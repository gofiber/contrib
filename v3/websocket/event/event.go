// Package event provides a plain WebSocket event helper built on top of the
// websocket middleware.
package event

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/gofiber/contrib/v3/websocket"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
	"github.com/google/uuid"
)

// Source @url:https://github.com/gorilla/websocket/blob/master/conn.go#L61
// The message types are defined in RFC 6455, section 11.8.
const (
	// TextMessage denotes a text data message. The text message payload is
	// interpreted as UTF-8 encoded text data.
	TextMessage = 1
	// BinaryMessage denotes a binary data message.
	BinaryMessage = 2
	// CloseMessage denotes a close control message. The optional message
	// payload contains a numeric code and text. Use the FormatCloseMessage
	// function to format a close message payload.
	CloseMessage = 8
	// PingMessage denotes a ping control frame.
	PingMessage = 9
	// PongMessage denotes a pong control frame.
	PongMessage = 10
)

// Supported event list.
const (
	// EventMessage is fired when a text or binary message is received.
	EventMessage = "message"
	// EventPing is fired when a WebSocket ping control frame is received.
	EventPing = "ping"
	// EventPong is fired when a WebSocket pong control frame is received.
	EventPong = "pong"
	// EventDisconnect is fired when the connection is closed. When the close is
	// caused by an error, EventError is fired as well (with the same error). Both
	// come after the listeners that were running, see On.
	EventDisconnect = "disconnect"
	// EventConnect is fired when the connection is initialized, immediately
	// after the New / NewWithConfig callback has run and before the read loop
	// starts. It is not fired when the callback closed the connection. A
	// listener that panics while the connection is being accepted refuses it
	// with a 1011 close and ErrorCallbackPanic.
	EventConnect = "connect"
	// EventClose is fired when the server actively closes the connection (for
	// example via Close or CloseAll).
	EventClose = "close"
	// EventError is fired when an error occurs, including a failed EmitTo, a
	// dropped outbound message, and error-driven disconnects.
	EventError = "error"
)

var (
	// ErrorInvalidConnection indicates that the addressed connection is no
	// longer available.
	ErrorInvalidConnection = errors.New("message cannot be delivered invalid/gone connection")
	// ErrorUUIDDuplication indicates that the UUID already exists in the pool.
	ErrorUUIDDuplication = errors.New("UUID already exists in the available connections pool")
	// ErrorCallbackPanic is carried by the EventError fired when a connection
	// callback panics, and by the EventDisconnect fired with it unless the
	// callback had already closed the connection. An EventConnect listener that
	// panics on a connection still being accepted fires both, unless it had
	// already closed the connection.
	ErrorCallbackPanic = errors.New("connection callback panicked")

	errInvalidUTF8 = errors.New("websocket/event: text message is not valid UTF-8")
)

var (
	// PongTimeout is the interval between server-originated Ping frames.
	// Despite its name, this helper uses Ping for liveness; the historical
	// name is preserved for backwards compatibility. The default is
	// Socket.IO's, chosen to stay under common proxy and NAT idle timeouts.
	//
	// Deprecated: prefer Config.PingInterval passed to NewWithConfig. The
	// package-level value is read once per connection at upgrade time;
	// mutating it after that has no effect on running connections.
	PongTimeout = defaultPingInterval
	// RetrySendTimeout controls how long a queued message waits before retrying.
	RetrySendTimeout = 20 * time.Millisecond
	// MaxSendRetry defines the max retries for transient socket write issues.
	MaxSendRetry = 5
	// SendQueueSize controls the per-connection outbound message queue size.
	SendQueueSize = 100
	// ReadTimeout is deprecated and no longer used; reads block until a
	// message arrives or the connection is closed.
	//
	// Deprecated: ReadTimeout is a no-op. Configure Config.ReadIdleTimeout
	// on NewWithConfig for the actual read deadline behaviour.
	ReadTimeout = 10 * time.Millisecond
)

// Socket.IO's heartbeat: a ping every 25s, and a peer that has not answered
// 20s after one is gone, so 45s of silence ends a connection.
const (
	defaultPingInterval = 25 * time.Second
	defaultPingTimeout  = 20 * time.Second
)

// listenerGrace is how long the report of a connection's end waits for a
// listener that is still running. It may itself be waiting for the report.
const listenerGrace = 5 * time.Second

type message struct {
	mType   int
	data    []byte
	retries int
}

// EventPayload stores information about an event and its connection.
type EventPayload struct {
	// Kws is the connection object.
	Kws *Websocket
	// Name is the event name.
	Name string
	// SocketUUID is the unique connection UUID.
	SocketUUID string
	// SocketAttributes is a snapshot of connection attributes.
	SocketAttributes map[string]any
	// Error is populated for disconnect and error events.
	Error error
	// Data is used on message, custom, and error events.
	Data []byte
}

// Config tunes a single event helper instance. Zero values fall back to the
// matching deprecated package-level var, which itself falls back to the
// historical default. Pass via NewWithConfig.
type Config struct {
	// PingInterval is the interval between server-originated Ping frames.
	// Must be less than any upstream proxy or load balancer idle timeout.
	// Zero falls back to PongTimeout, then 25s.
	PingInterval time.Duration
	// PingTimeout is how long a peer may stay silent after a Ping before it
	// is considered dead. Zero falls back to 20s.
	PingTimeout time.Duration
	// ReadIdleTimeout bounds how long a connection may stay silent before
	// it is considered dead. Zero falls back to PingInterval + PingTimeout.
	ReadIdleTimeout time.Duration
	// WriteTimeout bounds a single WriteMessage or WriteControl call. Zero
	// falls back to 10s.
	WriteTimeout time.Duration
	// MaxMessageSize bounds the largest inbound message in bytes, after
	// decompression when EnableCompression is on. Zero falls back to 1 MiB.
	// To opt out, set math.MaxInt64.
	MaxMessageSize int64
	// SendQueueSize is the per-connection outbound buffer. Zero falls back
	// to SendQueueSize package var, then 100.
	SendQueueSize int
	// MaxSendRetry caps retries for transient socket write issues. Zero
	// falls back to MaxSendRetry package var, then 5.
	MaxSendRetry int
	// RetrySendTimeout is the wait between retries. Zero falls back to
	// RetrySendTimeout package var, then 20ms.
	RetrySendTimeout time.Duration
	// RecoverHandler is called on a panic inside a user On callback. If
	// nil, panics are recovered silently. A panic in an EventConnect listener
	// during accept also refuses the connection.
	RecoverHandler func(event string, r any)
}

// settings is the per-connection immutable snapshot.
type settings struct {
	pingInterval     time.Duration
	pingTimeout      time.Duration
	readIdleTimeout  time.Duration
	writeTimeout     time.Duration
	maxMessageSize   int64
	sendQueueSize    int
	maxSendRetry     int
	retrySendTimeout time.Duration
	recover          func(event string, r any)
}

func resolveSettings(cfg Config) settings {
	s := settings{
		pingInterval:     cfg.PingInterval,
		pingTimeout:      cfg.PingTimeout,
		readIdleTimeout:  cfg.ReadIdleTimeout,
		writeTimeout:     cfg.WriteTimeout,
		maxMessageSize:   cfg.MaxMessageSize,
		sendQueueSize:    cfg.SendQueueSize,
		maxSendRetry:     cfg.MaxSendRetry,
		retrySendTimeout: cfg.RetrySendTimeout,
		recover:          cfg.RecoverHandler,
	}
	if s.pingInterval <= 0 {
		s.pingInterval = PongTimeout
		if s.pingInterval <= 0 {
			s.pingInterval = defaultPingInterval
		}
	}
	if s.pingTimeout <= 0 {
		s.pingTimeout = defaultPingTimeout
	}
	if s.readIdleTimeout <= 0 {
		s.readIdleTimeout = s.pingInterval + s.pingTimeout
	}
	if s.writeTimeout <= 0 {
		s.writeTimeout = 10 * time.Second
	}
	if s.maxMessageSize <= 0 {
		s.maxMessageSize = 1 << 20
	}
	if s.sendQueueSize <= 0 {
		s.sendQueueSize = SendQueueSize
		if s.sendQueueSize <= 0 {
			s.sendQueueSize = 1
		}
	}
	if s.maxSendRetry <= 0 {
		s.maxSendRetry = MaxSendRetry
		if s.maxSendRetry <= 0 {
			s.maxSendRetry = 5
		}
	}
	if s.retrySendTimeout <= 0 {
		s.retrySendTimeout = RetrySendTimeout
		if s.retrySendTimeout <= 0 {
			s.retrySendTimeout = 20 * time.Millisecond
		}
	}
	return s
}

type ws interface {
	IsAlive() bool
	GetUUID() string
	SetUUID(uuid string) error
	SetAttribute(key string, attribute any)
	GetAttribute(key string) any
	GetIntAttribute(key string) int
	GetStringAttribute(key string) string
	EmitToList(uuids []string, message []byte, mType ...int)
	EmitTo(uuid string, message []byte, mType ...int) error
	Broadcast(message []byte, except bool, mType ...int)
	Fire(event string, data []byte)
	Emit(message []byte, mType ...int)
	Close()
	pong(ctx context.Context)
	write(messageType int, messageBytes []byte)
	run(ctx context.Context, cancelFunc context.CancelFunc, wg *sync.WaitGroup)
	read(ctx context.Context)
	isPending() bool
	disconnected(err error) bool
	createUUID() string
	randomUUID() string
	fireEvent(event string, data []byte, err error)
	fireOwnedEvent(event string, data []byte, err error)
}

// Websocket wraps a websocket.Conn with event-bus helpers.
type Websocket struct {
	closeOnce sync.Once
	mu        sync.RWMutex
	// Conn is the underlying Fiber websocket connection.
	Conn *websocket.Conn
	// asked is when the upgrade request came.
	asked time.Time
	// settings holds the per-connection immutable tuning snapshot.
	settings settings
	// isAlive defines if the connection is alive or not.
	isAlive bool
	// endErr is what ended the connection.
	endErr error
	// closeCause is set before a close frame of ours goes out, to what led to it.
	closeCause atomic.Pointer[error]
	// holds counts the New callback and the listeners that began while the
	// connection was alive and still run. The end is reported after them.
	holds int
	// closeHeld is set while the EventClose listeners are one of these.
	closeHeld atomic.Bool
	// grace reports the end when a listener takes longer than listenerGrace.
	grace *time.Timer
	// told is set once the end is reported, telling until its listeners are
	// done. cleanup is set while these run.
	told    atomic.Bool
	telling sync.WaitGroup
	cleanup atomic.Bool
	// refusals counts the calls of Close that found the connection dead.
	refusals atomic.Uint32
	// pending is set until the New callback and EventConnect have accepted the connection.
	pending    atomic.Bool
	acceptOnce sync.Once
	// Set when Close starts; its close frame can wait up to WriteTimeout to go out.
	closing atomic.Bool
	// queue stores outbound messages.
	queue chan message
	// done signals goroutines to stop gracefully.
	done chan struct{}
	// attributes stores optional connection-scoped values.
	attributes map[string]any
	// localListeners holds listeners registered for this connection only via
	// the On method. They fire in addition to the process-global listeners and
	// are discarded when the connection disconnects.
	localListeners safeListeners
	// UUID is the unique connection identifier.
	UUID string
	// Locals wraps Fiber Locals.
	Locals func(key any) any
	// Params wraps Fiber Params.
	Params func(key string, defaultValue ...string) string
	// Query wraps Fiber Query.
	Query func(key string, defaultValue ...string) string
	// Cookies wraps Fiber Cookies.
	Cookies func(key string, defaultValue ...string) string
}

type safePool struct {
	sync.RWMutex
	conn map[string]ws
	// snap caches the last snapshot until conn changes.
	snap []ws
	// members holds the connections in conn by their number in order of joining,
	// for each to walk. joined is the last number given.
	members sync.Map // map[ws]uint64
	joined  uint64
	// closed is the last CloseAll.
	closed *closedAll
}

type closedAll struct {
	at     time.Time
	code   int
	reason string
}

var pool = safePool{
	conn: make(map[string]ws),
}

// set adds ws to the pool, unless it asked to upgrade before the last CloseAll,
// which could not find it yet. It returns that CloseAll then.
func (p *safePool) set(ws ws) *closedAll {
	p.Lock()
	defer p.Unlock()
	if kws, ok := ws.(*Websocket); ok && p.closed != nil && kws.asked.Before(p.closed.at) {
		return p.closed
	}
	p.conn[ws.GetUUID()] = ws
	p.snap = nil
	p.joined++
	p.members.Store(ws, p.joined)
	return nil
}

// each calls f for every connection that is in the pool now and still is when
// its turn comes. f may block for as long as a peer reads slowly, so each keeps
// neither a lock nor a copy of the pool meanwhile.
func (p *safePool) each(f func(conn ws)) {
	p.RLock()
	last := p.joined
	p.RUnlock()
	p.members.Range(func(conn, number any) bool {
		if number.(uint64) <= last {
			f(conn.(ws))
		}
		return true
	})
}

// closeAll returns the connections to close. Every other one that has asked to
// upgrade by now is turned away by set.
func (p *safePool) closeAll(code int, reason string) []ws {
	p.Lock()
	defer p.Unlock()
	p.closed = &closedAll{at: time.Now(), code: code, reason: utils.CopyString(reason)}
	return p.list()
}

// snapshot returns the live connections. The slice is shared until membership
// changes and must not be modified.
func (p *safePool) snapshot() []ws {
	p.RLock()
	s := p.snap
	p.RUnlock()
	if s != nil {
		return s
	}
	p.Lock()
	defer p.Unlock()
	return p.list()
}

// list is snapshot for a caller that holds the lock.
func (p *safePool) list() []ws {
	if p.snap == nil {
		p.snap = make([]ws, 0, len(p.conn))
		for _, kws := range p.conn {
			p.snap = append(p.snap, kws)
		}
	}
	return p.snap
}

func (p *safePool) get(key string) (ws, error) {
	p.RLock()
	ret, ok := p.conn[key]
	p.RUnlock()
	if !ok {
		return nil, ErrorInvalidConnection
	}
	return ret, nil
}

// delete takes conn out of the pool, unless it has left it before. Another
// connection may have its UUID by then.
func (p *safePool) delete(conn ws) {
	p.Lock()
	defer p.Unlock()
	if key := conn.GetUUID(); p.conn[key] == conn {
		p.members.Delete(conn)
		delete(p.conn, key)
		p.snap = nil
	}
}

type safeListeners struct {
	mu sync.Mutex
	// list is replaced wholesale on every change, so readers load a pointer
	// instead of taking a lock on every frame.
	list atomic.Pointer[map[string][]EventCallback]
}

// set registers callback for event. Published maps and slices are never
// modified, so get hands them out without copying.
func (l *safeListeners) set(event string, callback EventCallback) {
	l.mu.Lock()
	defer l.mu.Unlock()
	next := make(map[string][]EventCallback)
	if cur := l.list.Load(); cur != nil {
		maps.Copy(next, *cur)
	}
	next[event] = append(slices.Clip(next[event]), callback)
	l.list.Store(&next)
}

// get returns the callbacks registered for event, or nil when there are none.
// The result is a snapshot that must only be read, never appended to.
func (l *safeListeners) get(event string) []EventCallback {
	cur := l.list.Load()
	if cur == nil {
		return nil
	}
	return (*cur)[event]
}

func (l *safeListeners) remove(event string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	cur := l.list.Load()
	if cur == nil {
		return
	}
	if _, ok := (*cur)[event]; !ok {
		return
	}
	next := make(map[string][]EventCallback, len(*cur))
	maps.Copy(next, *cur)
	delete(next, event)
	l.list.Store(&next)
}

var listeners safeListeners

// New returns a Fiber handler that upgrades the request to WebSocket and wraps
// it with the event helper using default tuning. For per-instance tuning use
// NewWithConfig.
func New(callback func(kws *Websocket), config ...websocket.Config) fiber.Handler {
	return NewWithConfig(callback, Config{}, config...)
}

// askedKey is the Locals key that hands Websocket.asked to the upgraded connection.
type askedKey struct{}

// NewWithConfig returns a Fiber handler that upgrades the request to WebSocket
// and wraps it with the event helper, using the supplied per-instance tuning.
func NewWithConfig(callback func(kws *Websocket), eventCfg Config, wsConfig ...websocket.Config) fiber.Handler {
	if callback == nil {
		panic("websocket/event: callback must not be nil")
	}
	upgrade := websocket.New(func(c *websocket.Conn) {
		s := resolveSettings(eventCfg) // here, as the package vars can be set after New
		asked, _ := c.Locals(askedKey{}).(time.Time)
		kws := &Websocket{
			Conn:     c,
			asked:    asked,
			settings: s,
			Locals: func(key any) any {
				return c.Locals(key)
			},
			Params: func(key string, defaultValue ...string) string {
				return c.Params(key, defaultValue...)
			},
			Query: func(key string, defaultValue ...string) string {
				return c.Query(key, defaultValue...)
			},
			Cookies: func(key string, defaultValue ...string) string {
				return c.Cookies(key, defaultValue...)
			},
			queue:      make(chan message, s.sendQueueSize),
			done:       make(chan struct{}),
			attributes: make(map[string]any),
			isAlive:    true,
			holds:      1, // until finishAccept
		}

		kws.UUID = kws.createUUID()
		// Other connections reach kws through the pool only once it is accepted.
		kws.pending.Store(true)
		if closed := pool.set(kws); closed != nil {
			kws.writeClose(closed.code, closed.reason, nil)
			kws.closeConn()
			return
		}

		// The callback's own Emits must drain, or a full queue blocks it for good.
		ctx, cancelFunc := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		wg.Go(func() { kws.send(ctx) })

		// If callback panics before run starts, the pool entry would keep its done
		// channel open forever and every later Broadcast would block on its queue.
		// Detach and disconnect; the middleware closes the socket after
		// RecoverHandler.
		completed := false
		defer func() {
			if completed {
				return
			}
			kws.mu.Lock()
			kws.Conn = nil
			kws.mu.Unlock()
			kws.finishAccept()
			// A callback that closed the connection before panicking already spent the
			// one disconnect; still report the crash.
			if !kws.disconnected(ErrorCallbackPanic) {
				kws.fireEvent(EventError, nil, ErrorCallbackPanic)
			}
			// RecoverHandler writes to the socket next, so the sender must be gone.
			cancelFunc()
			wg.Wait()
		}()

		callback(kws)
		kws.endIfClosed()
		// fire drops EventConnect on a closed connection; a refused one also stays
		// pending, so a Fire still iterating an older pool snapshot skips it.
		kws.fireEvent(EventConnect, nil, nil)
		if kws.IsAlive() && !kws.closing.Load() {
			kws.pending.Store(false)
		}
		kws.finishAccept()
		kws.run(ctx, cancelFunc, &wg)
		completed = true
	}, wsConfig...)

	return func(c fiber.Ctx) error {
		c.Locals(askedKey{}, c.RequestCtx().Time())
		return upgrade(c)
	}
}

// GetUUID returns the connection UUID.
func (kws *Websocket) GetUUID() string {
	kws.mu.RLock()
	defer kws.mu.RUnlock()
	return kws.UUID
}

// SetUUID updates the connection UUID and its pool entry. It returns
// ErrorInvalidConnection once the connection has disconnected.
func (kws *Websocket) SetUUID(uuid string) error {
	pool.Lock()
	defer pool.Unlock()
	kws.mu.Lock()
	defer kws.mu.Unlock()

	// disconnected removes the entry only once: a dead conn must not get a new one.
	if !kws.isAlive {
		return ErrorInvalidConnection
	}

	prevUUID := kws.UUID
	if prevUUID == uuid {
		return nil
	}

	// Validate before mutating so a duplicate leaves kws untouched and no
	// rollback is needed. On conflict kws keeps prevUUID and stays in the
	// pool exactly as before.
	if existing, ok := pool.conn[uuid]; ok && existing != kws {
		return ErrorUUIDDuplication
	}

	kws.UUID = uuid
	if prevUUID != "" {
		delete(pool.conn, prevUUID)
	}
	pool.conn[uuid] = kws
	// Every write to conn drops the cached snapshot.
	pool.snap = nil
	return nil
}

// SetAttribute sets an attribute for the connection.
func (kws *Websocket) SetAttribute(key string, attribute any) {
	kws.mu.Lock()
	defer kws.mu.Unlock()
	kws.attributes[key] = attribute
}

// GetAttribute returns an attribute from the connection.
func (kws *Websocket) GetAttribute(key string) any {
	kws.mu.RLock()
	defer kws.mu.RUnlock()
	value, ok := kws.attributes[key]
	if ok {
		return value
	}
	return nil
}

// GetIntAttribute retrieves an attribute as an int.
func (kws *Websocket) GetIntAttribute(key string) int {
	kws.mu.RLock()
	defer kws.mu.RUnlock()
	value, ok := kws.attributes[key]
	if ok {
		if v, ok := value.(int); ok {
			return v
		}
	}
	return 0
}

// GetStringAttribute retrieves an attribute as a string.
func (kws *Websocket) GetStringAttribute(key string) string {
	kws.mu.RLock()
	defer kws.mu.RUnlock()
	value, ok := kws.attributes[key]
	if ok {
		if v, ok := value.(string); ok {
			return v
		}
	}
	return ""
}

// EmitToList emits a message to a list of connection UUIDs. Each failed UUID
// fires EventError on the originating connection (kws); unlike the package-level
// EmitToList, errors are not silently ignored.
func (kws *Websocket) EmitToList(uuids []string, message []byte, mType ...int) {
	t, message := outgoing(message, mType)
	for _, wsUUID := range uuids {
		// emitTarget already fires EventError on failure, so it is not fired again
		// here to avoid a duplicate event per failed UUID.
		if conn, err := kws.emitTarget(wsUUID); err == nil {
			conn.write(t, message)
		}
	}
}

// EmitToList emits a message to a list of connection UUIDs. Per-UUID errors are
// silently ignored and, unlike the (*Websocket).EmitToList method form, no
// EventError is fired.
func EmitToList(uuids []string, message []byte, mType ...int) {
	t, message := outgoing(message, mType)
	for _, wsUUID := range uuids {
		if conn, err := emitTarget(wsUUID); err == nil {
			conn.write(t, message)
		}
	}
}

// EmitTo emits a message to a connection UUID. On an invalid or dead target it
// fires EventError on the originating connection (kws) and returns the error;
// the package-level EmitTo does not fire EventError.
func (kws *Websocket) EmitTo(uuid string, message []byte, mType ...int) error {
	conn, err := kws.emitTarget(uuid)
	if err != nil {
		return err
	}
	conn.Emit(message, mType...)
	return nil
}

func (kws *Websocket) emitTarget(uuid string) (ws, error) {
	conn, err := pool.get(uuid)
	if err != nil {
		kws.fireOwnedEvent(EventError, []byte(uuid), ErrorInvalidConnection)
		return nil, ErrorInvalidConnection
	}
	if !conn.IsAlive() || (conn != ws(kws) && conn.isPending()) {
		kws.fireOwnedEvent(EventError, []byte(uuid), ErrorInvalidConnection)
		return nil, ErrorInvalidConnection
	}
	return conn, nil
}

// EmitTo emits a message to a connection UUID. It returns the error to the
// caller and, unlike the (*Websocket).EmitTo method form, does not fire
// EventError.
func EmitTo(uuid string, message []byte, mType ...int) error {
	conn, err := emitTarget(uuid)
	if err != nil {
		return err
	}
	conn.Emit(message, mType...)
	return nil
}

func emitTarget(uuid string) (ws, error) {
	conn, err := pool.get(uuid)
	if err != nil {
		return nil, ErrorInvalidConnection
	}
	if !conn.IsAlive() || conn.isPending() {
		return nil, ErrorInvalidConnection
	}
	return conn, nil
}

// Broadcast emits to all active connections, skipping the originating
// connection (kws) when except is true. Each failed target fires EventError on
// kws; the package-level Broadcast does not. One that leaves while Broadcast
// waits for a slow peer is skipped.
func (kws *Websocket) Broadcast(message []byte, except bool, mType ...int) {
	// One copy for every queue: the senders only read it.
	t, message := outgoing(message, mType)
	pool.each(func(conn ws) {
		// Identity rather than UUID: no lock, and right under a concurrent SetUUID.
		if except && conn == ws(kws) {
			return
		}
		// Not a member yet: its New callback or EventConnect may still refuse it.
		if conn != ws(kws) && conn.isPending() {
			return
		}
		if !conn.IsAlive() {
			kws.fireOwnedEvent(EventError, []byte(conn.GetUUID()), ErrorInvalidConnection)
			return
		}
		conn.write(t, message)
	})
}

// Broadcast emits to all active connections.
func Broadcast(message []byte, mType ...int) {
	t, message := outgoing(message, mType)
	pool.each(func(kws ws) {
		if !kws.isPending() {
			kws.write(t, message)
		}
	})
}

// On registers a listener for the event on this connection only. Unlike the
// package-level On, which is process-global, these listeners fire only for
// events on this connection and are discarded when it disconnects. Both
// per-connection and global listeners fire for a given event.
func (kws *Websocket) On(event string, callback EventCallback) {
	kws.localListeners.set(event, callback)
}

// Off removes all listeners registered for the event on this connection via the
// On method. It does not affect process-global listeners registered with the
// package-level On.
func (kws *Websocket) Off(event string) {
	kws.localListeners.remove(event)
}

// Fire fires a custom event on the current connection. The name and data are
// copied, so listeners may keep them.
func (kws *Websocket) Fire(event string, data []byte) {
	kws.fireEvent(utils.CopyString(event), data, nil)
}

// Fire fires a custom event on all active connections. The name and data are
// copied, so listeners may keep them.
func Fire(event string, data []byte) {
	fireGlobalEvent(utils.CopyString(event), data, nil)
}

// Emit writes a message to the current connection. The message is copied, so
// the caller may reuse it once Emit returns. Invalid UTF-8 in a text message is
// replaced with U+FFFD.
func (kws *Websocket) Emit(message []byte, mType ...int) {
	kws.write(outgoing(message, mType))
}

// outgoing returns the type of a message and the copy of it to queue. A peer
// drops the connection over text that is not valid UTF-8, so that is repaired.
func outgoing(message []byte, mType []int) (int, []byte) {
	if len(mType) > 0 && mType[0] != TextMessage {
		return mType[0], cloneBytes(message)
	}
	if !utf8.Valid(message) {
		return TextMessage, bytes.ToValidUTF8(message, []byte("\uFFFD"))
	}
	return TextMessage, cloneBytes(message)
}

// closeFrameMaxReason caps the reason payload in a close frame so the
// combined control frame stays within RFC 6455 §5.5's 125-byte limit
// (2 bytes status code + up to 123 bytes reason).
const closeFrameMaxReason = 123

// Close actively closes the current connection from the server. Messages,
// pings and pongs from the peer stop reaching listeners as soon as it starts.
// Any listener may call it. EventClose and EventDisconnect fire before it
// returns. The connection is dead by then, also when another Close or CloseAll
// is still running its EventClose listeners.
func (kws *Websocket) Close() {
	if !kws.IsAlive() {
		kws.refusals.Add(1)
		return
	}
	if kws.shut(websocket.CloseNormalClosure, "Connection closed") {
		// Not after the running listeners: one of them may be what called Close.
		kws.tell()
	}
}

// shut ends the connection with a close frame and reports whether this call is
// what ended it, also through the peer's answer. Only the first call sends the
// frame and fires EventClose, and not within closeOnce: the listeners may lead
// back here. A second one does not wait for the rest of them.
func (kws *Websocket) shut(code int, reason string) bool {
	first := false
	kws.closeOnce.Do(func() {
		// Hold it now: the peer may hang up before the listeners run.
		if first = kws.hold(); first {
			kws.closeHeld.Store(true)
			kws.closing.Store(true)
			kws.writeClose(code, reason, nil)
		}
	})
	if first {
		kws.fireEvent(EventClose, nil, nil)
	}
	kws.releaseClose()
	return kws.end(nil) || first
}

// writeClose sends an RFC 6455 compliant close control frame using
// WriteControl with a write deadline so shutdown cannot block on a slow
// peer. Reads and writes can fail because of the frame, so cause is noted first.
func (kws *Websocket) writeClose(code int, reason string, cause error) {
	kws.closeCause.Store(&cause)
	conn := kws.conn()
	if conn == nil {
		return
	}
	payload := websocket.FormatCloseMessage(sanitizeCloseCode(code), closeReason(reason))
	deadline := time.Now().Add(kws.settings.writeTimeout)
	_ = conn.WriteControl(CloseMessage, payload, deadline)
}

// sanitizeCloseCode replaces a status code the peer would reject with a normal
// closure. RFC 6455 section 7.4.1 forbids sending 1005, 1006 and 1015 and
// leaves 1004 reserved, and this library accepts only 1000-1003, 1007-1013 and
// 3000-4999 on receive, so anything else fails the connection with a protocol
// error. 1005 passes through: FormatCloseMessage renders it as the empty
// payload, which is how "no status" is expressed.
func sanitizeCloseCode(code int) int {
	switch code {
	case websocket.CloseNoStatusReceived:
		return code
	case websocket.CloseNormalClosure,
		websocket.CloseGoingAway,
		websocket.CloseProtocolError,
		websocket.CloseUnsupportedData,
		websocket.CloseInvalidFramePayloadData,
		websocket.ClosePolicyViolation,
		websocket.CloseMessageTooBig,
		websocket.CloseMandatoryExtension,
		websocket.CloseInternalServerErr,
		websocket.CloseServiceRestart,
		websocket.CloseTryAgainLater:
		return code
	}
	// 3000-3999 is registered for libraries and frameworks, 4000-4999 is
	// private use; both are accepted by a conformant peer.
	if code >= 3000 && code <= 4999 {
		return code
	}
	return websocket.CloseNormalClosure
}

// closeReason makes reason valid UTF-8 (RFC 6455 section 5.5.1) and cuts it
// back to closeFrameMaxReason bytes on a rune boundary.
func closeReason(reason string) string {
	reason = strings.ToValidUTF8(reason, "")
	if len(reason) <= closeFrameMaxReason {
		return reason
	}
	cut := closeFrameMaxReason
	for cut > 0 && !utf8.RuneStart(reason[cut]) {
		cut--
	}
	return reason[:cut]
}

// IsAlive reports whether the connection is active.
func (kws *Websocket) IsAlive() bool {
	kws.mu.RLock()
	defer kws.mu.RUnlock()
	return kws.isAlive
}

func (kws *Websocket) isPending() bool {
	return kws.pending.Load()
}

// conn returns the underlying connection, or nil once closeConn has cleared it.
func (kws *Websocket) conn() *websocket.Conn {
	kws.mu.RLock()
	defer kws.mu.RUnlock()
	return kws.Conn
}

// pong sends server-originated Ping control frames at PingInterval. The
// method is named "pong" purely to preserve the unexported ws interface; the
// frame type was corrected from Pong to Ping for RFC 6455 compliant
// liveness.
func (kws *Websocket) pong(ctx context.Context) {
	ticker := time.NewTicker(kws.settings.pingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			conn := kws.conn()
			if conn == nil {
				return
			}
			deadline := time.Now().Add(kws.settings.writeTimeout)
			if err := conn.WriteControl(PingMessage, nil, deadline); err != nil {
				kws.disconnected(kws.cause(err))
				return
			}
		case <-ctx.Done():
			return
		case <-kws.done:
			return
		}
	}
}

func (kws *Websocket) write(messageType int, messageBytes []byte) {
	msg := message{
		mType:   messageType,
		data:    messageBytes,
		retries: 0,
	}

	select {
	case <-kws.done:
		return // rather than queue what nobody sends
	default:
	}
	select {
	case kws.queue <- msg:
	case <-kws.done:
	}
}

func (kws *Websocket) send(ctx context.Context) {
	for {
		select {
		case msg := <-kws.queue:
			// One observation of the connection per message, so a message cannot be
			// dropped between two disagreeing reads.
			conn := kws.conn()
			if conn == nil {
				if msg.retries <= kws.settings.maxSendRetry {
					retryTimer := time.NewTimer(kws.settings.retrySendTimeout)
					select {
					case <-retryTimer.C:
					case <-ctx.Done():
						stopTimer(retryTimer)
						return
					case <-kws.done:
						stopTimer(retryTimer)
						return
					}

					msg.retries++
					select {
					case kws.queue <- msg:
					case <-ctx.Done():
						return
					case <-kws.done:
						return
					}
					continue
				}
				// Retries exhausted while the connection is not ready: drop the
				// message and fire EventError so the caller is not left
				// believing it was delivered. The dequeue above freed a slot,
				// so a single Emit from the handler will not block.
				kws.fireEvent(EventError, msg.data, ErrorInvalidConnection)
				continue
			}

			_ = conn.SetWriteDeadline(time.Now().Add(kws.settings.writeTimeout))
			err := conn.WriteMessage(msg.mType, msg.data)
			if err != nil {
				kws.drainQueue()
				kws.sendFailed(err)
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

// drainQueue discards all remaining queued messages so a closed connection
// does not pin payload memory until the channel is garbage collected.
func (kws *Websocket) drainQueue() {
	for {
		select {
		case <-kws.queue:
		default:
			return
		}
	}
}

// run starts the ping and read goroutines next to the sender already in wg,
// then waits for the connection to end and tears all of them down.
func (kws *Websocket) run(ctx context.Context, cancelFunc context.CancelFunc, wg *sync.WaitGroup) {
	// The handlers close over the connection value: they run on the read
	// goroutine while closeConn may clear kws.Conn.
	if conn := kws.conn(); conn != nil {
		if kws.settings.maxMessageSize > 0 {
			conn.SetReadLimit(kws.settings.maxMessageSize)
		}
		_ = conn.SetReadDeadline(time.Now().Add(kws.settings.readIdleTimeout))
		conn.SetPongHandler(func(string) error {
			// Best-effort short circuit so a peer that keeps ponging does not
			// keep firing events once shutdown started. Shutdown correctness
			// does not depend on winning this race: run closes the underlying
			// connection, which no deadline refresh can undo.
			if kws.closing.Load() {
				return nil
			}
			select {
			case <-kws.done:
				return nil
			default:
			}
			_ = conn.SetReadDeadline(time.Now().Add(kws.settings.readIdleTimeout))
			kws.fireEvent(EventPong, nil, nil)
			return nil
		})
		conn.SetPingHandler(func(data string) error {
			// Same short circuit as the pong handler. The pong is skipped too: Close writes
			// its Close frame right after setting closing, and the library refuses writes after it.
			if kws.closing.Load() {
				return nil
			}
			select {
			case <-kws.done:
				return nil
			default:
			}
			// A ping proves the peer is alive just as a pong does, so the idle
			// deadline restarts here too.
			_ = conn.SetReadDeadline(time.Now().Add(kws.settings.readIdleTimeout))
			kws.fireOwnedEvent(EventPing, []byte(data), nil)
			deadline := time.Now().Add(kws.settings.writeTimeout)
			err := conn.WriteControl(PongMessage, []byte(data), deadline)
			if errors.Is(err, websocket.ErrCloseSent) {
				return nil
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				return nil
			}
			return err
		})
	}

	wg.Add(2)
	go func() {
		defer wg.Done()
		kws.pong(ctx)
	}()
	go func() {
		defer wg.Done()
		kws.read(ctx)
	}()

	<-kws.done
	cancelFunc()
	// Unblock a read goroutine parked in ReadMessage before waiting on it,
	// otherwise a peer that never sends anything keeps run from reaching
	// closeConn.
	kws.unblockRead()
	wg.Wait()
	kws.closeConn()
}

func (kws *Websocket) read(ctx context.Context) {
	// run installs the connection before this goroutine starts and closeConn
	// clears it only after it exits, so read it once rather than under the mutex
	// on every frame.
	conn := kws.conn()
	if conn == nil {
		return
	}

	// A frame proves the peer is alive, so the idle deadline moves on data as
	// well as on pongs, but only once per quarter of the timeout: moving it is a
	// runtime timer update.
	refreshEvery := kws.settings.readIdleTimeout / 4
	var nextRefresh time.Time

	for {
		select {
		case <-ctx.Done():
			return
		case <-kws.done:
			return
		default:
		}

		mType, msg, err := conn.ReadMessage()
		if err != nil {
			// Control frames (Ping, Pong, Close) are handled by the
			// library's Set*Handler hooks above. An orderly client close
			// surfaces as a *CloseError here.
			if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
				kws.disconnected(nil)
				return
			}
			kws.disconnected(kws.cause(err))
			return
		}
		// Keep reading until Close is done, so the peer's own close still ends it.
		if kws.closing.Load() {
			continue
		}

		if now := time.Now(); now.After(nextRefresh) {
			_ = conn.SetReadDeadline(now.Add(kws.settings.readIdleTimeout))
			nextRefresh = now.Add(refreshEvery)
		}

		// RFC 6455 section 8.1. The library leaves the check to its caller.
		if mType == TextMessage && !utf8.Valid(msg) {
			kws.writeClose(websocket.CloseInvalidFramePayloadData, "invalid UTF-8", errInvalidUTF8)
			kws.disconnected(errInvalidUTF8)
			return
		}

		switch mType {
		case TextMessage, BinaryMessage:
			// ReadMessage returns a copy made for this frame, so the fan-out owns it.
			kws.fireOwnedEvent(EventMessage, msg, nil)
		default:
			// Defensive: NextReader never delivers control frames.
		}
	}
}

// disconnected tears the connection down once and reports whether this call
// was the one that did it; later calls are no-ops that return false.
func (kws *Websocket) disconnected(err error) bool {
	ended := kws.end(err)
	kws.settle(true)
	return ended
}

// end marks the connection dead; only the first call does and returns true.
func (kws *Websocket) end(err error) bool {
	kws.mu.Lock()
	ended := kws.isAlive
	if ended {
		kws.isAlive, kws.endErr = false, err
		kws.telling.Add(1)
	}
	kws.mu.Unlock()
	if ended {
		close(kws.done)
		pool.delete(kws)
	}
	return ended
}

// settle reports the end of the connection, unless the New callback or a
// listener holds that back: release then does it or, if bounded, grace.
func (kws *Websocket) settle(bounded bool) {
	kws.mu.Lock()
	held := kws.holds > 0 && !kws.told.Load()
	if held && bounded && kws.grace == nil {
		kws.grace = time.AfterFunc(listenerGrace, kws.tell)
	}
	kws.mu.Unlock()
	if !held {
		kws.tell()
	}
}

// tell fires EventDisconnect and, if an error ended the connection, EventError.
// Only the first call does.
func (kws *Websocket) tell() {
	if kws.told.Swap(true) {
		return
	}
	defer kws.telling.Done()
	// If end has not got that far, a listener that calls CloseAll would wait for itself.
	pool.delete(kws)
	kws.mu.Lock()
	err := kws.endErr
	if kws.grace != nil {
		kws.grace.Stop()
	}
	kws.mu.Unlock()
	kws.cleanup.Store(true)
	defer kws.cleanup.Store(false)
	kws.fireEvent(EventDisconnect, nil, err)
	if err != nil {
		kws.fireEvent(EventError, nil, err)
	}
}

// endIfClosed ends the connection if the callback or listener that just ran has
// closed kws.Conn itself, as it does to send a close code of its own.
func (kws *Websocket) endIfClosed() {
	kws.mu.RLock()
	conn, alive := kws.Conn, kws.isAlive
	kws.mu.RUnlock()
	if !alive || conn == nil {
		return
	}
	if c, ok := conn.NetConn().(interface{ Closed() bool }); ok && c.Closed() {
		kws.disconnected(net.ErrClosed)
	}
}

// hold makes the report of the end wait for release. It fails once the
// connection is dead.
func (kws *Websocket) hold() bool {
	kws.mu.Lock()
	defer kws.mu.Unlock()
	if kws.isAlive {
		kws.holds++
	}
	return kws.isAlive
}

func (kws *Websocket) release() {
	kws.mu.Lock()
	kws.holds--
	due := kws.holds == 0 && !kws.isAlive
	kws.mu.Unlock()
	if due {
		kws.tell()
	}
}

// releaseClose is release for the EventClose listeners, at the latest when
// somebody else ends the connection on purpose.
func (kws *Websocket) releaseClose() {
	if kws.closeHeld.Swap(false) {
		kws.release()
	}
}

// sendFailed is disconnected for a failed write. While the connection is being
// accepted the report waits for that however long it takes, so the listeners
// see all that the New callback and EventConnect have set up.
func (kws *Websocket) sendFailed(err error) {
	kws.end(kws.cause(err))
	kws.settle(!kws.isPending())
}

// cause returns why the connection ends once a read or write has failed with err:
// if a close frame of ours went out before, for the same reason as that one.
func (kws *Websocket) cause(err error) error {
	if sent := kws.closeCause.Load(); sent != nil {
		return *sent
	}
	return err
}

func (kws *Websocket) finishAccept() {
	kws.acceptOnce.Do(func() {
		kws.release()
		if !kws.IsAlive() {
			kws.settle(true) // for listeners that still run
		}
	})
}

// unblockRead closes the underlying network connection so a read goroutine
// blocked in ReadMessage returns immediately.
//
// Close is the only read-unblocking operation the websocket package documents
// as safe to call concurrently with the read methods, so it is used here
// instead of SetReadDeadline, which the package classifies as a read method
// and which a pong handler could immediately push back into the future. The
// Conn field is deliberately left in place: closeConn performs the final
// cleanup once the goroutines have exited, and closing twice is harmless.
func (kws *Websocket) unblockRead() {
	if conn := kws.conn(); conn != nil {
		_ = conn.Close()
	}
}

func (kws *Websocket) closeConn() {
	kws.mu.Lock()
	conn := kws.Conn
	kws.Conn = nil
	kws.mu.Unlock()
	// Close is nil-receiver safe and closing twice is harmless.
	if conn != nil {
		_ = conn.Close()
	}
}

func (kws *Websocket) createUUID() string {
	return kws.randomUUID()
}

func (kws *Websocket) randomUUID() string {
	return uuid.New().String()
}

func stopTimer(timer *time.Timer) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
}

func fireGlobalEvent(event string, data []byte, err error) {
	// Every connection gets its own copy: Data is mutable, and one listener must
	// not change what another connection's listeners see.
	pool.each(func(conn ws) {
		kws, ok := conn.(*Websocket)
		if !ok || kws.isPending() || !kws.hold() {
			return
		}
		defer kws.release()
		kws.fireEvent(event, data, err)
	})
}

// fireEvent delivers event to every listener with a copy of data, so a
// listener that retains the slice is not exposed to the caller reusing it.
func (kws *Websocket) fireEvent(event string, data []byte, err error) {
	kws.fire(event, data, err, true)
}

// fireOwnedEvent is fireEvent for data the fan-out already owns and need not
// copy.
func (kws *Websocket) fireOwnedEvent(event string, data []byte, err error) {
	kws.fire(event, data, err, false)
}

func (kws *Websocket) fire(event string, data []byte, err error, clone bool) {
	// Both registries hand back immutable snapshots: no locks, no copies, and an
	// event nobody listens for costs two map lookups.
	globalCallbacks := listeners.get(event)
	localCallbacks := kws.localListeners.get(event)
	if len(globalCallbacks) == 0 && len(localCallbacks) == 0 {
		return
	}

	// The tear-down events reach every listener, and so does what the listeners
	// that report the end fire to clean up. Any other dispatch stops with the
	// connection, or on one that was dead already with a Close.
	refusals := kws.refusals.Load()
	tearDown := event == EventDisconnect || event == EventClose || event == EventError
	live := event != EventClose && kws.hold() // shut does that for EventClose
	if live {
		defer kws.release() // EventDisconnect comes after it
	}
	cleanup := tearDown || kws.cleanup.Load()
	stopped := func() bool {
		if live && !tearDown {
			return !kws.IsAlive()
		}
		return !cleanup && kws.refusals.Load() != refusals
	}
	switch event {
	case EventConnect, EventMessage, EventPing, EventPong:
		if !live || kws.closing.Load() {
			return
		}
	}
	if clone {
		data = cloneBytes(data)
	}

	kws.mu.RLock()
	attrs := maps.Clone(kws.attributes)
	socketUUID := kws.UUID
	kws.mu.RUnlock()

	// Each listener gets its own EventPayload value; the attribute map and the
	// Data bytes are shared, as they always were.
	payload := EventPayload{
		Kws:              kws,
		Name:             event,
		SocketUUID:       socketUUID,
		SocketAttributes: attrs,
		Data:             data,
		Error:            err,
	}
	for _, callback := range globalCallbacks {
		if stopped() {
			return
		}
		p := payload
		kws.invokeCallback(event, callback, &p)
	}
	for _, callback := range localCallbacks {
		if stopped() {
			return
		}
		p := payload
		kws.invokeCallback(event, callback, &p)
	}
}

func cloneBytes(b []byte) []byte {
	if b == nil {
		return nil
	}
	out := make([]byte, len(b))
	copy(out, b)
	return out
}

// invokeCallback runs a single listener callback with panic recovery so a
// faulty user listener cannot tear down the read or send goroutine.
func (kws *Websocket) invokeCallback(event string, cb EventCallback, p *EventPayload) {
	defer func() {
		if r := recover(); r != nil {
			if kws.settings.recover != nil {
				kws.settings.recover(event, r)
			}
			// The listener may have panicked before it could refuse the connection.
			// Claim the cause first: queued writes fail once the close frame is out.
			if event == EventConnect && kws.isPending() && kws.disconnected(ErrorCallbackPanic) {
				kws.writeClose(websocket.CloseInternalServerErr, "internal error", ErrorCallbackPanic)
			}
		}
	}()
	cb(p)
	kws.endIfClosed()
}

// EventCallback is the listener signature invoked when an event fires.
type EventCallback func(payload *EventPayload)

// On registers a process-global listener for an event. The callback fires for
// that event on every connection created by New / NewWithConfig, regardless of
// route or Config, and stays registered until removed with Off. For listeners
// scoped to a single connection use the (*Websocket).On method instead.
//
// Listeners run in registration order, global before per-connection. Once one
// has ended the connection (for example with Close), the ones after it are
// skipped; EventDisconnect, EventClose and EventError always reach them all. A
// Close counts as well if the connection was lost before it.
//
// EventDisconnect waits for the New callback and for listeners that began
// before the connection ended, for these at most 5 seconds. Only Close does not
// wait, since a listener may be what calls it.
func On(event string, callback EventCallback) {
	listeners.set(event, callback)
}

// Off removes all process-global listeners registered for the event via On. It
// is the counterpart to On and does not affect per-connection listeners
// registered through (*Websocket).On.
func Off(event string) {
	listeners.remove(event)
}

var draining atomic.Bool

// IsDraining reports whether the package is in draining mode. Upgrade
// handlers can poll this to refuse new connections during a graceful
// shutdown.
func IsDraining() bool {
	return draining.Load()
}

// Drain marks the package as draining. New connections are not refused
// automatically; the upgrade gate is the caller's responsibility (a
// middleware that checks IsDraining and returns 503).
func Drain() {
	draining.Store(true)
}

// CloseAll sends every connection in the pool a close frame with code and
// reason, fires EventClose and marks it disconnected, and returns once that is
// done for all of them and their EventDisconnect listeners have run; each
// connection's goroutines then wind down on their own. If ctx expires first,
// the remaining connections are force closed and no listener is waited for.
//
// The New callback and the listeners still running on a connection get 5
// seconds to return before its EventDisconnect fires. That goes for the caller
// too, so called from a listener CloseAll takes that long.
//
// An upgrade that is under way is closed in the same way once it completes,
// before the New callback runs.
//
// Typical usage from a Fiber shutdown hook:
//
//	app.Hooks().OnPreShutdown(func() error {
//	    ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
//	    defer cancel()
//	    event.Drain()
//	    return event.CloseAll(ctx, websocket.CloseGoingAway, "server shutting down")
//	})
//
// Reason is capped at 123 bytes per RFC 6455.
func CloseAll(ctx context.Context, code int, reason string) error {
	conns := pool.closeAll(code, reason)
	if len(conns) == 0 {
		return nil
	}

	var wg sync.WaitGroup
	for _, c := range conns {
		kws, ok := c.(*Websocket)
		if !ok {
			continue
		}
		wg.Add(1)
		go func(kws *Websocket) {
			defer wg.Done()
			kws.shut(code, reason)
			kws.settle(true)
			kws.telling.Wait()
		}(kws)
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		// Nothing here may wait for a peer or a listener. All connections end
		// before the first listener runs, as that one may broadcast to the rest.
		var ended []*Websocket
		for _, c := range pool.snapshot() {
			if kws, ok := c.(*Websocket); ok && kws.end(ctx.Err()) {
				ended = append(ended, kws)
			}
		}
		for _, kws := range ended {
			go kws.closeConn()
			go func() {
				kws.releaseClose()
				kws.settle(true)
			}()
		}
		return ctx.Err()
	}
}
