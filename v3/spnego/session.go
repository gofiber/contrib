package spnego

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/jcmturner/gokrb5/v8/credentials"
)

// sessionKey is the key under which gokrb5 stores credentials in a session. With the same key
// and encoding, sessions survive an upgrade.
const sessionKey = "github.com/jcmturner/gokrb5/v8/sessionCredentials"

// Matched in sessionRequest so it stores the constant rather than a view into
// fasthttp's pooled buffer, without allocating a copy.
const (
	schemeHTTP  = "http"
	schemeHTTPS = "https"

	protocolHTTP11 = "HTTP/1.1"
	protocolHTTP10 = "HTTP/1.0"
)

// resume returns the identity of the session that a request belongs to, or nil. A session is
// valid for as long as the ticket that began it.
func (a attempt) resume(req *http.Request) *credentials.Credentials {
	stored, err := a.cfg.SessionManager.Get(req, sessionKey)
	if err != nil || len(stored) == 0 {
		return nil
	}
	identity := new(credentials.Credentials)
	if identity.Unmarshal(stored) != nil || !identity.Authenticated() || a.permits(identity) != nil {
		return nil
	}
	if until := identity.ValidUntil(); !until.IsZero() && nowOr(a.nowFn).Sub(until) > a.skew {
		return nil
	}
	return identity
}

// agree reports whether a session and a ticket name the same client with the same groups.
// Applications use both, and a newer ticket may have others.
func agree(session, ticket *credentials.Credentials) bool {
	return session.CName().Equal(ticket.CName()) && session.UserName() == ticket.UserName() && session.Domain() == ticket.Domain() &&
		slices.Equal(session.GetADCredentials().GroupMembershipSIDs, ticket.GetADCredentials().GroupMembershipSIDs)
}

// startSession stores an identity and passes on the headers that the manager has set, usually
// a cookie. If the session cannot be stored, the headers are dropped.
func (a attempt) startSession(req *http.Request, identity *credentials.Credentials) *fault {
	recorder := &responseRecorder{headers: http.Header{}}
	stored, err := identity.Marshal()
	if err == nil {
		err = a.cfg.SessionManager.New(recorder, req, sessionKey, stored)
	}
	if err != nil {
		err = foreign{err}
		if a.cfg.Log != nil {
			a.cfg.Log.Printf("SPNEGO could not create new session: %s", printable(err.Error()))
		}
		return &fault{kind: ErrSPNEGOHandlerFailed, cause: fmt.Errorf("session not stored: %w", err)}
	}
	for key, values := range recorder.headers {
		for _, value := range values {
			a.ctx.Response().Header.Add(key, value)
		}
	}
	a.trace(a.ctx, "%s %s@%s - SPNEGO new session (%s) created",
		printableName(identity.UserName()), printableName(identity.Domain()), identity.SessionID())
	return nil
}

// keepPrivate runs the rest of the chain for a client that is in by its session. Shared caches
// store no response to a request with an Authorization header unless told to, RFC 9111 section
// 3.5, but the requests of a session do not need one.
func keepPrivate(ctx fiber.Ctx) error {
	// For a cache behind this middleware, which stores the response before Next returns.
	ctx.Vary(fiber.HeaderCookie)
	err := ctx.Next()
	if ctx.RequestCtx().LastTimeoutErrorResponse() != nil {
		// After a timeout, the response belongs to the handler, which may still be writing it. If the
		// timeout was in an app that the handler ran on this request, only that app's Ctx is abandoned.
		ctx.Abandon()
		return err
	}
	// Not earlier, because static and SendFile only set their MaxAge if there is no policy yet.
	ctx.Append(fiber.HeaderCacheControl, "private")
	return err
}

// responseRecorder is the http.ResponseWriter a session manager gets. Only the
// headers count: the status and the body belong to the handler the request is
// being authenticated for.
type responseRecorder struct{ headers http.Header }

func (r *responseRecorder) Header() http.Header { return r.headers }

func (*responseRecorder) WriteHeader(int) {}

func (*responseRecorder) Write(b []byte) (int, error) { return len(b), nil }

// Flush exists so a session manager asserting w.(http.Flusher) does not panic.
func (*responseRecorder) Flush() {}

// sessionRequest builds the net/http request a session manager inspects,
// avoiding adaptor.ConvertRequest. Its strings are copied out of fasthttp's
// pooled buffer, because a manager can outlive that.
func sessionRequest(ctx fiber.Ctx) *http.Request {
	fasthttpCtx := ctx.RequestCtx()
	header := make(http.Header, 2)
	if auth := ctx.Get(fiber.HeaderAuthorization); auth != "" {
		header.Set(fiber.HeaderAuthorization, strings.Clone(auth))
	}
	// Rebuilt from the parsed cookies: fasthttp's Peek returns only the first
	// Cookie line, so a session cookie on a later one would go missing.
	var cookies strings.Builder
	for key, value := range fasthttpCtx.Request.Header.Cookies() {
		// fasthttp parses "Cookie: flag" and "Cookie: =sneaky" alike as an empty
		// key. Neither is lookupable by name, so forwarding either misleads.
		if len(key) == 0 {
			continue
		}
		// After the skip, or a dropped cookie leaves an empty element behind.
		if cookies.Len() > 0 {
			cookies.WriteString("; ")
		}
		cookies.Write(key)
		cookies.WriteByte('=')
		cookies.Write(value)
	}
	if cookies.Len() > 0 {
		header.Set(fiber.HeaderCookie, cookies.String())
	}
	req := &http.Request{
		// Not cloned: Fiber answers this from its own table of constants.
		Method: ctx.Method(),
		// Scheme at most: the path here is not faithfully reconstructible.
		URL:    &url.URL{},
		Header: header,
		// Host, not Hostname: net/http documents this as "host or host:port".
		Host: strings.Clone(ctx.Host()),
		// Not copied: net.Addr.String builds a new string every call.
		RemoteAddr: fasthttpCtx.RemoteAddr().String(),
		TLS:        fasthttpCtx.TLSConnectionState(),
		// net/http guarantees a non-nil Body, and a manager may well hold the
		// usual "defer r.Body.Close()". Nothing to offer, so the empty one.
		Body: http.NoBody,
	}
	// Each arm assigns its own constant, not the matched value: matching does
	// not move a string's bytes out of the request buffer.
	switch scheme := ctx.Scheme(); scheme {
	case schemeHTTP:
		req.URL.Scheme = schemeHTTP
	case schemeHTTPS:
		req.URL.Scheme = schemeHTTPS
	default:
		req.URL.Scheme = strings.Clone(scheme)
	}
	// Same shape and reason. Numbers stated alongside the string, so
	// ProtoAtLeast and Proto never disagree; an unparsable version sets none.
	switch proto := fasthttpCtx.Request.Header.Protocol(); string(proto) {
	case protocolHTTP11:
		req.Proto, req.ProtoMajor, req.ProtoMinor = protocolHTTP11, 1, 1
	case protocolHTTP10:
		req.Proto, req.ProtoMajor, req.ProtoMinor = protocolHTTP10, 1, 0
	default:
		parsed := string(proto)
		if major, minor, ok := http.ParseHTTPVersion(parsed); ok {
			req.Proto, req.ProtoMajor, req.ProtoMinor = parsed, major, minor
		}
	}
	// Skipped when there is nothing to carry, which saves copying the request.
	if requestCtx := requestContext(ctx); requestCtx != req.Context() {
		req = req.WithContext(requestCtx)
	}
	return req
}

// requestContext returns the context for calling the application's store. A custom fiber.Ctx
// may have none.
func requestContext(ctx fiber.Ctx) context.Context {
	if requestCtx := ctx.Context(); requestCtx != nil {
		return requestCtx
	}
	return context.Background()
}
