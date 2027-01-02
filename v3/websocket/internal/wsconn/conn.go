// Package wsconn gives a github.com/valyala/fasthttp/websocket connection the
// methods of the gorilla-style connection the middleware embedded before.
package wsconn

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
	"weak"

	"github.com/valyala/fasthttp/websocket"
)

// The message types of RFC 6455, section 11.8.
const (
	TextMessage   = 1
	BinaryMessage = 2
	CloseMessage  = 8
	PingMessage   = 9
	PongMessage   = 10
)

const (
	maxControlPayload = 125

	// handlerWriteWait bounds the frames the default handlers send, as gorilla's writeWait.
	handlerWriteWait = time.Second
	// closeGrace is how long Close waits for the peer to answer a Close frame.
	closeGrace = 100 * time.Millisecond
	// maxFailedReads is after how many reads of a failed connection the next panics, as gorilla's does.
	maxFailedReads = 1000

	minCompressionLevel = -2
	maxCompressionLevel = 9
)

var (
	// ErrBadHandshake is kept for the API; the server never returns it.
	ErrBadHandshake = errors.New("websocket: bad handshake")
	// ErrCloseSent is returned by a write after a Close frame was sent or received.
	ErrCloseSent = errors.New("websocket: close sent")
	// ErrReadLimit is returned once a message exceeds the read limit.
	ErrReadLimit = errors.New("websocket: read limit exceeded")

	errBadMessageType      = errors.New("websocket: bad message type")
	errBadCompression      = errors.New("websocket: invalid compression level")
	errInvalidControlFrame = errors.New("websocket: invalid control frame")
	errBadCloseCode        = errors.New("websocket: close code may not be sent")
	errWriteClosed         = errors.New("websocket: write closed")
)

// Conn is a WebSocket connection with gorilla's method set. Deadlines and the
// ping, pong and close handlers are emulated on top of the context-based API.
type Conn struct {
	ws *websocket.Conn
	nc net.Conn

	readDeadline  deadline
	writeDeadline deadline

	pingHandler  controlHandler
	pongHandler  controlHandler
	closeHandler atomic.Pointer[func(int, string) error]
	inClose      atomic.Bool // a close handler is running, so the package has answered the peer
	pinging      atomic.Bool
	closeSent    atomic.Bool
	closeCalled  atomic.Bool
	closed       chan struct{} // closed once the close handshake WriteControl began has ended

	// Read goroutine state.
	readLimit int64
	readErr   error
	failed    int // reads since readErr was set
	mr        *msgReader

	mw *msgWriter // write goroutine state: the NextWriter not yet closed
}

// New returns a Conn for the socket nc, to be attached once the handshake is done.
func New(nc net.Conn) *Conn {
	c := &Conn{nc: nc, closed: make(chan struct{})}
	c.readDeadline.init()
	c.writeDeadline.init()
	return c
}

// The helpers below are functions, not methods, so that they are not promoted
// to the middleware's Conn.

// Options returns opts with the callbacks c's handlers need. They do not keep c
// reachable, see Detach.
func Options(c *Conn, opts websocket.AcceptOptions) *websocket.AcceptOptions {
	w := weak.Make(c)
	opts.OnPingReceived = func(ctx context.Context, p []byte) {
		if c := w.Value(); c != nil {
			c.onControl(ctx, &c.pingHandler, p)
		}
	}
	opts.OnPongReceived = func(ctx context.Context, p []byte) {
		if c := w.Value(); c != nil {
			c.onControl(ctx, &c.pongHandler, p)
		}
	}
	return &opts
}

// Attach binds the accepted connection to c.
func Attach(c *Conn, ws *websocket.Conn) {
	c.ws = ws
	nc := c.nc
	hangUp := func() { _ = closeNow(ws, nc) } // without c, see Detach
	c.readDeadline.hangUp, c.writeDeadline.hangUp = hangUp, hangUp
}

// Detach closes the connection once nothing refers to c any more, as the
// finalizer of its socket would. The caller drops c and then calls wait, which
// returns when the connection is done and its deadline timers are stopped.
func Detach(c *Conn) (wait func()) {
	ws, w := c.ws, weak.Make(c)
	runtime.AddCleanup(c, func(ws *websocket.Conn) { _ = ws.CloseNow() }, ws)
	return func() {
		<-ws.Context().Done()
		if c := w.Value(); c != nil {
			c.readDeadline.stop()
			c.writeDeadline.stop()
		}
	}
}

// Closed reports whether Close was called, which the event package asks.
func Closed(c *Conn) bool { return c.closeCalled.Load() }

// EndedBy returns the Close frame that ended the connection, the peer's or the
// library's after a violation by the peer, if a write failed with err for that.
// It is for the event package: err itself only says that the connection has ended.
func EndedBy(c *Conn, err error) error {
	if errors.Is(err, ErrCloseSent) || errors.Is(err, net.ErrClosed) {
		select {
		case <-c.ws.Context().Done(): // at once after the frame, unless it was one of WriteControl's
			if cause := context.Cause(c.ws.Context()); closedByFrame(cause) {
				return cause
			}
		case <-time.After(closeGrace):
		}
	}
	return err
}

// controlHandler is a ping or pong handler; it may be set while a read runs.
type controlHandler struct {
	f atomic.Pointer[func(string) error]
}

func (h *controlHandler) set(f func(string) error) {
	if f == nil {
		h.f.Store(nil)
		return
	}
	h.f.Store(&f)
}

func (h *controlHandler) get() func(string) error {
	if f := h.f.Load(); f != nil {
		return *f
	}
	return func(string) error { return nil }
}

// onControl runs h only for a read of the caller's, not for one of the Close
// that WriteControl started: a panic there would end the process.
func (c *Conn) onControl(ctx context.Context, h *controlHandler, p []byte) {
	if f := h.f.Load(); f != nil && ctx == c.readDeadline.ctx {
		if err := (*f)(string(p)); err != nil {
			c.readDeadline.cancel(err)
		}
	}
}

// SetPingHandler sets the handler for pings. The package always answers a
// ping itself, so a handler cannot withhold the Pong.
func (c *Conn) SetPingHandler(h func(appData string) error) { c.pingHandler.set(h) }

// PingHandler returns the handler for pings.
func (c *Conn) PingHandler() func(appData string) error { return c.pingHandler.get() }

// SetPongHandler sets the handler for pongs.
func (c *Conn) SetPongHandler(h func(appData string) error) { c.pongHandler.set(h) }

// PongHandler returns the handler for pongs.
func (c *Conn) PongHandler() func(appData string) error { return c.pongHandler.get() }

// SetCloseHandler sets the handler for the peer's Close frame, and for the one
// the library sends after a protocol error by the peer. The package answers the
// Close frame itself, so the handler cannot change the reply and WriteControl
// of a Close frame inside it is a no-op; an error it returns is what the read
// returns.
func (c *Conn) SetCloseHandler(h func(code int, text string) error) {
	if h == nil {
		c.closeHandler.Store(nil)
		return
	}
	c.closeHandler.Store(&h)
}

// CloseHandler returns the handler for the peer's Close frame.
func (c *Conn) CloseHandler() func(code int, text string) error {
	if h := c.closeHandler.Load(); h != nil {
		return *h
	}
	return func(code int, _ string) error {
		_ = c.WriteControl(CloseMessage, FormatCloseMessage(code, ""), time.Now().Add(handlerWriteWait))
		return nil
	}
}

// SetReadDeadline sets the deadline for reads, including one in progress. A
// read that times out fails the connection, as in gorilla.
func (c *Conn) SetReadDeadline(t time.Time) error {
	c.readDeadline.set(t)
	return nil
}

// SetWriteDeadline sets the deadline for writes, including one in progress.
func (c *Conn) SetWriteDeadline(t time.Time) error {
	c.writeDeadline.set(t)
	return nil
}

// SetReadLimit sets the largest message NextReader and ReadMessage accept,
// counted after decompression. A larger one is answered with a 1009 Close
// frame and fails with ErrReadLimit.
func (c *Conn) SetReadLimit(limit int64) { c.readLimit = limit }

// NextReader returns the next data message. The reader stays valid until the
// next call to NextReader or ReadMessage.
func (c *Conn) NextReader() (messageType int, r io.Reader, err error) {
	if err := c.beginRead(); err != nil {
		return -1, nil, err
	}
	typ, msg, err := c.ws.Reader(c.readDeadline.ctx)
	if err := c.endRead(err); err != nil {
		return -1, nil, err
	}
	c.mr = &msgReader{c: c, r: msg}
	return int(typ), c.mr, nil
}

func (c *Conn) beginRead() error {
	if c.mr != nil && c.readLimit > 0 && c.readErr == nil {
		// The library would skip the rest of the message without counting it.
		_, _ = io.Copy(io.Discard, c.mr)
	}
	if c.readErr != nil {
		if c.failed++; c.failed > maxFailedReads {
			panic("websocket: repeated read on a failed connection")
		}
		return c.readErr
	}
	if err := c.readDeadline.begin(); err != nil {
		return c.failRead(err)
	}
	return nil
}

// endRead ends a read begun by beginRead and retires the last NextReader.
func (c *Conn) endRead(err error) error {
	c.readDeadline.end()
	if err != nil {
		return c.failRead(c.readError(err))
	}
	if c.mr != nil {
		c.mr.stale = true
		c.mr = nil
	}
	return nil
}

// readError maps an error back to the cause of a cancellation and calls the
// close handler for the peer's Close frame.
func (c *Conn) readError(err error) error {
	if mapped := causeOf(err, &c.readDeadline, &c.writeDeadline); mapped != err {
		return mapped
	}
	if ce, ok := errors.AsType[websocket.CloseError](err); ok && ce.Code != websocket.StatusAbnormalClosure {
		if h := c.closeHandler.Load(); h != nil {
			c.inClose.Store(true)
			herr := (*h)(int(ce.Code), ce.Reason)
			c.inClose.Store(false)
			if herr != nil {
				return herr
			}
		}
	}
	return err
}

// failRead makes err the result of every later read, as gorilla does.
func (c *Conn) failRead(err error) error {
	c.readErr = err
	return err
}

type msgReader struct {
	c     *Conn
	r     io.Reader
	n     int64
	stale bool // a later NextReader replaced it
}

func (r *msgReader) Read(p []byte) (int, error) {
	c := r.c
	if r.stale {
		return 0, io.EOF
	}
	if c.readErr != nil {
		return 0, c.readErr
	}
	if err := c.readDeadline.begin(); err != nil {
		return 0, c.failRead(err)
	}
	n, err := r.r.Read(p)
	c.readDeadline.end()
	r.n += int64(n)
	if c.readLimit > 0 && r.n > c.readLimit {
		_ = c.WriteControl(CloseMessage, FormatCloseMessage(int(websocket.StatusMessageTooBig), ""), time.Now().Add(handlerWriteWait))
		return 0, c.failRead(ErrReadLimit)
	}
	if err != nil && err != io.EOF {
		return n, c.failRead(c.readError(err))
	}
	if err == io.EOF {
		r.stale, c.mr = true, nil
	}
	return n, err
}

// WriteMessage writes a message; a control type is sent as WriteControl does.
func (c *Conn) WriteMessage(messageType int, data []byte) error {
	if isControl(messageType) {
		return c.WriteControl(messageType, data, c.writeDeadline.time())
	}
	if !isData(messageType) {
		return errBadMessageType
	}
	if err := c.beginMessage(); err != nil {
		return err
	}
	return c.endWrite(c.ws.Write(c.writeDeadline.ctx, websocket.MessageType(messageType), data))
}

// NextWriter returns a writer for the next data message.
func (c *Conn) NextWriter(messageType int) (io.WriteCloser, error) {
	if !isData(messageType) {
		return nil, errBadMessageType
	}
	if err := c.beginMessage(); err != nil {
		return nil, err
	}
	w, err := c.ws.Writer(c.writeDeadline.ctx, websocket.MessageType(messageType))
	if err := c.endWrite(err); err != nil {
		return nil, err
	}
	c.mw = &msgWriter{c: c, w: w}
	return c.mw, nil
}

// beginMessage closes a NextWriter left open, as gorilla does, and begins a write.
func (c *Conn) beginMessage() error {
	if c.mw != nil {
		_ = c.mw.Close()
	}
	return c.beginWrite()
}

// beginWrite fails once a Close frame was sent, as gorilla's writes do, and
// fails the connection once the deadline has passed.
func (c *Conn) beginWrite() error {
	if c.closeSent.Load() {
		return ErrCloseSent
	}
	if err := c.writeDeadline.begin(); err != nil {
		return c.failWrite(err)
	}
	return nil
}

func (c *Conn) endWrite(err error) error {
	c.writeDeadline.end()
	return c.writeError(err)
}

// failWrite closes the connection after a write past its deadline, which
// leaves gorilla's connection unusable too, so no write can wait on it.
func (c *Conn) failWrite(err error) error {
	c.writeDeadline.cancel(err)
	_ = closeNow(c.ws, c.nc)
	return err
}

// WriteJSON writes v as a JSON text message.
func (c *Conn) WriteJSON(v any) error {
	w, err := c.NextWriter(TextMessage)
	if err != nil {
		return err
	}
	err1 := json.NewEncoder(w).Encode(v)
	err2 := w.Close()
	if err1 != nil {
		return err1
	}
	return err2
}

func (c *Conn) writeError(err error) error {
	if err == nil {
		return nil
	}
	if mapped := causeOf(err, &c.writeDeadline, &c.readDeadline); mapped != err {
		return mapped
	}
	// A write fails with the CloseError once a close handshake, ours or the
	// peer's that the library answered, has closed the connection.
	if closedByFrame(err) || errors.Is(err, net.ErrClosed) && c.closeSent.Load() {
		return ErrCloseSent
	}
	return err
}

// causeOf maps the error of a call a deadline or handler error cancelled, or
// of the connection the library then closed keeping only ctx.Err(), to the
// cancellation's cause; the direction of the call is checked first.
func causeOf(err error, first, second *deadline) error {
	if !errors.Is(err, context.Canceled) && !errors.Is(err, net.ErrClosed) {
		return err
	}
	for _, d := range [...]*deadline{first, second} {
		if cause := context.Cause(d.ctx); cause != nil && !errors.Is(cause, context.Canceled) {
			return cause
		}
	}
	return err
}

type msgWriter struct {
	c *Conn
	w io.WriteCloser
}

func (w *msgWriter) Write(p []byte) (int, error) {
	if err := w.begin(); err != nil {
		return 0, err
	}
	n, err := w.w.Write(p)
	return n, w.c.endWrite(err)
}

func (w *msgWriter) Close() error {
	err := w.begin()
	if w.c.mw == w {
		w.c.mw = nil
	}
	if err != nil {
		return err
	}
	return w.c.endWrite(w.w.Close())
}

// begin begins a write, unless w is closed: past the write deadline that would fail the connection.
func (w *msgWriter) begin() error {
	if w.c.mw != w {
		return errWriteClosed
	}
	return w.c.beginWrite()
}

// WriteControl sends a control message. It returns once a Close frame is out,
// after a message being written; the reply may then take until deadline, or 100 ms
// once Close is called. A Close code that may not be sent is refused. A Ping goes
// out on a goroutine of its own with the package's payload, and is skipped while
// another is in flight. A Pong is skipped, as the package has sent the one a ping
// asks for.
func (c *Conn) WriteControl(messageType int, data []byte, deadline time.Time) error {
	if messageType == CloseMessage && c.inClose.Load() {
		return nil
	}
	if err := context.Cause(c.ws.Context()); err != nil {
		return c.writeError(err)
	}
	if len(data) > maxControlPayload {
		return errInvalidControlFrame
	}
	if !deadline.IsZero() && !time.Now().Before(deadline) {
		return os.ErrDeadlineExceeded
	}
	switch messageType {
	case CloseMessage:
		code, reason := parseClose(data)
		if !validCloseCode(code) {
			return errBadCloseCode
		}
		if !c.closeSent.CompareAndSwap(false, true) {
			return ErrCloseSent
		}
		ctx, cancel := deadlineContext(deadline)
		ws, nc, closed := c.ws, c.nc, c.closed // not c, as with a Ping
		go func() {
			defer close(closed)
			defer cancel()
			// The library gives up on a frame behind a blocked write after five seconds.
			for errors.Is(ws.Close(ctx, code, reason), context.DeadlineExceeded) && ctx.Err() == nil {
			}
			_ = closeNow(ws, nc)
		}()
		return c.awaitCloseFrame(ctx)
	case PingMessage:
		if c.closeSent.Load() {
			return ErrCloseSent
		}
		if !c.pinging.CompareAndSwap(false, true) {
			return nil
		}
		// Without a deadline the Pong may never come: the goroutine must not keep c from Detach's cleanup.
		ws, w := c.ws, weak.Make(c)
		go func() {
			ctx, cancel := deadlineContext(deadline)
			defer cancel()
			_ = ws.Ping(ctx)
			if c := w.Value(); c != nil {
				c.pinging.Store(false)
			}
		}()
		return nil
	case PongMessage:
		return nil
	}
	return errBadMessageType
}

// awaitCloseFrame returns once the Close frame is out, or with the reason why it cannot go out any more.
func (c *Conn) awaitCloseFrame(ctx context.Context) error {
	for wait := time.Millisecond; !c.closeFrameOut(); wait = min(2*wait, closeGrace) {
		select {
		case <-time.After(wait):
		case <-c.closed:
			err := context.Cause(c.ws.Context())
			if closedByFrame(err) {
				return nil // answered already
			}
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return os.ErrDeadlineExceeded
			}
			return err
		}
	}
	return nil
}

// closeFrameOut reports whether the Close frame is out: the library then refuses any other frame with net.ErrClosed.
// The message or Ping that asks is never sent, as its context is done.
func (c *Conn) closeFrameOut() bool {
	ctx, cancel := context.WithTimeout(context.Background(), closeGrace/10)
	defer cancel()
	w, err := c.ws.Writer(ctx, websocket.MessageBinary)
	cancel()
	if err == nil {
		err = w.Close()
	} else { // a message is still being written, or a NextWriter was left open
		err = c.ws.Ping(ctx)
	}
	return errors.Is(err, net.ErrClosed) && c.ws.Context().Err() == nil
}

// Close closes the connection without sending a Close frame. After WriteControl
// of one it first gives the peer up to 100 ms to answer.
func (c *Conn) Close() error {
	c.closeCalled.Store(true)
	if c.closeSent.Load() {
		select {
		case <-c.closed:
		case <-time.After(closeGrace):
		}
	}
	return closeNow(c.ws, c.nc)
}

// closeNow closes the connection and its socket. The library leaves a socket of
// a type it does not know open until the hijack handler has returned.
func closeNow(ws *websocket.Conn, nc net.Conn) error {
	err := ws.CloseNow()
	_ = nc.Close()
	return err
}

// Subprotocol returns the negotiated subprotocol.
func (c *Conn) Subprotocol() string { return c.ws.Subprotocol() }

// LocalAddr returns the local network address.
func (c *Conn) LocalAddr() net.Addr { return c.nc.LocalAddr() }

// RemoteAddr returns the remote network address.
func (c *Conn) RemoteAddr() net.Addr { return c.nc.RemoteAddr() }

// NetConn returns the socket. Reading from or writing to it corrupts the connection, and it is
// closed once nothing refers to c any more, see Detach.
func (c *Conn) NetConn() net.Conn { return c.nc }

// UnderlyingConn returns the socket, as NetConn does.
func (c *Conn) UnderlyingConn() net.Conn { return c.nc }

// EnableWriteCompression has no effect: compression is negotiated per
// connection and applies to messages above the compression threshold.
func (*Conn) EnableWriteCompression(bool) {}

// SetCompressionLevel checks level and otherwise has no effect.
func (*Conn) SetCompressionLevel(level int) error {
	if level < minCompressionLevel || level > maxCompressionLevel {
		return errBadCompression
	}
	return nil
}

// FormatCloseMessage formats closeCode and text as a Close frame payload;
// CloseNoStatusReceived gives an empty one.
func FormatCloseMessage(closeCode int, text string) []byte {
	if closeCode == int(websocket.StatusNoStatusReceived) {
		return []byte{}
	}
	buf := make([]byte, 2+len(text))
	binary.BigEndian.PutUint16(buf, uint16(closeCode)) //nolint:gosec // gorilla's truncation
	copy(buf[2:], text)
	return buf
}

// parseClose reads a Close payload. The package cannot send an empty Close
// frame, so no status is sent as a normal closure.
func parseClose(data []byte) (websocket.StatusCode, string) {
	if len(data) < 2 {
		return websocket.StatusNormalClosure, ""
	}
	reason := string(data[2:])
	if !utf8.ValidString(reason) {
		reason = strings.ToValidUTF8(reason, "")
	}
	return websocket.StatusCode(binary.BigEndian.Uint16(data)), reason
}

// CloseCode returns the code of a Close frame error.
func CloseCode(err error) (int, bool) {
	if ce, ok := errors.AsType[websocket.CloseError](err); ok {
		return int(ce.Code), true
	}
	return 0, false
}

// closedByFrame reports whether err comes from a Close frame, not from a
// connection that ended without one.
func closedByFrame(err error) bool {
	code, ok := CloseCode(err)
	return ok && code != int(websocket.StatusAbnormalClosure)
}

// validCloseCode reports whether the library sends code, the codes RFC 6455
// section 7.4 allows on the wire.
func validCloseCode(code websocket.StatusCode) bool {
	return code >= 1000 && code <= 1003 || code >= 1007 && code <= 1014 || code >= 3000 && code <= 4999
}

// deadlineContext returns a context for t. Without a deadline in it, the library would set one of five seconds.
func deadlineContext(t time.Time) (context.Context, context.CancelFunc) {
	if t.IsZero() {
		return context.WithTimeout(context.Background(), math.MaxInt64)
	}
	return context.WithDeadline(context.Background(), t)
}

func isControl(t int) bool { return t == CloseMessage || t == PingMessage || t == PongMessage }
func isData(t int) bool    { return t == TextMessage || t == BinaryMessage }

// deadline emulates a net.Conn deadline for one direction. Its context lives as
// long as the connection. Cancelling it fails the connection, as a socket timeout
// fails gorilla's: when the deadline passes during a call, for a write after it,
// for an error of a ping or pong handler, and once the connection is done.
type deadline struct {
	ctx      context.Context //nolint:containedctx // one per connection, see above
	cancelFn context.CancelCauseFunc
	base     time.Time // monotonic origin of at

	at     atomic.Int64 // the deadline as time since base, 0 for none
	active atomic.Int32 // calls in progress
	hangUp func()

	mu    sync.Mutex // guards timer
	timer *time.Timer
}

func (d *deadline) init() {
	d.ctx, d.cancelFn = context.WithCancelCause(context.Background())
	d.base = time.Now()
}

func (d *deadline) cancel(cause error) { d.cancelFn(cause) }

func (d *deadline) set(t time.Time) {
	var at int64
	if !t.IsZero() {
		// Not t.Sub: without a monotonic reading in t, a step of the wall clock would move the deadline.
		since := time.Since(d.base)
		at = max(int64(since+min(time.Until(t), math.MaxInt64-since)), 1) // Until saturates for a time far ahead
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.at.Store(at)
	switch {
	case at == 0:
		if d.timer != nil {
			d.timer.Stop()
		}
	case d.timer == nil:
		// Weak, so that a deadline far ahead does not keep the connection from Detach's cleanup.
		w := weak.Make(d)
		d.timer = time.AfterFunc(time.Until(t), func() {
			if d := w.Value(); d != nil {
				d.fire()
			}
		})
	default:
		d.timer.Reset(time.Until(t))
	}
}

// fire runs when the timer expires; a deadline moved since then has not passed.
// The library would close the connection too, but it only interrupts reads for a
// read, which may be stuck in a write: TLS answers a key update with one.
func (d *deadline) fire() {
	if d.active.Load() > 0 && d.passed() {
		d.cancelFn(os.ErrDeadlineExceeded)
		d.hangUp()
	}
}

func (d *deadline) time() time.Time {
	if at := d.at.Load(); at != 0 {
		return d.base.Add(time.Duration(at))
	}
	return time.Time{}
}

func (d *deadline) passed() bool {
	at := d.at.Load()
	return at != 0 && int64(time.Since(d.base)) >= at
}

// begin fails with a timeout once the deadline has passed, as a socket call
// would, and otherwise counts a call in progress.
func (d *deadline) begin() error {
	d.active.Add(1)
	if d.passed() {
		d.active.Add(-1)
		return os.ErrDeadlineExceeded
	}
	return nil
}

func (d *deadline) end() { d.active.Add(-1) }

func (d *deadline) stop() {
	d.mu.Lock()
	if d.timer != nil {
		d.timer.Stop()
	}
	d.mu.Unlock()
	d.cancelFn(nil)
}
