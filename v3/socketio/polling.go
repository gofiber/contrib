package socketio

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/contrib/v3/websocket"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
)

// EnablePolling toggles HTTP long-polling fallback support. When true, the
// handler returned from New() also accepts Engine.IO v4 polling requests
// (transport=polling) on the same route, in addition to the existing
// WebSocket upgrade. Default false preserves prior behavior.
//
// Read once per request; mutate before serving connections.
//
// To enable polling on the route, the user must mount the handler for both
// GET and POST methods, e.g.
//
//	h := socketio.New(cb)
//	app.Get("/socket.io/", h)
//	app.Post("/socket.io/", h)
//
// or app.All("/socket.io/", h).
//
// Polling sessions advertise an empty "upgrades" array in the Engine.IO
// OPEN packet: clients connected via polling stay on polling for the
// session lifetime. (Polling-to-WebSocket transport upgrade is not yet
// implemented; see issue tracker.)
var EnablePolling = false

// PollingMaxBufferSize bounds the size of a single polling HTTP body
// (POST request body and GET long-poll response body) in bytes. Matches
// engine.io's maxHttpBufferSize default of 1 MB.
var PollingMaxBufferSize = 1_000_000

// MaxPollWait caps how long a long-poll GET blocks waiting for outbound
// frames. The pong heartbeat (PingInterval, default 25s) typically
// enqueues a "2" PING packet within MaxPollWait, so most polls return
// well before this deadline. Set to zero to disable (not recommended).
var MaxPollWait = 30 * time.Second

// PollQueueMaxFrames caps the number of frames buffered in a polling
// session's outbound queue. When the cap is hit, behaviour mirrors the
// WebSocket SendQueueSize backpressure: with DropFramesOnOverflow=true
// the new frame is dropped and EventError fires with
// ErrSendQueueOverflow; otherwise the session is torn down with
// ErrSendQueueClosed. Without this cap, a slow or absent poller paired
// with a steady server-side emit stream would grow the queue without
// bound. Set to zero to disable the cap (not recommended).
var PollQueueMaxFrames = 1024

// pollQueue is the per-session outbound buffer for HTTP long-polling.
// Frames enqueued by any write-path goroutine (Emit, pong heartbeat, late
// SIO CONNECT ack, Close) are drained by the long-poll GET handler in
// batches separated by ASCII RS (0x1E).
//
// Lock ordering: pollQueue.mu is a leaf - never held across user code or
// other locks. enqueue and close are O(1) tail operations; drain copies
// the buffered frame slice and resets the notify channel.
type pollQueue struct {
	mu     sync.Mutex
	frames [][]byte
	closed bool
	// terminal counts the trailing frames that end the session (SIO
	// DISCONNECT and EIO CLOSE, queued by Close). They stay at the tail:
	// enqueue drops ordinary frames once they are queued, and drain
	// carries them whatever the byte cap.
	terminal int
	// head is the session's eventHead, for the frames that lack it.
	head []byte
	// notify is closed by the next signalLocked call after a successful
	// enqueue or close, waking every blocked drain. It is recreated by
	// drain after consuming frames so the next enqueue starts a fresh
	// signal cycle.
	notify chan struct{}
}

func newPollQueue() *pollQueue {
	return &pollQueue{notify: make(chan struct{})}
}

// signalLocked closes the current notify channel exactly once per cycle.
// Caller must hold q.mu.
func (q *pollQueue) signalLocked() {
	select {
	case <-q.notify:
		// already signalled this cycle
	default:
		close(q.notify)
	}
}

// enqueueResult is returned from enqueue to let the caller act on the
// queue overflow policy without exposing pollQueue internals.
type enqueueResult int

const (
	// enqueueOK indicates the frame was buffered (or silently dropped
	// because the queue was already closed or the packets that end the
	// session were already queued, to match post-disconnect best-effort
	// semantics).
	enqueueOK enqueueResult = iota
	// enqueueDroppedQueueFull indicates the queue is full and
	// DropFramesOnOverflow is true: the offending frame was discarded
	// and the caller should fire EventError(ErrSendQueueOverflow).
	enqueueDroppedQueueFull
	// enqueueRejectedDisconnect indicates the queue is full and
	// DropFramesOnOverflow is false: the caller should tear the
	// session down with ErrSendQueueClosed.
	enqueueRejectedDisconnect
)

// enqueue appends a frame to the buffer. Caller transfers ownership of
// frame; callers must not mutate it after the call. The return value
// instructs the caller how to react to the queue's overflow policy.
func (q *pollQueue) enqueue(frame []byte) enqueueResult {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed || q.terminal > 0 {
		return enqueueOK
	}
	if PollQueueMaxFrames > 0 && len(q.frames) >= PollQueueMaxFrames {
		if DropFramesOnOverflow {
			return enqueueDroppedQueueFull
		}
		return enqueueRejectedDisconnect
	}
	q.frames = append(q.frames, frame)
	q.signalLocked()
	return enqueueOK
}

// enqueueTerminal appends the packets that end a session, SIO DISCONNECT
// and EIO CLOSE, past PollQueueMaxFrames: they are two small fixed frames,
// and a peer that drained a queue an EventClose listener filled must still
// learn the session is over rather than meet an unknown sid on its next
// poll. Both land together, so one drain delivers both, and drain keeps
// them inside its byte cap. A no-op once the queue is closed or they are
// already queued.
func (q *pollQueue) enqueueTerminal(frames ...[]byte) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed || q.terminal > 0 {
		return
	}
	q.frames = append(q.frames, frames...)
	q.terminal = len(frames)
	q.signalLocked()
}

// close releases any blocked drain and marks the queue terminal: future
// enqueue calls become no-ops, and a drain that finds an empty buffer
// returns the closed flag. Idempotent.
func (q *pollQueue) close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	q.closed = true
	q.signalLocked()
}

// drain blocks until at least one frame is available, ctx is done, or
// the queue is closed. Returns frames in FIFO order capped at maxBytes
// total (counting one separator byte between consecutive frames); a
// frame larger than maxBytes is emitted alone rather than blocking
// forever. The closed flag indicates the session has terminated.
//
// Once the packets that end the session are queued, the drain that finds
// them carries them whatever else is buffered: the sid is released right
// after Close, so a second drain never comes. They are reserved out of
// the byte cap first and the ordinary prefix that still fits goes ahead
// of them; the rest is dropped.
//
// On ctx expiry returns (nil, false). On close with empty buffer returns
// (nil, true).
func (q *pollQueue) drain(ctx context.Context, maxBytes int) ([][]byte, bool) {
	for {
		q.mu.Lock()
		if len(q.frames) > 0 {
			ordinary, budget := q.frames, maxBytes
			var terminal [][]byte
			if q.terminal > 0 {
				ordinary = q.frames[:len(q.frames)-q.terminal]
				terminal = q.frames[len(q.frames)-q.terminal:]
				for _, f := range terminal {
					budget -= len(f) + 1
				}
			}
			taken := make([][]byte, 0, len(q.frames))
			var size int
			i := 0
			for ; i < len(ordinary); i++ {
				f := ordinary[i]
				add := len(f)
				if isShared(f) {
					add += len(q.head)
				}
				if i > 0 {
					add++
				}
				if maxBytes > 0 && size+add > budget && (len(taken) > 0 || terminal != nil) {
					break
				}
				taken = append(taken, f)
				size += add
			}
			if terminal != nil {
				if dropped := len(ordinary) - i; dropped > 0 {
					logf("warn", "poll_close_drop", "dropped", dropped, "cap", maxBytes)
				}
				taken = append(taken, terminal...)
				i = len(q.frames)
				q.terminal = 0
			}
			// Truncate in place to retain the backing array across
			// drain cycles. nil out the slots we are dropping so the
			// frame []byte references can be GC'd.
			if i >= len(q.frames) {
				for j := range q.frames {
					q.frames[j] = nil
				}
				q.frames = q.frames[:0]
			} else {
				n := copy(q.frames, q.frames[i:])
				for j := n; j < len(q.frames); j++ {
					q.frames[j] = nil
				}
				q.frames = q.frames[:n]
			}
			// If the buffer is empty, recycle the notify channel so a
			// future enqueue starts a fresh signal cycle. If frames
			// remain, leave notify closed so the next drain wakes
			// immediately.
			if len(q.frames) == 0 {
				q.notify = make(chan struct{})
			}
			closed := q.closed
			q.mu.Unlock()
			return taken, closed
		}
		if q.closed {
			q.mu.Unlock()
			return nil, true
		}
		notify := q.notify
		q.mu.Unlock()

		select {
		case <-notify:
			// fall through to re-check buffer or closed flag
		case <-ctx.Done():
			return nil, false
		}
	}
}

// pollingErrorBody returns the engine.io error body for the given numeric
// code per https://github.com/socketio/engine.io-protocol. Codes 0/1/2/3/5
// map to HTTP 400; code 4 (Forbidden) maps to HTTP 403.
func pollingErrorBody(code int) (status int, body string) {
	var msg string
	switch code {
	case 0:
		msg = "Transport unknown"
	case 1:
		msg = "Session ID unknown"
	case 2:
		msg = "Bad handshake method"
	case 3:
		msg = "Bad request"
	case 4:
		return http.StatusForbidden, fmt.Sprintf(`{"code":%d,"message":%q}`, code, "Forbidden")
	case 5:
		msg = "Unsupported protocol version"
	default:
		msg = "Unknown error"
	}
	return http.StatusBadRequest, fmt.Sprintf(`{"code":%d,"message":%q}`, code, msg)
}

func writePollingError(c fiber.Ctx, code int) error {
	status, body := pollingErrorBody(code)
	c.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
	c.Set(fiber.HeaderCacheControl, "no-store")
	return c.Status(status).SendString(body)
}

// handlePolling routes an inbound polling request. Returns true when the
// request was handled (response sent), false when the dispatcher should
// fall through to the WebSocket upgrade handler.
//
// Engine.IO error codes:
//
//	0 Transport unknown      - reserved (transport-validated upstream)
//	1 Session ID unknown     - sid query has no matching session on this endpoint
//	2 Bad handshake method   - new session opened with non-GET
//	3 Bad request            - JSONP, WebSocket upgrade, transport mismatch, malformed
//	4 Forbidden              - Origin refused by websocket.Config
//	5 Unsupported protocol   - EIO != 4 (validated upstream)
func handlePolling(c fiber.Ctx, guard *pollingGuard, callback func(kws *Websocket)) (handled bool, err error) {
	transport := c.Query("transport")
	if transport != "polling" {
		return false, nil
	}
	// Every request, not only the OPEN: a sid must not carry one the config refuses.
	if guard.next != nil && guard.next(c) {
		return true, c.Next()
	}
	if !guard.originAllowed(c) {
		return true, writePollingError(c, 4)
	}
	// A Next or a middleware that lets only upgrades through took this for one.
	if c.IsWebSocket() {
		return true, writePollingError(c, 3)
	}
	if c.Query("j") != "" {
		// JSONP polling fallback is not implemented. Reject cleanly so
		// modern clients fall back to XHR2 (or fail noisily).
		return true, writePollingError(c, 3)
	}

	sid := c.Query("sid")
	method := c.Method()

	if method == fiber.MethodOptions {
		// CORS preflight: respond 204 with no body. CORS allow headers
		// are intentionally NOT set here; mount the user's preferred
		// CORS middleware (e.g. github.com/gofiber/fiber/v3/middleware/cors)
		// upstream of the polling route to control the policy.
		c.Set(fiber.HeaderCacheControl, "no-store")
		return true, c.SendStatus(http.StatusNoContent)
	}

	if sid == "" {
		// New polling session.
		if method != fiber.MethodGet {
			return true, writePollingError(c, 2)
		}
		return true, openPollingSession(c, guard, callback)
	}

	// sid is the Engine.IO id, not the pool UUID: resolve it only through eioSessions.
	kws, ok := getEIOSession(sid)
	if !ok {
		return true, writePollingError(c, 1)
	}
	if kws.pollQ == nil {
		// sid resolves to a non-polling session: transport mismatch.
		return true, writePollingError(c, 3)
	}
	// Another endpoint, or another handler on this one, may check less than where the session was opened.
	if kws.pollEndpoint != newPollingEndpoint(c) || (kws.pollGuard != guard && !kws.pollGuard.allows(c)) {
		return true, writePollingError(c, 1)
	}

	switch method {
	case fiber.MethodGet:
		return true, drainPolling(c, kws)
	case fiber.MethodPost:
		kws.originUnknown.Store(false)
		return true, ingestPolling(c, kws)
	default:
		return true, writePollingError(c, 2)
	}
}

// pollingGuard holds the websocket.Config fields that decide who may use the
// route. The upgrader enforces them, and a polling request never reaches it.
type pollingGuard struct {
	next             func(fiber.Ctx) bool
	origins          []string // empty allows every origin
	allowEmptyOrigin bool
}

func newPollingGuard(config []websocket.Config) *pollingGuard {
	g := &pollingGuard{}
	if len(config) == 0 {
		return g
	}
	g.next = config[0].Next
	g.allowEmptyOrigin = config[0].AllowEmptyOrigin
	if !slices.Contains(config[0].Origins, "*") {
		g.origins = slices.Clone(config[0].Origins)
	}
	return g
}

// allows reports whether the handler of this guard would serve the request.
func (g *pollingGuard) allows(c fiber.Ctx) bool {
	return (g.next == nil || !g.next(c)) && g.originAllowed(c)
}

// pollingEndpoint is where a polling session was opened. eioSessions is one for
// the process, but the same sid sent to another app, host or path passes other
// middleware.
type pollingEndpoint struct {
	app  *fiber.App
	host string
	path string
}

func newPollingEndpoint(c fiber.Ctx) pollingEndpoint {
	// As sent, since middleware can rewrite c.Path.
	path, _, _ := strings.Cut(c.OriginalURL(), "?")
	return pollingEndpoint{c.App(), utils.CopyString(c.Hostname()), utils.CopyString(path)}
}

// originAllowed matches Origin as the upgrader does, except that a GET may omit
// it: browsers send none on a same-origin GET. Nor do they when another site has
// them load a page or an image, see Websocket.originUnknown.
func (g *pollingGuard) originAllowed(c fiber.Ctx) bool {
	if len(g.origins) == 0 {
		return true
	}
	origin := c.Get(fiber.HeaderOrigin)
	if origin == "" {
		return g.allowEmptyOrigin || c.Method() == fiber.MethodGet
	}
	for _, o := range g.origins {
		if utils.EqualFold(o, origin) {
			return true
		}
	}
	return false
}

// openPollingSession creates a fresh polling session and writes the Engine.IO
// OPEN packet as the response body. The user callback is deferred until the
// first SIO CONNECT POST so polling preserves the same callback ordering as
// the WebSocket path: EIO OPEN -> SIO CONNECT -> SIO CONNECT ACK -> callback.
func openPollingSession(c fiber.Ctx, guard *pollingGuard, callback func(kws *Websocket)) error {
	kws := newWebsocket()
	kws.pollQ = newPollQueue()
	kws.pollEndpoint, kws.pollGuard = newPollingEndpoint(c), guard
	kws.originUnknown.Store(len(guard.origins) > 0 && c.Get(fiber.HeaderOrigin) == "")

	// Snapshot per-request state into immutable lookup maps. fasthttp
	// recycles its RequestCtx after the handler returns, so capturing
	// live closures over c would race the pool's reuse on subsequent
	// reads from POST/drain handler goroutines. We therefore copy
	// Locals, Params, Query and Cookies from the OPEN request once;
	// listener callbacks on later transports see those frozen values.
	// Users needing per-connection mutable state should use
	// SetAttribute, which is transport-agnostic. Unless the app runs with
	// Immutable set, Fiber hands out strings that alias the request
	// buffers, so every value is copied. A repeated name keeps the
	// occurrence c.Query and c.Cookies return, so listeners read the value
	// middleware in front of the handler checked.
	args := c.RequestCtx().QueryArgs()
	queriesSnap := make(map[string]string, args.Len())
	for k, v := range args.All() {
		if _, seen := queriesSnap[string(k)]; !seen {
			queriesSnap[string(k)] = string(v)
		}
	}
	var paramsSnap map[string]string
	if route := c.Route(); route != nil && len(route.Params) > 0 {
		paramsSnap = make(map[string]string, len(route.Params))
		for _, k := range route.Params {
			paramsSnap[k] = utils.CopyString(c.Params(k))
		}
	}
	// Locals and Cookies are usually empty for socket.io routes; lazy-
	// init keeps the OPEN allocation budget low for the common case.
	var cookiesSnap map[string]string
	for k, v := range c.RequestCtx().Request.Header.Cookies() {
		if _, seen := cookiesSnap[string(k)]; seen {
			continue
		}
		if cookiesSnap == nil {
			cookiesSnap = make(map[string]string)
		}
		cookiesSnap[string(k)] = string(v)
	}
	// All keys, not just strings: Fiber middlewares store under typed keys.
	var localsSnap map[any]any
	c.RequestCtx().VisitUserValuesAll(func(k, v any) {
		if s, ok := k.(string); ok {
			k = utils.CopyString(s)
		} else if k != nil {
			if !reflect.ValueOf(k).Comparable() {
				return // fasthttp accepts e.g. a slice key, a map panics on it
			}
			k = copyNamedKind(k)
		}
		// Request strings and bytes alias buffers the next request reuses.
		switch val := v.(type) {
		case string:
			v = utils.CopyString(val)
		case []byte:
			v = bytes.Clone(val) // keeps nil, so a nil check reads as it did in middleware
		default:
			v = copyNamedKind(v)
		}
		if localsSnap == nil {
			localsSnap = make(map[any]any)
		}
		localsSnap[k] = v
	})

	// These answer as Fiber's getters do: an empty value counts as missing,
	// "*" and "+" are the first wildcard and plus parameter, and parameter
	// names are compared as the app is configured.
	newLookupFunc := func(m map[string]string) func(string, ...string) string {
		return func(key string, def ...string) string {
			if v := m[key]; v != "" || len(def) == 0 {
				return v
			}
			return def[0]
		}
	}
	foldParams := !c.App().Config().CaseSensitive
	param := newLookupFunc(paramsSnap)
	kws.Params = func(key string, def ...string) string {
		if key == "*" || key == "+" {
			key += "1"
		}
		if _, ok := paramsSnap[key]; !ok && foldParams {
			// Names that differ only in case all hold the value of the first.
			for name := range paramsSnap {
				if utils.EqualFold(name, key) {
					key = name
					break
				}
			}
		}
		return param(key, def...)
	}
	kws.Locals = func(key any) any {
		// fasthttp stores []byte keys as strings; a slice cannot key a map.
		if b, ok := key.([]byte); ok {
			key = string(b)
		}
		return localsSnap[key]
	}
	kws.Query = newLookupFunc(queriesSnap)
	kws.Cookies = newLookupFunc(cookiesSnap)
	kws.pollCallback = callback

	kws.registerEIOSession()
	pool.set(kws)

	frame, err := buildEIOOpenFrame(kws.eioSID)
	if err != nil {
		kws.disconnected(err)
		return writePollingError(c, 3)
	}

	// Heartbeat: a runtime timer, like the WebSocket path. Polling has
	// no send goroutine (the long-poll GET handler is the sender) and no
	// read goroutine (POST handlers are the readers), so a session owns
	// no goroutine at all; the heartbeat emits PINGs via kws.write,
	// which routes to pollQ.enqueue for polling sessions.
	kws.startHeartbeat()

	// Handshake budget: enforce parity with the WebSocket path
	// (handshake() uses HandshakeTimeout via SetReadDeadline). Without
	// this, a polling client could open a session, never POST "40", and
	// only the heartbeat enforcer (PingInterval+PingTimeout, default
	// 45s) would tear it down. The timer is a no-op once the SIO
	// CONNECT path flips connectFired. We retain the *time.Timer on
	// the session and Stop it in disconnected() so a graceful close
	// does not pin the *Websocket for the full HandshakeTimeout
	// budget on the runtime timer heap.
	if HandshakeTimeout > 0 {
		kws.handshakeTimer.Store(time.AfterFunc(HandshakeTimeout, func() {
			if !kws.connectFired.Load() {
				kws.disconnected(ErrHandshakeClosed)
			}
		}))
	}
	kws.refuseDuringShutdown()

	c.Set(fiber.HeaderContentType, "text/plain; charset=UTF-8")
	c.Set(fiber.HeaderCacheControl, "no-store")
	return c.Send(frame)
}

// copyNamedKind copies a named string or byte-slice type, such as
// json.RawMessage, as websocket's capture does.
func copyNamedKind(v any) any {
	switch rv := reflect.ValueOf(v); rv.Kind() {
	case reflect.String:
		return reflect.ValueOf(utils.CopyString(rv.String())).Convert(rv.Type()).Interface()
	case reflect.Slice:
		// Not Convert: it panics for an element type like `type B uint8`.
		if rv.Type().Elem().Kind() == reflect.Uint8 && !rv.IsNil() {
			cp := reflect.MakeSlice(rv.Type(), rv.Len(), rv.Len())
			reflect.Copy(cp, rv)
			return cp.Interface()
		}
	}
	return v
}

// drainPolling is the GET long-poll handler: blocks until queued frames
// arrive, the session is closed, or the wait deadline elapses. Concurrent
// GETs on the same sid are rejected with engine.io error code 3 (Bad
// request) to match the reference server's single-poller invariant.
func drainPolling(c fiber.Ctx, kws *Websocket) error {
	if !kws.pollGate.CompareAndSwap(false, true) {
		return writePollingError(c, 3)
	}

	drainCtx := c.Context()
	if MaxPollWait > 0 {
		var cancel context.CancelFunc
		drainCtx, cancel = context.WithTimeout(drainCtx, MaxPollWait)
		defer cancel()
	}

	frames, closed := kws.pollQ.drain(drainCtx, PollingMaxBufferSize)

	// Release the gate before writing the response body. Holding it
	// across c.Send would strand a slow-client session for the duration
	// of TCP backpressure on the response write, blocking subsequent
	// legitimate polls with concurrent-GET errors. The drain has already
	// taken its share of the queue, so a competing GET racing in here
	// either drains new frames or blocks on its own context.
	kws.pollGate.Store(false)

	c.Set(fiber.HeaderContentType, "text/plain; charset=UTF-8")
	c.Set(fiber.HeaderCacheControl, "no-store")

	if slices.ContainsFunc(frames, isShared) {
		return sendPollingFrames(c, frames, kws.pollQ.head)
	}
	body := encodePollingFrames(frames)
	if len(body) == 0 {
		if closed {
			// Session terminated and nothing left to deliver. Match the
			// engine.io reference: report unknown sid so the client
			// gives up cleanly instead of polling a dead session.
			return writePollingError(c, 1)
		}
		// Long-poll deadline elapsed with no data. The engine.io
		// reference holds the request open until either a frame is
		// queued or the underlying TCP connection drops; it does NOT
		// inject a synthetic packet on idle expiry. With our default
		// MaxPollWait (30s) > PingInterval (25s), the heartbeat almost
		// always enqueues a "2" PING before this branch fires, so this
		// path is the rare-fallback. Return an empty 200 to align with
		// the reference.
		return c.Send(nil)
	}
	return c.Send(body)
}

// sendPollingFrames answers a poll with frames of which some are shared. They
// are not joined: every session polling at the time would hold a copy.
func sendPollingFrames(c fiber.Ctx, frames [][]byte, head []byte) error {
	var body net.Buffers
	for i, f := range frames {
		if i > 0 {
			body = append(body, []byte{eioPacketSeparator})
		}
		if isShared(f) {
			body = append(body, head)
		}
		body = append(body, f)
	}
	size := 0
	for _, part := range body {
		size += len(part)
	}
	return c.SendStream(&body, size)
}

// encodePollingBinary returns the Engine.IO v4 polling text encoding of
// a binary payload: a single 'b' byte followed by the standard-base64
// representation of data. Used by the polling write path to wrap raw
// bytes that user code intends to send as a BinaryMessage; the
// WebSocket transport uses a binary frame instead.
func encodePollingBinary(data []byte) []byte {
	enc := base64.StdEncoding
	out := make([]byte, 1+enc.EncodedLen(len(data)))
	out[0] = 'b'
	enc.Encode(out[1:], data)
	return out
}

// encodePollingFrames serialises frames into a single HTTP body using
// ASCII RS (0x1E) as separator, per Engine.IO v4 polling. Single-frame
// payloads bypass the separator. Frames are appended verbatim; binary
// payloads must already be encoded as "b<base64>" by the caller.
func encodePollingFrames(frames [][]byte) []byte {
	if len(frames) == 0 {
		return nil
	}
	if len(frames) == 1 {
		return frames[0]
	}
	size := 0
	for _, f := range frames {
		size += len(f) + 1
	}
	buf := make([]byte, 0, size)
	for i, f := range frames {
		if i > 0 {
			buf = append(buf, eioPacketSeparator)
		}
		buf = append(buf, f...)
	}
	return buf
}

// ingestPolling is the POST handler: parses the request body as a stream
// of RS-separated EIO packets, dispatches each through the same packet
// pipeline used by the WebSocket read loop, and responds with the
// engine.io literal "ok" body.
//
// Concurrent POSTs on the same sid are rejected like concurrent GETs, see
// drainPolling.
func ingestPolling(c fiber.Ctx, kws *Websocket) error {
	// Before the body is read, not after: decoding one takes a buffer of up to
	// the app's BodyLimit rather than PollingMaxBufferSize, and
	// fiber.Config.Immutable copies even a plain one.
	if !kws.postGate.CompareAndSwap(false, true) {
		return writePollingError(c, 3)
	}
	defer kws.postGate.Store(false)

	// The POST before this one may have torn the session down (e.g. refused auth), or Close may have begun.
	if !kws.acceptsInbound() {
		return writePollingError(c, 1)
	}

	if !cheapToDecode(c) {
		c.Set(fiber.HeaderAcceptEncoding, "gzip, deflate")
		return writePollingError(c, 3)
	}

	// Not c.Body, which returns the text of an error in the body's place.
	src, err := c.Bind().BodyBytes()
	if errors.Is(err, fiber.ErrRequestEntityTooLarge) || (PollingMaxBufferSize > 0 && len(src) > PollingMaxBufferSize) {
		// Tear the session down: matching the WebSocket SetReadLimit
		// behaviour, an oversized inbound payload is a protocol-level
		// error, not just a single-request rejection. Without this an
		// adversary could repeatedly POST oversized bodies to keep
		// sessions alive in the pool until heartbeat reaps them.
		kws.fireEvent(EventError, nil, ErrPollingBodyTooLarge)
		kws.disconnected(ErrPollingBodyTooLarge)
		return writePollingError(c, 3)
	}
	if err != nil {
		// The packets it carried are lost, as after a failed read of a WebSocket.
		kws.disconnected(fmt.Errorf("socketio: read polling POST: %w", err))
		return writePollingError(c, 3)
	}

	// Copy the body once into a fresh buffer. fasthttp recycles the
	// request body buffer when the handler returns; without an owned
	// copy, listener callbacks that stash EventPayload.Data into a
	// goroutine could observe corrupted bytes. By copying once we
	// avoid the per-packet copy and listeners can safely retain
	// slices of body across goroutine boundaries.
	body := make([]byte, len(src))
	copy(body, src)

	// Any inbound HTTP body counts as proof of life for the heartbeat
	// enforcer, mirroring the WebSocket read loop.
	kws.lastPongNanos.Store(time.Now().UnixNano())

	rest := body
	count := 0
	// Checked before each packet, as read() does: a tear-down stops the dispatch.
	for len(rest) > 0 && kws.acceptsInbound() {
		if count >= MaxBatchPackets {
			kws.fireEvent(EventError, nil, ErrBatchPacketsExceeded)
			break
		}
		idx := bytes.IndexByte(rest, eioPacketSeparator)
		var packet []byte
		if idx < 0 {
			packet, rest = rest, nil
		} else {
			packet, rest = rest[:idx], rest[idx+1:]
		}
		if len(packet) == 0 {
			continue
		}
		// Whatever its outcome, as dispatchEIOFrame does: a packet that only fires EventError counts too.
		count++
		// Before CONNECT only "4" (carrying "40") may pass, as on the WebSocket handshake.
		if !kws.connectFired.Load() && (packet[0] != eioMessage || len(packet) == 1) {
			kws.fireEvent(EventError, packet, fmt.Errorf("%w: EIO packet type %q", ErrPollingBeforeConnect, packet[0]))
			kws.disconnected(ErrPollingBeforeConnect)
			break
		}
		// Binary packet encoding: "b" prefix + base64 payload. Decode
		// inline and surface as an EventMessage with the raw bytes,
		// matching the WebSocket BinaryMessage path in read(). The
		// decoded slice owns its memory; safe to surface to listeners
		// even after fasthttp recycles the request body.
		if packet[0] == 'b' {
			decoded := make([]byte, base64.StdEncoding.DecodedLen(len(packet)-1))
			n, decErr := base64.StdEncoding.Decode(decoded, packet[1:])
			// Decode skips CR and LF, which RFC 4648 section 3.3 requires rejecting.
			if i := bytes.IndexAny(packet, "\r\n"); i > 0 && decErr == nil {
				decErr = base64.CorruptInputError(i - 1)
			}
			if decErr != nil {
				kws.fireEvent(EventError, packet, decErr)
				continue
			}
			kws.fireInbound(EventMessage, decoded[:n])
			continue
		}
		// packet is a sub-slice of the body buffer we already copied
		// at the top of this function; safe to hand to the dispatcher
		// (and through it to listener callbacks) without an
		// additional per-packet allocation.
		kws.dispatchEIOPacket(packet)
	}

	c.Set(fiber.HeaderContentType, "text/html")
	c.Set(fiber.HeaderCacheControl, "no-store")
	return c.Status(http.StatusOK).SendString("ok")
}

// cheapToDecode reports whether c.Body() has at most one gzip or deflate coding to undo.
// BodyLimit bounds the size of the result, not the work: br can be slow for its size, and codings add up.
func cheapToDecode(c fiber.Ctx) bool {
	codings := 0
	list := strings.ToLower(strings.Join(c.GetAll(fiber.HeaderContentEncoding), ","))
	for coding := range strings.SplitSeq(list, ",") {
		switch utils.TrimSpace(coding) {
		case "", fiber.StrIdentity:
		case fiber.StrGzip, "x-gzip", fiber.StrDeflate:
			codings++
		default:
			return false
		}
	}
	return codings <= 1
}
