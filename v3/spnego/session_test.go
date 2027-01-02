package spnego

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	golog "log"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/cache"
	"github.com/gofiber/fiber/v3/middleware/timeout"
	"github.com/jcmturner/goidentity/v6"
	"github.com/jcmturner/gokrb5/v8/credentials"
	"github.com/jcmturner/gokrb5/v8/keytab"
	"github.com/jcmturner/gokrb5/v8/spnego"
	"github.com/jcmturner/gokrb5/v8/types"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// A session holds the identity that a ticket proved, for as long as the ticket is valid.
func TestASessionStandsInForItsTicket(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	var identities []*credentials.Credentials
	sessions := &recordingSessionManager{}
	send := protectedApp(t, Config{
		KeytabLookup:   kdc.lookup,
		SessionManager: sessions,
		OnSuccess: func(_ fiber.Ctx, identity goidentity.Identity) {
			identities = append(identities, identity.(*credentials.Credentials))
		},
	})
	var until time.Time
	request := kdc.forge(t, withLogonInfo(t), func(f *forgery) { until, f.enc.RenewTill = f.enc.EndTime, f.enc.EndTime.Add(24*time.Hour) })
	requireAccepted(t, send(request.header), "testuser1@"+testRealm)
	ctx := send("")
	requireAccepted(t, ctx, "testuser1@"+testRealm)
	require.Empty(t, wwwAuthenticate(ctx))
	require.Len(t, sessions.news, 1, "a session is not started again")
	require.Equal(t, request.header, sessions.news[0].Header.Get(fiber.HeaderAuthorization))
	require.Equal(t, request.header, sessions.gets[0].Header.Get(fiber.HeaderAuthorization))

	require.Len(t, identities, 2)
	for _, identity := range identities {
		require.True(t, identity.Authenticated())
		require.WithinDuration(t, time.Now(), identity.AuthTime(), time.Minute)
		require.True(t, until.Equal(identity.ValidUntil()))
		require.Equal(t, "TEST", identity.GetADCredentials().LogonDomainName)
	}
	require.ElementsMatch(t, identities[0].AuthzAttributes(), identities[1].AuthzAttributes())
	require.Equal(t, identities[0].SessionID(), identities[1].SessionID())
}

// cookieSessions gives every session its own identifier, reads it from a cookie, and accepts
// it from one client address only.
type cookieSessions struct{ saved map[string]savedSession }

type savedSession struct {
	peer     string
	identity []byte
}

func (s *cookieSessions) New(w http.ResponseWriter, r *http.Request, _ string, identity []byte) error {
	if s.saved == nil {
		s.saved = make(map[string]savedSession)
	}
	id := fmt.Sprintf("session-%d", len(s.saved)+1)
	s.saved[id] = savedSession{peerOf(r), identity}
	http.SetCookie(w, &http.Cookie{Name: "sid", Value: id})
	return nil
}

func (s *cookieSessions) Get(r *http.Request, _ string) ([]byte, error) {
	cookie, err := r.Cookie("sid")
	if err != nil || s.saved[cookie.Value].peer != peerOf(r) {
		return nil, http.ErrNoCookie
	}
	return s.saved[cookie.Value].identity, nil
}

func peerOf(r *http.Request) string {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	return host
}

func fromAddress(ip string) func(*fasthttp.RequestCtx) {
	return func(ctx *fasthttp.RequestCtx) { ctx.SetRemoteAddr(&net.TCPAddr{IP: net.ParseIP(ip), Port: 40000}) }
}

func inSession(id string) func(*fasthttp.RequestCtx) {
	return func(ctx *fasthttp.RequestCtx) { ctx.Request.Header.SetCookie("sid", id) }
}

// sessionStarted returns the session identifier in a response, or "".
func sessionStarted(t *testing.T, ctx *fasthttp.RequestCtx) string {
	t.Helper()
	var cookie fasthttp.Cookie
	cookie.SetKey("sid")
	if !ctx.Response.Header.Cookie(&cookie) {
		return ""
	}
	return string(cookie.Value())
}

func as(client ...string) func(*forgery) {
	return func(f *forgery) { f.enc.CName.NameString, f.authenticator.CName.NameString = client, client }
}

// Some clients send a ticket with every request, even if they have a session. It is validated
// like any other: the client gets mutual authentication if it asks for it, RFC 4120 section
// 5.5.1, and nobody who has seen the request can send it again.
func TestCredentialsCountBesideASession(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	var sessions []string
	cfg := Config{
		KeytabLookup: kdc.lookup,
		Storage:      &lossyReplays{},
		OnSuccess: func(_ fiber.Ctx, identity goidentity.Identity) {
			sessions = append(sessions, identity.(*credentials.Credentials).SessionID())
		},
	}
	another := protectedApp(t, cfg)
	cfg.SessionManager = &cookieSessions{}
	send, alice, mallory := protectedApp(t, cfg), fromAddress("192.0.2.7"), fromAddress("203.0.113.66")
	id, request := sessionStarted(t, send(kdc.forge(t).header, alice)), kdc.forge(t, askMutual)
	ctx := send(request.header, alice, inSession(id))
	requireAccepted(t, ctx, "alice@"+testRealm)
	requireAPRep(t, negTokenResp(t, ctx).ResponseToken, request)
	require.Empty(t, sessionStarted(t, ctx), "it goes on")
	require.Equal(t, slices.Repeat(sessions[:1], 2), sessions)
	requireRejected(t, send("", mallory, inSession(id)))
	requireRejected(t, send(request.header, mallory))
	requireRejected(t, another(request.header, mallory))
}

// A ticket is better proof of who sends it than a cookie. An application uses the client's
// name and groups, and groups change. A ticket whose client differs from the session's in
// either begins another session, and neither session is changed.
func TestATicketWithOtherNewsBeginsANewSession(t *testing.T) {
	later := func(f *forgery) { f.enc.EndTime = f.enc.EndTime.Add(time.Hour) }
	for name, tc := range map[string]struct {
		first, next func(*forgery)
		goesOn      bool
	}{
		"nothing new":                           {inGroups(t, "alice", 513, 512), inGroups(t, "alice", 513, 512), true},
		"nothing new, no PAC":                   {honest, honest, true},
		"fewer groups":                          {inGroups(t, "alice", 513, 512), inGroups(t, "alice", 513), false},
		"another group":                         {inGroups(t, "alice", 513, 512), inGroups(t, "alice", 513, 519), false},
		"no groups any more":                    {inGroups(t, "alice", 513, 512), honest, false},
		"another account":                       {inGroups(t, "alice", 513), inGroups(t, "bob", 513), false},
		"another client":                        {honest, as("bob"), false},
		"another realm":                         {honest, from("PARTNER.TEST", ""), false},
		"another name that is written the same": {as("alice", "admin"), as("alice/admin"), false},
	} {
		kdc, alice := newTestKDC(t, testEtype), fromAddress("192.0.2.7")
		var identity *credentials.Credentials
		send := protectedApp(t, Config{
			KeytabLookup:   kdc.lookup,
			SessionManager: &cookieSessions{},
			OnSuccess:      func(_ fiber.Ctx, now goidentity.Identity) { identity = now.(*credentials.Credentials) },
		})
		said := func(ctx *fasthttp.RequestCtx) string {
			require.Equal(t, fiber.StatusOK, ctx.Response.StatusCode(), name)
			return fmt.Sprintf("%s in %v", ctx.Response.Body(), identity.GetADCredentials().GroupMembershipSIDs)
		}
		first := send(kdc.forge(t, tc.first).header, alice)
		before, id := said(first), sessionStarted(t, first)
		ctx := send(kdc.forge(t, tc.next, later).header, alice, inSession(id))
		now, next := said(ctx), sessionStarted(t, ctx)
		require.Equal(t, said(send(kdc.forge(t, tc.next).header, alice)), now, "%s: as without a session", name)
		require.Equal(t, before, said(send("", alice, inSession(id))), "%s: the first goes on", name)
		require.Equal(t, tc.goesOn, next == "", name)
		if !tc.goesOn {
			require.Equal(t, now, said(send("", alice, inSession(next))), name)
		}
	}
}

// A service that cannot load its keytab serves nobody, even with a session, so that the
// failure is noticed. The same goes for requests that cannot be recorded, because anybody who
// sees one could send it again later.
func TestASessionDoesNotStandInForWhatIsLost(t *testing.T) {
	kdc, replays := newTestKDC(t, testEtype), &sharedReplays{}
	var lost, reported error
	send := protectedApp(t, Config{
		KeytabLookup:   func() (*keytab.Keytab, error) { return kdc.keytab, lost },
		SessionManager: &recordingSessionManager{},
		Storage:        replays,
		OnError:        func(_ fiber.Ctx, err error) { reported = err },
	})
	requireAccepted(t, send(kdc.forge(t).header), "alice@"+testRealm)
	lost = errors.New("no such file")
	require.Equal(t, fiber.StatusInternalServerError, send("").Response.StatusCode())
	require.ErrorIs(t, reported, ErrLookupKeytabFailed)
	lost, replays.fails = nil, errors.New("timeout")
	require.Equal(t, fiber.StatusInternalServerError, send(kdc.forge(t).header).Response.StatusCode())
	require.ErrorIs(t, reported, ErrStorageFailed)
	requireAccepted(t, send(""), "alice@"+testRealm)
}

// A session is valid without credentials, so by default it is also valid with unusable ones.
// RFC 9110 section 11.4 has a server SHOULD answer those with 401.
func TestASessionServesInSpiteOfUselessCredentials(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	var reason error
	cfg := Config{KeytabLookup: kdc.lookup, SessionManager: &cookieSessions{}, OnReject: func(_ fiber.Ctx, err error) { reason = err }}
	expired := func(f *forgery) { f.enc.EndTime = time.Now().Add(-time.Hour) }
	for _, strict := range []bool{false, true} {
		if strict {
			cfg = strictly(cfg)
		}
		send, alice := protectedApp(t, cfg), fromAddress("192.0.2.7")
		id := sessionStarted(t, send(kdc.forge(t).header, alice))
		for header, refusal := range map[string]string{
			"": "", "Basic YWxpY2U6c2VjcmV0": "", "Negotiate": "", // ask for no answer
			kdc.forge(t, expired, askMutual).header: "KRB_AP_ERR_TKT_EXPIRED",
			negotiateHeader([]byte("NTLMSSP\x00")):  errNTLM.Error(),
			kdc.forge(t, ntlmFirst).opening(t):      "the beginning of an exchange",
		} {
			reason = nil
			ctx := send(header, alice, inSession(id))
			require.Empty(t, sessionStarted(t, ctx), refusal)
			switch {
			case refusal == "" || !strict:
				requireAccepted(t, ctx, "alice@"+testRealm)
				require.Empty(t, wwwAuthenticate(ctx), refusal)
				require.NoError(t, reason, refusal)
			case reason != nil:
				requireRejected(t, ctx)
				require.ErrorContains(t, reason, refusal)
			default:
				requireContinue(t, ctx, spnego.NegStateRequestMIC, oidKRB5)
			}
		}
	}
}

// Anything that the store returns other than a valid session is ignored, and the request has
// to authenticate.
func TestAnUnusableSessionIsNoSession(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	session := func(authenticated bool, left time.Duration) []byte {
		identity := credentials.NewFromPrincipalName(types.NewPrincipalName(1, "alice"), testRealm)
		identity.SetAuthenticated(authenticated)
		identity.SetValidUntil(time.Now().Add(left))
		stored, err := identity.Marshal()
		require.NoError(t, err)
		return stored
	}
	for name, tc := range map[string]struct {
		sessions *recordingSessionManager
		good     bool
	}{
		"a live one":                {&recordingSessionManager{stored: session(true, time.Hour)}, true},
		"as good as the ticket is":  {&recordingSessionManager{stored: session(true, time.Second-defaultClockSkew)}, true},
		"one past its ticket's end": {&recordingSessionManager{stored: session(true, -time.Second-defaultClockSkew)}, false},
		"none":                      {&recordingSessionManager{}, false},
		"garbage":                   {&recordingSessionManager{stored: []byte("garbage")}, false},
		"one that never was":        {&recordingSessionManager{stored: session(false, time.Hour)}, false},
		"what comes with an error":  {&recordingSessionManager{stored: session(true, time.Hour), onGet: func() error { return errors.New("timeout") }}, false},
	} {
		send := protectedApp(t, Config{KeytabLookup: kdc.lookup, SessionManager: tc.sessions})
		if ctx := send(""); tc.good {
			requireAccepted(t, ctx, "alice@"+testRealm)
		} else {
			require.Equal(t, spnegoBareChallenge, wwwAuthenticate(ctx), name)
			requireAccepted(t, send(kdc.forge(t).header), "alice@"+testRealm)
		}
	}
}

// A shared cache stores no response to a request with an Authorization header unless told to. The
// requests of a session have none, and still one client must not get the page of another.
func TestSharedCachesKeepSessionsApart(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	cfg := Config{KeytabLookup: kdc.lookup, SessionManager: &cookieSessions{}}
	signIn := protectedApp(t, cfg)
	guard, err := New(cfg)
	require.NoError(t, err)
	page := func(c fiber.Ctx) error {
		identity, _ := GetAuthenticatedIdentityFromContext(c)
		return c.SendString(identity.UserName())
	}
	// Like static and SendFile, it only sets a lifetime if there is no policy yet.
	lasting := func(c fiber.Ctx) error {
		if c.GetRespHeader(fiber.HeaderCacheControl) == "" {
			c.Set(fiber.HeaderCacheControl, "max-age=60")
		}
		return page(c)
	}
	// Like proxy, it replaces all headers.
	replacing := func(c fiber.Ctx) error {
		c.Response().Reset()
		return page(c)
	}
	ignoringVary := cache.Config{DisableVaryHeaders: true}
	for name, tc := range map[string]struct {
		chain  []any
		policy string
	}{
		"in front":                  {[]any{cache.New(ignoringVary), guard, lasting}, "max-age=60, private"},
		"in front of other headers": {[]any{cache.New(ignoringVary), guard, replacing}, "private"},
		"behind":                    {[]any{guard, cache.New(), lasting}, "max-age=60, private"},
	} {
		app := fiber.New()
		app.Use(tc.chain...)
		get := func(decorate func(*fasthttp.RequestCtx)) *fasthttp.RequestCtx {
			ctx := &fasthttp.RequestCtx{}
			decorate(ctx)
			app.Handler()(ctx)
			return ctx
		}
		var ctx *fasthttp.RequestCtx
		for _, client := range []string{"alice", "bob"} {
			ctx = signIn(kdc.forge(t, as(client)).header)
			require.Empty(t, ctx.Response.Header.Peek(fiber.HeaderCacheControl), "a request with credentials needs none")
			ctx = get(inSession(sessionStarted(t, ctx)))
			require.Equal(t, client, string(ctx.Response.Body()), name)
		}
		require.Equal(t, tc.policy, string(ctx.Response.Header.Peek(fiber.HeaderCacheControl)), name)
		requireRejected(t, get(fromAddress("192.0.2.7")))
	}
}

// After a timeout, the context and its response belong to the handler, which may still use them.
// That also goes for a timeout in an app that the handler runs on the same request.
func TestALateHandlerKeepsItsResponse(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	cfg := Config{KeytabLookup: kdc.lookup, SessionManager: &recordingSessionManager{}}
	requireAccepted(t, protectedApp(t, cfg)(kdc.forge(t).header), "alice@"+testRealm)
	guard, err := New(cfg)
	require.NoError(t, err)
	over := make(chan struct{})
	defer close(over)
	late := timeout.New(func(fiber.Ctx) error { <-over; return nil }, timeout.Config{Timeout: time.Millisecond})
	inner := fiber.New()
	inner.Use(late)
	behindATimeout := timeout.New(guard, timeout.Config{Timeout: time.Minute})
	runInner := func(c fiber.Ctx) error { inner.Handler()(c.RequestCtx()); return nil }
	for name, chain := range map[string][]any{
		"with another timeout in front":                 {behindATimeout, late},
		"in an app that a handler runs":                 {guard, runInner},
		"in such an app, with another timeout in front": {behindATimeout, runInner},
	} {
		var used fiber.Ctx
		app := fiber.New()
		app.Use(func(c fiber.Ctx) error { used = c; return c.Next() })
		app.Use(chain...)
		ctx := &fasthttp.RequestCtx{}
		app.Handler()(ctx)
		require.NotNil(t, ctx.LastTimeoutErrorResponse(), name)
		require.Empty(t, ctx.Response.Header.Peek(fiber.HeaderCacheControl), name)
		require.True(t, used.IsAbandoned(), name)
	}
}

// Each request with credentials gets one line, in the format that gokrb5 used. The client's
// KDC chooses the name, which must not start a new line or be mistaken for the rest of one.
// The same goes for the name of a Unix socket, which the client chooses.
func TestConfigLogSaysWhatBecameOfARequest(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	var log bytes.Buffer
	sessions := &recordingSessionManager{}
	send := protectedApp(t, Config{KeytabLookup: kdc.lookup, SessionManager: sessions, Log: golog.New(&log, "", 0)})
	line := func(header string, from net.Addr) string {
		log.Reset()
		send(header, func(ctx *fasthttp.RequestCtx) { ctx.SetRemoteAddr(from) })
		return log.String()
	}
	peer, ntlm := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 7), Port: 40000}, negotiateHeader([]byte("NTLMSSP\x00"))
	require.Empty(t, line("", peer), "a request without credentials is not worth a line")
	accepted := line(kdc.forge(t).header, peer)
	var identity credentials.Credentials
	require.NoError(t, identity.Unmarshal(sessions.stored))
	require.Equal(t, "192.0.2.7:40000 alice@"+testRealm+" - SPNEGO new session ("+identity.SessionID()+") created\n"+
		"192.0.2.7:40000 alice@"+testRealm+" - SPNEGO authentication succeeded\n", accepted)
	require.Equal(t, "192.0.2.7:40000 - SPNEGO request served under session "+identity.SessionID()+"\n", line("", peer))

	const imitation = "root@EXAMPLE.TEST - SPNEGO authentication succeeded"
	for name, shown := range map[string]string{
		"müller": "müller", "alice\nroot": `"alice\nroot"`, imitation: `"` + imitation + `"`, `"root"`: `"\"root\""`,
		"al\x9b31mice": `"al\x9b31mice"`, // the start of a control sequence in ISO 8859
	} {
		sessions.stored = nil
		require.Contains(t, line(kdc.forge(t, as(name)).header, peer), "\n192.0.2.7:40000 "+shown+"@"+testRealm+" - SPNEGO authentication succeeded\n")
		sessions.stored = nil
		require.Contains(t, line(kdc.forge(t, from(name, "")).header, peer), "\n192.0.2.7:40000 alice@"+shown+" - SPNEGO authentication succeeded\n")
		sessions.stored = nil
		require.Equal(t, shown+" - SPNEGO validation error: "+errNTLM.Error()+"\n", line(ntlm, &net.UnixAddr{Name: name, Net: "unix"}))
	}
}

// Get may take long. A replay delayed there could arrive after the original request has been
// forgotten, so the time after Get counts. This client's clock is ahead by just less than the
// limit at that time.
func TestARequestIsJudgedByTheTimeAfterTheSessionStore(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	send := protectedApp(t, Config{KeytabLookup: kdc.lookup, SessionManager: &recordingSessionManager{
		onGet: func() error { time.Sleep(100 * time.Millisecond); return nil },
	}})
	made := time.Now().UTC().Add(defaultClockSkew + 50*time.Millisecond)
	requireAccepted(t, send(kdc.forge(t, func(f *forgery) {
		f.authenticator.CTime, f.authenticator.Cusec = made, made.Nanosecond()/1000
	}).header), "alice@"+testRealm)
}

// carriedValueKey is the key of a value that the application keeps in a request's context.
type carriedValueKey struct{}

// customCtx stands for the application's own fiber.Ctx, set with Config's NewCtxFunc.
type customCtx struct{ fiber.Ctx }

func (customCtx) Context() context.Context { return nil }

func (c customCtx) Scheme() string {
	scheme := c.RequestCtx().Request.Header.Peek(fiber.HeaderXForwardedProto)
	return unsafe.String(unsafe.SliceData(scheme), len(scheme))
}

// receive reads a request into the memory of the one before it, as a connection does.
func receive(t *testing.T, ctx *fasthttp.RequestCtx, request string) {
	t.Helper()
	require.NoError(t, ctx.Request.Read(bufio.NewReader(strings.NewReader(request+"\r\n"))))
	ctx.Request.URI() // has memory of its own
	ctx.SetRemoteAddr(&net.TCPAddr{IP: net.IPv4(203, 0, 113, 7), Port: 55123})
}

// passedOn returns the request that a session manager gets, behind a proxy that Fiber trusts.
func passedOn(t *testing.T, ctx *fasthttp.RequestCtx, as func(fiber.Ctx) fiber.Ctx) (got *http.Request) {
	t.Helper()
	app := fiber.New(fiber.Config{TrustProxy: true, TrustProxyConfig: fiber.TrustProxyConfig{Proxies: []string{"203.0.113.7"}}})
	app.All("/*", func(c fiber.Ctx) error {
		got = sessionRequest(as(c))
		return nil
	})
	app.Handler()(ctx)
	require.NotNil(t, got)
	return got
}

func unchanged(c fiber.Ctx) fiber.Ctx { return c }

// The request has no path, because the original cannot be reconstructed reliably. The manager
// may keep it, so its strings must not be in the memory that fasthttp reuses for the next
// request.
func TestASessionManagerGetsTheRequest(t *testing.T) {
	const next = "DELETE /x?y=2 HTTP/1.1\r\nHost: xxx.xxxxxxx.xxx:1111\r\nAuthorization: Negotiate xyz\r\nX-Forwarded-Proto: xxxxx\r\nCookie: xxxxxxx=xxxxxx\r\n"
	application := context.WithValue(context.Background(), carriedValueKey{}, "from the application")
	for scheme, as := range map[string]func(fiber.Ctx) fiber.Ctx{
		"https": func(c fiber.Ctx) fiber.Ctx {
			c.SetContext(application)
			return c
		},
		"other": func(c fiber.Ctx) fiber.Ctx { return customCtx{c} },
	} {
		ctx := &fasthttp.RequestCtx{}
		receive(t, ctx, "PATCH /a%2Fb?q=1 HTTP/1.1\r\nHost: sso.example.com:8443\r\nAuthorization: Negotiate abc\r\nX-Forwarded-Proto: "+scheme+"\r\nCookie: session=abc123\r\n")
		got := passedOn(t, ctx, as)
		receive(t, ctx, next)
		want := &http.Request{
			Method: "PATCH", URL: &url.URL{Scheme: scheme}, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
			Header: http.Header{"Authorization": {"Negotiate abc"}, "Cookie": {"session=abc123"}},
			Host:   "sso.example.com:8443", RemoteAddr: "203.0.113.7:55123", Body: http.NoBody,
		}
		if scheme == "https" {
			want = want.WithContext(application)
		}
		require.Equal(t, want, got)
	}
}

func TestASessionManagerGetsWhatTheClientSent(t *testing.T) {
	for sent, want := range map[string]http.Header{
		"":                                {},
		"Cookie: a=1\r\nCookie: b=2\r\n":  {"Cookie": {"a=1; b=2"}}, // fasthttp only returns the first line
		"Cookie: flag\r\nCookie: b=2\r\n": {"Cookie": {"b=2"}},      // nobody could look up the other one
		"Cookie: a=1\r\nCookie: =sneaky\r\nCookie: b=2\r\n": {"Cookie": {"a=1; b=2"}},
	} {
		ctx := &fasthttp.RequestCtx{}
		receive(t, ctx, "GET / HTTP/1.1\r\nHost: sso.example.com\r\n"+sent)
		require.Equal(t, want, passedOn(t, ctx, unchanged).Header, sent)
	}
	for sent, want := range map[string]http.Request{
		"HTTP/1.0":  {Proto: "HTTP/1.0", ProtoMajor: 1},
		"HTTP/2.0":  {Proto: "HTTP/2.0", ProtoMajor: 2},
		"HTTP/11.1": {}, // net/http cannot parse these numbers
	} {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.Header.SetProtocol(sent)
		got := passedOn(t, ctx, unchanged)
		require.Equal(t, want, http.Request{Proto: got.Proto, ProtoMajor: got.ProtoMajor, ProtoMinor: got.ProtoMinor})
		require.Equal(t, "http", got.URL.Scheme)
	}

	// A connection may not have finished its handshake yet.
	client, server := net.Pipe()
	t.Cleanup(func() { _ = client.Close(); _ = server.Close() })
	ctx := &fasthttp.RequestCtx{}
	ctx.Init2(tls.Server(server, &tls.Config{MinVersion: tls.VersionTLS12}), nil, true)
	require.NotNil(t, passedOn(t, ctx, unchanged).TLS)
}
