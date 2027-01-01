package socketio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// captureConnect registers an EventConnect listener that hands the first
// connected session to the returned channel.
func captureConnect(t *testing.T) <-chan *Websocket {
	t.Helper()
	kwsCh := make(chan *Websocket, 8)
	On(EventConnect, func(p *EventPayload) {
		select {
		case kwsCh <- p.Kws:
		default:
		}
	})
	return kwsCh
}

func awaitSession(t *testing.T, ch <-chan *Websocket) *Websocket {
	t.Helper()
	select {
	case kws := <-ch:
		return kws
	case <-time.After(2 * time.Second):
		t.Fatal("EventConnect did not fire")
		return nil
	}
}

// rawReadUntilError drains the socket underneath a client until it errors,
// returning that error. A server that never closed the socket shows up as
// a deadline error.
func rawReadUntilError(conn *websocket.Conn, timeout time.Duration) error {
	raw := conn.NetConn()
	_ = raw.SetReadDeadline(time.Now().Add(timeout))
	buf := make([]byte, 4096)
	for {
		if _, err := raw.Read(buf); err != nil {
			return err
		}
	}
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// forEachTransport runs f over WebSocket and over polling. start serves
// callback, connects a client that never reads again and has it send packets.
func forEachTransport(t *testing.T, f func(t *testing.T, start func(callback func(*Websocket), packets string))) {
	t.Helper()
	t.Run("websocket", func(t *testing.T) {
		resetSIOGlobals(t)
		f(t, func(callback func(*Websocket), packets string) {
			ln, teardown := newSIOTestServer(t, callback)
			t.Cleanup(teardown)
			conn := dialSIO(t, ln)
			t.Cleanup(func() { _ = conn.Close() })
			require.NoError(t, sioHandshake(t, conn))
			if packets != "" {
				require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(packets)))
			}
		})
	})
	t.Run("polling", func(t *testing.T) {
		resetSIOGlobals(t)
		f(t, func(callback func(*Websocket), packets string) {
			_, c, teardown := newPollingTestServer(t, callback)
			t.Cleanup(teardown)
			sid, _, _ := pollOpen(t, c)
			pollPost(t, c, sid, []byte("40\x1e"+packets))
		})
	})
}

func await[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(3 * time.Second):
		t.Fatal("timed out")
		panic("unreachable")
	}
}

// smallSendQueues lets a client that does not read overflow its queue at once.
func smallSendQueues(t *testing.T) {
	t.Helper()
	prevSize, prevCap := SendQueueSize, PollQueueMaxFrames
	SendQueueSize, PollQueueMaxFrames = 4, 4
	t.Cleanup(func() { SendQueueSize, PollQueueMaxFrames = prevSize, prevCap })
}

func overflow(kws *Websocket) {
	for kws.IsAlive() {
		kws.Emit(bytes.Repeat([]byte("x"), 64<<10))
	}
}

// TestSocketIOCloseCompletesClosingHandshakeAndReleasesSocket pins the
// server-initiated close sequence: SIO DISCONNECT, then a Close frame, then,
// once the peer answered, the socket is closed by the server. Before this
// the middleware left the hijacked socket open after the handler returned
// and nothing in socketio closed it.
func TestSocketIOCloseCompletesClosingHandshakeAndReleasesSocket(t *testing.T) {
	resetSIOGlobals(t)
	kwsCh := captureConnect(t)

	ln, teardown := newSIOTestServer(t, func(_ *Websocket) {})
	defer teardown()

	conn := dialSIO(t, ln)
	defer conn.Close()
	require.NoError(t, sioHandshake(t, conn))
	kws := awaitSession(t, kwsCh)

	go kws.Close()

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	mType, msg, err := sioReadSkipPings(conn)
	require.NoError(t, err)
	require.Equal(t, websocket.TextMessage, mType)
	require.Equal(t, "41", string(msg), "SIO DISCONNECT must precede the Close frame")

	// The library answers the Close frame from inside ReadMessage and
	// reports it as a CloseError.
	_, _, err = conn.ReadMessage()
	require.Truef(t, websocket.IsCloseError(err, websocket.CloseNormalClosure),
		"expected Close frame with code 1000, got %v", err)

	// The peer answered, so the server releases the session right away,
	// well inside CloseTimeout.
	waitClosed(t, kws, 2*time.Second)
	require.False(t, kws.IsAlive())

	// And the socket itself is gone: a raw read reports the close instead
	// of blocking until the deadline.
	err = rawReadUntilError(conn, 2*time.Second)
	require.Error(t, err)
	require.False(t, isTimeout(err), "server did not close the socket: %v", err)
}

// TestSocketIOCloseTimeoutClosesUnresponsivePeer verifies that a peer which
// never answers the Close frame cannot pin the session: after CloseTimeout
// the socket is closed regardless. A shorter WriteTimeout does not end the
// wait earlier.
func TestSocketIOCloseTimeoutClosesUnresponsivePeer(t *testing.T) {
	resetSIOGlobals(t)
	prev, prevWrite := CloseTimeout, WriteTimeout
	CloseTimeout, WriteTimeout = 300*time.Millisecond, 50*time.Millisecond
	defer func() { CloseTimeout, WriteTimeout = prev, prevWrite }()

	kwsCh := captureConnect(t)
	ln, teardown := newSIOTestServer(t, func(_ *Websocket) {})
	defer teardown()

	conn := dialSIO(t, ln)
	defer conn.Close()
	require.NoError(t, sioHandshake(t, conn))
	kws := awaitSession(t, kwsCh)

	start := time.Now()
	kws.Close()
	require.False(t, kws.IsAlive(), "Close must mark the session dead synchronously")

	// The client never reads. The server gives up after CloseTimeout, and
	// CloseTimeout is one budget for the whole tear-down, not one for the
	// read side and another for the writer.
	waitClosed(t, kws, 3*time.Second)
	require.GreaterOrEqual(t, time.Since(start), CloseTimeout)
	require.Less(t, time.Since(start), 1500*time.Millisecond)

	err := rawReadUntilError(conn, 2*time.Second)
	require.Error(t, err)
	require.False(t, isTimeout(err), "server did not close the socket: %v", err)
}

// TestSocketIOCloseWithSaturatedQueueUsesOneBudget verifies that Close on a
// session whose send queue is saturated behind a peer that stopped reading
// releases the socket after one CloseTimeout: the wait for a queue slot,
// the closing-handshake deadline and the wait for the stalled writer share
// a single budget instead of each starting their own. It runs over a real
// TCP socket, like TestSocketIOStalledPeerDoesNotWedgeTeardown: the send
// goroutine really blocks inside a write once the kernel buffers are full,
// and closing the socket is what returns it.
func TestSocketIOCloseWithSaturatedQueueUsesOneBudget(t *testing.T) {
	resetSIOGlobals(t)
	prevClose, prevDrop, prevSize := CloseTimeout, DropFramesOnOverflow, SendQueueSize
	CloseTimeout = 400 * time.Millisecond
	DropFramesOnOverflow = true
	SendQueueSize = 4
	defer func() { CloseTimeout, DropFramesOnOverflow, SendQueueSize = prevClose, prevDrop, prevSize }()

	kwsCh := captureConnect(t)
	var drops atomic.Int64
	On(EventError, func(p *EventPayload) {
		if errors.Is(p.Error, ErrSendQueueOverflow) {
			drops.Add(1)
		}
	})

	app := fiber.New()
	app.Use(upgradeMiddleware)
	app.Get("/", New(func(_ *Websocket) {}))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = app.Listener(ln) }()
	defer func() { _ = app.ShutdownWithTimeout(5 * time.Second) }()

	dialer := &websocket.Dialer{HandshakeTimeout: 5 * time.Second}
	conn, _, err := dialer.Dial("ws://"+ln.Addr().String()+"/", nil)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, sioHandshake(t, conn))
	kws := awaitSession(t, kwsCh)

	// Never read again. 64 KiB frames fill the kernel buffers, then the
	// send goroutine blocks and the queue stays full; the overflow policy
	// drops the rest rather than tearing the session down, so Close finds
	// a saturated queue behind a stalled writer.
	payload := bytes.Repeat([]byte("x"), 64<<10)
	var flood sync.WaitGroup
	flood.Add(1)
	go func() {
		defer flood.Done()
		for kws.IsAlive() {
			kws.Emit(payload)
		}
	}()
	// Joined before the deferred restore of the tunables the flood reads.
	defer flood.Wait()
	require.Eventually(t, func() bool {
		return len(kws.queue) == cap(kws.queue) && drops.Load() >= 32
	}, 15*time.Second, time.Millisecond)

	start := time.Now()
	kws.Close()
	waitClosed(t, kws, 10*time.Second)
	elapsed := time.Since(start)
	require.GreaterOrEqual(t, elapsed, CloseTimeout, "Close gave up on a queue slot before CloseTimeout")
	// Two budgets would be at least 800ms; the bound stays below that while
	// leaving the asynchronous read-loop and finishRun path scheduling slack.
	require.Less(t, elapsed, 750*time.Millisecond, "the tear-down spent more than one CloseTimeout budget")
}

// TestSocketIODrainingSetEmptyAfterConcurrentTeardown verifies that a
// tear-down started outside the read loop (a heartbeat timeout, simulated
// directly) while the peer closes at the same moment never leaves a
// finished session in the draining set: the session is marked before the
// read loop is woken, so finishRun's removal cannot run first.
func TestSocketIODrainingSetEmptyAfterConcurrentTeardown(t *testing.T) {
	resetSIOGlobals(t)
	kwsCh := captureConnect(t)
	ln, teardown := newSIOTestServer(t, func(_ *Websocket) {})
	defer teardown()

	for i := 0; i < 25; i++ {
		conn := dialSIO(t, ln)
		require.NoError(t, sioHandshake(t, conn))
		kws := awaitSession(t, kwsCh)

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			kws.disconnected(ErrHeartbeatTimeout)
		}()
		go func() {
			defer wg.Done()
			_ = conn.Close()
		}()
		wg.Wait()
		waitClosed(t, kws, 5*time.Second)
	}
	require.Empty(t, drainingSessions(), "finished sessions must not linger in the draining set")
}

func TestSocketIOSendFailureDuringAcceptFiresDisconnectAfterwards(t *testing.T) {
	for _, stage := range []string{"callback", "connect listener", "callback panic"} {
		t.Run(stage, func(t *testing.T) {
			resetSIOGlobals(t)
			var mu sync.Mutex
			var order []string
			var errs []error
			disconnected := make(chan struct{}, 1)
			On(EventDisconnect, func(p *EventPayload) {
				mu.Lock()
				order = append(order, "disconnect")
				errs = append(errs, p.Error)
				mu.Unlock()
				select {
				case disconnected <- struct{}{}:
				default:
				}
			})
			proceed := make(chan struct{})
			replay := func(kws *Websocket) {
				<-proceed
				for i := 0; i < 50 && kws.IsAlive(); i++ {
					kws.Emit([]byte(`"replay"`))
					time.Sleep(time.Millisecond)
				}
				select {
				case <-disconnected:
				case <-time.After(300 * time.Millisecond):
				}
				mu.Lock()
				order = append(order, "accept returned")
				mu.Unlock()
			}
			callback := func(*Websocket) {}
			switch stage {
			case "callback":
				callback = replay
			case "connect listener":
				On(EventConnect, func(p *EventPayload) { replay(p.Kws) })
			case "callback panic":
				callback = func(kws *Websocket) {
					replay(kws)
					panic("boom")
				}
			}
			ln, teardown := newSIOTestServer(t, callback)
			defer teardown()

			conn := dialSIO(t, ln)
			require.NoError(t, sioHandshake(t, conn))
			require.NoError(t, conn.Close())
			close(proceed)

			require.Eventually(t, func() bool {
				mu.Lock()
				defer mu.Unlock()
				return len(order) == 2
			}, 3*time.Second, 5*time.Millisecond)
			mu.Lock()
			defer mu.Unlock()
			require.Equal(t, []string{"accept returned", "disconnect"}, order)
			require.Len(t, errs, 1)
			require.Error(t, errs[0])
		})
	}
}

func TestSocketIOQueueOverflowDuringCallbackFiresDisconnectAfterwards(t *testing.T) {
	resetSIOGlobals(t)
	prevSize := SendQueueSize
	SendQueueSize = 4
	t.Cleanup(func() { SendQueueSize = prevSize })

	var mu sync.Mutex
	var order []string
	var errs []error
	On(EventDisconnect, func(p *EventPayload) {
		mu.Lock()
		order = append(order, "disconnect")
		errs = append(errs, p.Error)
		mu.Unlock()
	})
	big := bytes.Repeat([]byte("x"), 64*1024)
	ln, teardown := newSIOTestServer(t, func(kws *Websocket) {
		for i := 0; i < 1000 && kws.IsAlive(); i++ {
			kws.Emit(big, BinaryMessage)
		}
		mu.Lock()
		order = append(order, "accept returned")
		mu.Unlock()
	})
	defer teardown()

	conn := dialSIO(t, ln)
	defer conn.Close()
	require.NoError(t, sioHandshake(t, conn))

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(order) == 2
	}, 3*time.Second, 5*time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{"accept returned", "disconnect"}, order)
	require.Len(t, errs, 1)
	require.ErrorIs(t, errs[0], ErrSendQueueClosed)
}

// The application may emit while holding a lock that its listeners and ack
// callbacks take, and the client decides when a queue is full.
func TestSocketIOEmitRunsNoUserCode(t *testing.T) {
	smallSendQueues(t)
	for _, drop := range []bool{false, true} {
		t.Run(fmt.Sprintf("drop=%t", drop), func(t *testing.T) {
			DropFramesOnOverflow = drop
			defer func() { DropFramesOnOverflow = false }()
			forEachTransport(t, func(t *testing.T, start func(func(*Websocket), string)) {
				lock, seen := make(chan struct{}, 1), map[error]int{}
				record := func(err error) {
					select {
					case lock <- struct{}{}:
						seen[err]++
						<-lock
					case <-time.After(time.Second):
						t.Error("user code ran inside the emit")
					}
				}
				On(EventDisconnect, func(p *EventPayload) { record(p.Error) })
				On(EventError, func(p *EventPayload) { record(p.Error) })
				kwsCh := captureConnect(t)
				start(func(*Websocket) {}, "")
				kws := awaitSession(t, kwsCh)

				const emits = 50
				lock <- struct{}{}
				for i := 0; i < emits && !t.Failed(); i++ {
					kws.EmitWithAckTimeout("e", bytes.Repeat([]byte("x"), 64<<10), 0, func(_ []byte, err error) { record(err) })
				}
				<-lock

				require.Eventually(t, func() bool {
					lock <- struct{}{}
					defer func() { <-lock }()
					if drop { // one event per dropped frame, and few found room
						return seen[ErrSendQueueOverflow] > emits/2
					}
					return seen[ErrSendQueueClosed] == 2 && seen[ErrAckDisconnected] == emits
				}, 3*time.Second, 5*time.Millisecond)
			})
		})
	}
}

// A listener whose connection is lost may still register state, so the end is
// reported after it, unless it takes longer than CloseTimeout.
func TestSocketIOLostSessionReportedAfterListener(t *testing.T) {
	smallSendQueues(t)
	prev := CloseTimeout
	defer func() { CloseTimeout = prev }()
	for _, CloseTimeout = range []time.Duration{5 * time.Second, 50 * time.Millisecond} {
		t.Run(CloseTimeout.String(), func(t *testing.T) {
			forEachTransport(t, func(t *testing.T, start func(func(*Websocket), string)) {
				gone, during := make(chan struct{}), make(chan bool, 1)
				On(EventDisconnect, func(*EventPayload) { close(gone) })
				On(EventMessage, func(p *EventPayload) {
					overflow(p.Kws)
					select {
					case <-gone:
						during <- true
					case <-time.After(300 * time.Millisecond):
						during <- false
					}
				})
				start(func(*Websocket) {}, `42["message"]`)

				require.Equal(t, CloseTimeout < time.Second, await(t, during))
				await(t, gone)
			})
		})
	}
}

// On a lost session Close still stops what a listener passed on with Fire. What
// EventDisconnect passes on is clean-up and reaches every listener.
func TestSocketIOCloseStopsFireOnLostSession(t *testing.T) {
	smallSendQueues(t)
	for packet, want := range map[string][]string{
		`42["pass on"]`: {"transfer 1", "leave 1", "leave 2"},
		`42["lose"]`:    {"leave 1", "leave 2"},
	} {
		t.Run(packet, func(t *testing.T) {
			forEachTransport(t, func(t *testing.T, start func(func(*Websocket), string)) {
				order := make(chan string, 8)
				On("lose", func(p *EventPayload) { overflow(p.Kws) })
				On("pass on", func(p *EventPayload) {
					overflow(p.Kws)
					p.Kws.Fire("transfer", nil)
				})
				On(EventDisconnect, func(p *EventPayload) { p.Kws.Fire("leave", nil) })
				for _, event := range []string{"transfer", "leave"} {
					On(event, func(p *EventPayload) {
						order <- event + " 1"
						p.Kws.Close()
					})
					On(event, func(*EventPayload) { order <- event + " 2" })
				}
				start(func(*Websocket) {}, packet)
				for _, event := range want {
					require.Equal(t, event, await(t, order))
				}
			})
		})
	}
}

// A client refused while another goroutine, such as Shutdown, is inside Close stays refused.
func TestSocketIORefusalDuringConcurrentClose(t *testing.T) {
	for _, stage := range []string{"callback", EventConnect, "chat"} {
		t.Run(stage, func(t *testing.T) {
			forEachTransport(t, func(t *testing.T, start func(func(*Websocket), string)) {
				closing, release := make(chan struct{}), make(chan struct{})
				On(EventClose, func(*EventPayload) {
					close(closing)
					<-release
				})
				var other sync.WaitGroup
				defer other.Wait()
				defer close(release)
				refused := make(chan *Websocket, 1)
				refuse := func(kws *Websocket) {
					other.Go(kws.Close)
					<-closing
					kws.Close()
					refused <- kws
				}
				callback, guarded := refuse, EventConnect
				if stage != "callback" {
					callback, guarded = func(*Websocket) {}, stage
					On(stage, func(p *EventPayload) { refuse(p.Kws) })
				}
				var served atomic.Bool
				On(guarded, func(*EventPayload) { served.Store(true) })

				start(callback, `42["chat"]`)
				kws := await(t, refused)
				require.Never(t, served.Load, 100*time.Millisecond, 5*time.Millisecond)
				require.Equal(t, stage == "chat", kws.connected.Load())
			})
		})
	}
}

// A session can end between the check in front of a packet and its dispatch.
func TestSocketIOClientEventSkipsDeadSession(t *testing.T) {
	resetSIOGlobals(t)
	var fired atomic.Int32
	for _, event := range []string{"chat", EventMessage, EventPong, EventError} {
		On(event, func(*EventPayload) { fired.Add(1) })
	}
	kws := createWS()
	kws.setAlive(false)
	for _, packet := range []string{`42["chat"]`, "45raw", "3", `42["error"]`} {
		kws.dispatchEIOPacket([]byte(packet))
		require.Zero(t, fired.Load(), packet)
	}
}

// Shutdown returns only once the EventDisconnect listeners of a session that was
// lost just before have returned.
func TestSocketIOShutdownWaitsForLostSession(t *testing.T) {
	forEachTransport(t, func(t *testing.T, start func(func(*Websocket), string)) {
		entered, release := make(chan struct{}), make(chan struct{})
		On(EventDisconnect, func(*EventPayload) {
			close(entered)
			<-release
		})
		kwsCh := captureConnect(t)
		start(func(*Websocket) {}, "")
		awaitSession(t, kwsCh).lost(ErrHeartbeatTimeout)
		<-entered

		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		err := Shutdown(ctx)
		close(release)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NoError(t, Shutdown(context.Background()))
	})
}

// TestSocketIOStalledPeerDoesNotWedgeTeardown floods a peer that stopped
// reading over a real TCP socket, so the send goroutine blocks inside a
// write. The queue overflow tears the session down, and the tear-down must
// complete: closing the socket is what returns the stalled write. The old
// implementation waited for the writer before closing anything and hung.
func TestSocketIOStalledPeerDoesNotWedgeTeardown(t *testing.T) {
	resetSIOGlobals(t)
	prevClose, prevDrop := CloseTimeout, DropFramesOnOverflow
	CloseTimeout = 300 * time.Millisecond
	DropFramesOnOverflow = false
	defer func() { CloseTimeout, DropFramesOnOverflow = prevClose, prevDrop }()

	kwsCh := captureConnect(t)
	disc := make(chan error, 1)
	On(EventDisconnect, func(p *EventPayload) {
		select {
		case disc <- p.Error:
		default:
		}
	})

	app := fiber.New()
	app.Use(upgradeMiddleware)
	app.Get("/", New(func(_ *Websocket) {}))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = app.Listener(ln) }()
	defer func() { _ = app.ShutdownWithTimeout(5 * time.Second) }()

	dialer := &websocket.Dialer{HandshakeTimeout: 5 * time.Second}
	conn, _, err := dialer.Dial("ws://"+ln.Addr().String()+"/", nil)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, sioHandshake(t, conn))
	kws := awaitSession(t, kwsCh)

	// Never read again. 64 KiB frames fill the kernel buffers, then the
	// send goroutine blocks, then the queue overflows.
	payload := bytes.Repeat([]byte("x"), 64<<10)
	go func() {
		for i := 0; i < 4000 && kws.IsAlive(); i++ {
			kws.Emit(payload)
		}
	}()

	select {
	case err := <-disc:
		require.ErrorIs(t, err, ErrSendQueueClosed)
	case <-time.After(15 * time.Second):
		t.Fatal("queue overflow never tore the session down")
	}

	start := time.Now()
	waitClosed(t, kws, 10*time.Second)
	require.Less(t, time.Since(start), 5*time.Second, "stalled write held the tear-down")
}

// replyingConn writes before each read once EIO OPEN is out, as a TLS conn does
// to answer a key update. The reply is an empty Pong frame, which clients skip.
type replyingConn struct {
	net.Conn
	open atomic.Bool
}

func (c *replyingConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if bytes.Contains(p, []byte(`"sid"`)) {
		c.open.Store(true)
	}
	return n, err
}

func (c *replyingConn) Read(p []byte) (int, error) {
	if c.open.Load() {
		if _, err := c.Conn.Write([]byte{0x8A, 0}); err != nil {
			return 0, err
		}
	}
	return c.Conn.Read(p)
}

// No read deadline ends a read that is stuck in such a write.
func TestSocketIOStalledReadReleasesSocket(t *testing.T) {
	for _, tt := range []struct {
		name         string
		reads        int // messages the client reads before it stops
		closeTimeout time.Duration
	}{
		{"CONNECT", 1, 100 * time.Millisecond},
		{"session", 2, 100 * time.Millisecond},
		{"session without CloseTimeout", 2, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resetSIOGlobals(t)
			prevHandshake, prevInterval, prevTimeout, prevClose := HandshakeTimeout, PingInterval, PingTimeout, CloseTimeout
			HandshakeTimeout, PingInterval, PingTimeout, CloseTimeout = 100*time.Millisecond, 50*time.Millisecond, 50*time.Millisecond, tt.closeTimeout
			t.Cleanup(func() {
				HandshakeTimeout, PingInterval, PingTimeout, CloseTimeout = prevHandshake, prevInterval, prevTimeout, prevClose
			})
			disconnected := make(chan *Websocket, 1)
			On(EventDisconnect, func(p *EventPayload) { disconnected <- p.Kws })

			app := fiber.New()
			app.Get("/", New(func(*Websocket) {}))
			_ = app.Handler()            // ServeConn skips the start-up that builds the routes
			server, client := net.Pipe() // unbuffered, so a write waits for its reader
			defer client.Close()
			go func() { _ = app.Server().ServeConn(&replyingConn{Conn: server}) }()

			dialer := &websocket.Dialer{NetDial: func(_, _ string) (net.Conn, error) { return client, nil }}
			conn, _, err := dialer.Dial("ws://localhost/", nil)
			require.NoError(t, err)
			go func() { _ = conn.WriteMessage(websocket.TextMessage, []byte("40")) }()
			for range tt.reads {
				_, _, err = conn.ReadMessage()
				require.NoError(t, err)
			}
			waitClosed(t, await(t, disconnected), 3*time.Second)
		})
	}
}

// The handshake's deadline must not stay on the connection, neither for the
// next write nor for one that a read causes before it.
func TestSocketIOSessionOutlivesHandshakeTimeout(t *testing.T) {
	resetSIOGlobals(t)
	prev := HandshakeTimeout
	HandshakeTimeout = 50 * time.Millisecond
	t.Cleanup(func() { HandshakeTimeout = prev })

	direct := make(chan error, 1)
	app := fiber.New()
	app.Get("/", New(func(kws *Websocket) {
		time.Sleep(2 * HandshakeTimeout)
		_, err := kws.Conn.NetConn().Write([]byte{0x8A, 0}) // an empty Pong frame
		direct <- err
		kws.EmitEvent("late", nil)
	}))
	ln, err := net.Listen("tcp", "127.0.0.1:0") // the in-memory one ignores the deadline of a write that fits
	require.NoError(t, err)
	go func() { _ = app.Listener(ln) }()
	defer func() { _ = app.ShutdownWithTimeout(5 * time.Second) }()

	conn, _, err := websocket.DefaultDialer.Dial("ws://"+ln.Addr().String()+"/", nil)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, sioHandshake(t, conn))
	require.NoError(t, await(t, direct))
	_, msg, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, `42["late"]`, string(msg))
}

// TestSocketIOWriteTimeoutIsNotAHeartbeatTimeout verifies that a write to a
// peer that stopped reading is reported as what it is, although the timeout
// also ends the read in progress.
func TestSocketIOWriteTimeoutIsNotAHeartbeatTimeout(t *testing.T) {
	resetSIOGlobals(t)
	prev := WriteTimeout
	WriteTimeout = 50 * time.Millisecond
	defer func() { WriteTimeout = prev }()

	kwsCh := captureConnect(t)
	disc := make(chan error, 1)
	On(EventDisconnect, func(p *EventPayload) { disc <- p.Error })

	app := fiber.New()
	app.Use(upgradeMiddleware)
	app.Get("/", New(func(_ *Websocket) {}))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = app.Listener(ln) }()
	defer func() { _ = app.ShutdownWithTimeout(5 * time.Second) }()

	conn, _, err := websocket.DefaultDialer.Dial("ws://"+ln.Addr().String()+"/", nil)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, sioHandshake(t, conn))

	awaitSession(t, kwsCh).Emit(bytes.Repeat([]byte("x"), 16<<20)) // never read
	select {
	case err := <-disc:
		require.NotErrorIs(t, err, ErrHeartbeatTimeout)
		require.Truef(t, isTimeout(err), "expected the write's timeout, got %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("the stalled write did not end the session")
	}
}

// TestSocketIONewCallbackCloseCompletesClosingHandshake pins the documented
// auth-rejection pattern: a New callback that calls Close before the read
// loop ever ran. The closing handshake must still complete (SIO
// DISCONNECT, Close frame, wait for the peer's Close) before the socket is
// closed, or the client would see a transport error and reconnect.
func TestSocketIONewCallbackCloseCompletesClosingHandshake(t *testing.T) {
	resetSIOGlobals(t)
	connectFired := make(chan struct{}, 1)
	On(EventConnect, func(_ *EventPayload) {
		select {
		case connectFired <- struct{}{}:
		default:
		}
	})
	closedCh := make(chan *Websocket, 1)
	On(EventClose, func(p *EventPayload) {
		select {
		case closedCh <- p.Kws:
		default:
		}
	})

	ln, teardown := newSIOTestServer(t, func(kws *Websocket) {
		kws.Close() // e.g. after inspecting kws.HandshakeAuth()
	})
	defer teardown()

	conn := dialSIO(t, ln)
	defer conn.Close()
	require.NoError(t, sioHandshake(t, conn))

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	mType, msg, err := sioReadSkipPings(conn)
	require.NoError(t, err)
	require.Equal(t, websocket.TextMessage, mType)
	require.Equal(t, "41", string(msg), "SIO DISCONNECT must reach the rejected client")
	_, _, err = conn.ReadMessage()
	require.Truef(t, websocket.IsCloseError(err, websocket.CloseNormalClosure),
		"expected Close frame with code 1000, got %v", err)

	var kws *Websocket
	select {
	case kws = <-closedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("EventClose did not fire")
	}
	waitClosed(t, kws, 2*time.Second)
	err = rawReadUntilError(conn, 2*time.Second)
	require.Error(t, err)
	require.False(t, isTimeout(err), "server did not close the socket: %v", err)

	select {
	case <-connectFired:
		t.Fatal("EventConnect fired for a session the callback rejected")
	default:
	}
}

// A client withholding CONNECT, then refused in New, must not receive broadcasts.
func TestSocketIOBroadcastSkipsSessionInHandshake(t *testing.T) {
	resetSIOGlobals(t)
	kwsCh := captureConnect(t)
	var fired []string
	var firedMu sync.Mutex
	On("audit", func(p *EventPayload) {
		firedMu.Lock()
		fired = append(fired, p.Kws.GetUUID())
		firedMu.Unlock()
	})

	ln, teardown := newSIOTestServer(t, func(kws *Websocket) {
		if string(kws.HandshakeAuth()) != `{"token":"member"}` {
			kws.Close()
		}
	})
	defer teardown()

	member := dialSIO(t, ln)
	defer member.Close()
	sioHandshakeWithConnect(t, member, `{"token":"member"}`)
	memberKws := awaitSession(t, kwsCh)
	require.Eventually(t, memberKws.isConnected, 2*time.Second, 5*time.Millisecond)

	// The guest reads EIO OPEN, so its session is in the pool, and
	// stops there: no CONNECT, no callback.
	guest := dialSIO(t, ln)
	defer guest.Close()
	_, msg, err := guest.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, byte(eioOpen), msg[0])

	Broadcast([]byte(`"secret"`))
	memberKws.Broadcast([]byte(`"secret"`), false)
	Fire("audit", []byte(`"x"`))

	_ = member.SetReadDeadline(time.Now().Add(2 * time.Second))
	for i := 0; i < 2; i++ {
		_, msg, err = sioReadSkipPings(member)
		require.NoError(t, err)
		require.Equal(t, `42["message","secret"]`, string(msg))
	}
	firedMu.Lock()
	require.Equal(t, []string{memberKws.GetUUID()}, fired, "Fire must skip the session in its handshake")
	firedMu.Unlock()

	// Only now does the guest send its CONNECT; the callback refuses it.
	require.NoError(t, guest.WriteMessage(websocket.TextMessage, []byte(`40{"token":"wrong"}`)))
	_ = guest.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, msg, err = sioReadSkipPings(guest)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(string(msg), "40{"), "got %q", msg)
	_, msg, err = sioReadSkipPings(guest)
	require.NoError(t, err)
	require.Equal(t, "41", string(msg), "the refused session must receive nothing but SIO DISCONNECT")
	_, _, err = guest.ReadMessage()
	require.Truef(t, websocket.IsCloseError(err, websocket.CloseNormalClosure),
		"expected Close frame with code 1000, got %v", err)
}

// A client refused inside EventConnect must not receive broadcasts sent meanwhile.
func TestSocketIOBroadcastSkipsSessionInEventConnect(t *testing.T) {
	resetSIOGlobals(t)
	kwsCh := captureConnect(t)
	inListener := make(chan struct{}, 1)
	release := make(chan struct{})
	On(EventConnect, func(p *EventPayload) {
		if string(p.HandshakeAuth) == `{"token":"member"}` {
			return
		}
		inListener <- struct{}{}
		<-release
		p.Kws.Close()
	})

	ln, teardown := newSIOTestServer(t, func(_ *Websocket) {})
	defer teardown()

	member := dialSIO(t, ln)
	defer member.Close()
	sioHandshakeWithConnect(t, member, `{"token":"member"}`)
	require.Eventually(t, awaitSession(t, kwsCh).isConnected, 2*time.Second, 5*time.Millisecond)

	guest := dialSIO(t, ln)
	defer guest.Close()
	sioHandshakeWithConnect(t, guest, `{"token":"wrong"}`)
	select {
	case <-inListener:
	case <-time.After(2 * time.Second):
		t.Fatal("EventConnect did not fire")
	}

	// The guest's EventConnect listener is still running.
	Broadcast([]byte(`"secret"`))
	close(release)

	_ = member.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, msg, err := sioReadSkipPings(member)
	require.NoError(t, err)
	require.Equal(t, `42["message","secret"]`, string(msg))

	_ = guest.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, msg, err = sioReadSkipPings(guest)
	require.NoError(t, err)
	require.Equal(t, "41", string(msg), "the refused session must receive nothing but SIO DISCONNECT")
}

func TestSocketIOEmitToSkipsSessionInEventConnect(t *testing.T) {
	resetSIOGlobals(t)
	kwsCh := captureConnect(t)
	release := make(chan struct{})
	releaseGuest := sync.OnceFunc(func() { close(release) })
	On(EventConnect, func(p *EventPayload) {
		if string(p.HandshakeAuth) == `{"token":"member"}` {
			return
		}
		<-release
		p.Kws.Close()
	})
	var undelivered atomic.Int32
	On(EventError, func(p *EventPayload) {
		if errors.Is(p.Error, ErrorInvalidConnection) {
			undelivered.Add(1)
		}
	})

	ln, teardown := newSIOTestServer(t, func(_ *Websocket) {})
	defer teardown()
	defer releaseGuest()

	member := dialSIO(t, ln)
	defer member.Close()
	sioHandshakeWithConnect(t, member, `{"token":"member"}`)
	memberKws := awaitSession(t, kwsCh)
	require.Eventually(t, memberKws.isConnected, 2*time.Second, 5*time.Millisecond)

	guest := dialSIO(t, ln)
	defer guest.Close()
	sioHandshakeWithConnect(t, guest, `{"token":"wrong"}`)
	guestKws := awaitSession(t, kwsCh)
	uuid := guestKws.GetUUID()

	require.ErrorIs(t, EmitTo(uuid, []byte(`"secret"`)), ErrorInvalidConnection)
	require.ErrorIs(t, memberKws.EmitTo(uuid, []byte(`"secret"`)), ErrorInvalidConnection)
	EmitToList([]string{uuid}, []byte(`"secret"`))
	memberKws.EmitToList([]string{uuid}, []byte(`"secret"`))
	require.EqualValues(t, 2, undelivered.Load())

	require.NoError(t, guestKws.EmitTo(uuid, []byte(`"to myself"`)))
	require.NoError(t, EmitTo(memberKws.GetUUID(), []byte(`"hello"`)))
	releaseGuest()

	_ = member.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, msg, err := sioReadSkipPings(member)
	require.NoError(t, err)
	require.Equal(t, `42["message","hello"]`, string(msg))

	_ = guest.SetReadDeadline(time.Now().Add(2 * time.Second))
	for _, want := range []string{`42["message","to myself"]`, "41"} {
		_, msg, err = sioReadSkipPings(guest)
		require.NoError(t, err)
		require.Equal(t, want, string(msg))
	}
}

// TestSocketIOShutdownWaitsForClosingSessions verifies that Shutdown also
// waits for a session that was closed just before it was called and is
// still draining its closing handshake, even though it already left the
// pool.
func TestSocketIOShutdownWaitsForClosingSessions(t *testing.T) {
	resetSIOGlobals(t)
	prev := CloseTimeout
	CloseTimeout = 300 * time.Millisecond
	defer func() { CloseTimeout = prev }()
	kwsCh := captureConnect(t)

	ln, teardown := newSIOTestServer(t, func(_ *Websocket) {})
	defer teardown()

	conn := dialSIO(t, ln)
	defer conn.Close()
	require.NoError(t, sioHandshake(t, conn))
	kws := awaitSession(t, kwsCh)

	// The client never answers the Close frame, so the session drains for
	// the full CloseTimeout after leaving the pool.
	kws.Close()
	require.Empty(t, pool.snapshot(), "a closed session must leave the pool at once")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, Shutdown(ctx))
	select {
	case <-kws.closed:
	default:
		t.Fatal("Shutdown returned while the session was still draining")
	}
}

// A session that still waits for its CONNECT is in the pool, so Shutdown closes
// it. A CONNECT that comes after that must not run New any more.
func TestSocketIOConnectAfterShutdownSkipsCallback(t *testing.T) {
	resetSIOGlobals(t)
	gone := make(chan struct{})
	On(EventDisconnect, func(*EventPayload) { close(gone) })
	var callbacks atomic.Int32
	ln, teardown := newSIOTestServer(t, func(*Websocket) { callbacks.Add(1) })
	defer teardown()
	conn := dialSIO(t, ln)
	defer conn.Close()
	_, _, err := conn.ReadMessage() // EIO OPEN
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() { done <- Shutdown(context.Background()) }()
	await(t, gone)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte("40")))
	for err == nil {
		_, _, err = conn.ReadMessage()
	}
	require.NoError(t, await(t, done))
	require.Zero(t, callbacks.Load())
}

// EventDisconnect has to find what New and EventConnect register before they
// return, so Shutdown lets them finish. It does not wait for other listeners.
func TestSocketIOShutdownDuringUserCode(t *testing.T) {
	smallSendQueues(t)
	prev := CloseTimeout
	CloseTimeout = time.Second // the WebSocket client does not answer the Close frame
	defer func() { CloseTimeout = prev }()
	for stage, want := range map[string][]string{
		"callback":      {"returned", EventClose, EventDisconnect},
		"lost callback": {"returned", EventDisconnect},
		EventConnect:    {"returned", EventClose, EventDisconnect},
		"chat":          {EventClose, EventDisconnect, "returned"},
	} {
		t.Run(stage, func(t *testing.T) {
			forEachTransport(t, func(t *testing.T, start func(func(*Websocket), string)) {
				order, gone := make(chan string, 4), make(chan struct{})
				On(EventClose, func(*EventPayload) { order <- EventClose })
				On(EventDisconnect, func(*EventPayload) {
					order <- EventDisconnect
					close(gone)
				})
				done := make(chan error, 1)
				run := func(kws *Websocket) {
					go func() { done <- Shutdown(context.Background()) }()
					for kws.acceptsInbound() {
						time.Sleep(time.Millisecond)
					}
					patience := 50 * time.Millisecond
					switch stage {
					case "lost callback":
						overflow(kws)
					case "chat":
						patience = 3 * time.Second
					}
					select {
					case <-gone:
					case <-time.After(patience):
					}
					order <- "returned"
				}
				callback := func(*Websocket) {}
				if strings.Contains(stage, "callback") {
					callback = run
				} else {
					On(stage, func(p *EventPayload) { run(p.Kws) })
				}
				start(callback, `42["chat"]`)
				for _, event := range want {
					require.Equal(t, event, await(t, order))
				}
				require.NoError(t, await(t, done))
			})
		})
	}
}

// EventClose must not run into the New callback when the connection is lost between the steps of Shutdown.
func TestSocketIOShutdownLeavesALostSessionToItsCallback(t *testing.T) {
	kws := createWS()
	kws.connected.Store(false)
	kws.running.Store(userCode)
	require.True(t, kws.beginsClose())
	kws.lost(errors.New("gone"))
	require.True(t, kws.holdClose())
}

// Shutdown has not seen a session that joins while it is running.
func TestSocketIOShutdownRefusesLateSession(t *testing.T) {
	forEachTransport(t, func(t *testing.T, start func(func(*Websocket), string)) {
		first := newWebsocket()
		first.pollQ = newPollQueue()
		pool.set(first)
		closing, release := make(chan struct{}), make(chan struct{})
		On(EventClose, func(p *EventPayload) {
			if p.Kws == first {
				close(closing)
				<-release
			}
		})
		done := make(chan error, 1)
		go func() { done <- Shutdown(context.Background()) }()
		await(t, closing)

		var callbacks atomic.Int32
		start(func(*Websocket) { callbacks.Add(1) }, `42["chat"]`)
		close(release)
		require.NoError(t, await(t, done))
		require.Never(t, func() bool { return callbacks.Load() > 0 }, 100*time.Millisecond, 5*time.Millisecond)
	})
}

// TestSocketIOShutdownDeadlineClosesTogether verifies that sessions whose
// clients never answer the Close frame do not each add their wait to a
// Shutdown that is past its deadline.
func TestSocketIOShutdownDeadlineClosesTogether(t *testing.T) {
	resetSIOGlobals(t)
	prev := CloseTimeout
	CloseTimeout = 10 * time.Second
	defer func() { CloseTimeout = prev }()
	kwsCh := captureConnect(t)

	ln, teardown := newSIOTestServer(t, func(_ *Websocket) {})
	defer teardown()

	for range 20 {
		conn := dialSIO(t, ln)
		defer conn.Close()
		require.NoError(t, sioHandshake(t, conn))
		awaitSession(t, kwsCh)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	require.ErrorIs(t, Shutdown(ctx), context.DeadlineExceeded)
	require.Less(t, time.Since(start), time.Second)
}

// TestSocketIOClientDisconnectPacketCompletesClosingHandshake verifies that
// an inbound SIO DISCONNECT is answered with a Close frame, reported as a
// clean disconnect, and followed by the socket being closed.
func TestSocketIOClientDisconnectPacketCompletesClosingHandshake(t *testing.T) {
	resetSIOGlobals(t)
	kwsCh := captureConnect(t)
	disc := make(chan error, 1)
	On(EventDisconnect, func(p *EventPayload) {
		select {
		case disc <- p.Error:
		default:
		}
	})

	ln, teardown := newSIOTestServer(t, func(_ *Websocket) {})
	defer teardown()

	conn := dialSIO(t, ln)
	defer conn.Close()
	require.NoError(t, sioHandshake(t, conn))
	kws := awaitSession(t, kwsCh)

	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte("41")))

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _, err := sioReadSkipPings(conn)
	require.Truef(t, websocket.IsCloseError(err, websocket.CloseNormalClosure),
		"expected a Close frame after SIO DISCONNECT, got %v", err)

	select {
	case err := <-disc:
		require.NoError(t, err, "a client SIO DISCONNECT is a clean close")
	case <-time.After(2 * time.Second):
		t.Fatal("EventDisconnect did not fire")
	}
	waitClosed(t, kws, 2*time.Second)

	err = rawReadUntilError(conn, 2*time.Second)
	require.Error(t, err)
	require.False(t, isTimeout(err), "server did not close the socket: %v", err)
}

// TestSocketIOPeerCloseCauses checks the EventDisconnect cause for the two
// ways a peer can go away: a Close frame with a normal code is clean, an
// abrupt TCP close is an error.
func TestSocketIOPeerCloseCauses(t *testing.T) {
	resetSIOGlobals(t)
	kwsCh := captureConnect(t)
	disc := make(chan error, 2)
	On(EventDisconnect, func(p *EventPayload) {
		select {
		case disc <- p.Error:
		default:
		}
	})

	ln, teardown := newSIOTestServer(t, func(_ *Websocket) {})
	defer teardown()

	polite := dialSIO(t, ln)
	defer polite.Close()
	require.NoError(t, sioHandshake(t, polite))
	kwsPolite := awaitSession(t, kwsCh)

	require.NoError(t, polite.WriteControl(websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseGoingAway, "bye"), time.Now().Add(time.Second)))
	select {
	case err := <-disc:
		require.NoError(t, err, "a Close frame with code 1001 is a clean close")
	case <-time.After(2 * time.Second):
		t.Fatal("EventDisconnect did not fire for the Close frame")
	}
	waitClosed(t, kwsPolite, 2*time.Second)

	abrupt := dialSIO(t, ln)
	require.NoError(t, sioHandshake(t, abrupt))
	kwsAbrupt := awaitSession(t, kwsCh)
	_ = abrupt.Close() // closes the socket without a Close frame
	select {
	case err := <-disc:
		require.Error(t, err, "an abrupt TCP close is reported as an error")
	case <-time.After(2 * time.Second):
		t.Fatal("EventDisconnect did not fire for the abrupt close")
	}
	waitClosed(t, kwsAbrupt, 2*time.Second)
}

// TestSocketIOEventPingControlFrame verifies that a WebSocket Ping control
// frame reaches EventPing with its payload and is still answered with a
// Pong. The library consumes control frames inside ReadMessage, so the
// events only fire through the installed handlers.
func TestSocketIOEventPingControlFrame(t *testing.T) {
	resetSIOGlobals(t)
	kwsCh := captureConnect(t)
	pingCh := make(chan []byte, 1)
	On(EventPing, func(p *EventPayload) {
		select {
		case pingCh <- p.Data:
		default:
		}
	})

	ln, teardown := newSIOTestServer(t, func(_ *Websocket) {})
	defer teardown()

	conn := dialSIO(t, ln)
	defer conn.Close()
	require.NoError(t, sioHandshake(t, conn))
	_ = awaitSession(t, kwsCh)

	pongCh := make(chan string, 1)
	conn.SetPongHandler(func(data string) error {
		select {
		case pongCh <- data:
		default:
		}
		return nil
	})
	// The pong handler runs inside ReadMessage; keep a reader parked.
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	go func() {
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}()

	require.NoError(t, conn.WriteControl(websocket.PingMessage, []byte("hello"), time.Now().Add(time.Second)))

	select {
	case data := <-pingCh:
		require.Equal(t, "hello", string(data))
	case <-time.After(2 * time.Second):
		t.Fatal("EventPing did not fire for a Ping control frame")
	}
	select {
	case data := <-pongCh:
		require.Equal(t, "hello", data)
	case <-time.After(2 * time.Second):
		t.Fatal("no Pong answered the Ping")
	}
}

// TestSocketIOLateConnectOtherNamespaceRejected verifies that a CONNECT for
// a second namespace on an established connection is answered with
// CONNECT_ERROR rather than acknowledged into a namespace whose events
// would all be dropped, while a repeated CONNECT for the bound namespace is
// acknowledged again.
func TestSocketIOLateConnectOtherNamespaceRejected(t *testing.T) {
	resetSIOGlobals(t)
	kwsCh := captureConnect(t)

	ln, teardown := newSIOTestServer(t, func(_ *Websocket) {})
	defer teardown()

	conn := dialSIO(t, ln)
	defer conn.Close()
	require.NoError(t, sioHandshake(t, conn))
	kws := awaitSession(t, kwsCh)

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte("40/admin,")))
	_, msg, err := sioReadSkipPings(conn)
	require.NoError(t, err)
	require.Equal(t, `44/admin,{"message":"Invalid namespace"}`, string(msg))
	require.True(t, kws.IsAlive(), "a rejected late CONNECT must not end the connection")

	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte("40")))
	_, msg, err = sioReadSkipPings(conn)
	require.NoError(t, err)
	require.Equal(t, `40{"sid":"`+kws.GetUUID()+`"}`, string(msg))
}

// TestSocketIOBroadcastAcrossNamespaces verifies that a broadcast builds the
// right frame for each namespace while sharing it between recipients.
func TestSocketIOBroadcastAcrossNamespaces(t *testing.T) {
	resetSIOGlobals(t)
	kwsCh := captureConnect(t)

	ln, teardown := newSIOTestServer(t, func(_ *Websocket) {})
	defer teardown()

	root1 := dialSIO(t, ln)
	defer root1.Close()
	require.NoError(t, sioHandshake(t, root1))
	awaitSession(t, kwsCh)
	root2 := dialSIO(t, ln)
	defer root2.Close()
	require.NoError(t, sioHandshake(t, root2))
	awaitSession(t, kwsCh)

	admin := dialSIO(t, ln)
	defer admin.Close()
	_, _, err := admin.ReadMessage() // EIO OPEN
	require.NoError(t, err)
	require.NoError(t, admin.WriteMessage(websocket.TextMessage, []byte("40/admin,")))
	_, msg, err := admin.ReadMessage()
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(string(msg), "40/admin,"), "got %q", msg)
	awaitSession(t, kwsCh)

	Broadcast([]byte(`"hi"`))

	for _, c := range []*websocket.Conn{root1, root2} {
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, msg, err := sioReadSkipPings(c)
		require.NoError(t, err)
		require.Equal(t, `42["message","hi"]`, string(msg))
	}
	_ = admin.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, msg, err = sioReadSkipPings(admin)
	require.NoError(t, err)
	require.Equal(t, `42/admin,["message","hi"]`, string(msg))
}

// A large broadcast reaches every client whole and under its own namespace.
func TestBroadcastReachesEachNamespaceIntact(t *testing.T) {
	resetSIOGlobals(t)
	kwsCh := captureConnect(t)
	_, c, stopPolling := newPollingTestServer(t, func(*Websocket) {})
	defer stopPolling()
	ln, stop := newSIOTestServer(t, func(*Websocket) {})
	defer stop()

	prefixes := []string{"", "/a,", "/b,", "/c,"}
	conns, sids := make([]*websocket.Conn, len(prefixes)), make([]string, len(prefixes))
	for i, prefix := range prefixes {
		conns[i] = dialSIO(t, ln)
		defer conns[i].Close()
		sioHandshakeWithConnect(t, conns[i], prefix)
		require.Eventually(t, awaitSession(t, kwsCh).isConnected, 2*time.Second, time.Millisecond)
		sids[i], _, _ = pollOpen(t, c)
		pollPost(t, c, sids[i], []byte("40"+prefix))
		awaitSession(t, kwsCh)
		pollGet(t, c, sids[i]) // the CONNECT ack
	}

	payload := `"` + strings.Repeat("x", 100<<10) + `"`
	Broadcast([]byte(payload))
	Broadcast([]byte(payload))
	for i, prefix := range prefixes {
		event := "42" + prefix + `["message",` + payload + "]"
		for range 2 {
			_ = conns[i].SetReadDeadline(time.Now().Add(3 * time.Second))
			_, msg, err := sioReadSkipPings(conns[i])
			require.NoError(t, err)
			require.True(t, string(msg) == event, "websocket client in %q", prefix)
		}
		body, _ := pollGet(t, c, sids[i])
		require.True(t, string(body) == event+"\x1e"+event, "polling client in %q", prefix)
	}
}

// TestSocketIOEventCloseListenerEmitsBeforeDisconnect verifies that frames
// emitted from an EventClose listener are delivered ahead of the SIO
// DISCONNECT packet: the closing frames are queued after the listener ran.
func TestSocketIOEventCloseListenerEmitsBeforeDisconnect(t *testing.T) {
	resetSIOGlobals(t)
	kwsCh := captureConnect(t)
	On(EventClose, func(p *EventPayload) {
		p.Kws.EmitEvent("bye", []byte(`"now"`))
	})

	ln, teardown := newSIOTestServer(t, func(_ *Websocket) {})
	defer teardown()

	conn := dialSIO(t, ln)
	defer conn.Close()
	require.NoError(t, sioHandshake(t, conn))
	kws := awaitSession(t, kwsCh)

	go kws.Close()

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, msg, err := sioReadSkipPings(conn)
	require.NoError(t, err)
	require.Equal(t, `42["bye","now"]`, string(msg))
	_, msg, err = sioReadSkipPings(conn)
	require.NoError(t, err)
	require.Equal(t, "41", string(msg))
}

func TestSocketIOCloseStopsDispatchBeforeTeardown(t *testing.T) {
	resetSIOGlobals(t)
	kwsCh := captureConnect(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	releaseClose := sync.OnceFunc(func() { close(release) })
	On(EventClose, func(*EventPayload) {
		close(entered)
		<-release
	})
	var dispatched atomic.Int32
	On("chat", func(*EventPayload) { dispatched.Add(1) })
	On(EventPing, func(*EventPayload) { dispatched.Add(1) })

	ln, teardown := newSIOTestServer(t, func(_ *Websocket) {})
	defer teardown()
	conn := dialSIO(t, ln)
	defer conn.Close()
	require.NoError(t, sioHandshake(t, conn))
	kws := awaitSession(t, kwsCh)

	closed := make(chan struct{})
	go func() {
		kws.Close()
		close(closed)
	}()
	defer releaseClose()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("EventClose did not fire")
	}

	pong := make(chan struct{}, 1)
	conn.SetPongHandler(func(string) error {
		select {
		case pong <- struct{}{}:
		default:
		}
		return nil
	})
	go func() {
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}()
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`42["chat"]`)))
	require.NoError(t, conn.WriteControl(websocket.PingMessage, []byte("p"), time.Now().Add(time.Second)))
	select {
	case <-pong:
	case <-time.After(2 * time.Second):
		t.Fatal("server did not answer the ping")
	}
	require.Zero(t, dispatched.Load())

	releaseClose()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not return")
	}
}

// TestSocketIOHandshakeRejectionDeliversConnectError verifies that a
// rejected CONNECT still gets its CONNECT_ERROR through before the socket
// is closed, with a Close frame in between.
func TestSocketIOHandshakeRejectionDeliversConnectError(t *testing.T) {
	resetSIOGlobals(t)
	prev := CloseTimeout
	CloseTimeout = 500 * time.Millisecond
	defer func() { CloseTimeout = prev }()

	ln, teardown := newSIOTestServer(t, func(_ *Websocket) {})
	defer teardown()

	conn := dialSIO(t, ln)
	defer conn.Close()
	_, _, err := conn.ReadMessage() // EIO OPEN
	require.NoError(t, err)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`40["not","an","object"]`)))

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, msg, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, `44{"message":"Invalid auth payload"}`, string(msg))
	_, _, err = conn.ReadMessage()
	require.Truef(t, websocket.IsCloseError(err, websocket.ClosePolicyViolation),
		"expected Close frame with code 1008, got %v", err)

	err = rawReadUntilError(conn, 2*time.Second)
	require.Error(t, err)
	require.False(t, isTimeout(err), "server did not close the socket: %v", err)
}

// TestSocketIOHandshakeRejectionBoundedByCloseTimeout verifies that a
// rejected peer which never answers the Close frame is released after one
// CloseTimeout: the CONNECT_ERROR write, the Close frame and the drain
// share a single absolute deadline. The client reads raw bytes so the
// websocket library does not answer the Close frame on its behalf.
func TestSocketIOHandshakeRejectionBoundedByCloseTimeout(t *testing.T) {
	resetSIOGlobals(t)
	prev := CloseTimeout
	CloseTimeout = 300 * time.Millisecond
	defer func() { CloseTimeout = prev }()

	ln, teardown := newSIOTestServer(t, func(_ *Websocket) {})
	defer teardown()

	conn := dialSIO(t, ln)
	defer conn.Close()
	_, _, err := conn.ReadMessage() // EIO OPEN
	require.NoError(t, err)

	start := time.Now()
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`40["not","an","object"]`)))

	// CONNECT_ERROR and the Close frame arrive; the client answers nothing.
	// The server closes the socket when its deadline expires: after the
	// peer had its CloseTimeout to answer, and well inside a single budget
	// plus scheduling slack, never two of them.
	err = rawReadUntilError(conn, 2*time.Second)
	require.Error(t, err)
	require.False(t, isTimeout(err), "server did not close the socket: %v", err)
	elapsed := time.Since(start)
	require.GreaterOrEqual(t, elapsed, CloseTimeout, "socket closed before the peer could answer the Close frame")
	require.Less(t, elapsed, 1500*time.Millisecond)
}

// TestSocketIOPollingSessionReleasesOnDisconnect verifies that a polling
// session, which owns no goroutine, still signals its release.
func TestSocketIOPollingSessionReleasesOnDisconnect(t *testing.T) {
	resetSIOGlobals(t)
	kwsCh := captureConnect(t)

	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	sid, _, _ := pollOpen(t, c)
	_, _ = pollPost(t, c, sid, []byte(`40`))
	kws := awaitSession(t, kwsCh)
	require.True(t, kws.IsPolling())

	kws.Close()
	waitClosed(t, kws, 2*time.Second)
}

// ---------------------------------------------------------------------------
// codec
// ---------------------------------------------------------------------------

func TestMaxJSONDepth(t *testing.T) {
	nested := func(levels int) string { return strings.Repeat("[", levels) + strings.Repeat("]", levels) }
	// Neither brackets in a string nor values next to each other add a level.
	flat := `"` + strings.Repeat(`[\"{`, MaxJSONDepth) + `",[` + strings.Repeat(`[],`, MaxJSONDepth) + `{}]`
	for _, tt := range []struct {
		levels int
		err    error
	}{{MaxJSONDepth, nil}, {MaxJSONDepth + 1, ErrJSONTooDeep}} {
		_, _, err := parseSIOEvent([]byte(`["e",` + flat + `,` + nested(tt.levels-1) + `]`))
		require.ErrorIs(t, err, tt.err)
		auth := `{"a":[` + flat + `],"b":` + nested(tt.levels-1) + `}`
		require.Equal(t, tt.err == nil, isValidAuthPayload([]byte(auth)))
	}
	require.Equal(t, `42["e",`+nested(9000)+`]`, string(buildSIOEvent(nil, "e", []byte(nested(9000)))), "emits are not limited")
}

// Since Go 1.27 json.Valid takes stack for every level of nesting, and a
// goroutine that serves a connection would keep it.
func TestDeepJSONDoesNotGrowStack(t *testing.T) {
	deep := strings.Repeat("[", 9999) + strings.Repeat("]", 9999)
	for name, validate := range map[string]func(){
		"auth":  func() { isValidAuthPayload([]byte(`{"a":` + deep[:8000])) },
		"event": func() { _, _, _ = parseSIOEvent([]byte(deep)) },
		"ack":   func() { _, _ = parseSIOAckArgs([]byte(deep)) },
		"emit":  func() { buildSIOEvent(nil, "e", []byte(deep)) },
	} {
		t.Run(name, func(t *testing.T) {
			const connections = 32
			validated, release := make(chan struct{}), make(chan struct{})
			defer close(release)
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			for range connections {
				go func() {
					validate()
					validated <- struct{}{}
					<-release
				}()
			}
			for range connections {
				<-validated
			}
			runtime.GC()
			runtime.ReadMemStats(&after)
			require.Less(t, int64(after.StackInuse)-int64(before.StackInuse), int64(connections*256<<10))
		})
	}
}

func TestSplitJSONArray(t *testing.T) {
	cases := []struct {
		in   string
		want []string
		err  bool
	}{
		{in: `["ev"]`, want: []string{`"ev"`}},
		{in: `[]`, want: nil},
		{in: ` [ ] `, want: nil},
		{in: `["ev",{"a":[1,2]},[3,4],"x,y]"]`, want: []string{`"ev"`, `{"a":[1,2]}`, `[3,4]`, `"x,y]"`}},
		{in: " [ \"ev\" , 1 ,\t\"a\\\"b\" ]\n", want: []string{`"ev"`, `1`, `"a\"b"`}},
		{in: `["a\\",1]`, want: []string{`"a\\"`, `1`}},
		{in: `["[","{","}",","]`, want: []string{`"["`, `"{"`, `"}"`, `","`}},
		{in: `[null,true,false,-1.5e3,"é"]`, want: []string{`null`, `true`, `false`, `-1.5e3`, `"é"`}},
		{in: `[{"deep":{"deeper":[{"x":"]"}]}}]`, want: []string{`{"deep":{"deeper":[{"x":"]"}]}}`}},
		{in: `{"a":1}`, err: true},
		{in: `["a"`, err: true},
		{in: `["a",]`, err: true},
		{in: `[,]`, err: true},
		{in: `not json`, err: true},
		{in: ``, err: true},
		{in: `"str"`, err: true},
	}
	for _, tc := range cases {
		got, err := splitJSONArray([]byte(tc.in), nil)
		if tc.err {
			require.Errorf(t, err, "input %q", tc.in)
			continue
		}
		require.NoErrorf(t, err, "input %q", tc.in)
		require.Lenf(t, got, len(tc.want), "input %q: %q", tc.in, got)
		for i := range tc.want {
			require.Equalf(t, tc.want[i], string(got[i]), "input %q element %d", tc.in, i)
		}
	}
}

// TestParseSIOEventAliasesPayload pins the zero-copy contract: arguments
// are sub-slices of the frame, whose buffer belongs to the connection.
func TestParseSIOEventAliasesPayload(t *testing.T) {
	payload := []byte(`["ev",{"k":1},2]`)
	name, args, err := parseSIOEvent(payload)
	require.NoError(t, err)
	require.Equal(t, "ev", name)
	require.Len(t, args, 2)
	off := bytes.Index(payload, []byte(`{"k":1}`))
	require.Same(t, &payload[off], &args[0][0], "args must alias the payload, not copy it")
	require.Equal(t, len(args[0]), cap(args[0]), "capacity must be clipped so appends cannot clobber the next argument")
}

func TestParseSIOEventNames(t *testing.T) {
	name, args, err := parseSIOEvent([]byte(`["a\"bé",1]`))
	require.NoError(t, err)
	require.Equal(t, "a\"bé", name)
	require.Len(t, args, 1)

	// No escapes, valid UTF-8: the bytes are the name.
	name, _, err = parseSIOEvent([]byte(`["héllo wörld"]`))
	require.NoError(t, err)
	require.Equal(t, "héllo wörld", name)

	// json.Valid accepts invalid UTF-8 inside a string and encoding/json
	// decodes each offending byte as U+FFFD; the unescaped fast path must
	// come out the same as the escaped path and the old parser did, so a
	// listener registered for the decoded name still matches.
	name, _, err = parseSIOEvent([]byte("[\"\xff\"]"))
	require.NoError(t, err)
	require.Equal(t, "\ufffd", name)
	var want string
	require.NoError(t, json.Unmarshal([]byte("\"a\xffb\xe2\x82\""), &want))
	name, _, err = parseSIOEvent([]byte("[\"a\xffb\xe2\x82\",1]"))
	require.NoError(t, err)
	require.Equal(t, want, name)

	_, _, err = parseSIOEvent([]byte(`[1,2]`))
	require.ErrorIs(t, err, errEventNameNotString)

	_, _, err = parseSIOEvent([]byte(`[]`))
	require.ErrorIs(t, err, ErrEmptyEventArray)

	_, _, err = parseSIOEvent([]byte(`{"ev":1}`))
	require.ErrorIs(t, err, errNotJSONArray)
	require.Contains(t, err.Error(), "failed to parse event payload")
}

// TestSplitJSONArrayBoundsElements pins the MaxEventArgs cap: an array with
// more elements than the limit is rejected before its slice headers are
// allocated, on both the EVENT and the ACK path.
func TestSplitJSONArrayBoundsElements(t *testing.T) {
	prev := MaxEventArgs
	MaxEventArgs = 3
	defer func() { MaxEventArgs = prev }()

	got, err := splitJSONArray([]byte(`[1,2,3]`), nil)
	require.NoError(t, err)
	require.Len(t, got, 3)
	_, err = splitJSONArray([]byte(`[1,2,3,4]`), nil)
	require.ErrorIs(t, err, ErrTooManyArgs)
	_, _, err = parseSIOEvent([]byte(`["ev",1,2,3]`))
	require.ErrorIs(t, err, ErrTooManyArgs)
	_, err = parseSIOAckArgs([]byte(`[1,2,3,4]`))
	require.ErrorIs(t, err, ErrTooManyArgs)

	MaxEventArgs = 0
	got, err = splitJSONArray([]byte(`[1,2,3,4,5,6,7,8,9]`), nil)
	require.NoError(t, err)
	require.Len(t, got, 9)
}

func TestParseSIOAckArgs(t *testing.T) {
	args, err := parseSIOAckArgs([]byte(`[]`))
	require.NoError(t, err)
	require.Nil(t, args)
	args, err = parseSIOAckArgs([]byte(`[[1,2]]`))
	require.NoError(t, err)
	require.Equal(t, [][]byte{[]byte(`[1,2]`)}, args)
	args, err = parseSIOAckArgs([]byte(`[1,2]`))
	require.NoError(t, err)
	require.Equal(t, [][]byte{[]byte(`1`), []byte(`2`)}, args)
	_, err = parseSIOAckArgs([]byte(`1`))
	require.Error(t, err)
}

// TestBuildSIOEventEncodesLikeEncodingJSON pins the SWAR JSON string
// encoder to encoding/json's output for event names and raw-text arguments.
func TestBuildSIOEventEncodesLikeEncodingJSON(t *testing.T) {
	for _, name := range []string{"plain", `q"uote`, "<tag>&", "ünï", "\x00ctl\t", "  sep", "back\\slash"} {
		want, err := json.Marshal(name)
		require.NoError(t, err)
		require.Equal(t, `42[`+string(want)+`]`, string(buildSIOEvent(nil, name, nil)), "name %q", name)
		require.Equal(t, `42["e",`+string(want)+`]`, string(buildSIOEvent(nil, "e", []byte(name))), "raw arg %q", name)
	}
	// Invalid UTF-8 is replaced with U+FFFD by both encoders, but how the
	// replacement character itself is spelled differs between Go releases
	// (escaped as \ufffd up to Go 1.26, literal from Go 1.27), so compare
	// what the frames decode to rather than their bytes.
	invalid := "\xff invalid"
	var want string
	require.NoError(t, json.Unmarshal([]byte(`"\ufffd invalid"`), &want))
	for _, frame := range [][]byte{buildSIOEvent(nil, invalid, nil), buildSIOEvent(nil, "e", []byte(invalid))} {
		elems, err := splitJSONArray(frame[2:], nil)
		require.NoError(t, err, "frame %q", frame)
		var got string
		require.NoError(t, json.Unmarshal(elems[len(elems)-1], &got), "frame %q", frame)
		require.Equal(t, want, got, "frame %q", frame)
	}
	// Valid JSON passes through untouched.
	require.Equal(t, `42/ns,["e",{"a":1},[2],"s",3]`,
		string(buildSIOEventWithAck([]byte("/ns"), 0, false, "e", [][]byte{[]byte(`{"a":1}`), nil, []byte(`[2]`), []byte(`"s"`), []byte(`3`)})))
	require.Equal(t, `427["e"]`, string(buildSIOEventWithAck(nil, 7, true, "e", nil)))
}

func TestBuildEIOOpenFrameDecodes(t *testing.T) {
	frame, err := buildEIOOpenFrame(`s"id`)
	require.NoError(t, err)
	require.Equal(t, byte(eioOpen), frame[0])
	var open eioOpenPacket
	require.NoError(t, json.Unmarshal(frame[1:], &open))
	require.Equal(t, `s"id`, open.SID)
	require.NotNil(t, open.Upgrades)
	require.Empty(t, open.Upgrades)
	require.Equal(t, int(PingInterval.Milliseconds()), open.PingInterval)
	require.Equal(t, int(PingTimeout.Milliseconds()), open.PingTimeout)
	require.Equal(t, int(MaxPayload), open.MaxPayload)
}

func TestBuildSIOConnectFrames(t *testing.T) {
	require.Equal(t, `40{"sid":"abc"}`, string(buildSIOConnectAckSID(nil, "abc")))
	require.Equal(t, `40/admin,{"sid":"a\"b"}`, string(buildSIOConnectAckSID([]byte("/admin"), `a"b`)))
	require.Equal(t, `44/admin,{"message":"x"}`, string(buildSIOConnectError([]byte("/admin"), `{"message":"x"}`)))
	require.Equal(t, `41`, string(buildSIODisconnect(nil)))
	require.Equal(t, `41/admin,`, string(buildSIODisconnect([]byte("/admin"))))
}

func TestIsValidNamespaceTable(t *testing.T) {
	long := "/" + strings.Repeat("abcDEF019_-./", 8)
	for _, ok := range []string{"", "/", "/a", "/a-b.c_d/e", long} {
		require.Truef(t, isValidNamespace([]byte(ok)), "%q should be valid", ok)
	}
	for _, bad := range []string{"admin", "/a b", "/ab,c", "/ünï", "/a\"b", long + " ", "/" + strings.Repeat("a", 40) + "," + strings.Repeat("b", 40)} {
		require.Falsef(t, isValidNamespace([]byte(bad)), "%q should be invalid", bad)
	}
	atCap := "/" + strings.Repeat("a", MaxNamespaceLength-1)
	require.True(t, isValidNamespace([]byte(atCap)), "namespace of exactly MaxNamespaceLength bytes should be valid")
	require.False(t, isValidNamespace([]byte(atCap+"a")), "namespace over MaxNamespaceLength should be invalid")
}

func TestBroadcastFramesCache(t *testing.T) {
	var c broadcastFrames
	msg := []byte(`"m"`)
	root := c.frame(nil, msg)
	require.Equal(t, `42["message","m"]`, string(root))
	require.Same(t, &root[0], &c.frame(nil, msg)[0], "root frame must be built once")
	admin := c.frame([]byte("/admin"), msg)
	require.Equal(t, `42/admin,["message","m"]`, string(admin))
	require.Same(t, &admin[0], &c.frame([]byte("/admin"), msg)[0], "namespace frame must be built once")
	require.NotSame(t, &root[0], &admin[0])
}

func TestEmitBinaryQueuesCopyOfMessage(t *testing.T) {
	resetSIOGlobals(t)
	t.Cleanup(pool.reset)

	first, second := createWS(), createWS()
	first.queue = make(chan message, 3)
	second.queue = make(chan message, 2)
	pool.set(first)
	pool.set(second)

	buf := []byte("announcement")
	first.Emit(buf, BinaryMessage)
	Broadcast(buf, BinaryMessage)
	first.EmitToList([]string{first.UUID, second.UUID}, buf, BinaryMessage)
	copy(buf, "another user")

	emitted, toFirst, toSecond := <-first.queue, <-first.queue, <-second.queue
	require.Equal(t, "announcement", string(emitted.data))
	require.Equal(t, "announcement", string(toFirst.data))
	require.Equal(t, "announcement", string(toSecond.data))
	require.Same(t, &toFirst.data[0], &toSecond.data[0], "a broadcast copies the message once")
	listFirst, listSecond := <-first.queue, <-second.queue
	require.Equal(t, "announcement", string(listFirst.data))
	require.Equal(t, "announcement", string(listSecond.data))
	require.Same(t, &listFirst.data[0], &listSecond.data[0], "a list copies the message once")
}

// Listeners may keep a payload, while the memory of a request, which Fire is
// often given, belongs to the next request once the handler has returned.
func TestFireHandsListenersACopy(t *testing.T) {
	resetSIOGlobals(t)
	t.Cleanup(pool.reset)
	var kept []*EventPayload
	On("note", func(p *EventPayload) { kept = append(kept, p) })
	kws := createWS()
	pool.set(kws)

	app := fiber.New()
	app.Post("/:event", func(c fiber.Ctx) error {
		kws.Fire(c.Params("event"), c.Body())
		Fire(c.Params("event"), c.Body())
		return nil
	})
	handler := app.Handler()
	var request fasthttp.RequestCtx
	request.Request.Header.SetMethod(fiber.MethodPost)
	for _, sent := range []string{"note first", "else other"} {
		event, body, _ := strings.Cut(sent, " ")
		request.Request.SetRequestURI("/" + event)
		request.Request.SetBodyString(body)
		handler(&request)
	}

	require.Len(t, kept, 2)
	for _, p := range kept {
		require.Equal(t, "note", p.Name)
		require.Equal(t, "first", string(p.Data))
		require.Equal(t, len(p.Data), cap(p.Data), "an append must not reach what other listeners hold")
	}
	kws.Fire("note", nil)
	require.Nil(t, kept[2].Args)
}

// Clients choose their namespace, so a fan-out must not copy the message once
// for each, nor encode it once for each polling session.
func TestFanOutSharesMessageAcrossNamespaces(t *testing.T) {
	resetSIOGlobals(t)
	t.Cleanup(pool.reset)
	data := bytes.Repeat([]byte("x"), 1<<20)
	uuids := make([]string, 64)
	for i := range uuids {
		kws := createWS()
		kws.queue = make(chan message, 4)
		if i%2 == 1 {
			kws.pollQ = newPollQueue()
		}
		kws.bindNamespace(fmt.Appendf(nil, "/room%d", i), nil)
		pool.set(kws)
		uuids[i] = kws.UUID
	}
	for _, mType := range []int{TextMessage, BinaryMessage} {
		for name, send := range map[string]func(){
			"Broadcast":  func() { Broadcast(data, mType) },
			"EmitToList": func() { EmitToList(uuids, data, mType) },
		} {
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			send()
			runtime.ReadMemStats(&after)
			require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(4*len(data)), "%s, type %d", name, mType)
		}
	}
}

// Compared with a pool sharing one namespace rather than a fixed budget, so
// the check holds on any machine and under -race.
func TestBroadcastDistinctNamespacesStaysLinear(t *testing.T) {
	resetSIOGlobals(t)
	t.Cleanup(pool.reset) // runs first: the fake sessions have no socket to close

	const n = 8000
	prefix := "/" + strings.Repeat("a", 240)
	conns := make([]*Websocket, n)
	for i := range conns {
		conns[i] = createWS()
		conns[i].queue = make(chan message, 1)
	}
	broadcast := func(distinct bool) time.Duration {
		pool.reset()
		for i, kws := range conns {
			ns := prefix + "00000000"
			if distinct {
				ns = fmt.Sprintf("%s%08d", prefix, i)
			}
			kws.bindNamespace([]byte(ns), nil)
			select {
			case <-kws.queue:
			default:
			}
			pool.set(kws)
		}
		start := time.Now()
		Broadcast([]byte(`"m"`))
		return time.Since(start)
	}

	// A list scan is about 100x slower here; retries absorb a stray GC pause.
	var shared, distinct time.Duration
	for range 3 {
		shared, distinct = broadcast(false), broadcast(true)
		if distinct < 20*shared {
			break
		}
	}
	require.Less(t, distinct, 20*shared, "Broadcast cost must not grow with the namespaces already seen")
	last := string((<-conns[n-1].queue).data)
	if isShared([]byte(last)) {
		last = string(*conns[n-1].eventHead.Load()) + last
	}
	require.Equal(t, fmt.Sprintf(`42%s%08d,["message","m"]`, prefix, n-1), last)
}

func TestSocketIOLateConnectOversizeNamespaceNotEchoed(t *testing.T) {
	resetSIOGlobals(t)
	kwsCh := captureConnect(t)

	ln, teardown := newSIOTestServer(t, func(_ *Websocket) {})
	defer teardown()

	conn := dialSIO(t, ln)
	defer conn.Close()
	require.NoError(t, sioHandshake(t, conn))
	awaitSession(t, kwsCh)

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	ns := "/" + strings.Repeat("a", MaxNamespaceLength)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte("40"+ns+",")))
	_, msg, err := sioReadSkipPings(conn)
	require.NoError(t, err)
	require.Equal(t, `44{"message":"Invalid namespace"}`, string(msg))
}
