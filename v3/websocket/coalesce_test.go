package websocket

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"runtime/debug"
	"slices"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fasthttp/websocket"
	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	errScriptedTimeout = errors.New("scripted: i/o timeout")
	errNoDeadlines     = errors.New("scripted: deadlines unsupported")
)

// scriptedConn feeds reads from a channel and records each write. A past read
// deadline makes a read with nothing queued fail at once; a past write
// deadline, or Close, releases a write that was told to block. Told to refuse
// deadlines, it rejects them as a net.Conn may.
type scriptedConn struct {
	reads   chan []byte
	entered chan struct{} // one token per read that reached the socket
	writing chan struct{} // one token per write that blocked

	mu             sync.Mutex
	writes         [][]byte
	closed         bool
	writeErr       error
	blockWrites    bool
	unblock        chan struct{}
	noDeadlines    bool
	readDeadline   time.Time
	writeDeadlines []time.Time
}

func newScriptedConn() *scriptedConn {
	return &scriptedConn{
		reads:   make(chan []byte, 8),
		entered: make(chan struct{}, 8),
		writing: make(chan struct{}, 8),
		unblock: make(chan struct{}),
	}
}

func (s *scriptedConn) Read(p []byte) (int, error) {
	s.mu.Lock()
	expired := !s.readDeadline.IsZero() && s.readDeadline.Before(time.Now())
	s.mu.Unlock()
	if expired {
		select {
		case b := <-s.reads:
			return copy(p, b), nil
		default:
			return 0, errScriptedTimeout
		}
	}
	select {
	case s.entered <- struct{}{}:
	default:
	}
	b, ok := <-s.reads
	if !ok {
		return 0, io.EOF
	}
	return copy(p, b), nil
}

func (s *scriptedConn) Write(p []byte) (int, error) {
	s.mu.Lock()
	if s.writeErr != nil {
		err := s.writeErr
		s.mu.Unlock()
		return 0, err
	}
	block := s.blockWrites
	s.mu.Unlock()
	if block {
		select {
		case s.writing <- struct{}{}:
		default:
		}
		<-s.unblock
		return 0, errScriptedTimeout
	}
	s.mu.Lock()
	s.writes = append(s.writes, bytes.Clone(p))
	s.mu.Unlock()
	return len(p), nil
}

func (s *scriptedConn) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.release()
	return nil
}

func (s *scriptedConn) release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.blockWrites {
		s.blockWrites = false
		close(s.unblock)
	}
}

func (*scriptedConn) LocalAddr() net.Addr  { return &net.TCPAddr{} }
func (*scriptedConn) RemoteAddr() net.Addr { return &net.TCPAddr{} }

func (s *scriptedConn) SetDeadline(t time.Time) error {
	_ = s.SetReadDeadline(t)
	return s.SetWriteDeadline(t)
}

func (s *scriptedConn) SetReadDeadline(t time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.noDeadlines {
		return errNoDeadlines
	}
	s.readDeadline = t
	return nil
}

func (s *scriptedConn) SetWriteDeadline(t time.Time) error {
	s.mu.Lock()
	if s.noDeadlines {
		s.mu.Unlock()
		return errNoDeadlines
	}
	s.writeDeadlines = append(s.writeDeadlines, t)
	s.mu.Unlock()
	if !t.IsZero() && t.Before(time.Now()) {
		s.release()
	}
	return nil
}

func (s *scriptedConn) written() [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.writes)
}

func (s *scriptedConn) writeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.writes)
}

func (s *scriptedConn) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *scriptedConn) failWrites(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writeErr = err
}

func (s *scriptedConn) stallWrites() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.blockWrites = true
}

func (s *scriptedConn) refuseDeadlines() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.noDeadlines = true
}

// hijackedConn mimics fasthttp's hijacked conn: reads come through it,
// UnsafeConn is the socket underneath.
type hijackedConn struct {
	*scriptedConn
	raw *scriptedConn
}

func (h *hijackedConn) UnsafeConn() net.Conn { return h.raw }

// attachedConn returns an attached conn with the safety timer effectively off.
func attachedConn(t *testing.T) (*coalescingConn, *scriptedConn) {
	t.Helper()
	src := newScriptedConn()
	c := newCoalescingConn()
	c.maxDelay = time.Hour
	c.attach(src)
	return c, src
}

// feedAndRead leaves the reader holding a batch.
func feedAndRead(t *testing.T, c *coalescingConn, src *scriptedConn, data string) {
	t.Helper()
	src.reads <- []byte(data)
	buf := make([]byte, 64)
	n, err := c.Read(buf)
	require.NoError(t, err)
	require.Equal(t, data, string(buf[:n]))
}

// readInBackground parks the reader on the socket and releases it at cleanup.
func readInBackground(t *testing.T, c *coalescingConn, src *scriptedConn) {
	t.Helper()
	for len(src.entered) > 0 {
		<-src.entered
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 64)
		_, _ = c.Read(buf)
	}()
	select {
	case <-src.entered:
	case <-time.After(time.Second):
		t.Fatal("reader never reached the socket")
	}
	t.Cleanup(func() {
		close(src.reads)
		<-done
	})
}

func TestCoalescingConnHoldsRepliesUntilReaderReturns(t *testing.T) {
	c, src := attachedConn(t)
	feedAndRead(t, c, src, "frame1frame2")

	_, err := c.Write([]byte("reply1"))
	require.NoError(t, err)
	_, err = c.Write([]byte("reply2"))
	require.NoError(t, err)
	assert.Equal(t, 0, src.writeCount())

	readInBackground(t, c, src)
	assert.Equal(t, [][]byte{[]byte("reply1reply2")}, src.written())
}

func TestCoalescingConnWritesThroughAfterSingleFrameFill(t *testing.T) {
	c, src := attachedConn(t)
	feedAndRead(t, c, src, "hello") // too small to hold two frames

	_, err := c.Write([]byte("reply"))
	require.NoError(t, err)
	assert.Equal(t, [][]byte{[]byte("reply")}, src.written())
}

func TestCoalescingConnWritesThroughWithoutPendingInput(t *testing.T) {
	c, src := attachedConn(t)

	_, err := c.Write([]byte("push"))
	require.NoError(t, err)
	assert.Equal(t, [][]byte{[]byte("push")}, src.written())
}

func TestCoalescingConnWritesThroughWhileReaderParked(t *testing.T) {
	c, src := attachedConn(t)
	feedAndRead(t, c, src, "hello")
	readInBackground(t, c, src)

	_, err := c.Write([]byte("push"))
	require.NoError(t, err)
	assert.Equal(t, [][]byte{[]byte("push")}, src.written())
}

func TestCoalescingConnTimerFlushesWhenReaderStalls(t *testing.T) {
	c, src := attachedConn(t)
	c.maxDelay = 5 * time.Millisecond
	feedAndRead(t, c, src, "hello, world")

	_, err := c.Write([]byte("late"))
	require.NoError(t, err)
	assert.Eventually(t, func() bool { return src.writeCount() == 1 }, time.Second, time.Millisecond)

	require.Eventually(t, func() bool { return !c.batch.Load() }, time.Second, time.Millisecond)
	_, err = c.Write([]byte("next"))
	require.NoError(t, err)
	assert.Equal(t, [][]byte{[]byte("late"), []byte("next")}, src.written())
}

func TestCoalescingConnLargeWriteGoesDirectAfterPending(t *testing.T) {
	c, src := attachedConn(t)
	feedAndRead(t, c, src, "hello, world")

	_, err := c.Write([]byte("small"))
	require.NoError(t, err)
	big := bytes.Repeat([]byte{'x'}, coalesceLimit)
	_, err = c.Write(big)
	require.NoError(t, err)
	assert.Equal(t, [][]byte{[]byte("small"), big}, src.written())
}

func TestCoalescingConnCloseFlushesAndIsIdempotent(t *testing.T) {
	c, src := attachedConn(t)
	feedAndRead(t, c, src, "hello, world")

	_, err := c.Write([]byte("bye"))
	require.NoError(t, err)
	require.NoError(t, c.Close())
	assert.Equal(t, [][]byte{[]byte("bye")}, src.written())
	assert.True(t, src.isClosed())

	require.NoError(t, c.Close())
	_, err = c.Write([]byte("after"))
	assert.ErrorIs(t, err, net.ErrClosed)
}

func TestCoalescingConnCloseInterruptsStalledWriter(t *testing.T) {
	c, src := attachedConn(t)
	src.stallWrites()

	writeErr := make(chan error, 1)
	go func() {
		_, err := c.Write([]byte("stuck"))
		writeErr <- err
	}()
	select {
	case <-src.writing:
	case <-time.After(time.Second):
		t.Fatal("writer never reached the socket")
	}

	closed := make(chan error, 1)
	go func() { closed <- c.Close() }()
	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("Close waited behind a stalled writer")
	}
	require.Error(t, <-writeErr)
	assert.True(t, src.isClosed())
}

func TestCoalescingConnCloseFailsStalledWriterWithoutWriteDeadline(t *testing.T) {
	c, src := attachedConn(t)
	src.refuseDeadlines()
	src.stallWrites()

	writeErr := make(chan error, 1)
	go func() {
		_, err := c.Write([]byte("stuck"))
		writeErr <- err
	}()
	select {
	case <-src.writing:
	case <-time.After(time.Second):
		t.Fatal("writer never reached the socket")
	}

	closed := make(chan error, 1)
	go func() { closed <- c.Close() }()
	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("Close waited behind a writer it could not expire")
	}
	require.Error(t, <-writeErr)
	assert.True(t, src.isClosed())
}

func TestCoalescingConnLateWriterKeepsCloseBound(t *testing.T) {
	c, src := attachedConn(t)
	feedAndRead(t, c, src, "frame1frame2")
	_, err := c.Write([]byte("reply"))
	require.NoError(t, err)
	src.stallWrites()

	closed := make(chan error, 1)
	go func() { closed <- c.Close() }()
	select {
	case <-src.writing:
	case <-time.After(time.Second):
		t.Fatal("Close never flushed what was pending")
	}

	require.NoError(t, c.SetWriteDeadline(time.Time{}))
	require.NoError(t, c.SetDeadline(time.Time{}))
	_, err = c.Write([]byte("late"))
	require.ErrorIs(t, err, net.ErrClosed)

	src.mu.Lock()
	last := src.writeDeadlines[len(src.writeDeadlines)-1]
	src.mu.Unlock()
	assert.False(t, last.IsZero(), "a late writer lifted the bound on Close's flush")

	src.release()
	require.NoError(t, <-closed)
}

func TestCoalescingConnReaderDoesNotWaitForStalledWriter(t *testing.T) {
	c, src := attachedConn(t)
	src.stallWrites()
	go func() { _, _ = c.Write([]byte("stuck")) }()
	select {
	case <-src.writing:
	case <-time.After(time.Second):
		t.Fatal("writer never reached the socket")
	}

	src.reads <- []byte("in")
	buf := make([]byte, 64)
	read := make(chan int, 1)
	go func() {
		n, _ := c.Read(buf)
		read <- n
	}()
	select {
	case n := <-read:
		assert.Equal(t, "in", string(buf[:n]))
	case <-time.After(time.Second):
		t.Fatal("reader waited behind a stalled writer")
	}
	src.release()
}

func TestCoalescingConnHandshakeIsTakenNotSent(t *testing.T) {
	c := newCoalescingConn()
	response := []byte("HTTP/1.1 101 Switching Protocols\r\n\r\n")
	_, err := c.Write(response)
	require.NoError(t, err)
	assert.Equal(t, response, c.takeHandshake())

	src := newScriptedConn()
	c.attach(src)
	assert.Equal(t, 0, src.writeCount())
}

func TestCoalescingConnServesBytesFasthttpBufferedFirst(t *testing.T) {
	src, raw := newScriptedConn(), newScriptedConn()
	src.reads <- []byte("early frames")
	c := newCoalescingConn()
	c.maxDelay = time.Hour
	c.attach(&hijackedConn{scriptedConn: src, raw: raw})

	buf := make([]byte, 64)
	n, err := c.Read(buf)
	require.NoError(t, err)
	assert.Equal(t, "early frames", string(buf[:n]))
	assert.Empty(t, raw.entered, "the stash is served without touching the socket")

	raw.reads <- []byte("later")
	n, err = c.Read(buf)
	require.NoError(t, err)
	assert.Equal(t, "later", string(buf[:n]))

	_, err = c.Write([]byte("out")) // held: the reader has a batch in hand
	require.NoError(t, err)
	require.NoError(t, c.Close())
	assert.Equal(t, 0, src.writeCount())
	assert.Equal(t, [][]byte{[]byte("out")}, raw.written(), "writes reach the socket, not fasthttp's wrapper")
	assert.True(t, raw.isClosed(), "the socket is closed whatever fasthttp's wrapper does")
}

func TestCoalescingConnReadsThroughSourceWithoutReadDeadline(t *testing.T) {
	src, raw := newScriptedConn(), newScriptedConn()
	src.refuseDeadlines()
	src.reads <- []byte("early frames")
	c := newCoalescingConn()
	c.maxDelay = time.Hour

	attached := make(chan struct{})
	go func() {
		c.attach(&hijackedConn{scriptedConn: src, raw: raw})
		close(attached)
	}()
	select {
	case <-attached:
	case <-time.After(time.Second):
		t.Fatal("attach blocked draining a conn that refuses read deadlines")
	}

	buf := make([]byte, 64)
	n, err := c.Read(buf)
	require.NoError(t, err)
	assert.Equal(t, "early frames", string(buf[:n]))

	src.reads <- []byte("later")
	n, err = c.Read(buf)
	require.NoError(t, err)
	assert.Equal(t, "later", string(buf[:n]), "reads stay on fasthttp's conn")
	assert.Empty(t, raw.entered)

	_, err = c.Write([]byte("out"))
	require.NoError(t, err)
	require.NoError(t, c.Close())
	assert.Equal(t, [][]byte{[]byte("out")}, raw.written(), "writes still reach the socket")
}

// replyingConn answers each read with a write, as a TLS conn does when the peer
// asks it to update its key.
type replyingConn struct{ net.Conn }

func (r replyingConn) Read([]byte) (int, error) {
	if _, err := r.Write([]byte("reply")); err != nil {
		return 0, err
	}
	return 0, errScriptedTimeout
}

func (r replyingConn) UnsafeConn() net.Conn { return r.Conn }

func TestCoalescingConnAttachBoundsWritesItsReadsCause(t *testing.T) {
	server, peer := net.Pipe() // unbuffered, so a write waits for the peer
	defer server.Close()
	defer peer.Close()

	c := newCoalescingConn()
	attached := make(chan struct{})
	go func() {
		c.attach(replyingConn{server})
		close(attached)
	}()
	select {
	case <-attached:
	case <-time.After(5 * time.Second):
		t.Fatal("attach waits for a peer that is not reading")
	}

	go func() { _, _ = io.Copy(peer, peer) }()
	_, err := c.Write([]byte("x"))
	require.NoError(t, err, "attach left its write deadline behind")
	_, err = c.Read(make([]byte, 1))
	require.NoError(t, err, "attach left its read deadline behind")
}

func TestCoalescingConnWriteErrorIsSticky(t *testing.T) {
	c, src := attachedConn(t)
	src.failWrites(errors.New("boom"))

	_, err := c.Write([]byte("x"))
	require.EqualError(t, err, "boom")
	src.failWrites(nil)
	_, err = c.Write([]byte("y"))
	require.EqualError(t, err, "boom")
}

func TestFrameReaderCopyIsExactAndTrimmed(t *testing.T) {
	fr := &frameReader{}
	msg, err := fr.readAll(bytes.NewReader(bytes.Repeat([]byte{'x'}, frameBufferRetained)), 0)
	require.NoError(t, err)
	assert.Len(t, msg, frameBufferRetained)
	assert.Equal(t, len(msg), cap(msg))
	fr.trim()
	assert.Equal(t, frameBufferRetained, cap(fr.buf), "a buffer within the cap is kept")

	// Past the cap the buffer is handed over instead of copied, having grown
	// by at most a quarter.
	msg, err = fr.readAll(bytes.NewReader(bytes.Repeat([]byte{'x'}, frameBufferRetained+1)), 0)
	require.NoError(t, err)
	assert.Len(t, msg, frameBufferRetained+1)
	assert.LessOrEqual(t, cap(msg), frameBufferRetained+frameBufferRetained/4)
	assert.Nil(t, fr.buf, "a buffer past the cap is not kept")
}

func TestFrameReaderLimit(t *testing.T) {
	fr := &frameReader{}
	// A message that fills the limit exactly is read, one byte more is not,
	// whether the overflow lands in the pooled buffer or past it.
	for _, limit := range []int64{frameBufferInitial, frameBufferRetained + 1, frameBufferRetained * 2} {
		msg, err := fr.readAll(bytes.NewReader(make([]byte, limit)), limit)
		require.NoError(t, err)
		assert.Len(t, msg, int(limit))
		fr.trim()

		msg, err = fr.readAll(bytes.NewReader(make([]byte, limit+1)), limit)
		require.ErrorIs(t, err, ErrReadLimit)
		assert.Nil(t, msg)
		fr.trim()
	}
}

// clientFrame builds one masked client frame (payload up to 125 bytes).
func clientFrame(op int, payload []byte) []byte {
	key := [4]byte{1, 2, 3, 4}
	f := []byte{0x80 | byte(op), 0x80 | byte(len(payload))}
	f = append(f, key[:]...)
	for i, b := range payload {
		f = append(f, b^key[i&3])
	}
	return f
}

func echoHandler(c *Conn) {
	defer c.Close()
	for {
		mt, p, err := c.ReadMessage()
		if err != nil {
			return
		}
		if err := c.WriteMessage(mt, p); err != nil {
			return
		}
	}
}

func handshakeRequestHeaders() [][2]string {
	return [][2]string{
		{fiber.HeaderConnection, "Upgrade"},
		{fiber.HeaderUpgrade, "websocket"},
		{fiber.HeaderSecWebSocketVersion, "13"},
		{fiber.HeaderSecWebSocketKey, "dGhlIHNhbXBsZSBub25jZQ=="},
	}
}

// dialRaw sends the handshake for /ws and what follows it in one write, and
// returns the response with the reader that holds whatever came after it.
func dialRaw(t *testing.T, addr string, behind ...byte) (*http.Response, *bufio.Reader) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	req := []byte("GET /ws HTTP/1.1\r\nHost: localhost\r\n")
	for _, h := range handshakeRequestHeaders() {
		req = fmt.Appendf(req, "%s: %s\r\n", h[0], h[1])
	}
	_, err = conn.Write(slices.Concat(req, []byte("\r\n"), behind))
	require.NoError(t, err)
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	require.NoError(t, err)
	return resp, br
}

func TestPipelinedEcho(t *testing.T) {
	app := setupTestApp(Config{HandshakeTimeout: time.Second}, echoHandler)
	defer app.Shutdown()

	conn, _, err := websocket.DefaultDialer.Dial("ws://localhost:3000/ws/message", nil)
	require.NoError(t, err)
	defer conn.Close()

	// Sixteen frames in one write, as a pipelining peer sends them.
	const frames = 16
	var burst []byte
	for i := range frames {
		burst = append(burst, clientFrame(websocket.TextMessage, fmt.Appendf(nil, "frame-%02d", i))...)
	}
	_, err = conn.NetConn().Write(burst)
	require.NoError(t, err)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	for i := range frames {
		mt, p, err := conn.ReadMessage()
		require.NoError(t, err)
		assert.Equal(t, websocket.TextMessage, mt)
		assert.Equal(t, fmt.Sprintf("frame-%02d", i), string(p))
	}
}

func TestHandshakeRejectionStatuses(t *testing.T) {
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Set("X-Request-ID", "req-1")
		return c.Next()
	})
	// All, so a POST reaches the middleware's 405 rather than the router's.
	app.All("/ws", New(func(*Conn) {}, Config{Origins: []string{"http://allowed"}}))

	full := handshakeRequestHeaders()
	with := func(extra ...[2]string) [][2]string { return append(slices.Clone(full), extra...) }
	cases := []struct {
		name    string
		method  string
		headers [][2]string
		status  int
	}{
		{"no upgrade signal", fiber.MethodGet, nil, fiber.StatusUpgradeRequired},
		{"connection without upgrade", fiber.MethodGet, [][2]string{{fiber.HeaderConnection, "Upgrade"}}, fiber.StatusBadRequest},
		{"upgrade without connection", fiber.MethodGet, [][2]string{{fiber.HeaderUpgrade, "websocket"}}, fiber.StatusBadRequest},
		{"wrong protocol", fiber.MethodGet, [][2]string{{fiber.HeaderConnection, "Upgrade"}, {fiber.HeaderUpgrade, "h2c"}}, fiber.StatusBadRequest},
		{"unsupported version", fiber.MethodGet, with([2]string{fiber.HeaderSecWebSocketVersion, "12"}), fiber.StatusBadRequest},
		{"malformed key", fiber.MethodGet, with([2]string{fiber.HeaderOrigin, "http://allowed"}, [2]string{fiber.HeaderSecWebSocketKey, "not-base64"}), fiber.StatusBadRequest},
		{"forbidden origin", fiber.MethodGet, with([2]string{fiber.HeaderOrigin, "http://evil"}), fiber.StatusForbidden},
		{"not a GET", fiber.MethodPost, full, fiber.StatusMethodNotAllowed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "/ws", nil)
			for _, h := range tc.headers {
				req.Header.Set(h[0], h[1])
			}
			resp, err := app.Test(req)
			require.NoError(t, err)
			defer resp.Body.Close()

			assert.Equal(t, tc.status, resp.StatusCode)
			assert.Equal(t, "req-1", resp.Header.Get("X-Request-ID"))
			if tc.status != fiber.StatusUpgradeRequired {
				assert.Equal(t, supportedVersion, resp.Header.Get(fiber.HeaderSecWebSocketVersion))
			}
		})
	}
}

func TestUpgradeThroughAppTest(t *testing.T) {
	app := fiber.New()
	app.Get("/ws", New(func(*Conn) {}))

	req := httptest.NewRequest(fiber.MethodGet, "/ws", nil)
	for _, h := range handshakeRequestHeaders() {
		req.Header.Set(h[0], h[1])
	}
	resp, err := app.Test(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, fiber.StatusSwitchingProtocols, resp.StatusCode)
	assert.Equal(t, "websocket", resp.Header.Get(fiber.HeaderUpgrade))
	assert.Equal(t, "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=", resp.Header.Get(fiber.HeaderSecWebSocketAccept))
}

func TestUpgradeResponseIsVisibleAfterNext(t *testing.T) {
	type seen struct {
		status  int
		upgrade string
	}
	observed := make(chan seen, 1)
	app := fiber.New(fiber.Config{ServerHeader: "Fiber"})
	app.Use(func(c fiber.Ctx) error {
		err := c.Next()
		// What logger, metrics and session middleware see and do after Next.
		observed <- seen{c.Response().StatusCode(), string(c.Response().Header.Peek(fiber.HeaderUpgrade))}
		c.Set("X-After", "1")
		c.Cookie(&fiber.Cookie{Name: "session", Value: "s1"})
		return err
	})
	app.Get("/ws", New(func(*Conn) {}))
	addr := listenTestApp(t, app)

	conn, resp, err := websocket.DefaultDialer.Dial("ws://"+addr+"/ws", nil)
	require.NoError(t, err)
	defer conn.Close()

	assert.Equal(t, seen{fiber.StatusSwitchingProtocols, "websocket"}, <-observed)
	assert.Equal(t, fiber.StatusSwitchingProtocols, resp.StatusCode)
	assert.Equal(t, "1", resp.Header.Get("X-After"))
	assert.Contains(t, resp.Header.Get(fiber.HeaderSetCookie), "session=s1")
	assert.Equal(t, "Fiber", resp.Header.Get(fiber.HeaderServer))
	assert.NotEmpty(t, resp.Header.Get(fiber.HeaderDate))
}

func TestHandlerDoesNotRunWhenMiddlewareReplacesThe101(t *testing.T) {
	for name, tc := range map[string]struct {
		after  fiber.Handler
		status int
	}{
		"returned error": {func(fiber.Ctx) error { return fiber.ErrUnauthorized }, fiber.StatusUnauthorized},
		"set status":     {func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusForbidden) }, fiber.StatusForbidden},
		"response reset": {func(c fiber.Ctx) error { c.Response().Reset(); return nil }, fiber.StatusOK},
	} {
		t.Run(name, func(t *testing.T) {
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				if err := c.Next(); err != nil {
					return err
				}
				return tc.after(c)
			})
			app.Get("/ws", New(func(c *Conn) {
				defer c.Close()
				_ = c.WriteMessage(TextMessage, []byte("welcome"))
			}))

			resp, br := dialRaw(t, listenTestApp(t, app))
			assert.Equal(t, tc.status, resp.StatusCode)
			_, err := io.Copy(io.Discard, resp.Body)
			require.NoError(t, err)
			rest, err := io.ReadAll(br) // to the end of the connection
			require.NoError(t, err)
			assert.Empty(t, rest, "the handler wrote to a client that was refused")
		})
	}
}

// Frames can be in memory already when Close is called: behind the handshake,
// or in the buffer the library reads ahead into.
func TestReadsFailAfterClose(t *testing.T) {
	text := clientFrame(TextMessage, []byte("text"))
	ping, pong := clientFrame(PingMessage, nil), clientFrame(PongMessage, nil)
	first, last := []byte{0x01, 0x80, 0, 0, 0, 0}, clientFrame(0, []byte("last")) // one message in two frames

	onPong := func(c *Conn) { c.SetPongHandler(func(string) error { return c.Close() }) }
	reads := map[string]func(c *Conn) ([]byte, error){
		"ReadMessage": func(c *Conn) ([]byte, error) {
			_, p, err := c.ReadMessage()
			return p, err
		},
		"NextReader": func(c *Conn) ([]byte, error) {
			_, r, err := c.NextReader()
			if err != nil {
				return nil, err
			}
			return io.ReadAll(r)
		},
		"JoinMessages": func(c *Conn) ([]byte, error) { return io.ReadAll(JoinMessages(c.Conn, "")) },
	}
	for _, tc := range []struct {
		name   string
		frames []byte
		close  func(c *Conn)
	}{
		{"behind the handshake", text, func(c *Conn) { _ = c.Close() }},
		{"read ahead", slices.Concat(text, text), func(c *Conn) {
			_, _, _ = c.ReadMessage()
			_ = c.Close()
		}},
		{"message behind a handler's Close", slices.Concat(pong, text), onPong},
		{"ping behind a handler's Close", slices.Concat(pong, ping), onPong},
		{"between two fragments", slices.Concat(first, pong, last), onPong},
	} {
		for name, read := range reads {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				readErr := make(chan error, 1)
				app := fiber.New()
				app.Get("/ws", New(func(c *Conn) {
					pinged := errors.New("the ping handler ran")
					c.SetPingHandler(func(string) error { return pinged })
					tc.close(c)
					p, err := read(c)
					assert.Empty(t, p)
					readErr <- err
				}))
				dialRaw(t, listenTestApp(t, app), tc.frames...)
				require.ErrorIs(t, <-readErr, net.ErrClosed)
			})
		}
	}
}

// A close handler that calls Close leaves the peer's reason to the reader.
func TestCloseInCloseHandlerKeepsTheCloseError(t *testing.T) {
	readErr := make(chan error, 1)
	app := fiber.New()
	app.Get("/ws", New(func(c *Conn) {
		c.SetCloseHandler(func(int, string) error { return c.Close() })
		_, _, err := c.ReadMessage()
		readErr <- err
	}))
	dialRaw(t, listenTestApp(t, app), clientFrame(CloseMessage, FormatCloseMessage(CloseGoingAway, ""))...)
	err := <-readErr
	require.True(t, IsCloseError(err, CloseGoingAway), "%v", err)
}

func TestRepeatedReadAfterReadLimitPanics(t *testing.T) {
	recovered := make(chan any, 1)
	app := fiber.New()
	app.Get("/ws", New(func(c *Conn) {
		var v any
		for range 2000 {
			_ = c.ReadJSON(&v) // a loop that takes any error for malformed JSON
		}
	}, Config{RecoverHandler: func(*Conn) { recovered <- recover() }}))

	// A text frame that is to be continued, then a frame with an impossible length.
	dialRaw(t, listenTestApp(t, app), 0x01, 0x81, 0, 0, 0, 0, '{', 0x80, 0xff, 0x80, 0, 0, 0, 0, 0, 0, 0)
	require.Equal(t, "repeated read on failed websocket connection", <-recovered)
}

type closerFunc func()

func (f closerFunc) Close() error { f(); return nil }

// The connection belongs to whoever holds it, on the app's own server as well
// as on one that serves app.Handler(), like the front app in Fiber's FAQ.
func TestHandedOffConnOutlivesTheHandler(t *testing.T) {
	for _, throughHandler := range []bool{false, true} {
		t.Run(fmt.Sprintf("app.Handler()=%v", throughHandler), func(t *testing.T) {
			handedOff, ended := make(chan *Conn, 1), make(chan struct{})
			app := fiber.New()
			app.Get("/ws", func(c fiber.Ctx) error {
				c.Locals("closer", closerFunc(func() { close(ended) }))
				return c.Next()
			}, New(func(c *Conn) { handedOff <- c }))
			served := app
			if throughHandler {
				served = fiber.New()
				served.Use(func(c fiber.Ctx) error { app.Handler()(c.RequestCtx()); return nil })
			}
			conn, _, err := websocket.DefaultDialer.Dial("ws://"+listenTestApp(t, served)+"/ws", nil)
			require.NoError(t, err)
			defer conn.Close()
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))

			c := <-handedOff
			<-ended // the handler has returned and its request is over
			require.NoError(t, c.WriteMessage(TextMessage, []byte("late")))
			_, msg, err := conn.ReadMessage()
			require.NoError(t, err)
			assert.Equal(t, "late", string(msg))

			readErr := make(chan error, 1)
			go func() {
				_, _, err := c.ReadMessage()
				readErr <- err
			}()
			require.NoError(t, c.Close())
			require.ErrorIs(t, <-readErr, net.ErrClosed)
			_, err = conn.NetConn().Read(make([]byte, 1))
			require.ErrorIs(t, err, io.EOF)
		})
	}
}

// Nobody has to call Close once a read has failed and the handler has returned.
// A read deadline is no such failure: what the handler left can still write.
func TestConnIsClosedAfterAFailedRead(t *testing.T) {
	defer debug.SetGCPercent(debug.SetGCPercent(-1)) // the collector would close it as well

	echo := func(c *Conn) {
		for {
			mt, p, err := c.ReadMessage()
			if err != nil {
				return
			}
			_ = c.WriteMessage(mt, p)
		}
	}
	closing := clientFrame(CloseMessage, FormatCloseMessage(CloseNormalClosure, ""))
	message := slices.Concat(clientFrame(TextMessage, []byte("hi")), closing)
	unfinished := slices.Concat([]byte{0x01, 0x80, 0, 0, 0, 0}, closing)
	for name, tc := range map[string]struct {
		handler func(c *Conn, returned <-chan struct{})
		frames  []byte
		want    string
	}{
		"handler reads": {func(c *Conn, _ <-chan struct{}) { echo(c) }, message, "\x81\x02hi\x88\x02\x03\xe8"},
		"goroutine reads on": {func(c *Conn, returned <-chan struct{}) {
			go func() {
				<-returned
				echo(c)
			}()
		}, message, "\x81\x02hi\x88\x02\x03\xe8"},
		"within ReadMessage": {func(c *Conn, _ <-chan struct{}) { echo(c) }, unfinished, "\x88\x02\x03\xe8"},
		"within a message of NextReader": {func(c *Conn, _ <-chan struct{}) {
			_, r, _ := c.NextReader()
			_, _ = io.ReadAll(r)
		}, unfinished, "\x88\x02\x03\xe8"},
		"read deadline": {func(c *Conn, returned <-chan struct{}) {
			_ = c.SetReadDeadline(time.Now())
			echo(c)
			go func() {
				<-returned
				_ = c.WriteMessage(TextMessage, []byte("hi"))
				_ = c.Close()
			}()
		}, nil, "\x81\x02hi"},
	} {
		t.Run(name, func(t *testing.T) {
			returned := make(chan struct{})
			app := fiber.New()
			app.Get("/ws", func(c fiber.Ctx) error {
				c.Locals("closer", closerFunc(func() { close(returned) })) // at the end of the request
				return c.Next()
			}, New(func(c *Conn) { tc.handler(c, returned) }))
			_, br := dialRaw(t, listenTestApp(t, app), tc.frames...)
			rest, err := io.ReadAll(br)
			require.NoError(t, err, "the connection stays open")
			assert.Equal(t, tc.want, string(rest))
		})
	}
}

// A peer that is gone or done gets the end at once. One that this side refused
// may still be sending, and needs a moment to read why.
func TestCoalescingConnClosesAfterAFailure(t *testing.T) {
	const never = -1
	for err, after := range map[error]time.Duration{
		syscall.ECONNRESET:      0,
		&websocket.CloseError{}: 0,
		ErrReadLimit:            resetGrace,
		os.ErrDeadlineExceeded:  never,
	} {
		synctest.Test(t, func(t *testing.T) {
			c, src := attachedConn(t)
			src.failWrites(err)
			_, got := c.Write([]byte("x"))
			require.Equal(t, err, got)
			if after == never {
				require.Empty(t, c.failed)
				return
			}
			require.Len(t, c.failed, 1, "%v", err)
			start := time.Now()
			(<-c.failed)()
			assert.Equal(t, after, time.Since(start), "%v", err) // on the bubble's clock
			assert.True(t, src.isClosed())
		})
	}
}

func TestDroppedConnIsClosed(t *testing.T) {
	app := fiber.New()
	app.Get("/ws", New(func(*Conn) {}))
	conn, _, err := websocket.DefaultDialer.Dial("ws://"+listenTestApp(t, app)+"/ws", nil)
	require.NoError(t, err)
	defer conn.Close()

	closed := make(chan struct{})
	go func() {
		_, _, _ = conn.ReadMessage()
		close(closed)
	}()
	require.Eventually(t, func() bool {
		runtime.GC()
		select {
		case <-closed:
			return true
		default:
			return false
		}
	}, 5*time.Second, 10*time.Millisecond, "a connection nobody holds stays open")
}

// collectingConn has the garbage collector run while it is being closed.
type collectingConn struct{ net.Conn }

func (c collectingConn) Close() error {
	for range 5 {
		runtime.GC()
		time.Sleep(time.Millisecond) // for the cleanups, which run on their own
	}
	return c.Conn.Close()
}

func TestConnDroppedWhileItClosesIsClosedOnce(t *testing.T) {
	server, client := net.Pipe()
	defer client.Close()
	cc := newCoalescingConn()
	cc.attach(collectingConn{server})
	done := cc.done
	runtime.AddCleanup(cc, closeDropped, done)
	require.NoError(t, cc.Close()) // the last use of cc
	<-done
}

func TestUpgradeLeavesOtherHijacksToFasthttp(t *testing.T) {
	app := fiber.New()
	app.Get("/ws", New(echoHandler))
	app.Get("/raw", func(c fiber.Ctx) error {
		c.Hijack(func(conn net.Conn) { _, _ = conn.Write([]byte("bye")) })
		return c.SendStatus(fiber.StatusSwitchingProtocols)
	})
	addr := listenTestApp(t, app)
	ws, _, err := websocket.DefaultDialer.Dial("ws://"+addr+"/ws", nil)
	require.NoError(t, err)
	defer ws.Close()

	raw, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer raw.Close()
	_, err = raw.Write([]byte("GET /raw HTTP/1.1\r\nHost: localhost\r\n\r\n"))
	require.NoError(t, err)
	require.NoError(t, raw.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = io.ReadAll(raw)
	require.NoError(t, err, "a hijacked connection of the application stays open after its handler")
}

// Closing a TLS connection writes an alert, which a peer that stopped reading
// holds up as well.
func TestCloseOnTLSDoesNotWaitForThePeer(t *testing.T) {
	cert := httptest.NewTLSServer(nil)
	defer cert.Close()
	server, peer := net.Pipe() // unbuffered, so a write waits for the peer
	defer peer.Close()
	go func() { _ = tls.Client(peer, &tls.Config{InsecureSkipVerify: true}).Handshake() }()
	conn := tls.Server(server, &tls.Config{Certificates: cert.TLS.Certificates, SessionTicketsDisabled: true})
	require.NoError(t, conn.Handshake())

	c := newCoalescingConn()
	c.attach(conn)
	start := time.Now()
	_ = c.Close()
	require.Less(t, time.Since(start), 2*time.Second)
}

func TestConnNetConnExposesSocket(t *testing.T) {
	socket := make(chan net.Conn, 1)
	app := setupTestApp(Config{}, func(c *Conn) {
		u, ok := c.NetConn().(interface{ UnsafeConn() net.Conn })
		if !ok {
			socket <- nil
			return
		}
		socket <- u.UnsafeConn()
	})
	defer app.Shutdown()

	conn, _, err := websocket.DefaultDialer.Dial("ws://localhost:3000/ws/message", nil)
	require.NoError(t, err)
	defer conn.Close()
	_, isTCP := (<-socket).(*net.TCPConn)
	assert.True(t, isTCP)
}

func TestConnReadMessageReturnsOwnedCopy(t *testing.T) {
	app := setupTestApp(Config{}, echoHandler)
	defer app.Shutdown()

	conn, _, err := websocket.DefaultDialer.Dial("ws://localhost:3000/ws/message", nil)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))

	// Sizes around the pooled buffer's growth points, including an exact fill
	// and one past what the pool retains. Every result must survive the reads
	// that follow it.
	var results [][]byte
	sizes := []int{0, 5, frameBufferInitial, frameBufferInitial + 1, 100 << 10, frameBufferRetained, 7}
	for _, size := range sizes {
		payload := bytes.Repeat([]byte{byte(size)}, size)
		require.NoError(t, conn.WriteMessage(websocket.BinaryMessage, payload))
		mt, p, err := conn.ReadMessage()
		require.NoError(t, err)
		assert.Equal(t, websocket.BinaryMessage, mt)
		assert.Equal(t, payload, p)
		results = append(results, p)
	}
	for i, size := range sizes {
		assert.Equal(t, bytes.Repeat([]byte{byte(size)}, size), results[i], "message %d was overwritten", i)
	}
}

func TestSubprotocolServerPreference(t *testing.T) {
	app := setupTestApp(Config{Subprotocols: []string{"chat", "json"}}, func(c *Conn) {
		_ = c.WriteMessage(websocket.TextMessage, []byte(c.Subprotocol()))
	})
	defer app.Shutdown()

	dialer := websocket.Dialer{Subprotocols: []string{"json", "chat"}}
	conn, resp, err := dialer.Dial("ws://localhost:3000/ws/message", nil)
	require.NoError(t, err)
	defer conn.Close()
	assert.Equal(t, "chat", resp.Header.Get(fiber.HeaderSecWebSocketProtocol))

	_, p, err := conn.ReadMessage()
	require.NoError(t, err)
	assert.Equal(t, "chat", string(p))
}

func TestHandshakeTimeoutBoundsUpgradeResponse(t *testing.T) {
	app := fiber.New()
	app.Get("/ws", New(func(*Conn) {}, Config{HandshakeTimeout: time.Nanosecond}))
	addr := listenTestApp(t, app)

	// The deadline has passed by the time fasthttp writes the 101, so the
	// connection is closed unanswered.
	conn, resp, err := websocket.DefaultDialer.Dial("ws://"+addr+"/ws", nil)
	require.Error(t, err)
	assert.Nil(t, conn)
	assert.Nil(t, resp)
}

// listenTestApp serves app on a free port until the test ends and returns the
// address to dial.
func listenTestApp(t *testing.T, app *fiber.App) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	served := make(chan error, 1)
	go func() {
		served <- app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true})
	}()
	t.Cleanup(func() {
		assert.NoError(t, app.Shutdown())
		assert.NoError(t, <-served)
	})
	return ln.Addr().String()
}

// The library reads through a bufio reader sized by ReadBufferSize. When
// fasthttp has buffered a burst past the handshake, the stash is drained in
// those buffer-sized reads; the batch must stay set until the reader has
// consumed the fill.
func TestCoalescingConnStashDrainedInBufferReadsStillCoalesces(t *testing.T) {
	src, raw := newScriptedConn(), newScriptedConn()
	stash := bytes.Repeat([]byte("x"), 1536) // one full 1024-byte read, then a partial one
	src.reads <- stash
	c := newCoalescingConn()
	c.maxDelay = time.Hour
	c.attach(&hijackedConn{scriptedConn: src, raw: raw})

	buf := make([]byte, 1024)
	n, err := c.Read(buf)
	require.NoError(t, err)
	assert.Equal(t, 1024, n)

	_, err = c.Write([]byte("r1"))
	require.NoError(t, err)
	assert.Empty(t, raw.written(), "a reply queued between stash reads is held")

	n, err = c.Read(buf)
	require.NoError(t, err)
	assert.Equal(t, 512, n)
	assert.Empty(t, raw.written(), "draining the rest of the stash must not flush early")

	_, err = c.Write([]byte("r2"))
	require.NoError(t, err)
	assert.Empty(t, raw.written(), "both replies are held for the pipelined burst")
	// The reader coming back for more flushes what was held.
	raw.reads <- []byte("next")
	n, err = c.Read(buf)
	require.NoError(t, err)
	assert.Equal(t, "next", string(buf[:n]))
	assert.Equal(t, [][]byte{[]byte("r1r2")}, raw.written())
}
