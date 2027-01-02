// 🚀 Fiber is an Express inspired web framework written in Go with 💖
// 📌 API Documentation: https://fiber.wiki
// 📝 Github Repository: https://github.com/gofiber/fiber

package websocket

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"reflect"
	"runtime/debug"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/gofiber/contrib/v3/websocket/internal/wsconn"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/websocket"
	"golang.org/x/net/http/httpguts"
)

// Config ...
type Config struct {
	// Next defines a function to skip this middleware when it returns true.
	// Optional. Default: nil
	Next func(fiber.Ctx) bool

	// HandshakeTimeout bounds sending the 101 response, which fasthttp writes
	// once the handler chain returns. The server's WriteTimeout, when set,
	// applies instead.
	// Optional. Default: 0 (no deadline)
	HandshakeTimeout time.Duration

	// Subprotocols lists the subprotocols the server supports in order of
	// preference. The first one the client also offers is negotiated; with no
	// match none is (RFC 6455 section 4.2.2). Empty and repeated entries are
	// ignored; New panics on one that is not an HTTP token.
	Subprotocols []string

	// Allowed Origin's based on the Origin header, this validate the request origin to
	// prevent cross-site request forgery. Everything is allowed if left empty.
	// Matching is case-insensitive (RFC 6454 section 4).
	Origins []string

	// AllowEmptyOrigin allows WebSocket connections when the Origin header is absent.
	// When false (default), connections without an Origin header are rejected unless Origins includes "*".
	// Set to true to allow connections from non-browser clients that don't send Origin headers.
	// Optional. Default: false
	AllowEmptyOrigin bool

	// Deprecated: ReadBufferSize and WriteBufferSize have no effect; the
	// connection sizes its own buffers.
	ReadBufferSize, WriteBufferSize int

	// Deprecated: WriteBufferPool has no effect; write buffers are pooled by
	// the connection.
	WriteBufferPool BufferPool

	// EnableCompression negotiates per-message compression (RFC 7692) in its
	// "no context takeover" mode when the client offers it. Messages below
	// 512 bytes are sent uncompressed.
	EnableCompression bool

	// RecoverHandler is a panic handler function that recovers from panics
	// Default recover function is used when nil and writes error message in a response field `error`
	// It prints stack trace to the stderr by default
	// Optional. Default: defaultRecover
	RecoverHandler func(*Conn)
}

// supportedVersion is the only WebSocket protocol version defined by RFC 6455.
const supportedVersion = "13"

// defaultRecoverWriteTimeout bounds the error frame defaultRecover sends after
// a panic, so a peer that stopped reading cannot park the goroutine.
const defaultRecoverWriteTimeout = 5 * time.Second

// defaultRecoverMessage is what defaultRecover tells the peer. It is
// deliberately constant and carries nothing derived from the panic.
const defaultRecoverMessage = "internal error"

// defaultRecover is the default RecoverHandler: it logs the panic and stack to
// stderr and sends the peer a fixed error.
func defaultRecover(c *Conn) {
	if err := recover(); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "panic: %v\n%s\n", err, debug.Stack()) //nolint:errcheck // This will never fail
		_ = c.SetWriteDeadline(time.Now().Add(defaultRecoverWriteTimeout))
		// Fixed payload: the panic value may carry internal detail and is already on
		// stderr.
		if err := c.WriteJSON(fiber.Map{"error": defaultRecoverMessage}); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "could not write error response: %v\n", err)
		}
	}
}

// New returns a new `handler func(*Conn)` that upgrades a client to the
// websocket protocol, you can pass an optional config.
func New(handler func(*Conn), config ...Config) fiber.Handler {
	if handler == nil {
		panic("websocket: handler must not be nil")
	}

	// Init config
	var cfg Config
	if len(config) > 0 {
		cfg = config[0]
	}
	if cfg.RecoverHandler == nil {
		cfg.RecoverHandler = defaultRecover
	}

	// Resolved once: no wildcard search per request, and the clone keeps a later
	// mutation of cfg.Origins from changing a mounted handler.
	allowAllOrigins := len(cfg.Origins) == 0 || slices.Contains(cfg.Origins, "*")
	allowedOrigins := slices.Clone(cfg.Origins)
	originAllowed := func(origin string) bool {
		if allowAllOrigins {
			return true
		}
		if origin == "" {
			return cfg.AllowEmptyOrigin
		}
		// Scheme and host of an origin are case-insensitive (RFC 6454 section 4).
		for i := range allowedOrigins {
			if utils.EqualFold(allowedOrigins[i], origin) {
				return true
			}
		}
		return false
	}

	opts := websocket.AcceptOptions{
		CheckOrigin: func(fctx *fasthttp.RequestCtx) bool {
			// Peek misses another spelling of the name with DisableHeaderNormalizing, which Accept reads.
			for name, value := range fctx.Request.Header.All() {
				if utils.EqualFold(string(name), fiber.HeaderOrigin) {
					return originAllowed(string(value))
				}
			}
			return originAllowed("")
		},
		Subprotocols: subprotocols(cfg.Subprotocols),
		// SetReadLimit bounds messages, as gorilla's default is no limit.
		MaxMessageSize: math.MaxInt,
	}
	if cfg.EnableCompression {
		opts.CompressionMode = websocket.CompressionNoContextTakeover
	}

	return func(c fiber.Ctx) error {
		fctx := c.RequestCtx()
		// Read first: Next, c.IP and capture can parse the cookies, and c.Get then
		// answers with a line rebuilt from all of them, not the one middleware saw.
		var cookie string
		if asksToUpgrade(fctx) {
			cookie = utils.CopyString(c.Get(fiber.HeaderCookie))
		}
		if cfg.Next != nil && cfg.Next(c) {
			return c.Next()
		}
		// No upgrade signal at all: answer 426 before copying the request. A partial
		// handshake goes on to Accept for its 400.
		if !asksToUpgrade(fctx) {
			// A 426 names the protocol it asks for (RFC 9110 section 15.5.22).
			c.Set(fiber.HeaderUpgrade, "websocket")
			c.Set(fiber.HeaderConnection, "Upgrade")
			return fiber.ErrUpgradeRequired
		}

		conn := &Conn{foldParams: !c.App().Config().CaseSensitive}
		if cookie != "" {
			setEntry(&conn.headers, fiber.HeaderCookie, cookie)
		}

		// Route params and the IP come from the Fiber context, which is recycled
		// before the hijack callback runs. Param names outlive the request; only the
		// values are copied.
		for _, name := range c.Route().Params {
			setEntry(&conn.params, name, utils.CopyString(c.Params(name)))
		}
		conn.ip = utils.CopyString(c.IP())
		// Copied while the middleware chain is still on the stack: the hijack
		// callback runs only after it has unwound.
		conn.capture(fctx)

		return upgrade(c, &opts, conn, &cfg, handler)
	}
}

func runHandler(conn *Conn, fconn *wsconn.Conn, recoverHandler, handler func(*Conn)) {
	conn.Conn = fconn

	returned := false
	// Runs after RecoverHandler. A handler that panicked cannot be trusted with
	// the socket, which otherwise only garbage collection would close; a normal
	// return leaves it open.
	defer func() {
		if !returned {
			_ = fconn.Close()
		}
	}()
	defer recoverHandler(conn)
	handler(conn)
	returned = true
}

// UpgradeError is returned by the handler New builds when a request asks to
// upgrade but the handshake is refused. It wraps the *fiber.Error carrying the
// response status and Err, the reason for the refusal, so errors.As finds
// either; a type assertion to *fiber.Error does not match it. Error returns
// the status text alone, so an ErrorHandler that matches with errors.As, as
// Fiber's default does, builds the response a bare *fiber.Error gets, and the
// reason reaches only code that asks for it.
type UpgradeError struct {
	// Err is why the handshake was refused: the error from
	// github.com/valyala/fasthttp/websocket's Accept, or this middleware's own
	// reason for a refusal it makes before Accept runs.
	Err error

	status *fiber.Error
}

// NewUpgradeError returns an UpgradeError with status and reason, as the
// handler New builds returns for a refused handshake, so code outside the
// package, such as a test of an ErrorHandler, can produce one. A zero status
// means none: the error is then answered with 500, as an UpgradeError literal
// is.
func NewUpgradeError(status int, reason error) *UpgradeError {
	if status == 0 {
		return &UpgradeError{Err: reason}
	}
	return &UpgradeError{Err: reason, status: fiber.NewError(status)}
}

// Error returns the status text of the response.
func (e *UpgradeError) Error() string {
	if e == nil || e.status == nil {
		// No status, as in a literal or from a zero status: Fiber answers 500.
		return utils.StatusMessage(fiber.StatusInternalServerError)
	}
	return e.status.Error()
}

// StatusCode returns the HTTP status the refused handshake is answered with,
// 500 when the error carries none.
func (e *UpgradeError) StatusCode() int {
	if e == nil || e.status == nil {
		return fiber.StatusInternalServerError
	}
	return e.status.Code
}

// Unwrap returns the *fiber.Error carrying the status, then Err when it is
// set. Without a status, as in a literal or from a zero status, the first is
// Fiber's 500, so a *fiber.Error inside Err cannot pick another status.
func (e *UpgradeError) Unwrap() []error {
	if e == nil {
		return nil
	}
	status := e.status
	if status == nil {
		status = fiber.ErrInternalServerError
	}
	if e.Err == nil {
		return []error{status}
	}
	return []error{status, e.Err}
}

// rejectHandshake returns the refusal of a handshake. RFC 6455 section 4.4 asks
// for the supported version on it. The *fiber.Error inside the UpgradeError keeps
// it on the ErrorHandler path; reason is kept for errors.As.
func rejectHandshake(c fiber.Ctx, status int, reason error) error {
	c.Set(fiber.HeaderSecWebSocketVersion, supportedVersion)
	return NewUpgradeError(status, reason)
}

// Conn is a WebSocket connection with the methods of gorilla's
// https://pkg.go.dev/github.com/gorilla/websocket#Conn, except
// WritePreparedMessage.
type Conn struct {
	*wsconn.Conn
	locals  map[any]any
	params  map[string]string
	cookies map[string]string
	headers map[string]string
	queries map[string]string
	ip      string
	// foldParams is set unless the app is CaseSensitive.
	foldParams bool
}

// A Conn is allocated per upgrade and never reused: the event helper reads
// these maps from listeners on other goroutines after the handler returns, so
// pooling them is unsafe. Each map is allocated only when the request carries
// that kind of data.

// capture copies the request's locals, query arguments, cookies and headers
// into the Conn before fasthttp recycles the RequestCtx.
func (conn *Conn) capture(fctx *fasthttp.RequestCtx) {
	// All keys, not just strings: Fiber middlewares store under typed keys.
	fctx.VisitUserValuesAll(func(key, value any) {
		if s, ok := key.(string); ok {
			key = utils.CopyString(s)
		} else if key != nil {
			if !reflect.ValueOf(key).Comparable() {
				return // fasthttp accepts e.g. a slice key, a map panics on it
			}
			key = copyNamedKind(key)
		}
		// Request strings and bytes alias buffers the next request reuses.
		switch v := value.(type) {
		case string:
			value = utils.CopyString(v)
		case []byte:
			value = bytes.Clone(v) // keeps nil, so a nil check reads as it did in middleware
		default:
			value = copyNamedKind(value)
		}
		setEntry(&conn.locals, key, value)
	})
	// A repeated name keeps the occurrence Fiber's Query, Cookies and Get return,
	// so the handler cannot get a value the middleware never checked.
	// No size hint: Args.Len counts repeated keys that collapse into one entry.
	for key, value := range fctx.QueryArgs().All() {
		if _, seen := conn.queries[string(key)]; !seen {
			setEntry(&conn.queries, string(key), string(value))
		}
	}
	for key, value := range fctx.Request.Header.Cookies() {
		if _, seen := conn.cookies[string(key)]; !seen {
			setEntry(&conn.cookies, string(key), string(value))
		}
	}
	// Names are stored canonical so Headers is one probe. fasthttp delivers them
	// that way unless normalizing was disabled, server-wide or per request, which
	// is not observable here, so every name is checked; a canonical name comes
	// back without allocating.
	for key, value := range fctx.Request.Header.All() {
		name := utils.CanonicalHeaderKey(key)
		// First non-empty field line, as c.Get.
		if conn.headers[string(name)] == "" {
			setEntry(&conn.headers, string(name), string(value))
		}
	}
}

// copyNamedKind copies a named string or byte-slice type, such as
// json.RawMessage, which aliases request buffers as string and []byte do.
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

// setEntry stores value under key in *m, allocating the map on first use so a
// connection that carries no entries of a kind never allocates one.
func setEntry[K comparable, V any](m *map[K]V, key K, value V) {
	if *m == nil {
		*m = make(map[K]V)
	}
	(*m)[key] = value
}

// Locals makes it possible to pass interface{} values under keys scoped to the request
// and therefore available to all following routes that match the request.
// Keys work as in fiber.Ctx.Locals, typed keys included.
func (conn *Conn) Locals(key any, value ...any) any {
	// fasthttp stores []byte keys as strings; a slice cannot key a map.
	if b, ok := key.([]byte); ok {
		key = string(b)
	}
	if len(value) == 0 {
		return conn.locals[key]
	}
	setEntry(&conn.locals, key, value[0])
	return value[0]
}

// Params is used to get the route parameters, with the keys of fiber.Ctx.Params:
// "*" and "+" are the first wildcard and plus parameter.
// Defaults to empty string "" if the param doesn't exist.
// If a default value is given, it will return that value if the param doesn't exist or is empty.
func (conn *Conn) Params(key string, defaultValue ...string) string {
	switch key {
	case "*":
		key = "*1"
	case "+":
		key = "+1"
	}
	v, ok := conn.params[key]
	if !ok && conn.foldParams {
		// Names that differ only in case all hold the value of the first.
		for name, value := range conn.params {
			if utils.EqualFold(name, key) {
				v = value
				break
			}
		}
	}
	return defaultString(v, defaultValue)
}

// Query returns the query string parameter in the url.
// Defaults to empty string "" if the query doesn't exist.
// If a default value is given, it will return that value if the query doesn't exist or is empty.
func (conn *Conn) Query(key string, defaultValue ...string) string {
	return defaultString(conn.queries[key], defaultValue)
}

// Cookies is used for getting a cookie value by key
// Defaults to empty string "" if the cookie doesn't exist.
// If a default value is given, it will return that value if the cookie doesn't exist or is empty.
func (conn *Conn) Cookies(key string, defaultValue ...string) string {
	return defaultString(conn.cookies[key], defaultValue)
}

// Headers is used for getting a header value by key
// Defaults to empty string "" if the header doesn't exist.
// If a default value is given, it will return that value if the header doesn't exist or is empty.
// Header lookups are case-insensitive.
func (conn *Conn) Headers(key string, defaultValue ...string) string {
	// Names are canonical in the map; CanonicalHeaderKey returns key unchanged
	// when it already is.
	return defaultString(conn.headers[utils.CanonicalHeaderKey(key)], defaultValue)
}

// defaultString is the rule of Fiber's getters: an empty value counts as missing.
func defaultString(value string, defaultValue []string) string {
	if value == "" && len(defaultValue) > 0 {
		return defaultValue[0]
	}
	return value
}

// IP returns the client's network address
func (conn *Conn) IP() string {
	return conn.ip
}

// Close codes 1000-1011 and 1015 are defined in RFC 6455 section 11.7; 1012
// and 1013 come from the IANA registry. 1014 is not exported because
// gorilla-based peers reject it. Not every code may be sent: section 7.4.1
// forbids 1005, 1006 and 1015, and gorilla-based peers accept only 1000-1003,
// 1007-1013 and 3000-4999; the event package's sanitizeCloseCode applies that rule.
const (
	CloseNormalClosure           = 1000
	CloseGoingAway               = 1001
	CloseProtocolError           = 1002
	CloseUnsupportedData         = 1003
	CloseNoStatusReceived        = 1005
	CloseAbnormalClosure         = 1006
	CloseInvalidFramePayloadData = 1007
	ClosePolicyViolation         = 1008
	CloseMessageTooBig           = 1009
	CloseMandatoryExtension      = 1010
	CloseInternalServerErr       = 1011
	CloseServiceRestart          = 1012
	CloseTryAgainLater           = 1013
	CloseTLSHandshake            = 1015
)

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

	// PingMessage denotes a ping control message. The optional message payload
	// is UTF-8 encoded text.
	PingMessage = 9

	// PongMessage denotes a pong control message. The optional message payload
	// is UTF-8 encoded text.
	PongMessage = 10
)

var (
	// ErrBadHandshake is kept for compatibility; the server never returns it.
	ErrBadHandshake = wsconn.ErrBadHandshake
	// ErrCloseSent is returned when the application writes a message to the
	// connection after a close message was sent or received.
	ErrCloseSent = wsconn.ErrCloseSent
	// ErrReadLimit is returned when reading a message that is larger than the
	// read limit set for the connection.
	ErrReadLimit = wsconn.ErrReadLimit
)

// BufferPool is the pool type of Config.WriteBufferPool.
type BufferPool interface {
	Get() any
	Put(any)
}

// FormatCloseMessage formats closeCode and text as a WebSocket close message.
// An empty message is returned for code CloseNoStatusReceived.
func FormatCloseMessage(closeCode int, text string) []byte {
	return wsconn.FormatCloseMessage(closeCode, text)
}

// IsCloseError reports whether err is a close error with one of the codes.
func IsCloseError(err error, codes ...int) bool {
	code, ok := wsconn.CloseCode(err)
	return ok && slices.Contains(codes, code)
}

// IsUnexpectedCloseError reports whether err is a close error with a code not
// in expectedCodes.
func IsUnexpectedCloseError(err error, expectedCodes ...int) bool {
	code, ok := wsconn.CloseCode(err)
	return ok && !slices.Contains(expectedCodes, code)
}

// asksToUpgrade reports whether the request carries any upgrade signal: an
// Upgrade header or an upgrade token in Connection. Unlike IsWebSocketUpgrade
// it accepts a partial handshake, which is then answered with 400.
func asksToUpgrade(fctx *fasthttp.RequestCtx) bool {
	h := &fctx.Request.Header
	return h.ConnectionUpgrade() || len(h.Peek(fiber.HeaderUpgrade)) > 0
}

// IsWebSocketUpgrade returns true if the client requested upgrade to the
// WebSocket protocol. Like New it reads every Connection and Upgrade field line.
func IsWebSocketUpgrade(c fiber.Ctx) bool {
	fctx := c.RequestCtx()
	if !asksToUpgrade(fctx) {
		return false
	}
	h := &fctx.Request.Header
	return hasToken(h.PeekAll(fiber.HeaderConnection), upgradeToken) && hasToken(h.PeekAll(fiber.HeaderUpgrade), websocketToken)
}

var (
	upgradeToken   = []byte("upgrade")
	websocketToken = []byte("websocket")
)

// hasToken reports whether any of the comma-separated lists holds token.
func hasToken(lists [][]byte, token []byte) bool {
	for _, list := range lists {
		for t := range bytes.SplitSeq(list, []byte(",")) {
			if bytes.EqualFold(bytes.TrimSpace(t), token) {
				return true
			}
		}
	}
	return false
}

// JoinMessages concatenates received messages to create a single io.Reader.
// The string term is appended to each message. The returned reader does not
// support concurrent calls to the Read method. It fails once c is closed.
func JoinMessages(c interface {
	NextReader() (messageType int, r io.Reader, err error)
}, term string,
) io.Reader {
	return &joinReader{c: c, term: term}
}

type joinReader struct {
	c interface {
		NextReader() (messageType int, r io.Reader, err error)
	}
	r    io.Reader
	term string
}

func (r *joinReader) Read(p []byte) (int, error) {
	if r.r == nil {
		_, mr, err := r.c.NextReader()
		if err != nil {
			return 0, err
		}
		r.r = mr
		if r.term != "" {
			r.r = io.MultiReader(mr, bytes.NewReader([]byte(r.term)))
		}
	}
	n, err := r.r.Read(p)
	if errors.Is(err, io.EOF) {
		err = nil
		r.r = nil
	}
	return n, err
}

// headerPool holds the response headers kept across Accept, whose refusal
// resets the response.
var headerPool = sync.Pool{New: func() any { return new(fasthttp.ResponseHeader) }}

// errApplicationExtensions is the reason for the one refusal made before
// Accept runs.
var errApplicationExtensions = errors.New("websocket: application specific 'Sec-WebSocket-Extensions' headers are unsupported")

func upgrade(c fiber.Ctx, base *websocket.AcceptOptions, conn *Conn, cfg *Config, handler func(*Conn)) error {
	fctx := c.RequestCtx()
	if len(fctx.Response.Header.Peek(fiber.HeaderSecWebSocketExtensions)) > 0 {
		// Accept would replace them; refuse them, as the gorilla upgrader did.
		fctx.SetStatusCode(fiber.StatusInternalServerError)
		return rejectHandshake(c, fiber.StatusInternalServerError, errApplicationExtensions)
	}
	opts := *base
	if opts.Subprotocols == nil {
		// One set by earlier middleware stands, if the client offered it.
		if p := fctx.Response.Header.Peek(fiber.HeaderSecWebSocketProtocol); len(p) > 0 {
			opts.Subprotocols = []string{string(p)}
		}
	}
	netConn := fctx.Conn()
	wc := wsconn.New(netConn)
	kept := headerPool.Get().(*fasthttp.ResponseHeader)
	defer func() {
		kept.Reset()
		headerPool.Put(kept)
	}()
	fctx.Response.Header.CopyTo(kept)
	err := websocket.Accept(fctx, wsconn.Options(wc, opts), func(ws *websocket.Conn) {
		// fasthttp calls this whatever response it sent. One that is not the 101,
		// because middleware replaced it, refused the client.
		if fctx.Response.StatusCode() != fiber.StatusSwitchingProtocols {
			return
		}
		wsconn.Attach(wc, ws)
		runHandler(conn, wc, cfg.RecoverHandler, handler)
		// A handler that returns normally leaves the connection open until it is
		// closed or no longer referenced, as before; Accept would close it on return.
		wait := wsconn.Detach(wc)
		conn, wc = nil, nil
		// The request is over, so let go of its body and close its Locals.
		fctx.Request.ReleaseBody(0)
		fctx.Request.Reset()
		wait()
	})
	if err != nil {
		status := fctx.Response.StatusCode()
		if status == fiber.StatusUpgradeRequired { // an unsupported version: 400, as documented
			status = fiber.StatusBadRequest
		}
		// Accept's refusal reset the response and wrote its reason as the body;
		// earlier middleware's headers stay, the body is the ErrorHandler's.
		kept.CopyTo(&fctx.Response.Header)
		fctx.Response.ResetBody()
		if status == fiber.StatusMethodNotAllowed {
			fctx.Response.Header.Set(fiber.HeaderAllow, fiber.MethodGet)
		}
		fctx.SetStatusCode(status)
		return rejectHandshake(c, status, err)
	}
	if netConn != nil && cfg.HandshakeTimeout > 0 {
		// Bounds fasthttp's write of the 101; fasthttp clears it before the
		// hijack, and replaces it with its own when the server has a WriteTimeout.
		_ = netConn.SetWriteDeadline(time.Now().Add(cfg.HandshakeTimeout))
	}
	return nil
}

// subprotocols copies list without empty and repeated names, which the library
// refuses on every handshake but which never changed the negotiation.
func subprotocols(list []string) []string {
	if list == nil {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, name := range list {
		if name == "" || slices.Contains(out, name) {
			continue
		}
		if !httpguts.ValidHeaderFieldName(name) {
			panic("websocket: Config.Subprotocols entry " + strconv.Quote(name) + " is not an HTTP token")
		}
		out = append(out, name)
	}
	return out
}
