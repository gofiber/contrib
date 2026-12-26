// Package mcp serves a Fiber app's tools to Model Context Protocol clients over
// MCP's Streamable HTTP transport, and with Server.Run over transports that
// carry no requests, such as stdio.
//
// The protocol and the transport come from the official Go SDK
// (github.com/modelcontextprotocol/go-sdk). This package mounts the SDK's HTTP
// handler in the app and lets tools, resources and prompts be written as
// Fiber-style handlers. Config.Options takes the SDK's server options, and
// Server.MCP returns the SDK's server for anything this package does not wrap.
// A handler set or registered there gets its call's Fiber context from
// FromContext.
//
// The handler does not authenticate requests. Register it behind a middleware
// that does, such as keyauth or basicauth. Authentication alone does not tie a
// session to a user: anyone who passes it and knows a session's Mcp-Session-Id
// can use that session. To prevent that, set Config.SessionOwner, or
// authenticate with the SDK's auth.RequireBearerToken mounted through
// adaptor.HTTPMiddleware. A request from a browser page on another origin is
// refused unless Config.AllowedOrigins lists that origin.
package mcp

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"maps"
	"math"
	"net/http"
	"reflect"
	"runtime/debug"
	"sync"
	"time"

	"github.com/gofiber/utils/v2"
	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/log"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
)

// ErrNoContext is returned by a tool, resource or prompt when its call did not
// arrive through a request to a Fiber app: it came over another transport
// connected through Server.MCP, or the request that carried it has already been
// answered. Server.Run serves another transport with a context for each call.
var ErrNoContext = errors.New("mcp: the handler was not called for a request of a Fiber app")

// ErrOriginNotAllowed is returned for a request whose Origin is neither the
// scheme, host and port the request was sent to nor an entry of
// Config.AllowedOrigins.
var ErrOriginNotAllowed = fiber.NewError(fiber.StatusForbidden, "mcp: the origin of the request is not allowed")

// ErrSessionOwner is returned for a request in a session when
// Config.SessionOwner returns a different owner for it than for the request that
// opened the session.
var ErrSessionOwner = fiber.NewError(fiber.StatusForbidden, "mcp: the session is another's")

// errToolPanicked is the error a client gets when a tool panics. The panic is logged with its stack trace and its
// value is not sent to the client, much as net/http tells a client nothing about a handler's panic.
var errToolPanicked = errors.New("mcp: the tool panicked")

const (
	// statelessProtocol is the first protocol revision without sessions. Every request on it stands on its own and
	// names its revision in protocolHeader. Older revisions send that header only once a session is open.
	statelessProtocol = "2026-07-28"
	protocolHeader    = "Mcp-Protocol-Version"
	sessionHeader     = "Mcp-Session-Id"
	lastEventHeader   = "Last-Event-ID" // names the event after which a GET resumes a stream
	// listenMethod is the method of the request a client served without a session sends to hear of changes. It is
	// answered once the client leaves or the server shuts down.
	listenMethod = "subscriptions/listen"
	// requestHeader is the header in which the middleware names a request served in a session, so that the calls it
	// carries can find it (see requestIndex). Only the middleware sets it: a value sent by a client is dropped, and
	// the Fiber context of a call never has the header. The SDK's request has it, among the headers in its Extra.
	requestHeader = "X-Fiber-Mcp-Request"
)

// entryKey is the context key under which a request served without a session carries its requestEntry. The SDK
// runs such a request's calls on the request's own context, so they find the entry there.
type entryKey struct{}

// errHandlerPanicked is the error a client gets when the handler of a request other than a tool call panics. The
// panic is logged with its stack trace and its value is not sent to the client.
var errHandlerPanicked = errors.New("mcp: the handler panicked")

// callKey is the context key under which the context of a message the SDK is handling carries its call (see
// Server.receive).
type callKey struct{}

// ownerKey is the Locals key under which the Fiber handler passes the SDK's handler a sessionRequest, on a server
// with Config.SessionOwner.
type ownerKey struct{}

// sessionRequest is how the Fiber handler and the SDK's handler exchange what they know about a request, on a server
// with Config.SessionOwner. The Fiber handler has the Fiber context, so it asks who the request is from. The SDK's
// handler has the request as the SDK reads it, so it reads which session the request names. The two read a repeated
// header differently, and the owner must be checked against the session the request is actually served in.
type sessionRequest struct {
	owner     string // who the request is from
	session   string // the session the request names, if it is served in one
	inSession bool   // the handler with sessions serves the request
	refused   bool   // the session belongs to someone else, so the request was not served
}

// ctxKey is the Locals key under which the Fiber handler passes the SDK's handler the copy of a request that
// carries calls. Each call's Fiber context is built from that copy (see call).
type ctxKey struct{}

// ToolHandler is the handler of a tool. It receives the call's context, a Fiber
// context and the client's arguments decoded into In, and returns the result as
// Out.
//
// ctx is the SDK's. Its values are not the call's: in a session, they are those
// of the request that opened the session. Read what earlier middleware set from
// c.
//
// ctx is canceled when the client abandons the call, so a long-running tool can
// stop early. A client in a session cancels a call by sending a message. A
// client on a protocol revision without sessions closes the request instead,
// which is noticed within a few StreamKeepAlive intervals on a streamed response
// and not at all on a response sent in one piece (see Config.Transport).
//
// c belongs to the call. It is built from a copy of the request that carried the
// call (see fiber.CopyCtx), taken when the request reached the handler, and
// has the request's method, path, headers, IP and Locals. c.Context() returns
// the values of the request's context. A tool can read the Locals and headers
// that earlier middleware set, but c is not the request's context:
//
//   - Anything a tool writes to c reaches no response.
//   - The route's params are not set.
//   - A Local holds the request's own value, except for a string, which is
//     copied. The middleware that stored a value may change or release it once
//     the response starts streaming.
//   - session.FromContext(c) is nil: the session middleware gives a copy no
//     session, and a *session.Session in a Local is left out too. Store the
//     values a tool needs of the session in Locals before.
//   - A value a tool stores in a Local is not closed when the tool returns. A
//     request's Locals are closed when the request ends, so close what you store
//     on c yourself.
//   - c is valid only until the tool returns. Do not keep it.
//
// An error is sent to the client as a failed tool result, and so is a panic,
// which is also logged with its stack trace. The status of the response stays
// 200.
type ToolHandler[In, Out any] func(ctx context.Context, c fiber.Ctx, in In) (Out, error)

// Server is an MCP server. Register its tools with Tool or AddTool and mount
// Handler to serve it over HTTP, or call Run to serve it over another
// transport. Register the tools before the app starts.
type Server struct {
	server   *gomcp.Server
	handler  fiber.Handler
	owners   *sessionOwners // nil without Config.SessionOwner
	requests requestIndex
	hook     sync.Once // adds receive to the SDK's server
}

// newOrigins parses Config.AllowedOrigins the way the CORS middleware parses AllowOrigins. It panics on an entry that
// is not an origin, because a mistake there would refuse the pages it was meant to allow, or allow others.
func newOrigins(entries []string) fiber.OriginList {
	allowed, err := fiber.NewOriginList(entries...)
	if err != nil {
		panic("mcp: AllowedOrigins: " + err.Error())
	}
	return allowed
}

// originAllowed reports whether the request on c passes the Origin check, which follows the CSRF middleware. A
// request passes when it has no Origin header, as when it does not come from a browser, when its Origin is the
// scheme, host and port it was sent to, or when its Origin is an allowed origin.
func originAllowed(c fiber.Ctx, allowed fiber.OriginList) bool {
	origin := c.Get(fiber.HeaderOrigin)
	return origin == "" || fiber.IsSameOrigin(c, origin) || allowed.Allows(origin)
}

// ownersSweepAt is how many sessions sessionOwners records before it first looks for sessions that are gone.
const ownersSweepAt = 64

// sessionOwners records who opened each session, on a server with Config.SessionOwner. A session the client deletes
// is removed at once. A session the server closed, such as an idle one, is removed by a sweep, which runs when the
// record has grown to twice its size after the previous sweep.
type sessionOwners struct {
	owner   map[string]string // by session ID
	mu      sync.Mutex
	sweepAt int
}

// bind records owner as the owner of session id. live reports whether the server still has a given session.
func (o *sessionOwners) bind(id, owner string, live func(id string) bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.owner) >= max(o.sweepAt, ownersSweepAt) {
		for known := range o.owner {
			if !live(known) {
				delete(o.owner, known)
			}
		}
		o.sweepAt = 2 * len(o.owner)
	}
	o.owner[id] = owner
}

// owns reports whether owner may use session id: either owner opened it, or the record does not have the session,
// in which case refusing it is left to the SDK.
func (o *sessionOwners) owns(id, owner string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	known, ok := o.owner[id]
	return !ok || known == owner
}

// forget removes session id from the record once the session has ended.
func (o *sessionOwners) forget(id string) {
	o.mu.Lock()
	delete(o.owner, id)
	o.mu.Unlock()
}

// liveSessions returns a function that reports whether the SDK's server still has a session. It reads the server's
// sessions the first time it is called.
func (s *Server) liveSessions() func(id string) bool {
	var ids map[string]struct{}
	return func(id string) bool {
		if ids == nil {
			ids = map[string]struct{}{}
			for session := range s.server.Sessions() {
				ids[session.ID()] = struct{}{}
			}
		}
		_, ok := ids[id]
		return ok
	}
}

// requestIndex maps the name the middleware gave a request served in a session to what the request's calls need
// from it, for as long as the request is being answered. The SDK runs a session's tools on the context of the
// request that opened the session, not on that of the request carrying the call, so the context cannot lead a call
// to its request. The SDK does hand the tool the carrying request's headers, which is where the name is (see
// requestHeader).
type requestIndex struct {
	m  map[string]*requestEntry
	mu sync.Mutex
}

// requestEntry holds what a request's tool calls need from it, taken when the SDK's handler started on the request,
// and counts the calls the SDK is running for it. A requestEntry must not be copied after its first use.
type requestEntry struct {
	ctx context.Context //nolint:containedctx // the context the SDK's handler was given, for c.Context() of a call
	// serving ends when the server shuts down, which ctx does not. It is nil for a connection that Run serves.
	serving context.Context //nolint:containedctx // only watched while the request is served
	from    *fiber.CtxCopy  // the request's copy, taken when it reached the handler, which call contexts are built from
	index   *requestIndex   // the index of the server answering the request, which counts the calls
	calls   sync.WaitGroup
	ended   bool // the request has been answered, so no more calls are counted on it
	// lasting is set for the entry of a connection that Run serves. It is there for as long as the connection's
	// messages are handled, so a notification has a call too.
	lasting bool
}

// begin adds e to the index and returns the name it is indexed under. The name is random and cannot be guessed. The
// middleware drops a name a client sent to its own handler, but an app may serve the same SDK server with another
// Streamable HTTP handler, whose clients' headers reach entryOf as they were sent: a client that could guess the name
// of a request, as it could a count, would get that request's Fiber context for its own call. A random name is also
// unique across all servers, two of which may serve the same SDK server. Each then looks a name up and finds only its
// own requests.
func (i *requestIndex) begin(e *requestEntry) string {
	name := rand.Text()
	i.mu.Lock()
	i.m[name] = e
	i.mu.Unlock()
	return name
}

// take returns the entry indexed under name and counts a call on it.
func (i *requestIndex) take(name string) (*requestEntry, bool) {
	i.mu.Lock()
	e, ok := i.m[name]
	if ok {
		e.calls.Add(1)
	}
	i.mu.Unlock()
	return e, ok
}

// hold counts a call on e, an entry a call found in its own context, unless the request has been answered.
func (i *requestIndex) hold(e *requestEntry) bool {
	i.mu.Lock()
	ok := !e.ended
	if ok {
		e.calls.Add(1)
	}
	i.mu.Unlock()
	return ok
}

// end stops e from taking new calls, removes it from the index if name is not empty, and waits for the calls counted
// on it. The request's copy, which call contexts are built from, is released after end returns, so every call must
// have returned by then, including one the SDK keeps running after the request's context is canceled.
func (i *requestIndex) end(name string, e *requestEntry) {
	i.mu.Lock()
	e.ended = true
	delete(i.m, name)
	i.mu.Unlock()
	e.calls.Wait()
}

// entryOf returns the entry of the request that carried req, a message the SDK is handling on ctx, and counts a call
// on it. A request served in a session is found by the name the middleware gave it. A request served without a
// session is found in ctx, which is then the request's own context.
//
// A notification that a request carried has no entry. The SDK handles it once it has answered the request, usually
// after the request has ended. A call counted on the entry of a request that happened not to have ended yet would
// hold the request's answer back until the notification's handler returned.
func (s *Server) entryOf(ctx context.Context, req gomcp.Request) (*requestEntry, bool) {
	notification := !req.GetID().IsValid()
	// A message that came over another transport connected through MCP has no request. One over a transport that Run
	// serves has none either, and finds the entry Run made in ctx.
	if extra := req.GetExtra(); extra != nil {
		if name := extra.Header.Get(requestHeader); name != "" {
			if notification {
				return nil, false
			}
			return s.requests.take(name)
		}
	}
	e, ok := ctx.Value(entryKey{}).(*requestEntry)
	if !ok || (notification && !e.lasting) {
		return nil, false
	}
	return e, e.index.hold(e)
}

// call holds the Fiber context of a message the SDK is handling for a request. The context is built from the
// request's copy the first time a handler asks for it and released once the message has been handled. It belongs to
// the call alone. Once the SDK starts streaming the response, the Fiber handler returns while the call keeps running,
// and the handlers in front carry on with the request's own context, which then goes back to the pool.
type call struct {
	entry    *requestEntry
	c        fiber.Ctx
	giveBack func()
	mu       sync.Mutex
	done     bool // the message has been handled, so no handler may use the context anymore
}

// ctx returns the call's Fiber context, unless the message has already been handled.
func (k *call) ctx() (fiber.Ctx, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.done {
		return nil, false
	}
	if k.c == nil {
		k.c, k.giveBack = k.entry.from.Ctx()
		k.c.SetContext(k.entry.ctx)
	}
	return k.c, true
}

// release releases the call's Fiber context, if a handler asked for one.
func (k *call) release() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.done = true
	if k.c != nil {
		k.giveBack()
		k.c, k.giveBack = nil, nil
	}
}

// receive is the SDK middleware the server runs every incoming request through. When a message arrived with a
// request to a Fiber app, receive puts its call in the message's context, where FromContext finds it, and releases
// the call's Fiber context after the handler and any middleware the app added around it have returned.
//
// A panic in any of those is answered with an error, as the recover middleware does for a Fiber handler. The SDK
// runs handlers on its own goroutines, where an unrecovered panic would take the process down. A panic in a tool
// call is answered with a failed tool result, like an error returned by the tool.
func (s *Server) receive(next gomcp.MethodHandler) gomcp.MethodHandler {
	//nolint:nonamedreturns // the recover sets them
	return func(ctx context.Context, method string, req gomcp.Request) (result gomcp.Result, err error) {
		// Deferred first so that it covers every path below, including a message that came with no request of the
		// app, and runs last, so that a panic in the release is answered too.
		defer func() {
			if rec := recover(); rec != nil {
				result, err = recovered(method, req, rec)
			}
		}()
		if _, given := ctx.Value(callKey{}).(*call); given {
			return next(ctx, method, req) // another server serving the same SDK server already set the call
		}
		e, ok := s.entryOf(ctx, req)
		if !ok {
			return next(ctx, method, req)
		}
		defer e.calls.Done()
		k := &call{entry: e}
		defer k.release()
		if method == listenMethod && e.serving != nil {
			// A shutdown waits for a call to finish, but this one would go on for as long as the client listens.
			listening, cancel := context.WithCancel(ctx)
			defer cancel()
			stop := context.AfterFunc(e.serving, cancel) //nolint:contextcheck // the one that ends with the server
			defer stop()
			ctx = listening
		}
		return next(context.WithValue(ctx, callKey{}, k), method, req)
	}
}

// recoverHandler is the SDK middleware New adds to the server. It answers a panic in a handler from the start, also
// for a call over a transport connected through MCP before the first request has added receive, which comes late so
// that it wraps the app's own middleware.
func recoverHandler(next gomcp.MethodHandler) gomcp.MethodHandler {
	//nolint:nonamedreturns // the recover sets them
	return func(ctx context.Context, method string, req gomcp.Request) (result gomcp.Result, err error) {
		defer func() {
			if rec := recover(); rec != nil {
				result, err = recovered(method, req, rec)
			}
		}()
		return next(ctx, method, req)
	}
}

// recovered logs rec, what a middleware recovered of a panic in what it ran, with the stack trace, and returns the
// answer the client gets (see panicked).
func recovered(method string, req gomcp.Request, rec any) (gomcp.Result, error) {
	log.Errorw("panic recovered in MCP handler", "method", method, "panic", rec, "stack", string(debug.Stack()))
	return panicked(method, req)
}

// panicked returns the answer to req, a message of the given method whose handler panicked. A notification gets
// nothing, because it has no answer. A tool call gets a failed tool result, and any other request gets an error.
// None of them tells the client more than that the handler panicked.
func panicked(method string, req gomcp.Request) (gomcp.Result, error) {
	switch {
	case !req.GetID().IsValid():
		return nil, nil //nolint:nilnil // a notification is answered with neither
	case method == "tools/call":
		result := new(gomcp.CallToolResult)
		result.SetError(errToolPanicked)
		return result, nil
	default:
		return nil, errHandlerPanicked
	}
}

// FromContext returns the Fiber context of the call that a handler of the SDK's server is running for. It works for
// a tool, resource or prompt registered on Server.MCP, and for a middleware added to that server before the app
// starts, for the requests it runs for. ctx is the context the handler was given. The Fiber context is the one
// ToolHandler describes, and it is valid until the handler or middleware returns.
//
// FromContext reports false for a context that is not a handler's, for a message that did not arrive through a
// request to a Fiber app, such as one over another transport connected through Server.MCP, and for a notification,
// which the SDK handles after it has answered the request that carried it. A message over a transport that
// Server.Run serves has the context Run describes.
func FromContext(ctx context.Context) (fiber.Ctx, bool) {
	_, c, ok := callOf(ctx)
	return c, ok
}

// callOf returns the call that ctx carries and its Fiber context. It reports false unless ctx belongs to a message
// that arrived with a request to a Fiber app and is still being handled.
func callOf(ctx context.Context) (*call, fiber.Ctx, bool) {
	k, ok := ctx.Value(callKey{}).(*call)
	if !ok {
		return nil, nil, false
	}
	c, ok := k.ctx()
	return k, c, ok
}

// dropRequestName removes from the request on c a header in which a client named the request. Only the middleware
// names requests (see requestHeader), and tools must not see a name a client sent. An app that does not normalize
// header names treats the header in a different case as a different header, so every case is looked for.
func dropRequestName(c fiber.Ctx) {
	header := &c.Request().Header
	header.Del(requestHeader)
	if !c.App().Config().DisableHeaderNormalizing {
		return
	}
	var name []byte
	for found := true; found; {
		found = false
		for key := range header.All() {
			if utils.EqualFold(utils.UnsafeString(key), requestHeader) {
				name, found = append(name[:0], key...), true
				break
			}
		}
		if found {
			header.DelBytes(name)
		}
	}
}

// cloneStringLocals replaces every string among the Locals of ctx with a copy of its own. The SDK keeps the context of
// the request that opened a session for as long as the session lives and runs the session's handlers on it, and that
// context answers with the request's Locals. A string read of the request, as c.Get returns one, points into memory
// that fasthttp reuses, so such a handler would read there what a later request, perhaps of another user, sent. A value
// under a key that cannot be compared is left as it is: nothing can look it up, and replacing it would panic.
func cloneStringLocals(ctx *fasthttp.RequestCtx) {
	ctx.VisitUserValuesAll(func(key, value any) {
		if s, ok := value.(string); ok && reflect.ValueOf(key).Comparable() {
			ctx.SetUserValue(key, utils.CopyString(s)) // replaces the value in place
		}
	})
}

// isStateless reports whether a request that names the given protocol version is served without a session. That is
// so for any revision without sessions, whatever the request's method, because a client on such a revision has no
// stream to open and no session to end. A version is the date of its revision. Anything that does not look like one
// goes to the handler with sessions, which refuses versions it does not know.
func isStateless(version string) bool {
	return len(version) == len(statelessProtocol) && version >= statelessProtocol && version[0] <= '9'
}

// New creates a new MCP server.
func New(config ...Config) *Server {
	cfg := configDefault(config...)
	server := cfg.Server
	if server == nil {
		server = gomcp.NewServer(&gomcp.Implementation{Name: cfg.Name, Version: cfg.Version}, &cfg.Options)
	}
	server.AddReceivingMiddleware(recoverHandler)
	s := &Server{server: server, requests: requestIndex{m: map[string]*requestEntry{}}}
	allowed := newOrigins(cfg.AllowedOrigins)
	if cfg.SessionOwner != nil && !cfg.Transport.Stateless {
		s.owners = &sessionOwners{owner: map[string]string{}}
	}
	getServer := func(*http.Request) *gomcp.Server { return s.server }
	// A request on a revision without sessions goes to a stateless SDK handler, the only kind that accepts it. Every
	// other request goes to an SDK handler with sessions, unless sessions are turned off.
	opts := cfg.Transport
	opts.Stateless, opts.PropagateRequestCancellation = true, true
	stateless := gomcp.NewStreamableHTTPHandler(getServer, &opts)
	var sessions *gomcp.StreamableHTTPHandler
	if !cfg.Transport.Stateless {
		opts = cfg.Transport
		opts.SessionTimeout = max(opts.SessionTimeout, 0) // 0 tells the SDK never to close an idle session
		sessions = gomcp.NewStreamableHTTPHandler(getServer, &opts)
	}
	// The SDK keeps the stream of a POST alive itself. It does not do so for the standalone stream, which only a
	// session has.
	keepAlive := cfg.Transport.StreamKeepAlive
	adapted := adaptor.HTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ctx context.Context = newSteadyContext(r.Context())
		// Only the middleware names requests (see requestHeader). The Fiber handler below already dropped a name the
		// client sent from the request as the app reads it. This drops it from the request as net/http reads it,
		// which is where a call reads the name, whatever the app made of the header.
		r.Header.Del(requestHeader)
		// The Fiber handler below stores the copy of a request that carries calls. It is released once they return.
		requestCopy, copied := r.Context().Value(ctxKey{}).(*fiber.CtxCopy)
		if copied {
			defer requestCopy.Release()
		}
		transport, inSession := stateless, false
		if sessions != nil && !isStateless(r.Header.Get(protocolHeader)) {
			transport, inSession = sessions, true
		}
		if sr, owned := r.Context().Value(ownerKey{}).(*sessionRequest); owned && inSession {
			sr.inSession, sr.session = true, r.Header.Get(sessionHeader)
			if !s.owners.owns(sr.session, sr.owner) {
				sr.refused = true
				return // the Fiber handler answers the request
			}
		}
		switch {
		case r.Method == http.MethodPost: // only POST requests carry tool calls
			// The context ends when the handler returns, as a net/http server's does. The SDK counts on that: the
			// goroutine that keeps a POST's stream alive runs until the request's context ends, and would otherwise
			// stay, with the request's context, for a StreamKeepAlive after every request answered in a session.
			//
			// It does not end when the app shuts down, where fasthttp marks every request done at once: the SDK would drop
			// the answer of a call that is running, which the shutdown waits for (see receive for the one it does not).
			serving := ctx
			requestCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
			defer cancel()
			ctx = requestCtx
			if !inSession {
				// A client served without a session abandons a call by closing the request. The write that then
				// fails cancels the context, and the SDK cancels the request's calls.
				w = &cancelWriter{ResponseWriter: w, cancel: cancel}
			}
			if copied {
				e := &requestEntry{from: requestCopy, index: &s.requests, serving: serving}
				name := ""
				if inSession {
					e.ctx = ctx
					name = s.requests.begin(e)
					r.Header.Set(requestHeader, name)
				} else {
					ctx = context.WithValue(ctx, entryKey{}, e)
					e.ctx = ctx
				}
				defer s.requests.end(name, e)
			}
		case r.Method == http.MethodGet && inSession && keepAlive > 0:
			streamCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			kw := newKeepAliveWriter(w, keepAlive, cancel)
			defer kw.finish()
			if r.Header.Get(lastEventHeader) != "" {
				kw.resume()
			}
			w, ctx = kw, streamCtx
		default:
		}
		transport.ServeHTTP(w, r.WithContext(ctx)) //nolint:contextcheck // the request's own context, made stable
	}))
	// The SDK refuses a body over this limit, but only once it reads it. The adaptor reads the body first, and in an
	// app that streams request bodies it reads up to the app's BodyLimit, which may be larger (see limitBody).
	bodyLimit := cfg.Transport.MaxRequestBodyBytes
	if bodyLimit == 0 {
		bodyLimit = gomcp.DefaultMaxRequestBodyBytes
	}
	s.handler = func(c fiber.Ctx) error {
		if !originAllowed(c, allowed) {
			return ErrOriginNotAllowed
		}
		if bodyLimit > 0 {
			// The app's BodyLimit holds as well when it is the smaller one. fasthttp does not apply it to a streamed
			// body that declares no length, and the adaptor, which does, finds a body that limitBody has read already.
			limit := bodyLimit
			if appLimit := int64(c.App().Server().MaxRequestBodySize); appLimit > 0 {
				limit = min(limit, appLimit)
			}
			if err := limitBody(c.Request(), limit); err != nil {
				return err
			}
		}
		// The middleware is added with the first request, not in New, so that it wraps any middleware the app added
		// to the SDK's server in the meantime. The SDK runs the middleware added last first, so the app's middleware
		// then finds the call in its context.
		s.hook.Do(func() { s.server.AddReceivingMiddleware(s.receive) })
		dropRequestName(c)
		// A request in a session may come only from the session's owner. A request outside a session either opens
		// one, which the SDK names in the response, or is refused by the SDK. The SDK's handler reports which it is
		// (see sessionRequest). The owner is copied here, and the session's name below, because either may point
		// into the request, which fasthttp reuses.
		var sr *sessionRequest
		if s.owners != nil {
			sr = &sessionRequest{owner: utils.CopyString(cfg.SessionOwner(c))}
		}
		// The copy is made last so that it has every Local of the request, including any that SessionOwner stored.
		if c.Method() == fiber.MethodPost { // only POST requests carry calls
			if sessions != nil && c.Get(sessionHeader) == "" && !isStateless(c.Get(protocolHeader)) {
				cloneStringLocals(c.RequestCtx()) // the request may open a session, which keeps its context
			}
			c.Locals(ctxKey{}, fiber.CopyCtx(c))
		}
		if sr == nil {
			return adapted(c)
		}
		c.Locals(ownerKey{}, sr)
		err := adapted(c)
		switch {
		case sr.refused:
			return ErrSessionOwner
		case !sr.inSession:
		case sr.session == "":
			if opened := c.GetRespHeader(sessionHeader); opened != "" {
				s.owners.bind(utils.CopyString(opened), sr.owner, s.liveSessions())
			}
		case c.Method() == fiber.MethodDelete && c.Response().StatusCode() < fiber.StatusMultipleChoices:
			s.owners.forget(sr.session)
		default:
		}
		return err
	}
	return s
}

// steadyContext is the context of the request that the SDK's handler receives. The SDK leaves goroutines reading that
// context after the handler has returned, and it keeps the context of the request that opened a session for as long
// as the session lives. The context the adaptor gives a request answers Done, Deadline and Err from the fasthttp
// request, and fasthttp reuses that request for the next one once the handler returns. A net/http server's context
// has no such problem, because it is simply canceled when the handler returns. steadyContext reads Done and Deadline
// once, while the request is current, and answers from those values afterwards. fasthttp ends it when the server shuts
// down, which ends a session's standalone stream. The context of a POST is not ended by that (see New).
type steadyContext struct {
	context.Context //nolint:containedctx // it must keep answering Value once its request is recycled
	done            <-chan struct{}
	deadline        time.Time
	hasDeadline     bool
}

// newSteadyContext reads Done and Deadline from ctx, which must be the context of a request that is still current.
func newSteadyContext(ctx context.Context) steadyContext {
	deadline, hasDeadline := ctx.Deadline()
	return steadyContext{Context: ctx, done: ctx.Done(), deadline: deadline, hasDeadline: hasDeadline}
}

func (c steadyContext) Done() <-chan struct{} { return c.done }

func (c steadyContext) Deadline() (time.Time, bool) { return c.deadline, c.hasDeadline }

func (c steadyContext) Err() error {
	select {
	case <-c.done:
		return context.Canceled
	default:
		return nil
	}
}

// cancelWriter writes the response to a request served without a session. A client of such a request abandons a
// call by closing the request. net/http's server notices that while reading the connection and cancels the request's
// context, but fasthttp notices a client that left only when a write fails, so a failed write cancels the context
// here. The SDK writes a comment to a stream that has carried nothing for StreamKeepAlive, so a client that left a
// stream is noticed within a few of those intervals. A client waiting for a response the SDK writes in one piece, as
// with JSONResponse, is not noticed.
type cancelWriter struct {
	http.ResponseWriter
	cancel context.CancelFunc
}

func (w *cancelWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if err != nil {
		w.cancel()
	}
	return n, err //nolint:wrapcheck // the writer's own, as the SDK reads it
}

// Flush flushes the response. The SDK calls it on the writer it was given.
func (w *cancelWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// keepAliveWriter writes a stream that a session's client opened with a GET: the standalone stream, or the stream of a
// call that the client resumes. The SDK leaves both silent until it has a message for the client. Whenever the stream
// has carried nothing for interval, keepAliveWriter writes a comment, which clients ignore.
//
// net/http's server notices a client that left while reading the connection and cancels the request's context, which
// ends the SDK's handler for the stream. fasthttp notices only when a write fails, so a failed write cancels the
// context here. Without that, a client that left without a DELETE would leave its stream behind, holding a goroutine,
// the request and its connection, and keeping its session from opening another stream. The comments start once the
// SDK has flushed the stream, which commits its status, or with resume.
type keepAliveWriter struct {
	http.ResponseWriter
	last     time.Time // when the stream was last written to
	cancel   context.CancelFunc
	stop     chan struct{} // closed once the SDK's handler has returned
	done     chan struct{} // closed once the comments have stopped
	header   http.Header   // the map the SDK sets the header of a resumed stream in, nil for another (see resume)
	interval time.Duration
	mu       sync.Mutex // keeps a comment from landing inside an event, which the SDK writes in one call
	started  bool       // the comments have started
	// committed is set once a resumed stream has its header, which nothing changes from then on.
	committed bool
}

func newKeepAliveWriter(w http.ResponseWriter, interval time.Duration, cancel context.CancelFunc) *keepAliveWriter {
	return &keepAliveWriter{ResponseWriter: w, cancel: cancel, stop: make(chan struct{}), done: make(chan struct{}), interval: interval}
}

// resume starts the comments of a stream the client resumes, before the SDK's handler runs. The SDK flushes such a
// stream only with an event, and there may be none to replay until the call returns. Its handler returns at once when
// it refuses the request, so one still running after an interval is waiting for an event, and the first comment then
// commits the status and the header the SDK gives a stream. The SDK sets its own header without a lock, so until one is
// committed it gets a map that the comments do not touch.
func (w *keepAliveWriter) resume() {
	w.header = http.Header{}
	maps.Copy(w.header, w.ResponseWriter.Header())
	w.start()
}

// start starts the comments. Once the SDK's handler runs, w.mu must be held.
func (w *keepAliveWriter) start() {
	w.started = true
	w.last = time.Now()
	go w.keepAlive()
}

// Header returns the header of the response, which on a resumed stream is the SDK's own map (see resume).
func (w *keepAliveWriter) Header() http.Header {
	if w.header != nil {
		return w.header
	}
	return w.ResponseWriter.Header()
}

// commit gives the response the header the SDK set on a resumed stream, unless one is committed. w.mu must be held.
func (w *keepAliveWriter) commit() {
	if w.header == nil || w.committed {
		return
	}
	w.committed = true
	header := w.ResponseWriter.Header()
	clear(header)
	maps.Copy(header, w.header)
}

// WriteHeader sends the status, unless a comment on a resumed stream has committed it.
func (w *keepAliveWriter) WriteHeader(status int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.committed {
		return
	}
	w.commit()
	w.ResponseWriter.WriteHeader(status)
}

func (w *keepAliveWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.commit()
	w.last = time.Now()
	n, err := w.ResponseWriter.Write(p)
	if err != nil {
		w.cancel()
	}
	return n, err //nolint:wrapcheck // the writer's own, as the SDK reads it
}

// Flush flushes the stream and, on its first call, starts the comments.
func (w *keepAliveWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.commit()
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
	if !w.started {
		w.start()
	}
}

// keepAlive writes a comment whenever the stream has carried nothing for interval. It stops when a write fails, which
// cancels the request's context, or when the SDK's handler has returned.
func (w *keepAliveWriter) keepAlive() {
	defer close(w.done)
	timer := time.NewTimer(w.interval)
	defer timer.Stop()
	for {
		select {
		case <-w.stop:
			return
		case <-timer.C:
		}
		w.mu.Lock()
		wait := w.interval - time.Since(w.last)
		if wait <= 0 {
			if w.header != nil && !w.committed {
				w.committed = true
				header := w.ResponseWriter.Header()
				header.Set("Content-Type", "text/event-stream")
				header.Set("Cache-Control", "no-cache, no-transform")
				header.Set("Connection", "keep-alive")
			}
			if _, err := io.WriteString(w.ResponseWriter, ":\n\n"); err != nil {
				w.mu.Unlock()
				w.cancel()
				return
			}
			if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
				flusher.Flush()
			}
			w.last = time.Now()
			wait = w.interval
		}
		// The timer is reset before a later write can move last, so it never fires later than interval after a write.
		timer.Reset(wait)
		w.mu.Unlock()
	}
}

// finish stops the comments and waits for one that is being written. Nothing may write to the stream after the SDK's
// handler has returned, because the writer then belongs to the next request.
func (w *keepAliveWriter) finish() {
	close(w.stop)
	w.mu.Lock()
	started := w.started
	w.mu.Unlock()
	if started {
		<-w.done
	}
}

// Tool registers a tool on s that a client can call by name. The JSON field
// tags of In define its input schema, and those of Out its output schema. If a
// client sends arguments that In does not accept, it gets a failed tool result
// and the handler does not run. Tool panics on an invalid name or on a type the
// SDK cannot describe with a schema, as the SDK's AddTool does. For a tool that
// needs more than a name and a description, or the SDK's request or result, see
// AddTool.
func Tool[In, Out any](s *Server, name, description string, h ToolHandler[In, Out]) {
	AddTool(s, &gomcp.Tool{Name: name, Description: description},
		func(ctx context.Context, c fiber.Ctx, _ *gomcp.CallToolRequest, in In) (*gomcp.CallToolResult, Out, error) {
			out, err := h(ctx, c, in)
			if err != nil {
				var zero Out
				return nil, zero, err
			}
			return nil, out, nil
		})
}

// ToolCallHandler is the handler of a tool registered with AddTool. It is the
// handler the SDK's AddTool takes, with the Fiber context a ToolHandler gets:
// it also receives the SDK's request and may return the SDK's result.
//
// The request has what the client sent besides the arguments, such as the
// token a tool reports its progress under and the client's answers to input
// requests, and the session the call belongs to. The result, when it is not
// nil, carries what Out cannot: content such as text and images, a failure the
// tool reports itself, or requests for input from the client. The SDK adds out
// to it as the structured content.
type ToolCallHandler[In, Out any] func(ctx context.Context, c fiber.Ctx, req *gomcp.CallToolRequest, in In) (*gomcp.CallToolResult, Out, error)

// AddTool registers on s a tool with the SDK's definition, which says more
// than Tool takes: a title, annotations, schemas of your own. Its handler is a
// ToolCallHandler. In and Out define the schemas the definition leaves out, as
// they do for Tool, and AddTool panics where the SDK's AddTool does.
func AddTool[In, Out any](s *Server, t *gomcp.Tool, h ToolCallHandler[In, Out]) {
	gomcp.AddTool(s.server, t, func(ctx context.Context, req *gomcp.CallToolRequest, in In) (*gomcp.CallToolResult, Out, error) {
		// The server's middleware answers a panic in h and releases the context (see receive).
		c, ok := FromContext(ctx)
		if !ok {
			var zero Out
			return nil, zero, ErrNoContext
		}
		return h(ctx, c, req, in)
	})
}

// ResourceHandler is the handler of a resource, or of the resources of a template. It receives the call's context, a
// Fiber context like the one a ToolHandler gets, and the SDK's request, and returns the contents of the resource the
// request names.
type ResourceHandler func(ctx context.Context, c fiber.Ctx, req *gomcp.ReadResourceRequest) (*gomcp.ReadResourceResult, error)

// PromptHandler is the handler of a prompt. It receives the call's context, a Fiber context like the one a
// ToolHandler gets, and the SDK's request, and returns the prompt's messages.
type PromptHandler func(ctx context.Context, c fiber.Ctx, req *gomcp.GetPromptRequest) (*gomcp.GetPromptResult, error)

// Resource registers a resource on s that a client can read by its URI. It panics on a URI that is invalid or not
// absolute, as the SDK's AddResource does. If h returns an error, the client's request fails with that error. If h
// panics, the panic is logged with its stack trace and the client is told only that the handler panicked.
func Resource(s *Server, r *gomcp.Resource, h ResourceHandler) {
	s.server.AddResource(r, readWith(h))
}

// ResourceTemplate registers on s the resources that a client can read by a URI matching the template. It panics on
// a template that is invalid or not absolute, as the SDK's AddResourceTemplate does.
func ResourceTemplate(s *Server, t *gomcp.ResourceTemplate, h ResourceHandler) {
	s.server.AddResourceTemplate(t, readWith(h))
}

// readWith returns an SDK resource handler that runs h with the call's Fiber context.
func readWith(h ResourceHandler) gomcp.ResourceHandler {
	return func(ctx context.Context, req *gomcp.ReadResourceRequest) (*gomcp.ReadResourceResult, error) {
		c, ok := FromContext(ctx)
		if !ok {
			return nil, ErrNoContext
		}
		return h(ctx, c, req)
	}
}

// Prompt registers a prompt on s that a client can get by its name. If h returns an error, the client's request
// fails with that error, and a panic in h is handled as it is for a resource.
func Prompt(s *Server, p *gomcp.Prompt, h PromptHandler) {
	s.server.AddPrompt(p, func(ctx context.Context, req *gomcp.GetPromptRequest) (*gomcp.GetPromptResult, error) {
		c, ok := FromContext(ctx)
		if !ok {
			return nil, ErrNoContext
		}
		return h(ctx, c, req)
	})
}

// Handler returns the Fiber handler that serves the server's Streamable HTTP
// endpoint. It answers every request that reaches it. Register it on the
// endpoint's routes, or with Use to serve every path.
func (s *Server) Handler() fiber.Handler {
	return s.handler
}

// Run serves s over t, a transport that carries no HTTP requests, such as the
// SDK's StdioTransport, in place of the SDK's Server.Run. It returns when the
// client closes the connection or ctx is canceled, as that does. Canceling ctx
// does not cancel a call that is running: Run returns once that call has.
//
// The handlers that Tool and the other helpers registered answer a call over t
// as they answer one over HTTP. No request carried the call, so the Fiber
// context each gets is one of app that holds none: it has no headers and no
// Locals, since no middleware of the app ran, and its address is not a
// client's. c.App() is app, and c.Context() has the values of ctx. FromContext
// returns that context for any other handler of the SDK's server.
//
// A handler that reads what a middleware set, such as the user that the
// authentication stored in a Local, finds nothing there. Over stdio the client
// is the process that started the app, so decide in the handler what such a
// caller may do.
func (s *Server) Run(ctx context.Context, app *fiber.App, t gomcp.Transport) error {
	s.hook.Do(func() { s.server.AddReceivingMiddleware(s.receive) })
	c := app.AcquireCtx(new(fasthttp.RequestCtx))
	blank := fiber.CopyCtx(c)
	app.ReleaseCtx(c)
	defer blank.Release()
	e := &requestEntry{ctx: ctx, from: blank, index: &s.requests, lasting: true}
	// The SDK's Run returns once the calls it served have. The entry is ended all the same before the copy those
	// calls read is released, which waits for any call that was left running.
	defer s.requests.end("", e)
	// The SDK handles every message of the connection on a context made of this one, where entryOf finds the entry.
	//nolint:wrapcheck // the SDK's own error, as its Run returns it
	return s.server.Run(context.WithValue(ctx, entryKey{}, e), t)
}

// MCP returns the SDK's server that the handler serves. Use it to register
// anything this package does not wrap: a tool with the SDK's own definition and
// result types, a handler for another kind of request, or a middleware. A
// handler registered on it gets its call's Fiber context from FromContext.
func (s *Server) MCP() *gomcp.Server {
	return s.server
}

// failedBody is the body stream of a request whose body limitBody gave up on. Part of that body is read, so a later
// read must not take the rest for the body.
type failedBody struct {
	err error
}

func (f failedBody) Read([]byte) (int, error) { return 0, f.err }

// limitBody applies limit, the smaller of the transport's limit and the app's BodyLimit, to the body of req before
// the adaptor reads it. A body declared over the limit is refused with 413 before anything reads it. A streamed body
// that declares no length, as a chunked one, is read here up to the limit and refused with 413 past it, or with 400
// if it cannot be read. A body the server has read already is within the app's BodyLimit and is left to the SDK.
func limitBody(req *fasthttp.Request, limit int64) error {
	if int64(req.Header.ContentLength()) > limit {
		return fiber.ErrRequestEntityTooLarge
	}
	if !req.IsBodyStream() || req.Header.ContentLength() >= 0 {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(req.BodyStream(), min(limit, math.MaxInt64-1)+1))
	switch {
	case int64(len(body)) > limit:
		err = fiber.ErrRequestEntityTooLarge
	case err != nil:
		if _, ok := errors.AsType[*fiber.Error](err); !ok { // a stream that fails with a status keeps it
			err = fiber.ErrBadRequest
		}
	default:
		req.SetBodyRaw(body) // closes the stream, which is read to its end
		return nil
	}
	req.SetBodyStream(failedBody{err: err}, req.Header.ContentLength())
	return err
}
