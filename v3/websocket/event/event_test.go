package event

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	fws "github.com/gofiber/contrib/v3/websocket"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp/fasthttputil"
	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m,
		// fasthttp keeps a worker pool and a server-date refresher that
		// drain lazily after Server.Shutdown. The top of stack is
		// time.Sleep, so match these by any-frame.
		goleak.IgnoreAnyFunction("github.com/valyala/fasthttp.(*workerPool).Start.func1"),
		goleak.IgnoreAnyFunction("github.com/valyala/fasthttp.(*workerPool).Start.func2"),
		goleak.IgnoreAnyFunction("github.com/valyala/fasthttp.(*workerPool).workerFunc"),
		goleak.IgnoreAnyFunction("github.com/valyala/fasthttp.updateServerDate.func1"),
	)
}

const (
	numTestConn         = 10
	numParallelTestConn = 200
)

type HandlerMock struct {
	mock.Mock
	wg sync.WaitGroup
}

type WebsocketMock struct {
	mock.Mock
	mu         sync.RWMutex
	wg         sync.WaitGroup
	Conn       *websocket.Conn
	isAlive    bool
	queue      map[string]message
	attributes map[string]string
	UUID       string
	Locals     func(key string) interface{}
	Params     func(key string, defaultValue ...string) string
	Query      func(key string, defaultValue ...string) string
	Cookies    func(key string, defaultValue ...string) string
}

func resetState() {
	pool.Lock()
	pool.conn = make(map[string]ws)
	pool.snap = nil
	pool.members.Clear()
	pool.closed = nil
	pool.Unlock()
	listeners.list.Store(nil)
	draining.Store(false)
}

func (s *WebsocketMock) SetUUID(uuid string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, err := pool.get(uuid); err == nil {
		return ErrorUUIDDuplication
	}
	s.UUID = uuid
	return nil
}

func (s *WebsocketMock) GetIntAttribute(key string) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	value, ok := s.attributes[key]
	if ok {
		if intValue, err := strconv.Atoi(value); err == nil {
			return intValue
		}
	}
	return 0
}

func (s *WebsocketMock) GetStringAttribute(key string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	value, ok := s.attributes[key]
	if ok {
		return value
	}
	return ""
}

func (h *HandlerMock) OnCustomEvent(payload *EventPayload) {
	h.Called(payload)
	h.wg.Done()
}

func (s *WebsocketMock) Emit(message []byte, _ ...int) {
	s.Called(message)
	s.wg.Done()
}

func (s *WebsocketMock) IsAlive() bool {
	args := s.Called()
	return args.Bool(0)
}

func (s *WebsocketMock) GetUUID() string {
	return s.UUID
}

func TestPlainWebSocketClientReceivesEventResponse(t *testing.T) {
	resetState()

	app := fiber.New()
	ln := fasthttputil.NewInmemoryListener()
	wg := sync.WaitGroup{}

	defer func() {
		_ = app.Shutdown()
		_ = ln.Close()
	}()

	app.Use(upgradeMiddleware)
	On(EventMessage, func(payload *EventPayload) {
		if string(payload.Data) == "test" {
			payload.Kws.Emit([]byte("response"))
		}
	})
	app.Get("/", New(func(_ *Websocket) {}))

	go func() {
		_ = app.Listener(ln)
	}()

	wsURL := "ws://" + ln.Addr().String()
	for i := 0; i < numParallelTestConn; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			dialer := &websocket.Dialer{
				NetDial: func(network, addr string) (net.Conn, error) {
					return ln.Dial()
				},
				HandshakeTimeout: 45 * time.Second,
			}
			dial, _, err := dialer.Dial(wsURL, nil)
			require.NoError(t, err)
			defer func() { _ = dial.Close() }()

			require.NoError(t, dial.WriteMessage(websocket.TextMessage, []byte("test")))

			tp, msg, err := dial.ReadMessage()
			require.NoError(t, err)
			require.Equal(t, TextMessage, tp)
			require.Equal(t, "response", string(msg))
		}()
	}
	wg.Wait()
}

func TestGlobalFire(t *testing.T) {
	resetState()

	for i := 0; i < numTestConn; i++ {
		kws := createWS()
		pool.set(kws)
	}

	h := new(HandlerMock)
	h.On("OnCustomEvent", mock.Anything).Return(nil)
	h.wg.Add(numTestConn)

	On("customevent", h.OnCustomEvent)
	Fire("customevent", []byte("test"))

	h.wg.Wait()
	h.AssertNumberOfCalls(t, "OnCustomEvent", numTestConn)
}

func TestGlobalBroadcast(t *testing.T) {
	resetState()

	for i := 0; i < numParallelTestConn; i++ {
		mws := new(WebsocketMock)
		require.NoError(t, mws.SetUUID(mws.createUUID()))
		pool.set(mws)

		mws.On("Emit", mock.Anything).Return(nil)
		mws.wg.Add(1)
	}

	Broadcast([]byte("test"), TextMessage)

	for _, mws := range pool.snapshot() {
		mws.(*WebsocketMock).wg.Wait()
		mws.(*WebsocketMock).AssertNumberOfCalls(t, "Emit", 1)
	}
}

func TestGlobalEmitTo(t *testing.T) {
	resetState()

	aliveUUID := "80a80sdf809dsf"
	closedUUID := "las3dfj09808"

	alive := new(WebsocketMock)
	alive.UUID = aliveUUID
	pool.set(alive)

	closed := new(WebsocketMock)
	closed.UUID = closedUUID
	pool.set(closed)

	alive.On("Emit", mock.Anything).Return(nil)
	alive.On("IsAlive").Return(true)
	closed.On("IsAlive").Return(false)

	err := EmitTo("non-existent", []byte("error"))
	require.ErrorIs(t, err, ErrorInvalidConnection)

	err = EmitTo(closedUUID, []byte("error"))
	require.ErrorIs(t, err, ErrorInvalidConnection)

	alive.wg.Add(1)
	err = EmitTo(aliveUUID, []byte("test"))
	require.NoError(t, err)

	alive.wg.Wait()
	alive.AssertNumberOfCalls(t, "Emit", 1)
}

func TestGlobalEmitToList(t *testing.T) {
	resetState()

	uuids := []string{
		"80a80sdf809dsf",
		"las3dfj09808",
	}

	for _, id := range uuids {
		kws := new(WebsocketMock)
		require.NoError(t, kws.SetUUID(id))
		kws.On("Emit", mock.Anything).Return(nil)
		kws.On("IsAlive").Return(true)
		kws.wg.Add(1)
		pool.set(kws)
	}

	EmitToList(uuids, []byte("test"), TextMessage)

	for _, kws := range pool.snapshot() {
		kws.(*WebsocketMock).wg.Wait()
		kws.(*WebsocketMock).AssertNumberOfCalls(t, "Emit", 1)
	}
}

func TestWebsocketGetIntAttribute(t *testing.T) {
	kws := &Websocket{
		attributes: make(map[string]interface{}),
	}

	kws.SetAttribute("notInt", "")
	kws.SetAttribute("int", 3)

	require.Equal(t, 3, kws.GetIntAttribute("int"))
	require.Equal(t, 0, kws.GetIntAttribute("notInt"))
	require.Equal(t, 0, kws.GetIntAttribute("missing"))
}

func TestWebsocketGetStringAttribute(t *testing.T) {
	kws := &Websocket{
		attributes: make(map[string]interface{}),
	}

	kws.SetAttribute("notString", 3)
	kws.SetAttribute("str", "3")

	require.Equal(t, "3", kws.GetStringAttribute("str"))
	require.Equal(t, "", kws.GetStringAttribute("notString"))
	require.Equal(t, "", kws.GetStringAttribute("missing"))
}

func TestWebsocketSetUUIDUpdatesPool(t *testing.T) {
	resetState()

	kws := createWS()
	pool.set(kws)

	oldUUID := kws.GetUUID()
	newUUID := "new-uuid"

	err := kws.SetUUID(newUUID)
	require.NoError(t, err)
	require.Equal(t, newUUID, kws.GetUUID())

	_, err = pool.get(oldUUID)
	require.ErrorIs(t, err, ErrorInvalidConnection)

	poolEntry, err := pool.get(newUUID)
	require.NoError(t, err)
	require.Equal(t, kws, poolEntry)

	other := createWS()
	other.UUID = "other-uuid"
	pool.set(other)

	err = kws.SetUUID(other.UUID)
	require.ErrorIs(t, err, ErrorUUIDDuplication)
	require.Equal(t, newUUID, kws.GetUUID())

	poolEntry, err = pool.get(newUUID)
	require.NoError(t, err)
	require.Equal(t, kws, poolEntry)
}

func TestWebsocketSetUUIDAfterDisconnectStaysOutOfPool(t *testing.T) {
	resetState()

	kws := createWS()
	require.NoError(t, kws.SetUUID("name"))
	require.True(t, kws.hold()) // a listener that still runs, so the end is reported later
	kws.disconnected(nil)

	// The former UUID is free again and now belongs to another connection.
	successor := createWS()
	require.NoError(t, successor.SetUUID("name"))
	kws.release()

	require.ErrorIs(t, kws.SetUUID("late"), ErrorInvalidConnection)
	_, err := pool.get("late")
	require.ErrorIs(t, err, ErrorInvalidConnection, "a dead connection went back into the pool")

	poolEntry, err := pool.get("name")
	require.NoError(t, err, "a dead connection removed its successor from the pool")
	require.Equal(t, successor, poolEntry)
	require.Len(t, pool.snapshot(), 1)
}

func TestWebsocketCloseRemovesConnectionFromPool(t *testing.T) {
	resetState()

	kws := createWS()
	pool.set(kws)
	closeEvents := 0
	disconnectEvents := 0
	On(EventClose, func(*EventPayload) {
		closeEvents++
	})
	On(EventDisconnect, func(*EventPayload) {
		disconnectEvents++
	})

	kws.Close()
	kws.Close()
	var wg sync.WaitGroup
	wg.Add(numTestConn)
	for range numTestConn {
		go func() {
			defer wg.Done()
			kws.Close()
		}()
	}
	wg.Wait()

	require.False(t, kws.IsAlive())
	_, err := pool.get(kws.GetUUID())
	require.ErrorIs(t, err, ErrorInvalidConnection)
	require.Equal(t, 1, closeEvents)
	require.Equal(t, 1, disconnectEvents)
}

func TestWebsocketCloseDoesNotBlockOnFullQueue(t *testing.T) {
	resetState()

	kws := createWS()
	pool.set(kws)

	// Fill the send queue to capacity so any further write would block on the
	// queue channel if it were not guarded by the done channel.
	for i := 0; i < cap(kws.queue); i++ {
		kws.queue <- message{mType: TextMessage, data: []byte("queued")}
	}

	kws.Close()
	require.False(t, kws.IsAlive())

	// write() is the path that genuinely interacts with the queue. After Close
	// the done channel is closed, so write must return immediately via its
	// <-kws.done case instead of blocking on the full queue.
	done := make(chan struct{})
	go func() {
		kws.write(TextMessage, []byte("after close"))
		close(done)
	}()

	require.Eventually(t, func() bool {
		select {
		case <-done:
			return true
		default:
			return false
		}
	}, time.Second, time.Millisecond)
}

func TestDrainFlag(t *testing.T) {
	resetState()
	require.False(t, IsDraining())
	Drain()
	require.True(t, IsDraining())
	draining.Store(false)
	require.False(t, IsDraining())
}

func TestCloseAllSendsGoingAway(t *testing.T) {
	resetState()

	app := fiber.New()
	ln := fasthttputil.NewInmemoryListener()
	defer func() {
		_ = app.Shutdown()
		_ = ln.Close()
	}()

	app.Use(upgradeMiddleware)
	app.Get("/", New(func(_ *Websocket) {}))

	go func() { _ = app.Listener(ln) }()

	dialer := &websocket.Dialer{
		NetDial:          func(_, _ string) (net.Conn, error) { return ln.Dial() },
		HandshakeTimeout: 5 * time.Second,
	}

	const numConn = 5
	clients := make([]*websocket.Conn, 0, numConn)
	defer func() {
		for _, c := range clients {
			_ = c.Close()
		}
	}()

	for i := 0; i < numConn; i++ {
		conn, _, err := dialWithRetry(dialer, "ws://"+ln.Addr().String())
		require.NoError(t, err)
		clients = append(clients, conn)
	}

	// Give upgrades a moment to register in the pool.
	require.Eventually(t, func() bool {
		return len(pool.snapshot()) == numConn
	}, 2*time.Second, 10*time.Millisecond, "expected %d pool entries", numConn)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	require.NoError(t, CloseAll(ctx, websocket.CloseGoingAway, "bye"))

	for _, c := range clients {
		_, _, err := c.ReadMessage()
		require.Error(t, err)
		ce, ok := err.(*websocket.CloseError)
		require.True(t, ok, "expected *websocket.CloseError, got %T", err)
		require.Equal(t, websocket.CloseGoingAway, ce.Code)
		require.Equal(t, "bye", ce.Text)
	}

	require.Empty(t, pool.snapshot())
}

// Close and CloseAll return once the close frames are out. The process may exit next, which closing the sockets stands for.
func TestCloseFramesAreOutOnReturn(t *testing.T) {
	resetState()
	const numConn = 20
	accepted := make(chan *Websocket, numConn)
	app := fiber.New()
	ln := fasthttputil.NewInmemoryListener()
	defer func() {
		_ = app.Shutdown()
		_ = ln.Close()
	}()
	app.Use(upgradeMiddleware)
	app.Get("/", New(func(kws *Websocket) { accepted <- kws }))
	go func() { _ = app.Listener(ln) }()

	dialer := &websocket.Dialer{NetDial: func(_, _ string) (net.Conn, error) { return ln.Dial() }}
	var clients []*websocket.Conn
	var sockets []net.Conn
	for i := range numConn {
		client, _, err := dialWithRetry(dialer, "ws://"+ln.Addr().String())
		require.NoError(t, err)
		defer client.Close()
		clients = append(clients, client)
		kws := <-accepted
		sockets = append(sockets, kws.Conn.NetConn())
		if i%2 == 0 {
			kws.Close()
			_ = sockets[i].Close()
		}
	}
	require.NoError(t, CloseAll(context.Background(), websocket.CloseGoingAway, "bye"))
	for i, client := range clients {
		_ = sockets[i].Close()
		_, _, err := client.ReadMessage()
		require.True(t, websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway), "connection %d: %v", i, err)
	}
}

// CloseAll lets a message on its way to a slow peer finish, but not past its context.
func TestCloseAllWithAMessageInFlight(t *testing.T) {
	const size = 32 << 20
	for name, timeout := range map[string]time.Duration{"in time": 10 * time.Second, "expired": 200 * time.Millisecond} {
		t.Run(name, func(t *testing.T) {
			resetState()
			ln, err := net.Listen("tcp", "127.0.0.1:0") // an in-memory connection never blocks a write
			require.NoError(t, err)
			accepted := make(chan *Websocket, 1)
			app := fiber.New()
			defer func() { _ = app.Shutdown() }()
			app.Use(upgradeMiddleware)
			app.Get("/", New(func(kws *Websocket) { accepted <- kws }))
			go func() { _ = app.Listener(ln) }()
			client, _, err := websocket.DefaultDialer.Dial("ws://"+ln.Addr().String(), nil)
			require.NoError(t, err)
			defer client.Close()
			(<-accepted).Emit(make([]byte, size), BinaryMessage)
			_, r, err := client.NextReader() // the message has begun
			require.NoError(t, err)

			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- CloseAll(ctx, websocket.CloseGoingAway, "bye") }()
			if name == "expired" {
				select {
				case err := <-done:
					require.ErrorIs(t, err, context.DeadlineExceeded)
				case <-time.After(2 * time.Second):
					t.Fatal("CloseAll went on past its context")
				}
				return
			}
			time.Sleep(300 * time.Millisecond)
			msg, err := io.ReadAll(r)
			require.NoError(t, err)
			require.Len(t, msg, size)
			_, _, err = client.ReadMessage()
			require.True(t, websocket.IsCloseError(err, websocket.CloseGoingAway), "expected a 1001 close, got %v", err)
			require.NoError(t, <-done)
		})
	}
}

// An upgrade joins the pool only once its 101 is out. One that was asked for
// before CloseAll has to get the close frame all the same.
func TestCloseAllCoversUpgradesUnderWay(t *testing.T) {
	for _, beforeHandler := range []bool{true, false} {
		t.Run(fmt.Sprintf("beforeHandler=%v", beforeHandler), func(t *testing.T) {
			resetState()
			ran := make(chan string, 8)
			for _, event := range []string{EventConnect, EventClose, EventDisconnect, EventError} {
				On(event, func(p *EventPayload) { ran <- p.Name })
			}
			closeAll := func(now bool) {
				if now {
					_ = CloseAll(context.Background(), websocket.CloseGoingAway, "bye")
				}
			}
			dial := serve(t, func(c fiber.Ctx) error {
				early := c.Query("early") != ""
				closeAll(early && beforeHandler)
				err := c.Next()
				closeAll(early && !beforeHandler) // the 101 is still to be sent
				return err
			}, New(func(*Websocket) { ran <- "callback" }))

			early := dial("?early=1")
			require.NoError(t, early.SetReadDeadline(time.Now().Add(2*time.Second)))
			_, _, err := early.ReadMessage()
			require.Equal(t, &websocket.CloseError{Code: websocket.CloseGoingAway, Text: "bye"}, err)
			_, err = early.NetConn().Read(make([]byte, 1))
			require.ErrorIs(t, err, io.EOF)
			require.Empty(t, ran)

			late := dial("") // asks afterwards, and is served
			require.Equal(t, "callback", <-ran)
			require.Equal(t, EventConnect, <-ran)
			require.NoError(t, late.Close())
			require.Equal(t, EventDisconnect, <-ran) // not after the next case has begun to listen
			require.Equal(t, EventError, <-ran)
		})
	}
}

func TestCloseSendsFormatCloseMessage(t *testing.T) {
	resetState()

	app := fiber.New()
	ln := fasthttputil.NewInmemoryListener()
	defer func() {
		_ = app.Shutdown()
		_ = ln.Close()
	}()

	upgraded := make(chan *Websocket, 1)
	app.Use(upgradeMiddleware)
	app.Get("/", New(func(kws *Websocket) {
		upgraded <- kws
	}))

	go func() { _ = app.Listener(ln) }()

	dialer := &websocket.Dialer{
		NetDial:          func(_, _ string) (net.Conn, error) { return ln.Dial() },
		HandshakeTimeout: 5 * time.Second,
	}
	conn, _, err := dialWithRetry(dialer, "ws://"+ln.Addr().String())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	var kws *Websocket
	select {
	case kws = <-upgraded:
	case <-time.After(2 * time.Second):
		t.Fatal("upgrade did not complete")
	}

	go kws.Close()

	_, _, err = conn.ReadMessage()
	require.Error(t, err)
	ce, ok := err.(*websocket.CloseError)
	require.True(t, ok, "expected *websocket.CloseError, got %T (%v)", err, err)
	require.Equal(t, websocket.CloseNormalClosure, ce.Code)
	require.Equal(t, "Connection closed", ce.Text)
}

func TestLocalsKeepTypedKeys(t *testing.T) {
	resetState()

	app := fiber.New()
	ln := fasthttputil.NewInmemoryListener()
	defer func() {
		_ = app.Shutdown()
		_ = ln.Close()
	}()

	type ctxKey struct{}
	got := make(chan any, 1)
	app.Use(func(c fiber.Ctx) error {
		c.Locals(ctxKey{}, "typed")
		return c.Next()
	})
	app.Use(upgradeMiddleware)
	app.Get("/", New(func(kws *Websocket) {
		got <- kws.Locals(ctxKey{})
	}))

	go func() { _ = app.Listener(ln) }()

	dialer := &websocket.Dialer{
		NetDial:          func(_, _ string) (net.Conn, error) { return ln.Dial() },
		HandshakeTimeout: 5 * time.Second,
	}
	conn, _, err := dialWithRetry(dialer, "ws://"+ln.Addr().String())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	select {
	case v := <-got:
		require.Equal(t, "typed", v)
	case <-time.After(2 * time.Second):
		t.Fatal("upgrade did not complete")
	}
}

func TestCloseInterruptsReadDespitePongs(t *testing.T) {
	resetState()

	app := fiber.New()
	ln := fasthttputil.NewInmemoryListener()
	defer func() {
		_ = app.Shutdown()
		_ = ln.Close()
	}()

	upgraded := make(chan *Websocket, 1)
	app.Use(upgradeMiddleware)
	app.Get("/", NewWithConfig(func(kws *Websocket) {
		upgraded <- kws
	}, Config{
		PingInterval: time.Hour,
		// Long enough that shutdown completing at all proves it does not
		// depend on the read deadline expiring, whether the initial one or
		// one refreshed by a pong racing with Close.
		ReadIdleTimeout: time.Hour,
	}))

	go func() { _ = app.Listener(ln) }()

	dialer := &websocket.Dialer{
		NetDial:          func(_, _ string) (net.Conn, error) { return ln.Dial() },
		HandshakeTimeout: 5 * time.Second,
	}
	conn, _, err := dialWithRetry(dialer, "ws://"+ln.Addr().String())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	var kws *Websocket
	select {
	case kws = <-upgraded:
	case <-time.After(2 * time.Second):
		t.Fatal("upgrade did not complete")
	}

	// Keep pongs in flight before and during Close so a pong handler can be
	// mid-flight, past its done check, exactly when shutdown starts.
	stopPongs := make(chan struct{})
	pongsStopped := make(chan struct{})
	go func() {
		defer close(pongsStopped)
		for {
			select {
			case <-stopPongs:
				return
			default:
			}
			if err := conn.WriteControl(websocket.PongMessage, nil, time.Now().Add(time.Second)); err != nil {
				// The server closed the connection; nothing left to send.
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	defer func() {
		close(stopPongs)
		<-pongsStopped
	}()

	// Give the pong flood a moment to reach the read goroutine.
	time.Sleep(20 * time.Millisecond)

	kws.Close()

	require.Eventually(t, func() bool {
		kws.mu.RLock()
		defer kws.mu.RUnlock()
		return kws.Conn == nil
	}, 2*time.Second, 10*time.Millisecond)
}

func TestCloseConnNilsConnField(t *testing.T) {
	kws := createWS()
	kws.settings = resolveSettings(Config{})
	kws.closeConn()
	kws.mu.RLock()
	defer kws.mu.RUnlock()
	require.Nil(t, kws.Conn)
}

// serve runs the handlers behind an in-memory listener until the test ends and
// returns a func that opens a connection to them.
func serve(t *testing.T, handlers ...any) (dial func(query string) *websocket.Conn) {
	t.Helper()
	app := fiber.New()
	app.Get("/", handlers[0], handlers[1:]...)
	ln := fasthttputil.NewInmemoryListener()
	t.Cleanup(func() {
		_ = app.Shutdown()
		_ = ln.Close()
	})
	go func() { _ = app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true}) }()
	return func(query string) *websocket.Conn {
		t.Helper()
		conn, _, err := dialWithRetry(&websocket.Dialer{
			NetDial:          func(_, _ string) (net.Conn, error) { return ln.Dial() },
			HandshakeTimeout: 5 * time.Second,
		}, "ws://"+ln.Addr().String()+"/"+query)
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(10*time.Second)))
		return conn
	}
}

func TestPackageVarsAreReadAtUpgrade(t *testing.T) {
	resetState()
	defer func(size, retries int, interval, retry time.Duration) {
		SendQueueSize, MaxSendRetry, PongTimeout, RetrySendTimeout = size, retries, interval, retry
	}(SendQueueSize, MaxSendRetry, PongTimeout, RetrySendTimeout)

	accepted := make(chan *Websocket, 1)
	handler := New(func(kws *Websocket) { accepted <- kws })
	SendQueueSize, MaxSendRetry, PongTimeout, RetrySendTimeout = 4, 2, 10*time.Second, time.Millisecond
	conn := serve(t, handler)("")

	kws := <-accepted
	require.Equal(t, 4, cap(kws.queue))
	require.Equal(t, 2, kws.settings.maxSendRetry)
	require.Equal(t, 10*time.Second, kws.settings.pingInterval)
	require.Equal(t, 30*time.Second, kws.settings.readIdleTimeout)
	require.Equal(t, time.Millisecond, kws.settings.retrySendTimeout)

	// The vars are restored only once the connection no longer reads them.
	require.NoError(t, conn.Close())
	require.Eventually(t, func() bool { return len(pool.snapshot()) == 0 }, 5*time.Second, time.Millisecond)
}

func TestHeartbeatDefaultsMirrorSocketIO(t *testing.T) {
	s := resolveSettings(Config{})
	require.Equal(t, 25*time.Second, s.pingInterval)
	require.Equal(t, 45*time.Second, s.readIdleTimeout)

	// The idle timeout follows a custom interval by the ping timeout instead
	// of a multiple of it, and an explicit value wins.
	s = resolveSettings(Config{PingInterval: 10 * time.Second})
	require.Equal(t, 30*time.Second, s.readIdleTimeout)
	s = resolveSettings(Config{PingInterval: 10 * time.Second, PingTimeout: 5 * time.Second})
	require.Equal(t, 15*time.Second, s.readIdleTimeout)
	s = resolveSettings(Config{PingInterval: 10 * time.Second, ReadIdleTimeout: time.Minute})
	require.Equal(t, time.Minute, s.readIdleTimeout)
}

func TestPingIsSentAtInterval(t *testing.T) {
	resetState()

	app := fiber.New()
	ln := fasthttputil.NewInmemoryListener()
	defer func() {
		_ = app.Shutdown()
		_ = ln.Close()
	}()

	app.Use(upgradeMiddleware)
	app.Get("/", NewWithConfig(func(_ *Websocket) {},
		Config{PingInterval: 50 * time.Millisecond}))

	go func() { _ = app.Listener(ln) }()

	dialer := &websocket.Dialer{
		NetDial:          func(_, _ string) (net.Conn, error) { return ln.Dial() },
		HandshakeTimeout: 5 * time.Second,
	}
	conn, _, err := dialWithRetry(dialer, "ws://"+ln.Addr().String())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	pings := make(chan struct{}, 4)
	// Answered as gorilla's default handler does: the server keeps one ping in flight.
	conn.SetPingHandler(func(data string) error {
		select {
		case pings <- struct{}{}:
		default:
		}
		return conn.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(time.Second))
	})

	go func() {
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}()

	deadline := time.After(2 * time.Second)
	for i := 0; i < 2; i++ {
		select {
		case <-pings:
		case <-deadline:
			t.Fatalf("expected at least 2 pings within 2s, got %d", i)
		}
	}
}

func TestReadDeadlineFiresDisconnectOnSilentPeer(t *testing.T) {
	resetState()

	app := fiber.New()
	ln := fasthttputil.NewInmemoryListener()
	defer func() {
		_ = app.Shutdown()
		_ = ln.Close()
	}()

	disconnected := make(chan error, 1)
	On(EventDisconnect, func(p *EventPayload) {
		select {
		case disconnected <- p.Error:
		default:
		}
	})

	app.Use(upgradeMiddleware)
	app.Get("/", NewWithConfig(func(_ *Websocket) {},
		Config{
			PingInterval:    50 * time.Millisecond,
			ReadIdleTimeout: 150 * time.Millisecond,
		}))

	go func() { _ = app.Listener(ln) }()

	dialer := &websocket.Dialer{
		NetDial:          func(_, _ string) (net.Conn, error) { return ln.Dial() },
		HandshakeTimeout: 5 * time.Second,
	}
	conn, _, err := dialWithRetry(dialer, "ws://"+ln.Addr().String())
	require.NoError(t, err)
	// Suppress automatic pong response so the server's read deadline fires.
	conn.SetPingHandler(func(_ string) error { return nil })
	defer func() { _ = conn.Close() }()

	go func() {
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}()

	select {
	case discErr := <-disconnected:
		require.Error(t, discErr)
		type timeoutErr interface{ Timeout() bool }
		te, ok := discErr.(timeoutErr)
		require.True(t, ok, "expected error with Timeout() method, got %T", discErr)
		require.True(t, te.Timeout(), "expected timeout error, got %v", discErr)
	case <-time.After(2 * time.Second):
		t.Fatal("expected disconnect after read deadline")
	}
}

func TestReadLimitRejectsOversizedFrame(t *testing.T) {
	resetState()

	app := fiber.New()
	ln := fasthttputil.NewInmemoryListener()
	defer func() {
		_ = app.Shutdown()
		_ = ln.Close()
	}()

	disconnected := make(chan error, 1)
	On(EventDisconnect, func(p *EventPayload) {
		select {
		case disconnected <- p.Error:
		default:
		}
	})

	app.Use(upgradeMiddleware)
	app.Get("/", NewWithConfig(func(_ *Websocket) {}, Config{MaxMessageSize: 16}))

	go func() {
		_ = app.Listener(ln)
	}()

	dialer := &websocket.Dialer{
		NetDial: func(_, _ string) (net.Conn, error) {
			return ln.Dial()
		},
		HandshakeTimeout: 5 * time.Second,
	}
	conn, _, err := dialWithRetry(dialer, "ws://"+ln.Addr().String())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	require.NoError(t, conn.WriteMessage(websocket.TextMessage, make([]byte, 1024)))

	select {
	case discErr := <-disconnected:
		require.Error(t, discErr)
	case <-time.After(2 * time.Second):
		t.Fatal("expected disconnect event after oversize frame")
	}
}

func TestReadLimitRejectsOversizedCompressedMessage(t *testing.T) {
	resetState()

	app := fiber.New()
	ln := fasthttputil.NewInmemoryListener()
	defer func() {
		_ = app.Shutdown()
		_ = ln.Close()
	}()

	var delivered atomic.Int64
	On(EventMessage, func(p *EventPayload) {
		delivered.Store(int64(len(p.Data)))
	})
	disconnected := make(chan error, 1)
	On(EventDisconnect, func(p *EventPayload) {
		select {
		case disconnected <- p.Error:
		default:
		}
	})

	app.Use(upgradeMiddleware)
	app.Get("/", NewWithConfig(func(_ *Websocket) {}, Config{MaxMessageSize: 4096}, fws.Config{EnableCompression: true}))

	go func() {
		_ = app.Listener(ln)
	}()

	dialer := &websocket.Dialer{
		NetDial: func(_, _ string) (net.Conn, error) {
			return ln.Dial()
		},
		HandshakeTimeout:  5 * time.Second,
		EnableCompression: true,
	}
	conn, resp, err := dialWithRetry(dialer, "ws://"+ln.Addr().String())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	require.Contains(t, resp.Header.Get("Sec-WebSocket-Extensions"), "permessage-deflate")

	// 1 MiB of zeros is a few KiB on the wire: under the limit there, far over
	// it once inflated.
	conn.EnableWriteCompression(true)
	require.NoError(t, conn.WriteMessage(websocket.BinaryMessage, make([]byte, 1<<20)))

	select {
	case discErr := <-disconnected:
		require.ErrorIs(t, discErr, fws.ErrReadLimit)
	case <-time.After(2 * time.Second):
		t.Fatal("expected disconnect event after oversize compressed message")
	}
	require.Zero(t, delivered.Load(), "the message over the limit reached a listener")

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(2*time.Second)))
	_, _, err = conn.ReadMessage()
	require.True(t, websocket.IsCloseError(err, websocket.CloseMessageTooBig), "expected a 1009 close, got %v", err)
}

func dialWithRetry(dialer *websocket.Dialer, url string) (*websocket.Conn, *http.Response, error) {
	var lastErr error
	for i := 0; i < 50; i++ {
		conn, resp, err := dialer.Dial(url, nil)
		if err == nil {
			return conn, resp, nil
		}
		lastErr = err
		time.Sleep(10 * time.Millisecond)
	}
	return nil, nil, lastErr
}

func TestListenerPanicIsRecovered(t *testing.T) {
	resetState()

	kws := createWS()
	kws.settings = resolveSettings(Config{
		RecoverHandler: func(event string, r any) {
			atomic.AddInt32(panicCounter, 1)
		},
	})
	atomic.StoreInt32(panicCounter, 0)
	pool.set(kws)

	On(EventMessage, func(*EventPayload) {
		panic("listener boom")
	})
	survived := 0
	On(EventMessage, func(*EventPayload) {
		survived++
	})

	kws.fireEvent(EventMessage, []byte("ignored"), nil)

	require.Equal(t, int32(1), atomic.LoadInt32(panicCounter))
	require.Equal(t, 1, survived)
}

func TestEventPayloadDataIsIndependentOfReadBuffer(t *testing.T) {
	resetState()

	kws := createWS()
	pool.set(kws)

	var captured []byte
	On(EventMessage, func(p *EventPayload) {
		captured = p.Data
	})

	buf := []byte("first")
	kws.fireEvent(EventMessage, buf, nil)
	buf[0] = 'x'

	require.Equal(t, "first", string(captured))
}

func TestOffRemovesGlobalListener(t *testing.T) {
	resetState()

	var calls int32
	On(EventMessage, func(*EventPayload) { atomic.AddInt32(&calls, 1) })

	kws := createWS()
	kws.fireEvent(EventMessage, nil, nil)
	require.Equal(t, int32(1), atomic.LoadInt32(&calls))

	Off(EventMessage)
	kws.fireEvent(EventMessage, nil, nil)
	require.Equal(t, int32(1), atomic.LoadInt32(&calls))
}

func TestConnectionScopedListeners(t *testing.T) {
	resetState()

	var calls int32
	kws1 := createWS()
	kws2 := createWS()
	kws1.On(EventMessage, func(*EventPayload) { atomic.AddInt32(&calls, 1) })

	// A per-connection listener does not fire for other connections.
	kws2.fireEvent(EventMessage, nil, nil)
	require.Equal(t, int32(0), atomic.LoadInt32(&calls))

	// It fires for its own connection.
	kws1.fireEvent(EventMessage, nil, nil)
	require.Equal(t, int32(1), atomic.LoadInt32(&calls))

	// Off removes the per-connection listener.
	kws1.Off(EventMessage)
	kws1.fireEvent(EventMessage, nil, nil)
	require.Equal(t, int32(1), atomic.LoadInt32(&calls))
}

func TestGlobalAndScopedListenersBothFire(t *testing.T) {
	resetState()

	var global, local int32
	On(EventMessage, func(*EventPayload) { atomic.AddInt32(&global, 1) })

	kws := createWS()
	kws.On(EventMessage, func(*EventPayload) { atomic.AddInt32(&local, 1) })
	kws.fireEvent(EventMessage, nil, nil)

	require.Equal(t, int32(1), atomic.LoadInt32(&global))
	require.Equal(t, int32(1), atomic.LoadInt32(&local))
}

func TestSendDropFiresEventErrorAfterRetries(t *testing.T) {
	resetState()

	var errs int32
	On(EventError, func(p *EventPayload) {
		if errors.Is(p.Error, ErrorInvalidConnection) {
			atomic.AddInt32(&errs, 1)
		}
	})

	// createWS leaves Conn nil, so conn() returns nil and zero settings give
	// maxSendRetry 0: the message is requeued once and then dropped.
	kws := createWS()
	kws.queue <- message{mType: TextMessage, data: []byte("x")}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go kws.send(ctx)

	require.Eventually(t, func() bool {
		return atomic.LoadInt32(&errs) == 1
	}, time.Second, time.Millisecond)
}

func TestMethodEmitToFiresEventError(t *testing.T) {
	resetState()

	var errs int32
	On(EventError, func(p *EventPayload) {
		if errors.Is(p.Error, ErrorInvalidConnection) {
			atomic.AddInt32(&errs, 1)
		}
		p.Kws.Close()
	})
	On(EventError, func(*EventPayload) { atomic.AddInt32(&errs, 1) }) // also after that Close

	kws := createWS()
	err := kws.EmitTo("does-not-exist", []byte("x"))
	require.ErrorIs(t, err, ErrorInvalidConnection)
	require.Equal(t, int32(2), atomic.LoadInt32(&errs))
}

func TestMethodEmitToListFiresEventError(t *testing.T) {
	resetState()

	var errs int32
	On(EventError, func(*EventPayload) { atomic.AddInt32(&errs, 1) })

	kws := createWS()
	kws.EmitToList([]string{"missing-1", "missing-2"}, []byte("x"))
	require.Equal(t, int32(2), atomic.LoadInt32(&errs))
}

var panicCounter = new(int32)

func TestWebsocketDisconnectedFiresOnce(t *testing.T) {
	resetState()

	kws := createWS()
	pool.set(kws)
	disconnectEvents := 0
	errorEvents := 0
	On(EventDisconnect, func(payload *EventPayload) {
		require.Error(t, payload.Error)
		disconnectEvents++
	})
	On(EventError, func(payload *EventPayload) {
		require.Error(t, payload.Error)
		errorEvents++
	})

	testErr := errors.New("disconnect")
	kws.disconnected(testErr)
	kws.disconnected(testErr)
	kws.disconnected(nil)

	require.False(t, kws.IsAlive())
	_, err := pool.get(kws.GetUUID())
	require.ErrorIs(t, err, ErrorInvalidConnection)
	require.Equal(t, 1, disconnectEvents)
	require.Equal(t, 1, errorEvents)
}

func createWS() *Websocket {
	kws := &Websocket{
		Conn: nil,
		Locals: func(key any) any {
			return ""
		},
		Params: func(key string, defaultValue ...string) string {
			return ""
		},
		Query: func(key string, defaultValue ...string) string {
			return ""
		},
		Cookies: func(key string, defaultValue ...string) string {
			return ""
		},
		queue:      make(chan message, 1),
		done:       make(chan struct{}, 1),
		attributes: make(map[string]interface{}),
		isAlive:    true,
	}

	kws.UUID = kws.createUUID()
	return kws
}

func upgradeMiddleware(c fiber.Ctx) error {
	if fws.IsWebSocketUpgrade(c) {
		fiber.StoreInContext(c, "allowed", true)
		return c.Next()
	}
	return fiber.ErrUpgradeRequired
}

func (s *WebsocketMock) SetAttribute(_ string, _ interface{}) {
	panic("implement me")
}

func (s *WebsocketMock) GetAttribute(_ string) interface{} {
	panic("implement me")
}

func (s *WebsocketMock) EmitToList(_ []string, _ []byte, _ ...int) {
	panic("implement me")
}

func (s *WebsocketMock) EmitTo(_ string, _ []byte, _ ...int) error {
	panic("implement me")
}

func (s *WebsocketMock) Broadcast(_ []byte, _ bool, _ ...int) {
	panic("implement me")
}

func (s *WebsocketMock) Fire(_ string, _ []byte) {
	panic("implement me")
}

func (s *WebsocketMock) Close() {
	panic("implement me")
}

func (s *WebsocketMock) pong(_ context.Context) {
	panic("implement me")
}

func (s *WebsocketMock) write(_ int, message []byte) {
	s.Emit(message)
}

func (s *WebsocketMock) run(_ context.Context, _ context.CancelFunc, _ *sync.WaitGroup) {
	panic("implement me")
}

func (s *WebsocketMock) read(_ context.Context) {
	panic("implement me")
}

func (s *WebsocketMock) isPending() bool {
	return false
}

func (s *WebsocketMock) disconnected(_ error) bool {
	panic("implement me")
}

func (s *WebsocketMock) createUUID() string {
	return s.randomUUID()
}

func (s *WebsocketMock) randomUUID() string {
	return uuid.New().String()
}

func (s *WebsocketMock) fireEvent(_ string, _ []byte, _ error) {
	panic("implement me")
}

func (s *WebsocketMock) fireOwnedEvent(_ string, _ []byte, _ error) {
	panic("implement me")
}

func TestCloseReasonStaysValidUTF8(t *testing.T) {
	t.Run("short reason is untouched", func(t *testing.T) {
		require.Equal(t, "bye", closeReason("bye"))
	})

	t.Run("truncation lands on a rune boundary", func(t *testing.T) {
		// Each euro sign is three bytes, so a plain byte cut at 123 would slice
		// the 41st one in half and put invalid UTF-8 in the close frame.
		reason := closeReason(strings.Repeat("€", 50))
		require.LessOrEqual(t, len(reason), closeFrameMaxReason)
		require.True(t, utf8.ValidString(reason))
		require.Equal(t, 41, utf8.RuneCountInString(reason))
	})

	t.Run("ascii reason fills the limit exactly", func(t *testing.T) {
		reason := closeReason(strings.Repeat("a", 200))
		require.Len(t, reason, closeFrameMaxReason)
	})

	t.Run("invalid input is scrubbed", func(t *testing.T) {
		reason := closeReason("ok\xff\xfebye")
		require.True(t, utf8.ValidString(reason))
		require.Equal(t, "okbye", reason)
	})
}

func TestSanitizeCloseCode(t *testing.T) {
	// See sanitizeCloseCode for why each of these is rewritten.
	for _, code := range []int{
		0, 999, 1004, websocket.CloseAbnormalClosure, 1014,
		websocket.CloseTLSHandshake, 1016, 2999, 5000,
	} {
		require.Equal(t, websocket.CloseNormalClosure, sanitizeCloseCode(code),
			"code %d must not reach the wire", code)
	}

	// Everything a peer accepts travels unchanged.
	for _, code := range []int{
		websocket.CloseNormalClosure, websocket.CloseGoingAway,
		websocket.CloseProtocolError, websocket.CloseUnsupportedData,
		websocket.CloseInvalidFramePayloadData, websocket.ClosePolicyViolation,
		websocket.CloseMessageTooBig, websocket.CloseMandatoryExtension,
		websocket.CloseInternalServerErr, websocket.CloseServiceRestart,
		websocket.CloseTryAgainLater, 3000, 4000, 4999,
	} {
		require.Equal(t, code, sanitizeCloseCode(code), "code %d must survive", code)
	}

	// 1005 keeps its meaning: FormatCloseMessage renders it as an empty payload.
	require.Equal(t, websocket.CloseNoStatusReceived, sanitizeCloseCode(websocket.CloseNoStatusReceived))
	require.Empty(t, websocket.FormatCloseMessage(sanitizeCloseCode(websocket.CloseNoStatusReceived), "ignored"))
}

func TestCloseAllSanitizesReservedCode(t *testing.T) {
	// Each of these makes a conformant peer fail the connection with a protocol
	// error (see sanitizeCloseCode), so CloseAll must not send them.
	for _, code := range []int{1004, websocket.CloseAbnormalClosure, 1014, websocket.CloseTLSHandshake, 2999} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			resetState()

			app := fiber.New()
			ln := fasthttputil.NewInmemoryListener()
			defer func() {
				_ = app.Shutdown()
				_ = ln.Close()
			}()

			app.Use(upgradeMiddleware)
			app.Get("/", New(func(_ *Websocket) {}))

			go func() { _ = app.Listener(ln) }()

			dialer := &websocket.Dialer{
				NetDial:          func(_, _ string) (net.Conn, error) { return ln.Dial() },
				HandshakeTimeout: 5 * time.Second,
			}
			conn, _, err := dialWithRetry(dialer, "ws://"+ln.Addr().String())
			require.NoError(t, err)
			defer conn.Close()

			require.Eventually(t, func() bool {
				return len(pool.snapshot()) == 1
			}, 2*time.Second, 10*time.Millisecond)

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			require.NoError(t, CloseAll(ctx, code, strings.Repeat("€", 50)))

			// The peer reads a well formed close rather than rejecting the
			// frame, and the reason survives as valid UTF-8 within the limit.
			_, _, err = conn.ReadMessage()
			require.Error(t, err)
			var ce *websocket.CloseError
			require.ErrorAs(t, err, &ce)
			require.Equal(t, websocket.CloseNormalClosure, ce.Code)
			require.True(t, utf8.ValidString(ce.Text))
			require.LessOrEqual(t, len(ce.Text), closeFrameMaxReason)
		})
	}
}

func TestCallbackPanicDoesNotStrandPoolEntry(t *testing.T) {
	resetState()

	app := fiber.New()
	ln := fasthttputil.NewInmemoryListener()
	defer func() {
		_ = app.Shutdown()
		_ = ln.Close()
	}()

	type disconnect struct {
		err      error
		detached bool
	}
	disconnects := make(chan disconnect, 1)
	On(EventDisconnect, func(p *EventPayload) {
		disconnects <- disconnect{err: p.Error, detached: p.Kws.conn() == nil}
	})

	app.Use(upgradeMiddleware)
	app.Get("/", NewWithConfig(func(_ *Websocket) {
		panic("callback boom")
	}, Config{}, fws.Config{
		RecoverHandler: func(c *fws.Conn) {
			if r := recover(); r != nil {
				_ = c.WriteJSON(fiber.Map{"error": r})
			}
		},
	}))

	go func() { _ = app.Listener(ln) }()

	dialer := &websocket.Dialer{
		NetDial:          func(_, _ string) (net.Conn, error) { return ln.Dial() },
		HandshakeTimeout: 5 * time.Second,
	}
	conn, _, err := dialWithRetry(dialer, "ws://"+ln.Addr().String())
	require.NoError(t, err)
	defer conn.Close()

	// The cleanup must not run ahead of the middleware's recover handler: the
	// client still receives the error frame the handler is documented to send.
	var msg fiber.Map
	require.NoError(t, conn.ReadJSON(&msg))
	require.Equal(t, "callback boom", msg["error"])

	// A panicking callback must still leave the pool: a stranded entry has a
	// done channel nobody closes, so every later Broadcast would block.
	require.Eventually(t, func() bool {
		return len(pool.snapshot()) == 0
	}, 2*time.Second, 10*time.Millisecond, "panicking callback stranded a pool entry")

	// Listeners learn it was a crash, not a clean close, and the helper no
	// longer points at the wrapper the middleware is about to recycle.
	select {
	case d := <-disconnects:
		require.ErrorIs(t, d.err, ErrorCallbackPanic)
		require.True(t, d.detached, "kws.Conn still aliases the pooled wrapper")
	case <-time.After(2 * time.Second):
		t.Fatal("EventDisconnect was not fired for the panicking callback")
	}

	// The socket must be closed rather than left dangling; a timeout here means
	// it stayed open.
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, _, err = conn.ReadMessage()
	require.Error(t, err)
	var netErr net.Error
	require.False(t, errors.As(err, &netErr) && netErr.Timeout(),
		"panicking callback left the connection open: %v", err)
}

func TestCallbackPanicAfterCloseStillReportsError(t *testing.T) {
	resetState()

	app := fiber.New()
	ln := fasthttputil.NewInmemoryListener()
	defer func() {
		_ = app.Shutdown()
		_ = ln.Close()
	}()

	disconnects := make(chan error, 2)
	On(EventDisconnect, func(p *EventPayload) { disconnects <- p.Error })
	errs := make(chan error, 2)
	On(EventError, func(p *EventPayload) { errs <- p.Error })

	app.Use(upgradeMiddleware)
	app.Get("/", NewWithConfig(func(kws *Websocket) {
		// The callback ends the connection cleanly and only then crashes.
		kws.Close()
		panic("callback boom after close")
	}, Config{}, fws.Config{
		RecoverHandler: func(*fws.Conn) { _ = recover() },
	}))

	go func() { _ = app.Listener(ln) }()

	dialer := &websocket.Dialer{
		NetDial:          func(_, _ string) (net.Conn, error) { return ln.Dial() },
		HandshakeTimeout: 5 * time.Second,
	}
	conn, _, err := dialWithRetry(dialer, "ws://"+ln.Addr().String())
	require.NoError(t, err)
	defer conn.Close()

	// The close the callback asked for is what the peer sees.
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, _, err = conn.ReadMessage()
	require.True(t, websocket.IsCloseError(err, websocket.CloseNormalClosure), "expected the callback's close frame, got %v", err)

	// The disconnect was clean and happened once; the crash is still reported
	// on EventError instead of vanishing into the already-spent disconnect.
	select {
	case discErr := <-disconnects:
		require.NoError(t, discErr)
	case <-time.After(2 * time.Second):
		t.Fatal("EventDisconnect was not fired for the close")
	}
	select {
	case panicErr := <-errs:
		require.ErrorIs(t, panicErr, ErrorCallbackPanic)
	case <-time.After(2 * time.Second):
		t.Fatal("EventError with ErrorCallbackPanic was not fired")
	}
	select {
	case discErr := <-disconnects:
		t.Fatalf("EventDisconnect fired twice, second with %v", discErr)
	case <-time.After(100 * time.Millisecond):
	}
	require.Eventually(t, func() bool {
		return len(pool.snapshot()) == 0
	}, 2*time.Second, 10*time.Millisecond)
}

// Once user code has closed a connection, nothing more is dispatched for it;
// the tear-down events still reach every listener.
func TestCloseStopsDispatch(t *testing.T) {
	for _, tc := range []struct {
		name       string
		closeEvent string // empty: the New callback closes
		want       []string
	}{
		{"callback", "", []string{"close 1", "close 2", "disconnect 1", "disconnect 2"}},
		{"connect listener", EventConnect, []string{"refuse", "close 1", "close 2", "disconnect 1", "disconnect 2"}},
		{"message listener", EventMessage, []string{"connect", "connect local", "refuse", "close 1", "close 2", "disconnect 1", "disconnect 2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetState()

			var mu sync.Mutex
			var order []string
			record := func(s string) EventCallback {
				return func(*EventPayload) {
					mu.Lock()
					order = append(order, s)
					mu.Unlock()
				}
			}
			if tc.closeEvent != "" {
				On(tc.closeEvent, func(p *EventPayload) {
					record("refuse")(p)
					p.Kws.Close()
				})
			}
			On(EventConnect, record("connect"))
			On(EventMessage, record("message"))
			On(EventClose, record("close 1"))
			On(EventClose, record("close 2"))
			On(EventDisconnect, record("disconnect 1"))
			On(EventDisconnect, record("disconnect 2"))

			app := fiber.New()
			ln := fasthttputil.NewInmemoryListener()
			defer func() {
				_ = app.Shutdown()
				_ = ln.Close()
			}()

			app.Use(upgradeMiddleware)
			app.Get("/", New(func(kws *Websocket) {
				kws.On(EventConnect, record("connect local"))
				kws.On(EventMessage, record("message local"))
				if tc.closeEvent == "" {
					kws.Close()
				}
			}))

			go func() { _ = app.Listener(ln) }()

			dialer := &websocket.Dialer{
				NetDial:          func(_, _ string) (net.Conn, error) { return ln.Dial() },
				HandshakeTimeout: 5 * time.Second,
			}
			conn, _, err := dialWithRetry(dialer, "ws://"+ln.Addr().String())
			require.NoError(t, err)
			defer conn.Close()
			if tc.closeEvent == EventMessage {
				require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte("after close")))
			}

			require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
			_, _, err = conn.ReadMessage()
			require.True(t, websocket.IsCloseError(err, websocket.CloseNormalClosure), "expected the close frame, got %v", err)
			_, err = conn.NetConn().Read(make([]byte, 1))
			require.ErrorIs(t, err, io.EOF)

			// After a Close on the read goroutine the socket can close before the disconnect listeners ran.
			require.Eventually(t, func() bool {
				mu.Lock()
				defer mu.Unlock()
				return len(order) >= len(tc.want)
			}, 5*time.Second, time.Millisecond)
			mu.Lock()
			defer mu.Unlock()
			require.Equal(t, tc.want, order)
			require.Empty(t, pool.snapshot())
		})
	}
}

func requireReturns(t *testing.T, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the call did not return")
	}
}

// EventClose listeners can lead back to the close that runs them.
func TestCloseFromCloseListeners(t *testing.T) {
	closeAll := func(*Websocket) { _ = CloseAll(context.Background(), websocket.CloseGoingAway, "bye") }
	var other atomic.Pointer[Websocket]
	for name, tc := range map[string]struct{ outer, inner func(*Websocket) }{
		"Close in Close":       {(*Websocket).Close, (*Websocket).Close},
		"Close in CloseAll":    {closeAll, (*Websocket).Close},
		"CloseAll in Close":    {(*Websocket).Close, closeAll},
		"CloseAll in CloseAll": {closeAll, closeAll},
		"failed EmitTo":        {(*Websocket).Close, func(kws *Websocket) { _ = kws.EmitTo("gone", nil) }},
		"two connections":      {(*Websocket).Close, func(*Websocket) { other.Load().Close() }},
	} {
		t.Run(name, func(t *testing.T) {
			resetState()
			accepted := make(chan *Websocket, 2)
			dial := serve(t, New(func(kws *Websocket) { accepted <- kws }))
			conns := []*websocket.Conn{dial(""), dial("")}
			kws := <-accepted
			other.Store(<-accepted)

			var closes, disconnects atomic.Int32
			On(EventClose, func(p *EventPayload) {
				if p.Kws == other.Load() {
					kws.Close()
				} else {
					tc.inner(p.Kws)
				}
				assert.False(t, kws.IsAlive(), "alive after Close")
			})
			On(EventClose, func(*EventPayload) { closes.Add(1) })
			On(EventDisconnect, func(*EventPayload) { disconnects.Add(1) })
			On(EventError, func(p *EventPayload) { p.Kws.Close() })

			requireReturns(t, func() {
				tc.outer(kws)
				other.Load().Close()
			})
			require.EqualValues(t, 2, closes.Load())
			require.EqualValues(t, 2, disconnects.Load())
			for _, conn := range conns {
				_, err := io.ReadAll(conn.NetConn())
				require.NoError(t, err, "the socket stays open")
			}
		})
	}
}

// A listener refuses what it is given with Close. That holds on a connection
// that was lost before, except for what EventDisconnect listeners fire to clean up.
func TestCloseStopsAFireOnADeadConnection(t *testing.T) {
	for _, tc := range []struct {
		name    string
		firedBy string
		refuse  func(*Websocket)
		want    int32
	}{
		{"fired by a message listener", EventMessage, (*Websocket).Close, 0},
		{"fired once the end is reported", "", (*Websocket).Close, 0},
		{"clean-up", EventDisconnect, (*Websocket).Close, 1},
		{"clean-up, closed by an EventError listener", EventDisconnect, func(kws *Websocket) { _ = kws.EmitTo("gone", nil) }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetState()
			var ran atomic.Int32
			On("command", func(p *EventPayload) { tc.refuse(p.Kws) })
			On("command", func(*EventPayload) { ran.Add(1) })
			On(EventError, func(p *EventPayload) { p.Kws.Close() })
			fire := func(p *EventPayload) {
				if p.Name == tc.firedBy {
					p.Kws.Fire("command", nil)
				}
			}
			On(EventMessage, func(p *EventPayload) {
				p.Kws.sendFailed(errors.New("write failed"))
				fire(p)
			})
			reported := make(chan *Websocket, 1)
			On(EventDisconnect, func(p *EventPayload) {
				fire(p)
				reported <- p.Kws
			})

			conn := serve(t, New(func(*Websocket) {}))("")
			require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte("command")))
			kws := <-reported
			if tc.firedBy == "" {
				kws.telling.Wait()
				kws.Fire("command", nil)
			}
			require.Equal(t, tc.want, ran.Load())
		})
	}
}

// An application refuses a client with a close code of its own by closing
// kws.Conn rather than calling Close.
func TestClosingConnEndsTheConnection(t *testing.T) {
	for closedBy, want := range map[string][]string{
		"callback":   nil,
		EventConnect: {"refuse"},
		EventMessage: {EventConnect, "refuse"},
	} {
		t.Run(closedBy, func(t *testing.T) {
			resetState()
			var ran []string // by one goroutine after the other
			refuse := func(kws *Websocket) {
				_ = kws.Conn.WriteControl(CloseMessage, fws.FormatCloseMessage(fws.ClosePolicyViolation, "no"), time.Now().Add(time.Second))
				_ = kws.Conn.Close()
			}
			On(closedBy, func(p *EventPayload) {
				ran = append(ran, "refuse")
				refuse(p.Kws)
			})
			On(EventConnect, func(p *EventPayload) { ran = append(ran, p.Name) })
			On(EventMessage, func(p *EventPayload) { ran = append(ran, p.Name) })
			reported := make(chan error, 1)
			On(EventDisconnect, func(p *EventPayload) { reported <- p.Error })

			conn := serve(t, New(func(kws *Websocket) {
				if closedBy == "callback" {
					refuse(kws)
				}
			}))("")
			_ = conn.WriteMessage(websocket.TextMessage, []byte("hello"))
			_, _, err := conn.ReadMessage()
			require.True(t, websocket.IsCloseError(err, websocket.ClosePolicyViolation), "expected the 1008 close, got %v", err)
			require.ErrorIs(t, <-reported, net.ErrClosed)
			require.Equal(t, want, ran)
		})
	}
}

func TestConnectSkipsConnectionDeadAtDispatch(t *testing.T) {
	resetState()

	var fired atomic.Int32
	On(EventConnect, func(*EventPayload) { fired.Add(1) })

	kws := createWS()
	// The early sender failed a write after NewWithConfig last saw it alive.
	kws.disconnected(errors.New("write failed"))
	kws.fireEvent(EventConnect, nil, nil)
	require.Zero(t, fired.Load(), "EventConnect ran on a disconnected connection")
}

func TestConnectListenerPanicRefusesConnection(t *testing.T) {
	resetState()

	// An authorization listener that crashes before it gets to Close.
	On(EventConnect, func(*EventPayload) { panic("connect boom") })
	var later atomic.Int32
	On(EventConnect, func(*EventPayload) { later.Add(1) })
	disconnects := make(chan error, 1)
	On(EventDisconnect, func(p *EventPayload) { disconnects <- p.Error })
	errs := make(chan error, 1)
	On(EventError, func(p *EventPayload) { errs <- p.Error })

	app := fiber.New()
	ln := fasthttputil.NewInmemoryListener()
	defer func() {
		_ = app.Shutdown()
		_ = ln.Close()
	}()

	accepted := make(chan *Websocket, 1)
	app.Use(upgradeMiddleware)
	app.Get("/", New(func(kws *Websocket) { accepted <- kws }))

	go func() { _ = app.Listener(ln) }()

	dialer := &websocket.Dialer{
		NetDial:          func(_, _ string) (net.Conn, error) { return ln.Dial() },
		HandshakeTimeout: 5 * time.Second,
	}
	conn, _, err := dialWithRetry(dialer, "ws://"+ln.Addr().String())
	require.NoError(t, err)
	defer conn.Close()
	kws := <-accepted

	require.Eventually(t, func() bool {
		return !kws.isPending() || !kws.IsAlive()
	}, 5*time.Second, time.Millisecond)
	Broadcast([]byte("members only"))

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, msg, err := conn.ReadMessage()
	require.True(t, websocket.IsCloseError(err, websocket.CloseInternalServerErr), "expected a 1011 close, got %q / %v", msg, err)
	require.Zero(t, later.Load(), "an EventConnect listener ran after an earlier one panicked")
	select {
	case discErr := <-disconnects:
		require.ErrorIs(t, discErr, ErrorCallbackPanic)
	case <-time.After(2 * time.Second):
		t.Fatal("EventDisconnect was not fired for the panicking connect listener")
	}
	select {
	case evErr := <-errs:
		require.ErrorIs(t, evErr, ErrorCallbackPanic)
	case <-time.After(2 * time.Second):
		t.Fatal("EventError was not fired for the panicking connect listener")
	}
	require.Eventually(t, func() bool {
		return len(pool.snapshot()) == 0
	}, 2*time.Second, 10*time.Millisecond)
}

func TestConnectListenerPanicAfterEmitReportsPanic(t *testing.T) {
	resetState()

	// Queued writes that fail on the close frame must not take over the disconnect cause.
	On(EventConnect, func(p *EventPayload) {
		for range SendQueueSize {
			p.Kws.Emit([]byte("queued"))
		}
		panic("connect boom")
	})
	disconnects := make(chan error, 1)
	On(EventDisconnect, func(p *EventPayload) { disconnects <- p.Error })

	app := fiber.New()
	ln := fasthttputil.NewInmemoryListener()
	defer func() {
		_ = app.Shutdown()
		_ = ln.Close()
	}()

	app.Use(upgradeMiddleware)
	app.Get("/", New(func(*Websocket) {}))

	go func() { _ = app.Listener(ln) }()

	dialer := &websocket.Dialer{
		NetDial:          func(_, _ string) (net.Conn, error) { return ln.Dial() },
		HandshakeTimeout: 5 * time.Second,
	}
	conn, _, err := dialWithRetry(dialer, "ws://"+ln.Addr().String())
	require.NoError(t, err)
	defer conn.Close()
	go func() {
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}()

	select {
	case discErr := <-disconnects:
		require.ErrorIs(t, discErr, ErrorCallbackPanic)
	case <-time.After(5 * time.Second):
		t.Fatal("EventDisconnect was not fired for the panicking connect listener")
	}
}

func TestConnectListenerPanicAfterAcceptKeepsConnection(t *testing.T) {
	resetState()

	var armed atomic.Bool
	On(EventConnect, func(*EventPayload) {
		if armed.Load() {
			panic("connect boom")
		}
	})

	app := fiber.New()
	ln := fasthttputil.NewInmemoryListener()
	defer func() {
		_ = app.Shutdown()
		_ = ln.Close()
	}()

	accepted := make(chan *Websocket, 1)
	app.Use(upgradeMiddleware)
	app.Get("/", New(func(kws *Websocket) { accepted <- kws }))

	go func() { _ = app.Listener(ln) }()

	dialer := &websocket.Dialer{
		NetDial:          func(_, _ string) (net.Conn, error) { return ln.Dial() },
		HandshakeTimeout: 5 * time.Second,
	}
	conn, _, err := dialWithRetry(dialer, "ws://"+ln.Addr().String())
	require.NoError(t, err)
	defer conn.Close()
	kws := <-accepted

	require.Eventually(t, func() bool { return !kws.isPending() }, 5*time.Second, time.Millisecond)
	// The app fires "connect" itself on a connection that is already a member.
	armed.Store(true)
	Fire(EventConnect, nil)
	require.True(t, kws.IsAlive(), "an accepted connection was closed by a panic in an app-fired connect")

	Broadcast([]byte("still here"))
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, msg, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "still here", string(msg))
}

func TestCallbackEmitBeyondQueueSizeDoesNotBlock(t *testing.T) {
	resetState()

	app := fiber.New()
	ln := fasthttputil.NewInmemoryListener()
	defer func() {
		_ = app.Shutdown()
		_ = ln.Close()
	}()

	const queueSize = 4
	const numMessages = 3 * queueSize
	returned := make(chan struct{})
	app.Use(upgradeMiddleware)
	app.Get("/", NewWithConfig(func(kws *Websocket) {
		// A history replay larger than the queue.
		for i := range numMessages {
			kws.Emit([]byte(strconv.Itoa(i)))
		}
		close(returned)
	}, Config{SendQueueSize: queueSize}))

	go func() { _ = app.Listener(ln) }()

	dialer := &websocket.Dialer{
		NetDial:          func(_, _ string) (net.Conn, error) { return ln.Dial() },
		HandshakeTimeout: 5 * time.Second,
	}
	conn, _, err := dialWithRetry(dialer, "ws://"+ln.Addr().String())
	require.NoError(t, err)
	defer conn.Close()

	// Read while the callback runs, as a client would: nothing dropped, in order.
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	for i := range numMessages {
		_, msg, err := conn.ReadMessage()
		require.NoError(t, err, "callback is still blocked in Emit on a full queue")
		require.Equal(t, strconv.Itoa(i), string(msg))
	}
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("callback is still blocked in Emit on a full queue")
	}

	require.NoError(t, conn.Close())
	require.Eventually(t, func() bool {
		return len(pool.snapshot()) == 0
	}, 5*time.Second, 10*time.Millisecond)
}

func TestEmitOnADeadConnectionQueuesNothing(t *testing.T) {
	resetState()
	kws := createWS()
	kws.queue = make(chan message, 64)
	kws.disconnected(nil)
	for range cap(kws.queue) {
		kws.Emit([]byte("late"))
	}
	require.Empty(t, kws.queue)
}

func TestFinishAcceptFiresAFailedSendOnce(t *testing.T) {
	resetState()
	var disconnects atomic.Int32
	On(EventDisconnect, func(*EventPayload) { disconnects.Add(1) })
	kws := createWS()
	pool.set(kws)

	kws.sendFailed(errors.New("broken pipe"))
	kws.finishAccept()
	kws.finishAccept()

	require.Equal(t, int32(1), disconnects.Load())
	resetState()
}

func TestSendFailureDuringCallbackDisconnectsAfterIt(t *testing.T) {
	resetState()

	var mu sync.Mutex
	var order []string
	record := func(s string) {
		mu.Lock()
		order = append(order, s)
		mu.Unlock()
	}
	disconnected := make(chan struct{}, 1)
	On(EventDisconnect, func(*EventPayload) {
		record("disconnect")
		disconnected <- struct{}{}
	})

	app := fiber.New()
	ln := fasthttputil.NewInmemoryListener()
	defer func() {
		_ = app.Shutdown()
		_ = ln.Close()
	}()

	hungUp := make(chan struct{})
	app.Use(upgradeMiddleware)
	app.Get("/", New(func(kws *Websocket) {
		<-hungUp
		kws.Emit([]byte("history"))
		assert.Eventually(t, func() bool { return !kws.IsAlive() }, 5*time.Second, time.Millisecond)
		kws.On(EventDisconnect, func(*EventPayload) { record("local disconnect") })
		select {
		case <-disconnected:
		case <-time.After(100 * time.Millisecond):
		}
		record("callback returned")
	}))

	go func() { _ = app.Listener(ln) }()

	dialer := &websocket.Dialer{
		NetDial:          func(_, _ string) (net.Conn, error) { return ln.Dial() },
		HandshakeTimeout: 5 * time.Second,
	}
	conn, _, err := dialWithRetry(dialer, "ws://"+ln.Addr().String())
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	close(hungUp)

	assert.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(order) == 3
	}, 5*time.Second, time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{"callback returned", "disconnect", "local disconnect"}, order)
	require.Empty(t, pool.snapshot())
}

// EventDisconnect is the only chance to drop what a listener set up, so it comes
// after a listener that was running when the connection was lost.
func TestLostConnectionIsReportedAfterTheRunningListener(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg   Config
		event string               // the listener is for EventMessage if this is empty
		start func(kws *Websocket) // fires event
		lose  func(kws *Websocket)
	}{
		"failed write": {lose: func(kws *Websocket) { kws.Emit([]byte("reply")) }},
		"failed ping":  {cfg: Config{PingInterval: 10 * time.Millisecond}},
		"CloseAll": {lose: func(*Websocket) {
			go func() { _ = CloseAll(context.Background(), websocket.CloseGoingAway, "bye") }()
		}},
		"EventError listener": {event: EventError, start: func(kws *Websocket) { _ = kws.EmitTo("gone", nil) }},
		"EventClose listener": {event: EventClose, start: (*Websocket).Close},
	} {
		t.Run(name, func(t *testing.T) {
			resetState()
			order := make(chan string, 3)
			early := make(chan struct{})
			running := make(chan struct{}, 2)
			hungUp := make(chan struct{})
			On(EventDisconnect, func(*EventPayload) {
				order <- "disconnect"
				close(early)
			})
			On(cmp.Or(tc.event, EventMessage), func(p *EventPayload) {
				running <- struct{}{}
				<-hungUp
				if tc.lose != nil {
					tc.lose(p.Kws)
				}
				assert.Eventually(t, func() bool { return !p.Kws.IsAlive() }, 5*time.Second, time.Millisecond)
				select {
				case <-early:
				case <-time.After(50 * time.Millisecond):
				}
				order <- "listener returns"
			})

			conn := serve(t, NewWithConfig(func(kws *Websocket) {
				if tc.start != nil {
					go tc.start(kws)
				}
			}, tc.cfg))("")
			if tc.start == nil {
				require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte("join")))
			}
			<-running
			require.NoError(t, conn.Close())
			close(hungUp)
			require.Equal(t, "listener returns", <-order)
			require.Equal(t, "disconnect", <-order)
		})
	}
}

// The peer may hang up before the listeners for EventClose run.
func TestEventCloseComesBeforeEventDisconnect(t *testing.T) {
	resetState()
	for range 2000 {
		kws := createWS()
		var gone atomic.Bool
		kws.On(EventDisconnect, func(*EventPayload) { gone.Store(true) })
		kws.On(EventClose, func(*EventPayload) { assert.False(t, gone.Load()) })
		var wg sync.WaitGroup
		wg.Go(kws.Close)
		wg.Go(func() {
			for !kws.closing.Load() {
				runtime.Gosched()
			}
			kws.disconnected(nil)
		})
		wg.Wait()
	}
}

// Also if the peer's answer ends the connection while another listener still runs.
func TestCloseFiresEventDisconnectBeforeItReturns(t *testing.T) {
	resetState()
	kws := createWS()
	require.True(t, kws.hold()) // the other listener
	var events []string
	kws.On(EventClose, func(p *EventPayload) {
		kws.disconnected(nil)
		events = append(events, p.Name)
	})
	kws.On(EventDisconnect, func(p *EventPayload) { events = append(events, p.Name) })
	kws.Close()
	require.Equal(t, []string{EventClose, EventDisconnect}, events)
	kws.release()
}

func TestNothingFollowsEventDisconnect(t *testing.T) {
	resetState()
	for range 200 {
		kws := createWS()
		var gone atomic.Bool
		kws.On(EventDisconnect, func(*EventPayload) { gone.Store(true) })
		for _, event := range []string{EventMessage, EventPing, EventPong} {
			kws.On(event, func(*EventPayload) {
				runtime.Gosched()
				assert.False(t, gone.Load(), "%s ran on after EventDisconnect", event)
			})
		}
		var wg sync.WaitGroup
		wg.Go(func() {
			for alive := true; alive; { // once more on the dead connection
				alive = kws.IsAlive()
				for _, event := range []string{EventMessage, EventPing, EventPong} {
					kws.fireEvent(event, nil, nil)
				}
			}
		})
		wg.Go(func() { kws.disconnected(errors.New("write failed")) })
		wg.Wait()
		require.True(t, gone.Load())
	}
}

// EventDisconnect waits for a listener that may itself wait for the event, for
// instance with a context it cancels, or for CloseAll, which waits for it too.
func TestNoListenerWaitsForItselfForEver(t *testing.T) {
	for name, tc := range map[string]struct {
		pending bool
		listen  func(kws *Websocket)
	}{
		"waits for EventDisconnect":        {false, func(kws *Websocket) { kws.disconnected(errors.New("write failed")) }},
		"calls CloseAll":                   {false, func(*Websocket) { _ = CloseAll(context.Background(), websocket.CloseGoingAway, "") }},
		"New callback that calls CloseAll": {true, func(*Websocket) { _ = CloseAll(context.Background(), websocket.CloseGoingAway, "") }},
	} {
		t.Run(name, func(t *testing.T) {
			resetState()
			synctest.Test(t, func(t *testing.T) {
				kws := createWS()
				kws.pending.Store(tc.pending)
				pool.set(kws)
				gone := make(chan struct{})
				kws.On(EventDisconnect, func(*EventPayload) { close(gone) })
				start := time.Now()
				require.True(t, kws.hold()) // what the callback and a running listener have in common
				tc.listen(kws)
				<-gone
				require.Equal(t, listenerGrace, time.Since(start)) // on the bubble's clock
				kws.release()
			})
		})
	}
}

// An EventDisconnect listener that calls CloseAll would wait for itself if its connection was still in the pool.
func TestDisconnectIsReportedOutsideThePool(t *testing.T) {
	resetState()
	kws := createWS()
	pool.set(kws)
	inPool := make(chan bool, 1)
	kws.On(EventDisconnect, func(*EventPayload) {
		_, ok := pool.members.Load(kws)
		inPool <- ok
	})

	pool.Lock() // stops the first failure once it has marked the connection as dead
	go kws.disconnected(errors.New("read failed"))
	<-kws.done
	go kws.tell()                     // as a second failure does, or the timer for slow listeners
	time.Sleep(20 * time.Millisecond) // for it to get as far as it can
	pool.Unlock()
	require.False(t, <-inPool)
}

func TestCloseAllLeavesLaterUpgradesAlone(t *testing.T) {
	p := safePool{conn: make(map[string]ws)}
	var wg sync.WaitGroup
	done := make(chan struct{})
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
					kws := &Websocket{UUID: uuid.New().String(), asked: time.Now()}
					p.set(kws)
					p.delete(kws)
				}
			}
		})
	}
	for range 5000 {
		conns := p.closeAll(websocket.CloseGoingAway, "")
		for _, conn := range conns {
			require.True(t, conn.(*Websocket).asked.Before(p.closed.at))
		}
	}
	close(done)
	wg.Wait()
}

func TestCloseStopsPeerEventsBeforeTheCloseFrameIsOut(t *testing.T) {
	closers := map[string]func(*Websocket){
		"Close":    func(kws *Websocket) { kws.Close() },
		"CloseAll": func(*Websocket) { _ = CloseAll(context.Background(), websocket.CloseGoingAway, "bye") },
	}
	for name, closeConn := range closers {
		t.Run(name, func(t *testing.T) {
			resetState()

			peerEvents := make(chan string, 3)
			for _, event := range []string{EventMessage, EventPing, EventPong} {
				On(event, func(p *EventPayload) { peerEvents <- p.Name })
			}
			accepted := make(chan *Websocket, 1)
			On(EventConnect, func(p *EventPayload) { accepted <- p.Kws })
			inClose, release := make(chan struct{}, 1), make(chan struct{})
			On(EventClose, func(*EventPayload) {
				inClose <- struct{}{}
				<-release
			})

			app := fiber.New()
			ln := fasthttputil.NewInmemoryListener()
			defer func() {
				_ = app.Shutdown()
				_ = ln.Close()
			}()
			app.Use(upgradeMiddleware)
			app.Get("/", New(func(*Websocket) {}))
			go func() { _ = app.Listener(ln) }()

			dialer := &websocket.Dialer{
				NetDial:          func(_, _ string) (net.Conn, error) { return ln.Dial() },
				HandshakeTimeout: 5 * time.Second,
			}
			conn, _, err := dialWithRetry(dialer, "ws://"+ln.Addr().String())
			require.NoError(t, err)
			defer conn.Close()

			kws := <-accepted
			closed := make(chan struct{})
			go func() {
				closeConn(kws)
				close(closed)
			}()
			<-inClose

			deadline := time.Now().Add(time.Second)
			require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte("after close")))
			require.NoError(t, conn.WriteControl(websocket.PingMessage, nil, deadline))
			require.NoError(t, conn.WriteControl(websocket.PongMessage, nil, deadline))
			select {
			case event := <-peerEvents:
				t.Errorf("%s reached a listener after Close started", event)
			case <-time.After(100 * time.Millisecond):
			}

			close(release)
			<-closed
		})
	}
}

func TestPendingConnectionGetsNoPoolTraffic(t *testing.T) {
	for _, refuse := range []bool{false, true} {
		t.Run(fmt.Sprintf("refuse=%v", refuse), func(t *testing.T) {
			resetState()

			var fired atomic.Int32
			On("custom", func(*EventPayload) { fired.Add(1) })

			app := fiber.New()
			ln := fasthttputil.NewInmemoryListener()
			defer func() {
				_ = app.Shutdown()
				_ = ln.Close()
			}()

			const queueSize = 2
			inCallback := make(chan *Websocket, 1)
			release := make(chan struct{})
			app.Use(upgradeMiddleware)
			app.Get("/", NewWithConfig(func(kws *Websocket) {
				inCallback <- kws
				<-release // stands in for a user or token lookup
				if refuse {
					kws.Close()
				}
			}, Config{SendQueueSize: queueSize}))

			go func() { _ = app.Listener(ln) }()

			dialer := &websocket.Dialer{
				NetDial:          func(_, _ string) (net.Conn, error) { return ln.Dial() },
				HandshakeTimeout: 5 * time.Second,
			}
			conn, _, err := dialWithRetry(dialer, "ws://"+ln.Addr().String())
			require.NoError(t, err)
			defer conn.Close()

			var kws *Websocket
			select {
			case kws = <-inCallback:
			case <-time.After(2 * time.Second):
				t.Fatal("callback did not run")
			}

			// Traffic from other connections while the callback still decides.
			sent := make(chan struct{})
			go func() {
				for i := range 3 * queueSize {
					Broadcast([]byte("early " + strconv.Itoa(i)))
				}
				close(sent)
			}()
			select {
			case <-sent:
			case <-time.After(2 * time.Second):
				t.Fatal("Broadcast blocked on a connection still in its New callback")
			}
			require.ErrorIs(t, EmitTo(kws.GetUUID(), []byte("early")), ErrorInvalidConnection)
			Fire("custom", nil)
			require.Zero(t, fired.Load(), "listeners ran for a connection not yet accepted")
			stale := pool.snapshot() // what a Fire under way since before the refusal iterates
			close(release)

			require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
			if refuse {
				_, msg, err := conn.ReadMessage()
				require.True(t, websocket.IsCloseError(err, websocket.CloseNormalClosure), "refused client got %q, %v", msg, err)
				// EOF once the handler is done with kws.
				_, err = conn.NetConn().Read(make([]byte, 1))
				require.ErrorIs(t, err, io.EOF)

				pool.Lock()
				pool.snap = stale
				pool.Unlock()
				Fire("custom", nil)
				require.Zero(t, fired.Load(), "a Fire from before the refusal reached the refused connection")
				return
			}
			require.Eventually(t, func() bool { return !kws.isPending() }, 2*time.Second, 5*time.Millisecond)
			Broadcast([]byte("after"))
			_, msg, err := conn.ReadMessage()
			require.NoError(t, err)
			require.Equal(t, "after", string(msg))
		})
	}
}

func TestCloseAllListenersStillSeeRequestData(t *testing.T) {
	// EventDisconnect listeners run on CloseAll's goroutine while each handler
	// returns concurrently; the request data they read must survive that.
	resetState()

	const numConn = 25
	var mu sync.Mutex
	seen := make(map[string]int)
	On(EventDisconnect, func(p *EventPayload) {
		mu.Lock()
		seen[p.Kws.Query("who")]++
		mu.Unlock()
	})

	app := fiber.New()
	ln := fasthttputil.NewInmemoryListener()
	defer func() {
		_ = app.Shutdown()
		_ = ln.Close()
	}()

	app.Use(upgradeMiddleware)
	app.Get("/", New(func(_ *Websocket) {}))

	go func() { _ = app.Listener(ln) }()

	dialer := &websocket.Dialer{
		NetDial:          func(_, _ string) (net.Conn, error) { return ln.Dial() },
		HandshakeTimeout: 5 * time.Second,
	}
	clients := make([]*websocket.Conn, 0, numConn)
	defer func() {
		for _, c := range clients {
			_ = c.Close()
		}
	}()
	for i := 0; i < numConn; i++ {
		conn, _, err := dialWithRetry(dialer, "ws://"+ln.Addr().String()+"/?who=c"+strconv.Itoa(i))
		require.NoError(t, err)
		clients = append(clients, conn)
	}
	require.Eventually(t, func() bool {
		return len(pool.snapshot()) == numConn
	}, 2*time.Second, 10*time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	require.NoError(t, CloseAll(ctx, websocket.CloseGoingAway, "bye"))

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, seen, numConn, "a listener saw an empty or duplicated query value: %v", seen)
	for i := 0; i < numConn; i++ {
		require.Equal(t, 1, seen["c"+strconv.Itoa(i)])
	}
}

func TestCloseAllListenersSurviveConcurrentUpgrades(t *testing.T) {
	// A disconnect listener reads the wrapper's request data on CloseAll's
	// goroutine while new upgrades keep landing; it must never see another
	// connection's value, an empty one, or a race report.
	resetState()

	const numConn = 25
	var mu sync.Mutex
	seen := make(map[string]int)
	On(EventDisconnect, func(p *EventPayload) {
		mu.Lock()
		seen[p.Kws.Query("who")]++
		mu.Unlock()
	})

	app := fiber.New()
	ln := fasthttputil.NewInmemoryListener()
	defer func() {
		_ = app.Shutdown()
		_ = ln.Close()
	}()

	app.Use(upgradeMiddleware)
	app.Get("/", New(func(_ *Websocket) {}))

	go func() { _ = app.Listener(ln) }()

	dialer := &websocket.Dialer{
		NetDial:          func(_, _ string) (net.Conn, error) { return ln.Dial() },
		HandshakeTimeout: 5 * time.Second,
	}
	clients := make([]*websocket.Conn, 0, numConn)
	defer func() {
		for _, c := range clients {
			_ = c.Close()
		}
	}()
	for i := 0; i < numConn; i++ {
		conn, _, err := dialWithRetry(dialer, "ws://"+ln.Addr().String()+"/?who=c"+strconv.Itoa(i))
		require.NoError(t, err)
		clients = append(clients, conn)
	}
	require.Eventually(t, func() bool {
		return len(pool.snapshot()) == numConn
	}, 2*time.Second, 10*time.Millisecond)

	// Keep new upgrades arriving for the whole of CloseAll so a recycled
	// wrapper would be re-acquired while listeners are still reading it.
	stop := make(chan struct{})
	churned := make(chan struct{})
	go func() {
		defer close(churned)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			c, _, err := dialer.Dial("ws://"+ln.Addr().String()+"/?who=late"+strconv.Itoa(i), nil)
			if err == nil {
				_ = c.Close()
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := CloseAll(ctx, websocket.CloseGoingAway, "bye")
	close(stop)
	<-churned
	require.NoError(t, err)

	// Late connections may or may not have been caught by CloseAll; whatever
	// was seen must be a real value that was seen exactly once.
	mu.Lock()
	defer mu.Unlock()
	for i := 0; i < numConn; i++ {
		require.Equal(t, 1, seen["c"+strconv.Itoa(i)], "connection c%d: %v", i, seen)
	}
	require.NotContains(t, seen, "", "a listener read an emptied wrapper")
	for who, n := range seen {
		require.Equal(t, 1, n, "%q seen %d times", who, n)
	}
}

// A disconnect listener that broadcasts waits for slow readers. CloseAll must
// not once its context is over.
func TestCloseAllKeepsToItsContext(t *testing.T) {
	resetState()
	const numConn = 3
	release := make(chan struct{})
	reported := make(chan error, numConn)
	On(EventClose, func(*EventPayload) { <-release })
	On(EventDisconnect, func(p *EventPayload) {
		Broadcast([]byte("left"))
		reported <- p.Error
	})
	for range numConn {
		kws := createWS()
		kws.queue <- message{} // full, and nothing sends
		pool.set(kws)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	requireReturns(t, func() {
		assert.ErrorIs(t, CloseAll(ctx, websocket.CloseGoingAway, "bye"), context.DeadlineExceeded)
		for range numConn {
			assert.ErrorIs(t, <-reported, context.DeadlineExceeded)
		}
	})
	require.Empty(t, pool.snapshot())
	close(release)
}

func TestGlobalFireGivesEachConnectionItsOwnData(t *testing.T) {
	// Package-level Fire must give each connection its own copy: a listener
	// mutating Data for one connection must not affect another's or the caller's.
	resetState()

	var mu sync.Mutex
	seen := make(map[string]byte)
	for i, kws := range []*Websocket{createWS(), createWS()} {
		pool.set(kws)
		name, marker := "c"+strconv.Itoa(i), byte('X'+i)
		kws.On("custom", func(p *EventPayload) {
			mu.Lock()
			seen[name] = p.Data[0]
			mu.Unlock()
			p.Data[0] = marker
		})
	}

	payload := []byte("abc")
	Fire("custom", payload)

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, byte('a'), seen["c0"])
	require.Equal(t, byte('a'), seen["c1"])
	require.Equal(t, "abc", string(payload))
}

// A peer that reads slowly can hold up any number of callers.
func TestWaitingFanOutsKeepNoCopyOfThePool(t *testing.T) {
	const members, callers = 4096, 64
	liveHeap := func() int {
		var m runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m)
		return int(m.HeapAlloc)
	}
	for name, fanOut := range map[string]func(kws *Websocket){
		"Broadcast":        func(*Websocket) { Broadcast([]byte("hi")) },
		"Broadcast method": func(kws *Websocket) { kws.Broadcast([]byte("hi"), true) },
		"Fire":             func(*Websocket) { Fire("custom", nil) },
	} {
		t.Run(name, func(t *testing.T) {
			resetState()
			defer resetState()
			synctest.Test(t, func(t *testing.T) {
				On("custom", func(p *EventPayload) { p.Kws.Emit([]byte("hi")) })
				for range members {
					kws := createWS()
					kws.queue <- message{} // full, and nothing sends
					pool.set(kws)
					defer kws.disconnected(nil)
				}
				before := liveHeap()
				for range callers {
					kws := createWS()
					kws.pending.Store(true)
					pool.set(kws) // each caller finds another pool
					go fanOut(kws)
					synctest.Wait()
				}
				// A copy takes 16 bytes per member.
				require.Less(t, liveHeap()-before, 4*members*callers)
			})
		})
	}
}

func TestFireReachesWhoIsConnectedThroughout(t *testing.T) {
	resetState()
	a, b := createWS(), createWS()
	pool.set(a)
	pool.set(b)
	fired := 0
	On("custom", func(*EventPayload) {
		fired++
		// Whichever is first, the other one leaves while the Fire is under way, and more join.
		a.Close()
		b.Close()
		for range 64 {
			pool.set(createWS())
		}
	})
	Fire("custom", nil)
	require.Equal(t, 1, fired)
	resetState()
}

// The name can be a view of a buffer that is reused, as with c.Params.
func TestListenerMayKeepTheNameOfAFiredEvent(t *testing.T) {
	for name, fire := range map[string]func(kws *Websocket, event string){
		"Fire":        func(_ *Websocket, event string) { Fire(event, nil) },
		"Fire method": func(kws *Websocket, event string) { kws.Fire(event, nil) },
	} {
		t.Run(name, func(t *testing.T) {
			resetState()
			kws := createWS()
			pool.set(kws)
			var kept *EventPayload
			On("joined", func(p *EventPayload) { kept = p })
			buf := []byte("joined")
			fire(kws, utils.UnsafeString(buf))
			copy(buf, "reused")
			require.Equal(t, "joined", kept.Name)
		})
	}
	resetState()
}

func TestMethodBroadcastSkipsSelfAndReportsDead(t *testing.T) {
	resetState()

	var errs int32
	On(EventError, func(p *EventPayload) {
		if errors.Is(p.Error, ErrorInvalidConnection) {
			atomic.AddInt32(&errs, 1)
		}
	})

	sender := createWS()
	pool.set(sender)

	alive := new(WebsocketMock)
	require.NoError(t, alive.SetUUID("alive"))
	alive.On("IsAlive").Return(true)
	alive.On("Emit", mock.Anything).Return(nil)
	alive.wg.Add(1)
	pool.set(alive)

	dead := new(WebsocketMock)
	require.NoError(t, dead.SetUUID("dead"))
	dead.On("IsAlive").Return(false)
	pool.set(dead)

	sender.Broadcast([]byte("test"), true, TextMessage)

	alive.wg.Wait()
	alive.AssertNumberOfCalls(t, "Emit", 1)
	dead.AssertNumberOfCalls(t, "Emit", 0)
	require.Equal(t, int32(1), atomic.LoadInt32(&errs))
	// The sender was skipped, so nothing was queued on it.
	require.Empty(t, sender.queue)
}

func TestEmitQueuesACopyOfTheMessage(t *testing.T) {
	emits := map[string]func(t *testing.T, first, second *Websocket, msg []byte){
		"Emit": func(_ *testing.T, first, second *Websocket, msg []byte) {
			first.Emit(msg)
			second.Emit(msg)
		},
		"EmitTo": func(t *testing.T, first, second *Websocket, msg []byte) {
			require.NoError(t, EmitTo(first.UUID, msg))
			require.NoError(t, first.EmitTo(second.UUID, msg))
		},
		"EmitToList": func(_ *testing.T, first, second *Websocket, msg []byte) {
			EmitToList([]string{first.UUID, second.UUID}, msg)
		},
		"EmitToList method": func(_ *testing.T, first, second *Websocket, msg []byte) {
			first.EmitToList([]string{first.UUID, second.UUID}, msg)
		},
		"Broadcast":        func(_ *testing.T, _, _ *Websocket, msg []byte) { Broadcast(msg) },
		"Broadcast method": func(_ *testing.T, first, _ *Websocket, msg []byte) { first.Broadcast(msg, false) },
	}
	for name, emit := range emits {
		t.Run(name, func(t *testing.T) {
			resetState()
			first, second := createWS(), createWS()
			pool.set(first)
			pool.set(second)

			msg := []byte("announcement")
			emit(t, first, second, msg)
			copy(msg, "password=123")

			toFirst, toSecond := <-first.queue, <-second.queue
			require.Equal(t, "announcement", string(toFirst.data))
			require.Equal(t, "announcement", string(toSecond.data))
			if strings.HasPrefix(name, "EmitToList") {
				require.Same(t, &toFirst.data[0], &toSecond.data[0])
			}
		})
	}
	resetState()
}

// A browser drops its connection over text that is not valid UTF-8.
func TestTextGoesOutAsValidUTF8(t *testing.T) {
	for name, emit := range map[string]func(kws *Websocket, msg []byte, mType ...int){
		"Emit": (*Websocket).Emit,
		"EmitToList": func(kws *Websocket, msg []byte, mType ...int) {
			EmitToList([]string{kws.UUID}, msg, mType...)
		},
		"EmitToList method": func(kws *Websocket, msg []byte, mType ...int) {
			kws.EmitToList([]string{kws.UUID}, msg, mType...)
		},
		"Broadcast":        func(_ *Websocket, msg []byte, mType ...int) { Broadcast(msg, mType...) },
		"Broadcast method": func(kws *Websocket, msg []byte, mType ...int) { kws.Broadcast(msg, false, mType...) },
	} {
		t.Run(name, func(t *testing.T) {
			resetState()
			kws := createWS()
			pool.set(kws)
			emit(kws, []byte("caf\xff"))
			require.Equal(t, message{mType: TextMessage, data: []byte("caf\uFFFD")}, <-kws.queue)
			emit(kws, []byte("caf\xff"), BinaryMessage)
			require.Equal(t, message{mType: BinaryMessage, data: []byte("caf\xff")}, <-kws.queue)
		})
	}
	resetState()
}

func TestTextThatIsNotUTF8EndsTheConnection(t *testing.T) {
	resetState()
	fired := make(chan *EventPayload, 4)
	On(EventMessage, func(p *EventPayload) { p.Kws.Emit(p.Data) })
	for _, event := range []string{EventMessage, EventDisconnect, EventError} {
		On(event, func(p *EventPayload) { fired <- p })
	}
	conn := serve(t, New(func(*Websocket) {}))("")

	require.NoError(t, conn.WriteMessage(websocket.BinaryMessage, []byte("caf\xff")))
	_, msg, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "caf\uFFFD", string(msg))
	require.Equal(t, EventMessage, (<-fired).Name)

	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte("caf\xff")))
	_, _, err = conn.ReadMessage()
	require.Equal(t, &websocket.CloseError{Code: websocket.CloseInvalidFramePayloadData, Text: "invalid UTF-8"}, err)
	for _, event := range []string{EventDisconnect, EventError} {
		p := <-fired
		require.Equal(t, event, p.Name)
		require.True(t, fws.IsCloseError(p.Error, fws.CloseInvalidFramePayloadData), "%v", p.Error)
	}
}

// Writes fail once a close frame of ours is out, and the peer may hang up. Neither is why the connection ends.
func TestAFailureAfterTheCloseFrameIsNotTheCause(t *testing.T) {
	causes := make(chan error, 1)
	for name, fail := range map[string]func(kws *Websocket, peer *websocket.Conn){
		"write": func(kws *Websocket, _ *websocket.Conn) { kws.Emit([]byte("late")) },
		"read":  func(_ *Websocket, peer *websocket.Conn) { _ = peer.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			resetState()
			accepted := make(chan *Websocket, 1)
			On(EventConnect, func(p *EventPayload) { accepted <- p.Kws })
			On(EventDisconnect, func(p *EventPayload) { causes <- p.Error })
			peer := serve(t, New(func(*Websocket) {}))("")
			On(EventClose, func(p *EventPayload) {
				fail(p.Kws, peer)
				assert.Eventually(t, func() bool { return !p.Kws.IsAlive() }, 5*time.Second, time.Millisecond)
			})
			(<-accepted).Close()
			require.NoError(t, <-causes)
		})
	}

	kws := createWS()
	kws.writeClose(websocket.CloseInternalServerErr, "internal error", ErrorCallbackPanic)
	kws.sendFailed(websocket.ErrCloseSent)
	require.ErrorIs(t, <-causes, ErrorCallbackPanic)
}

func BenchmarkFireEventNoListeners(b *testing.B) {
	resetState()
	kws := createWS()

	b.ReportAllocs()
	for b.Loop() {
		kws.fireEvent(EventMessage, nil, nil)
	}
}

func BenchmarkFireEventSingleListener(b *testing.B) {
	resetState()
	On(EventMessage, func(*EventPayload) {})
	kws := createWS()
	payload := []byte("hello websocket")

	b.ReportAllocs()
	for b.Loop() {
		kws.fireEvent(EventMessage, payload, nil)
	}
	resetState()
}

func BenchmarkPoolSnapshot(b *testing.B) {
	resetState()
	for i := 0; i < 128; i++ {
		kws := createWS()
		kws.UUID = strconv.Itoa(i)
		pool.set(kws)
	}

	b.ReportAllocs()
	for b.Loop() {
		if len(pool.snapshot()) != 128 {
			b.Fatal("unexpected snapshot size")
		}
	}
	resetState()
}

func TestListenersRegistryIsCopyOnWrite(t *testing.T) {
	var reg safeListeners
	calls := 0
	reg.set("e", func(*EventPayload) { calls++ })
	reg.set("e", func(*EventPayload) { calls += 10 })
	before := reg.get("e")
	require.Len(t, before, 2)
	require.Nil(t, reg.get("other"))

	// A slice handed out earlier is not changed by a later registration.
	reg.set("e", func(*EventPayload) { calls += 100 })
	require.Len(t, before, 2)
	require.Len(t, reg.get("e"), 3)
	for _, cb := range reg.get("e") {
		cb(nil)
	}
	require.Equal(t, 111, calls)

	reg.remove("e")
	require.Nil(t, reg.get("e"))
	reg.remove("e")
	require.Nil(t, reg.get("e"))

	// Readers never block on writers; the race detector checks the rest.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			reg.set("spin", func(*EventPayload) {})
			if i%8 == 0 {
				reg.remove("spin")
			}
		}
	}()
	for i := 0; i < 10000; i++ {
		_ = reg.get("spin")
	}
	close(stop)
	wg.Wait()
}

func TestPoolSnapshotIsCachedUntilMembershipChanges(t *testing.T) {
	resetState()
	defer resetState()

	a, b := createWS(), createWS()
	pool.set(a)
	pool.set(b)

	first := pool.snapshot()
	require.Len(t, first, 2)
	require.Same(t, &first[0], &pool.snapshot()[0], "unchanged pool must hand out the same slice")

	c := createWS()
	pool.set(c)
	third := pool.snapshot()
	require.Len(t, third, 3)
	require.NotSame(t, &first[0], &third[0])
	require.Len(t, first, 2, "an earlier snapshot is never modified")

	pool.delete(c)
	afterDelete := pool.snapshot()
	require.Len(t, afterDelete, 2)
	require.NotSame(t, &third[0], &afterDelete[0])

	// A rename keeps the same set of connections but still refreshes the cache.
	require.NoError(t, a.SetUUID("renamed"))
	renamed := pool.snapshot()
	require.NotSame(t, &afterDelete[0], &renamed[0])
	require.ElementsMatch(t, afterDelete, renamed)
}

func TestFrameReaderHandsOutExactSizeOwnedCopies(t *testing.T) {
	app := fiber.New()
	ln := fasthttputil.NewInmemoryListener()
	defer func() {
		_ = app.Shutdown()
		_ = ln.Close()
	}()

	type result struct {
		msg      []byte
		prevKept bool
	}
	results := make(chan result, 16)
	app.Use(upgradeMiddleware)
	app.Get("/", fws.New(func(c *fws.Conn) {
		var prev, prevCopy []byte
		for {
			_, msg, err := c.ReadMessage()
			if err != nil {
				return
			}
			// prev was handed out by the previous read; reading this frame
			// must not have touched it.
			results <- result{msg: msg, prevKept: bytes.Equal(prev, prevCopy)}
			prev = msg
			prevCopy = bytes.Clone(msg)
		}
	}))
	go func() { _ = app.Listener(ln) }()

	// A small client write buffer splits the larger messages into
	// continuation frames, so the reader is exercised across fragments too.
	dialer := &websocket.Dialer{
		NetDial: func(_, _ string) (net.Conn, error) {
			return ln.Dial()
		},
		HandshakeTimeout: 5 * time.Second,
		WriteBufferSize:  256,
	}
	conn, _, err := dialWithRetry(dialer, "ws://"+ln.Addr().String())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	// Around the pooled reader's growth points: its 512-byte start and 64 KiB retain cap.
	sizes := []int{0, 1, 511, 512, 513, 3000, 64 << 10, 64<<10 + 1, 16}
	for _, size := range sizes {
		want := make([]byte, size)
		for i := range want {
			want[i] = byte(i % 251)
		}
		require.NoError(t, conn.WriteMessage(websocket.BinaryMessage, want))
		select {
		case r := <-results:
			require.Equal(t, want, r.msg, "size %d", size)
			require.True(t, r.prevKept, "size %d: reading this frame changed the previous message", size)
		case <-time.After(5 * time.Second):
			t.Fatalf("no result for size %d", size)
		}
	}
}

// frameBench is an upgraded loopback connection whose client side is a raw
// TCP socket, so a benchmark can feed the server batches of pre-built frames.
type frameBench struct {
	server *fws.Conn
	client net.Conn
	app    *fiber.App
	done   chan struct{}
}

func newFrameBench(tb testing.TB) *frameBench {
	tb.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(tb, err)
	done := make(chan struct{})
	connCh := make(chan *fws.Conn, 1)
	app := fiber.New()
	app.Get("/", fws.New(func(c *fws.Conn) {
		connCh <- c
		<-done
	}))
	go func() { _ = app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true}) }()

	client, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(tb, err)
	_, err = fmt.Fprintf(client, "GET / HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n", ln.Addr())
	require.NoError(tb, err)
	br := bufio.NewReader(client)
	status, err := br.ReadString('\n')
	require.NoError(tb, err)
	require.Contains(tb, status, "101")
	for {
		line, err := br.ReadString('\n')
		require.NoError(tb, err)
		if line == "\r\n" {
			break
		}
	}
	select {
	case server := <-connCh:
		return &frameBench{server: server, client: client, app: app, done: done}
	case <-time.After(5 * time.Second):
		tb.Fatal("server side never upgraded")
		return nil
	}
}

func (fb *frameBench) close() {
	close(fb.done)
	_ = fb.server.Close()
	_ = fb.client.Close()
	_ = fb.app.ShutdownWithTimeout(time.Second)
}

// maskedFrame builds one client-to-server binary frame carrying payload.
func maskedFrame(payload []byte) []byte {
	n := len(payload)
	frame := make([]byte, 0, 14+n)
	frame = append(frame, 0x80|byte(websocket.BinaryMessage))
	switch {
	case n < 126:
		frame = append(frame, 0x80|byte(n))
	case n < 1<<16:
		frame = append(frame, 0x80|126, byte(n>>8), byte(n))
	default:
		frame = append(frame, 0x80|127, 0, 0, 0, 0, byte(n>>24), byte(n>>16), byte(n>>8), byte(n))
	}
	key := [4]byte{0x11, 0x22, 0x33, 0x44}
	frame = append(frame, key[:]...)
	for i, b := range payload {
		frame = append(frame, b^key[i%4])
	}
	return frame
}

func benchmarkFrameRead(b *testing.B, size int, exact bool) {
	fb := newFrameBench(b)
	defer fb.close()

	payload := make([]byte, size)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	frame := maskedFrame(payload)
	batch := frame
	for len(batch) < 256<<10 {
		batch = append(batch, frame...)
	}
	go func() {
		for {
			if _, err := fb.client.Write(batch); err != nil {
				return
			}
		}
	}()

	b.SetBytes(int64(size))
	b.ReportAllocs()
	for b.Loop() {
		var msg []byte
		var err error
		if exact {
			_, msg, err = fb.server.ReadMessage()
		} else {
			_, msg, err = fb.server.Conn.ReadMessage()
		}
		if err != nil {
			b.Fatal(err)
		}
		if len(msg) != size || msg[size/2] != payload[size/2] {
			b.Fatalf("bad message of %d bytes", len(msg))
		}
	}
}

var frameBenchSizes = []struct {
	name string
	size int
}{{"128B", 128}, {"4KB", 4 << 10}, {"64KB", 64 << 10}}

func BenchmarkReadMessage(b *testing.B) {
	for _, s := range frameBenchSizes {
		b.Run(s.name, func(b *testing.B) { benchmarkFrameRead(b, s.size, false) })
	}
}

func BenchmarkFrameReader(b *testing.B) {
	for _, s := range frameBenchSizes {
		b.Run(s.name, func(b *testing.B) { benchmarkFrameRead(b, s.size, true) })
	}
}

// The per-frame fan-out under the contention a busy server sees: every read
// goroutine consults the one global registry.
func BenchmarkFireOwnedEventParallel(b *testing.B) {
	resetState()
	On(EventMessage, func(*EventPayload) {})
	data := []byte("hello websocket")

	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		kws := createWS()
		for pb.Next() {
			kws.fireOwnedEvent(EventMessage, data, nil)
		}
	})
	resetState()
}

// One connection joins or leaves per ten snapshots: the amortised cost of a
// broadcast on a pool whose membership keeps changing.
func BenchmarkPoolSnapshotChurn(b *testing.B) {
	resetState()
	for i := 0; i < 128; i++ {
		kws := createWS()
		kws.UUID = strconv.Itoa(i)
		pool.set(kws)
	}
	extra := createWS()
	extra.UUID = "extra"

	b.ReportAllocs()
	i := 0
	for b.Loop() {
		switch i % 20 {
		case 0:
			pool.set(extra)
		case 10:
			pool.delete(extra)
		}
		i++
		if len(pool.snapshot()) < 128 {
			b.Fatal("unexpected snapshot size")
		}
	}
	resetState()
}
