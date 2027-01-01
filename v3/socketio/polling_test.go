package socketio

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	fws "github.com/gofiber/contrib/v3/websocket"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttputil"
)

// newPollingTestServer starts a Fiber app with EnablePolling=true and the
// socketio middleware mounted on / for both GET and POST. Returns the
// in-memory listener, an http.Client preconfigured to talk to it, and a
// teardown function that closes both.
func newPollingTestServer(t *testing.T, callback func(*Websocket)) (*fasthttputil.InmemoryListener, *http.Client, func()) {
	t.Helper()

	prevEnable := EnablePolling
	prevWait := MaxPollWait
	EnablePolling = true
	// Tighten the long-poll deadline so timeout-driven tests do not have
	// to wait the default 30s.
	MaxPollWait = 2 * time.Second

	// fasthttp's Shutdown waits for every open connection, and it counts a
	// keep-alive connection that has not yet sent its first request as
	// active, not idle. net/http's Transport produces exactly that when
	// two requests race for a connection: the dial that loses the race is
	// parked in the idle pool without ever being used. A bounded read
	// timeout on the server side lets such a connection expire on its
	// own, and the teardown below closes the client side first anyway.
	app := fiber.New(fiber.Config{
		ReadTimeout: 5 * time.Second,
		IdleTimeout: 5 * time.Second,
	})
	ln := fasthttputil.NewInmemoryListener()

	h := New(callback)
	app.Get("/", h)
	app.Post("/", h)
	app.Options("/", h)

	go func() { _ = app.Listener(ln) }()

	transport := &http.Transport{
		DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
			return ln.Dial()
		},
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   10 * time.Second,
	}

	return ln, client, func() {
		// Close the client side first: an idle keep-alive connection,
		// including one that never carried a request, would otherwise
		// keep app.Shutdown waiting until its read timeout. Then bound
		// the shutdown so a session still draining a long-poll cannot
		// stall the whole suite.
		transport.CloseIdleConnections()
		_ = app.ShutdownWithTimeout(5 * time.Second)
		_ = ln.Close()
		EnablePolling = prevEnable
		MaxPollWait = prevWait
	}
}

func pollOpen(t *testing.T, c *http.Client) (sid string, body []byte, status int) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "http://test/?EIO=4&transport=polling", nil)
	require.NoError(t, err)
	resp, err := c.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	status = resp.StatusCode
	if status != http.StatusOK {
		return "", body, status
	}
	require.True(t, len(body) > 1 && body[0] == eioOpen, "expected OPEN packet, got %q", body)
	var open eioOpenPacket
	require.NoError(t, json.Unmarshal(body[1:], &open))
	sid = open.SID
	return sid, body, status
}

func pollGet(t *testing.T, c *http.Client, sid string) (body []byte, status int) {
	t.Helper()
	url := "http://test/?EIO=4&transport=polling&sid=" + sid
	req, err := http.NewRequest(http.MethodGet, url, nil)
	require.NoError(t, err)
	resp, err := c.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	return body, resp.StatusCode
}

func pollPost(t *testing.T, c *http.Client, sid string, body []byte) (resp []byte, status int) {
	t.Helper()
	url := "http://test/?EIO=4&transport=polling&sid=" + sid
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	require.NoError(t, err)
	r, err := c.Do(req)
	require.NoError(t, err)
	defer r.Body.Close()
	resp, err = io.ReadAll(r.Body)
	require.NoError(t, err)
	return resp, r.StatusCode
}

func splitPollFrames(body []byte) [][]byte {
	if len(body) == 0 {
		return nil
	}
	if !bytes.ContainsRune(body, 0x1E) {
		return [][]byte{body}
	}
	out := bytes.Split(body, []byte{0x1E})
	clean := out[:0]
	for _, f := range out {
		if len(f) > 0 {
			clean = append(clean, f)
		}
	}
	return clean
}

func TestPollingOpenKeepsTypedLocals(t *testing.T) {
	resetSIOGlobals(t)
	prevEnable := EnablePolling
	EnablePolling = true
	t.Cleanup(func() { EnablePolling = prevEnable })

	type ctxKey struct{}
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals(ctxKey{}, "typed")
		c.Locals("plain", "string")
		c.Locals([]int{1}, "unhashable, skipped")
		c.Locals(nil, "nil key")
		return c.Next()
	})
	app.Get("/", New(func(*Websocket) {}))

	req, err := http.NewRequest(http.MethodGet, "/?EIO=4&transport=polling", nil)
	require.NoError(t, err)
	resp, err := app.Test(req)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.True(t, len(body) > 1 && body[0] == eioOpen, "expected OPEN packet, got %q", body)
	var open eioOpenPacket
	require.NoError(t, json.Unmarshal(body[1:], &open))

	kws, ok := getEIOSession(open.SID)
	require.True(t, ok)
	require.Equal(t, "typed", kws.Locals(ctxKey{}))
	require.Equal(t, "string", kws.Locals("plain"))
	require.Equal(t, "string", kws.Locals([]byte("plain")))
	require.Equal(t, "nil key", kws.Locals(nil))
}

// pollOpenSession opens a polling session through app.Test and returns it.
func pollOpenSession(t *testing.T, app *fiber.App, req *http.Request) *Websocket {
	t.Helper()
	resp, err := app.Test(req)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.True(t, len(body) > 1 && body[0] == eioOpen, "expected OPEN packet, got %q", body)
	var open eioOpenPacket
	require.NoError(t, json.Unmarshal(body[1:], &open))
	kws, ok := getEIOSession(open.SID)
	require.True(t, ok)
	return kws
}

func TestPollingOpenCopiesStringAndByteLocals(t *testing.T) {
	resetSIOGlobals(t)
	prevEnable := EnablePolling
	EnablePolling = true
	t.Cleanup(func() { EnablePolling = prevEnable })

	// A Local taken from c.Params or c.Query aliases a buffer the next request reuses.
	buf := []byte("alice")
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals("user", utils.UnsafeString(buf))
		c.Locals("raw", buf)
		return c.Next()
	})
	app.Get("/", New(func(*Websocket) {}))

	req, err := http.NewRequest(http.MethodGet, "/?EIO=4&transport=polling", nil)
	require.NoError(t, err)
	kws := pollOpenSession(t, app, req)
	copy(buf, "carol")

	require.Equal(t, "alice", kws.Locals("user"))
	require.Equal(t, []byte("alice"), kws.Locals("raw"))
}

func TestPollingOpenKeepsNilByteLocalNil(t *testing.T) {
	resetSIOGlobals(t)
	prevEnable := EnablePolling
	EnablePolling = true
	t.Cleanup(func() { EnablePolling = prevEnable })

	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals("user", []byte(nil))
		c.Locals("empty", []byte{})
		return c.Next()
	})
	app.Get("/", New(func(*Websocket) {}))

	req, err := http.NewRequest(http.MethodGet, "/?EIO=4&transport=polling", nil)
	require.NoError(t, err)
	kws := pollOpenSession(t, app, req)

	user, ok := kws.Locals("user").([]byte)
	require.True(t, ok)
	require.Nil(t, user)
	empty, ok := kws.Locals("empty").([]byte)
	require.True(t, ok)
	require.NotNil(t, empty)
}

func TestPollingOpenCopiesNamedStringAndByteLocals(t *testing.T) {
	resetSIOGlobals(t)
	prevEnable := EnablePolling
	EnablePolling = true
	t.Cleanup(func() { EnablePolling = prevEnable })

	type userID string
	type octet uint8
	buf := []byte("alice")
	octets := []octet("alice")
	ptr := &struct{ N int }{N: 1}
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals("user", userID(utils.UnsafeString(buf)))
		c.Locals("raw", json.RawMessage(buf))
		c.Locals("octets", octets)
		c.Locals("none", json.RawMessage(nil))
		c.Locals("ptr", ptr)
		return c.Next()
	})
	app.Get("/", New(func(*Websocket) {}))

	req, err := http.NewRequest(http.MethodGet, "/?EIO=4&transport=polling", nil)
	require.NoError(t, err)
	kws := pollOpenSession(t, app, req)
	copy(buf, "carol")
	copy(octets, []octet("carol"))

	require.Equal(t, userID("alice"), kws.Locals("user"))
	require.Equal(t, json.RawMessage("alice"), kws.Locals("raw"))
	require.Equal(t, []octet("alice"), kws.Locals("octets"))
	require.Nil(t, kws.Locals("none"))
	require.Same(t, ptr, kws.Locals("ptr"))
}

func TestPollingOpenCopiesNamedStringLocalKeys(t *testing.T) {
	resetSIOGlobals(t)
	prevEnable := EnablePolling
	EnablePolling = true
	t.Cleanup(func() { EnablePolling = prevEnable })

	type roomGrant string
	buf := []byte("lobby")
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals(roomGrant(utils.UnsafeString(buf)), true)
		return c.Next()
	})
	app.Get("/", New(func(*Websocket) {}))

	req, err := http.NewRequest(http.MethodGet, "/?EIO=4&transport=polling", nil)
	require.NoError(t, err)
	kws := pollOpenSession(t, app, req)
	copy(buf, "staff")

	require.Equal(t, true, kws.Locals(roomGrant("lobby")))
	require.Nil(t, kws.Locals(roomGrant("staff")))
}

func TestPollingOpenResolvesRepeatedNamesLikeFiber(t *testing.T) {
	resetSIOGlobals(t)
	prevEnable := EnablePolling
	EnablePolling = true
	t.Cleanup(func() { EnablePolling = prevEnable })

	// Middleware in front of the handler reads through Fiber; listeners must see the same occurrence.
	var seen map[string]string
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		seen = map[string]string{
			"room":  strings.Clone(c.Query("room")),
			"empty": strings.Clone(c.Query("empty")),
			"user":  strings.Clone(c.Cookies("user")),
			"blank": strings.Clone(c.Cookies("blank")),
		}
		return c.Next()
	})
	app.Get("/", New(func(*Websocket) {}))

	req, err := http.NewRequest(http.MethodGet, "/?EIO=4&transport=polling&room=first&room=last&empty=&empty=last", nil)
	require.NoError(t, err)
	req.Header.Set(fiber.HeaderCookie, "user=first; user=last; blank=; blank=last")
	kws := pollOpenSession(t, app, req)

	require.Equal(t, "first", kws.Query("room"))
	require.Equal(t, seen["room"], kws.Query("room"))
	require.Empty(t, kws.Query("empty"))
	require.Equal(t, seen["empty"], kws.Query("empty"))
	require.Equal(t, "first", kws.Cookies("user"))
	require.Equal(t, seen["user"], kws.Cookies("user"))
	require.Empty(t, kws.Cookies("blank"))
	require.Equal(t, seen["blank"], kws.Cookies("blank"))
}

// Middleware checks a value it got from Fiber, so listeners must get the same.
func TestPollingGettersAnswerLikeFiber(t *testing.T) {
	resetSIOGlobals(t)
	prevEnable := EnablePolling
	EnablePolling = true
	t.Cleanup(func() { EnablePolling = prevEnable })

	type get = func(key string, defaultValue ...string) string
	type getters struct{ params, query, cookies get }
	for _, tc := range []struct {
		name, route, target string
		caseSensitive       bool
		read                func(getters) []string
		want                []string
	}{
		{name: "wildcard and case", route: "/:roomID/*", target: "/lobby/a/b?x=1", read: func(g getters) []string {
			return []string{g.params("*"), g.params("*1"), g.params("roomid"), g.params("*2", "none")}
		}, want: []string{"a/b", "a/b", "lobby", "none"}},
		{name: "plus", route: "/+", target: "/a/b?x=1", read: func(g getters) []string {
			return []string{g.params("+")}
		}, want: []string{"a/b"}},
		{name: "case sensitive", route: "/:roomID", target: "/lobby?x=1", caseSensitive: true, read: func(g getters) []string {
			return []string{g.params("roomID"), g.params("roomid", "none")}
		}, want: []string{"lobby", "none"}},
		{name: "empty values", route: "/:room?", target: "/?q=&q=later", read: func(g getters) []string {
			return []string{g.params("room", "P"), g.query("q", "Q"), g.cookies("c", "C"), g.query("q")}
		}, want: []string{"P", "Q", "C", ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var seen []string
			app := fiber.New(fiber.Config{CaseSensitive: tc.caseSensitive})
			app.Get(tc.route, func(c fiber.Ctx) error {
				seen = tc.read(getters{c.Params, c.Query, c.Cookies})
				for i := range seen {
					seen[i] = utils.CopyString(seen[i])
				}
				return c.Next()
			}, New(func(*Websocket) {}))
			req, err := http.NewRequest(http.MethodGet, tc.target+"&EIO=4&transport=polling", nil)
			require.NoError(t, err)
			req.Header.Set(fiber.HeaderCookie, "c=; c=later")
			kws := pollOpenSession(t, app, req)

			require.Equal(t, tc.want, seen)
			require.Equal(t, tc.want, tc.read(getters{kws.Params, kws.Query, kws.Cookies}))
		})
	}
}

// TestPollingOpenHandshake verifies the GET-with-no-sid path returns a
// well-formed OPEN packet with the configured timing fields and an
// empty upgrades array (polling-to-WS upgrade is not yet implemented).
func TestPollingOpenHandshake(t *testing.T) {
	resetSIOGlobals(t)
	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	sid, body, status := pollOpen(t, c)
	require.Equal(t, http.StatusOK, status)
	require.NotEmpty(t, sid)

	var open eioOpenPacket
	require.NoError(t, json.Unmarshal(body[1:], &open))
	require.Equal(t, sid, open.SID)
	require.Empty(t, open.Upgrades, "polling sessions advertise no upgrades in MVP")
	require.Equal(t, int(PingInterval.Milliseconds()), open.PingInterval)
	require.Equal(t, int(PingTimeout.Milliseconds()), open.PingTimeout)
	require.Greater(t, open.MaxPayload, 0)
}

// TestPollingDisabledByDefault verifies that without EnablePolling=true,
// polling requests are NOT served and the WebSocket-only flow is preserved.
func TestPollingDisabledByDefault(t *testing.T) {
	resetSIOGlobals(t)
	prev := EnablePolling
	EnablePolling = false
	defer func() { EnablePolling = prev }()

	app := fiber.New()
	ln := fasthttputil.NewInmemoryListener()
	app.Get("/", New(func(_ *Websocket) {}))
	go func() { _ = app.Listener(ln) }()
	defer func() { _ = app.Shutdown(); _ = ln.Close() }()

	c := &http.Client{Transport: &http.Transport{
		DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
			return ln.Dial()
		},
	}, Timeout: 5 * time.Second}

	req, _ := http.NewRequest(http.MethodGet, "http://test/?EIO=4&transport=polling", nil)
	resp, err := c.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	require.NotEqual(t, http.StatusOK, resp.StatusCode,
		"polling must be rejected when EnablePolling=false")
}

// TestPollingConnectFiresEventConnect verifies the SIO CONNECT flow over
// polling: client OPENs via GET, POSTs "40", and the server fires
// EventConnect exactly once with the auth payload populated.
func TestPollingConnectFiresEventConnect(t *testing.T) {
	resetSIOGlobals(t)

	type connEvt struct{ auth json.RawMessage }
	connCh := make(chan connEvt, 1)
	On(EventConnect, func(p *EventPayload) {
		select {
		case connCh <- connEvt{auth: p.HandshakeAuth}:
		default:
		}
	})

	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	sid, _, status := pollOpen(t, c)
	require.Equal(t, http.StatusOK, status)

	// POST SIO CONNECT with auth.
	body := []byte(`40{"token":"abc"}`)
	resp, st := pollPost(t, c, sid, body)
	require.Equal(t, http.StatusOK, st)
	require.Equal(t, "ok", string(resp))

	select {
	case ev := <-connCh:
		require.Equal(t, `{"token":"abc"}`, string(ev.auth))
	case <-time.After(2 * time.Second):
		t.Fatal("EventConnect did not fire")
	}

	// Subsequent GET drains the SIO CONNECT ack.
	frames, _ := pollGet(t, c, sid)
	hasAck := false
	for _, f := range splitPollFrames(frames) {
		if bytes.HasPrefix(f, []byte{eioMessage, sioConnect}) && bytes.Contains(f, []byte(`"sid"`)) {
			hasAck = true
			break
		}
	}
	require.True(t, hasAck, "expected 40{\"sid\":...} ack frame in drain, got %q", frames)
}

// TestPollingConnectListenerCloseStopsDispatch mirrors
// TestSocketIOListenerCloseStopsDispatch on the polling transport.
func TestPollingConnectListenerCloseStopsDispatch(t *testing.T) {
	resetSIOGlobals(t)

	var afterRefuse, disconnects atomic.Int32
	On(EventConnect, func(p *EventPayload) { p.Kws.Close() })
	On(EventConnect, func(*EventPayload) { afterRefuse.Add(1) })
	On(EventDisconnect, func(*EventPayload) { disconnects.Add(1) })
	On(EventDisconnect, func(*EventPayload) { disconnects.Add(1) })

	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	sid, _, status := pollOpen(t, c)
	require.Equal(t, http.StatusOK, status)

	// The POST returns once the CONNECT packet has been dispatched.
	pollPost(t, c, sid, []byte(`40{"token":"wrong"}`))

	require.Equal(t, int32(2), disconnects.Load())
	require.Zero(t, afterRefuse.Load(), "EventConnect listener ran after the session was closed")
}

// TestPollingCallbackEmitArrivesAfterConnectAck verifies polling preserves the
// same callback ordering as WebSocket: the user's New callback runs only after
// SIO CONNECT, so callback Emits are drained after the CONNECT ack.
func TestPollingCallbackEmitArrivesAfterConnectAck(t *testing.T) {
	resetSIOGlobals(t)

	callbackAuth := make(chan json.RawMessage, 1)
	_, c, td := newPollingTestServer(t, func(kws *Websocket) {
		callbackAuth <- kws.HandshakeAuth()
		kws.Emit([]byte("welcome raw text"))
	})
	defer td()

	sid, _, status := pollOpen(t, c)
	require.Equal(t, http.StatusOK, status)

	resp, st := pollPost(t, c, sid, []byte(`40{"token":"abc"}`))
	require.Equal(t, http.StatusOK, st)
	require.Equal(t, "ok", string(resp))

	select {
	case auth := <-callbackAuth:
		require.JSONEq(t, `{"token":"abc"}`, string(auth))
	case <-time.After(2 * time.Second):
		t.Fatal("polling callback did not run")
	}

	body, _ := pollGet(t, c, sid)
	frames := splitPollFrames(body)
	require.GreaterOrEqual(t, len(frames), 2, "expected CONNECT ack + callback emit, got %q", body)
	require.Truef(t,
		len(frames[0]) >= 2 && frames[0][0] == eioMessage && frames[0][1] == sioConnect,
		"first frame must be SIO CONNECT ack, got %q in body %q", frames[0], body,
	)
	require.Equal(t, `42["message","welcome raw text"]`, string(frames[1]))
}

// TestPollingPostEventDispatch verifies a SIO event posted via polling
// reaches the registered listener and that the listener can Emit a reply
// that is delivered on the next GET drain.
func TestPollingPostEventDispatch(t *testing.T) {
	resetSIOGlobals(t)

	gotPayload := make(chan []byte, 1)
	On("hello", func(p *EventPayload) {
		select {
		case gotPayload <- append([]byte(nil), p.Data...):
		default:
		}
		p.Kws.EmitEvent("reply", []byte(`"world"`))
	})

	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	sid, _, _ := pollOpen(t, c)

	// Connect first.
	resp, st := pollPost(t, c, sid, []byte(`40`))
	require.Equal(t, http.StatusOK, st)
	require.Equal(t, "ok", string(resp))

	// POST the event.
	resp, st = pollPost(t, c, sid, []byte(`42["hello","world"]`))
	require.Equal(t, http.StatusOK, st)
	require.Equal(t, "ok", string(resp))

	select {
	case data := <-gotPayload:
		require.Equal(t, `"world"`, string(data))
	case <-time.After(2 * time.Second):
		t.Fatal("listener did not fire")
	}

	// GET drains the connect ack and the reply event.
	body, _ := pollGet(t, c, sid)
	frames := splitPollFrames(body)
	var sawReply bool
	for _, f := range frames {
		if bytes.HasPrefix(f, []byte("42")) && bytes.Contains(f, []byte(`"reply"`)) {
			sawReply = true
		}
	}
	require.Truef(t, sawReply, "expected reply event in drain, got %q", body)
}

// TestPollingUnknownSid verifies that a GET/POST with an unknown sid
// returns HTTP 400 with engine.io error code 1.
func TestPollingUnknownSid(t *testing.T) {
	resetSIOGlobals(t)
	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	body, status := pollGet(t, c, "deadbeef-0000-0000-0000-000000000000")
	require.Equal(t, http.StatusBadRequest, status)
	require.Contains(t, string(body), `"code":1`)
}

// TestPollingJSONPRejected verifies the JSONP fallback is refused.
func TestPollingJSONPRejected(t *testing.T) {
	resetSIOGlobals(t)
	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	req, _ := http.NewRequest(http.MethodGet, "http://test/?EIO=4&transport=polling&j=0", nil)
	resp, err := c.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	require.Contains(t, string(body), `"code":3`)
}

// TestPollingOptionsPreflight verifies the documented app.Options(path, h)
// setup works for sid-less browser CORS preflight requests.
func TestPollingOptionsPreflight(t *testing.T) {
	resetSIOGlobals(t)
	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	req, _ := http.NewRequest(http.MethodOptions, "http://test/?EIO=4&transport=polling", nil)
	resp, err := c.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	require.Empty(t, body)
}

// TestPollingConcurrentGetsRejected verifies that a second long-poll GET
// while another is in flight is rejected with engine.io code 3.
func TestPollingConcurrentGetsRejected(t *testing.T) {
	resetSIOGlobals(t)
	var captured atomic.Pointer[Websocket]
	On(EventConnect, func(p *EventPayload) {
		captured.Store(p.Kws)
	})
	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	sid, _, _ := pollOpen(t, c)
	_, _ = pollPost(t, c, sid, []byte(`40`))
	require.Eventually(t, func() bool { return captured.Load() != nil }, 2*time.Second, 10*time.Millisecond)
	// Drain the connect ack so the next GET will block.
	_, _ = pollGet(t, c, sid)

	// Start a long-poll GET in a goroutine; it will block until MaxPollWait
	// or until something is enqueued.
	firstDone := make(chan struct{})
	go func() {
		_, _ = pollGet(t, c, sid)
		close(firstDone)
	}()

	// Wait until the first poll actually holds the gate rather than
	// guessing with a sleep, which lost the race on a loaded CI runner.
	require.Eventually(t, func() bool { return captured.Load().pollGate.Load() },
		2*time.Second, 5*time.Millisecond, "first long-poll never took the gate")

	body, status := pollGet(t, c, sid)
	require.Equal(t, http.StatusBadRequest, status,
		"expected concurrent GET to be rejected with 400, got %d body=%q", status, body)
	require.Contains(t, string(body), `"code":3`)

	// Let the first poll wind down.
	select {
	case <-firstDone:
	case <-time.After(MaxPollWait + 2*time.Second):
		t.Fatal("first long-poll did not return")
	}
}

// Engine.IO clients send one POST at a time. Another one is refused like a
// second GET, because nothing would end its wait, not even the client hanging up.
func TestPollingConcurrentPostsRejected(t *testing.T) {
	resetSIOGlobals(t)
	entered, release := make(chan struct{}), make(chan struct{})
	releaseFirst := sync.OnceFunc(func() { close(release) })
	defer releaseFirst()
	On("slow", func(*EventPayload) {
		close(entered)
		<-release
	})
	var chats atomic.Int32
	On("chat", func(*EventPayload) { chats.Add(1) })
	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()
	c.Timeout = 2 * time.Second

	sid, _, _ := pollOpen(t, c)
	first := make(chan error, 1)
	go func() {
		resp, err := c.Post("http://test/?EIO=4&transport=polling&sid="+sid, "text/plain", strings.NewReader("40\x1e42[\"slow\"]"))
		if err == nil {
			_ = resp.Body.Close()
		}
		first <- err
	}()
	await(t, entered)
	body, status := pollPost(t, c, sid, []byte(`42["chat"]`))
	require.Equal(t, http.StatusBadRequest, status)
	require.Contains(t, string(body), `"code":3`)

	releaseFirst()
	require.NoError(t, await(t, first))
	_, status = pollPost(t, c, sid, []byte(`42["chat"]`))
	require.Equal(t, http.StatusOK, status)
	require.EqualValues(t, 1, chats.Load())
}

// TestPollingCloseDeliversDisconnect verifies that Close() on a polling
// session enqueues SIO DISCONNECT + EIO CLOSE so an in-flight long-poll
// receives them and subsequent GETs report unknown sid.
func TestPollingCloseDeliversDisconnect(t *testing.T) {
	resetSIOGlobals(t)

	var captured atomic.Pointer[Websocket]
	On(EventConnect, func(p *EventPayload) {
		captured.Store(p.Kws)
	})

	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	sid, _, _ := pollOpen(t, c)
	_, _ = pollPost(t, c, sid, []byte(`40`))
	require.Eventually(t, func() bool { return captured.Load() != nil }, 2*time.Second, 10*time.Millisecond)

	// Drain the CONNECT ack first.
	_, _ = pollGet(t, c, sid)

	// Start a long-poll, then Close from another goroutine.
	pollResult := make(chan []byte, 1)
	go func() {
		body, _ := pollGet(t, c, sid)
		pollResult <- body
	}()
	time.Sleep(50 * time.Millisecond)
	captured.Load().Close()

	select {
	case body := <-pollResult:
		// Body should contain SIO DISCONNECT and/or EIO CLOSE.
		joined := string(body)
		require.Truef(t,
			strings.Contains(joined, string([]byte{eioMessage, sioDisconnect})) ||
				strings.Contains(joined, string([]byte{eioClose})),
			"expected disconnect/close frames in drain, got %q", body)
	case <-time.After(2 * time.Second):
		t.Fatal("long-poll did not return after Close")
	}

	// Subsequent GET reports unknown sid.
	body, status := pollGet(t, c, sid)
	require.Equal(t, http.StatusBadRequest, status)
	require.Contains(t, string(body), `"code":1`)
}

// TestPollQueueEnqueueTerminalBypassesCap pins the pollQueue contract for
// the packets that end a session: they are appended past
// PollQueueMaxFrames, together, and are a no-op once the queue is closed.
func TestPollQueueEnqueueTerminalBypassesCap(t *testing.T) {
	prevCap := PollQueueMaxFrames
	PollQueueMaxFrames = 2
	t.Cleanup(func() { PollQueueMaxFrames = prevCap })

	q := newPollQueue()
	require.Equal(t, enqueueOK, q.enqueue([]byte("a")))
	require.Equal(t, enqueueOK, q.enqueue([]byte("b")))
	require.Equal(t, enqueueRejectedDisconnect, q.enqueue([]byte("c")))
	q.enqueueTerminal([]byte("41"), []byte("1"))

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	frames, closed := q.drain(ctx, 0)
	require.False(t, closed)
	require.Equal(t, [][]byte{[]byte("a"), []byte("b"), []byte("41"), []byte("1")}, frames)

	q.close()
	q.enqueueTerminal([]byte("41"), []byte("1"))
	frames, closed = q.drain(ctx, 0)
	require.True(t, closed)
	require.Nil(t, frames)
}

// TestPollingCloseTerminalPacketsSurviveFullQueue verifies that Close on a
// polling session still queues SIO DISCONNECT and EIO CLOSE when an
// EventClose listener filled the queue to PollQueueMaxFrames: before, both
// enqueues were rejected and their result ignored, so the peer drained the
// farewell frames and then met an unknown sid instead of a disconnect.
func TestPollingCloseTerminalPacketsSurviveFullQueue(t *testing.T) {
	resetSIOGlobals(t)
	prevCap := PollQueueMaxFrames
	PollQueueMaxFrames = 2
	t.Cleanup(func() { PollQueueMaxFrames = prevCap })

	var captured atomic.Pointer[Websocket]
	On(EventConnect, func(p *EventPayload) { captured.Store(p.Kws) })
	On(EventClose, func(p *EventPayload) {
		for i := 0; i < PollQueueMaxFrames; i++ {
			p.Kws.Emit([]byte(`"bye"`))
		}
	})
	disc := make(chan error, 1)
	On(EventDisconnect, func(p *EventPayload) {
		select {
		case disc <- p.Error:
		default:
		}
	})

	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	sid, _, _ := pollOpen(t, c)
	_, _ = pollPost(t, c, sid, []byte(`40`))
	require.Eventually(t, func() bool { return captured.Load() != nil }, 2*time.Second, 10*time.Millisecond)
	_, _ = pollGet(t, c, sid) // drain the CONNECT ack so the queue starts empty

	kws := captured.Load()
	kws.Close()
	select {
	case err := <-disc:
		require.NoError(t, err, "the farewell frames must not overflow the queue")
	case <-time.After(2 * time.Second):
		t.Fatal("EventDisconnect did not fire")
	}

	// No long-poll was in flight, so everything is still buffered: the
	// listener's frames up to the cap, then the two terminal packets.
	q := kws.pollQ
	q.mu.Lock()
	frames := make([]string, 0, len(q.frames))
	for _, f := range q.frames {
		frames = append(frames, string(f))
	}
	q.mu.Unlock()
	require.Len(t, frames, PollQueueMaxFrames+2)
	for _, f := range frames[:PollQueueMaxFrames] {
		require.True(t, strings.HasPrefix(f, "42"), "farewell frame %q is not an event", f)
	}
	require.Equal(t, "41", frames[PollQueueMaxFrames])
	require.Equal(t, "1", frames[PollQueueMaxFrames+1])
}

// TestPollQueueDrainReservesTerminalPackets pins the byte-cap rule once
// the packets that end a session are queued: the drain that carries them
// takes the ordinary prefix that fits beside them and drops the rest,
// because the sid is released right after and a second drain never comes.
func TestPollQueueDrainReservesTerminalPackets(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	q := newPollQueue()
	q.enqueue(bytes.Repeat([]byte("a"), 100))
	q.enqueue(bytes.Repeat([]byte("b"), 100))
	q.enqueue(bytes.Repeat([]byte("c"), 100))
	q.enqueueTerminal([]byte("41"), []byte("1"))
	require.Equal(t, enqueueOK, q.enqueue([]byte("late")), "frames after the terminal packets are dropped")
	q.close()

	// 150 bytes hold one 100-byte frame plus the terminal packets and
	// their separators; the second frame no longer fits and is dropped
	// together with the third.
	frames, closed := q.drain(ctx, 150)
	require.True(t, closed)
	require.Len(t, frames, 3)
	require.Len(t, frames[0], 100)
	require.Equal(t, "41", string(frames[1]))
	require.Equal(t, "1", string(frames[2]))
	frames, closed = q.drain(ctx, 150)
	require.True(t, closed)
	require.Nil(t, frames)

	// A cap smaller than the first ordinary frame delivers the terminal
	// packets alone instead of the oversized frame alone.
	q = newPollQueue()
	q.enqueue(bytes.Repeat([]byte("a"), 100))
	q.enqueueTerminal([]byte("41"), []byte("1"))
	frames, _ = q.drain(ctx, 10)
	require.Equal(t, [][]byte{[]byte("41"), []byte("1")}, frames)

	// Without a cap everything goes, in order.
	q = newPollQueue()
	q.enqueue([]byte("x"))
	q.enqueueTerminal([]byte("41"), []byte("1"))
	frames, _ = q.drain(ctx, 0)
	require.Equal(t, [][]byte{[]byte("x"), []byte("41"), []byte("1")}, frames)
}

// TestPollingCloseTerminalPacketsWithinBufferCap verifies that after Close
// on a polling session whose EventClose listener queued more than a
// long-poll can carry, the drain that ends the session still delivers
// SIO DISCONNECT and EIO CLOSE within the cap.
func TestPollingCloseTerminalPacketsWithinBufferCap(t *testing.T) {
	resetSIOGlobals(t)

	var captured atomic.Pointer[Websocket]
	On(EventConnect, func(p *EventPayload) { captured.Store(p.Kws) })
	farewell := []byte(`"` + strings.Repeat("a", 280) + `"`)
	On(EventClose, func(p *EventPayload) {
		for i := 0; i < 3; i++ {
			p.Kws.Emit(farewell)
		}
	})

	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	sid, _, _ := pollOpen(t, c)
	_, _ = pollPost(t, c, sid, []byte(`40`))
	require.Eventually(t, func() bool { return captured.Load() != nil }, 2*time.Second, 10*time.Millisecond)
	_, _ = pollGet(t, c, sid) // drain the CONNECT ack so the queue starts empty

	kws := captured.Load()
	kws.Close()

	// The drain a long-poll performs, with a cap no farewell frame fits in.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	frames, closed := kws.pollQ.drain(ctx, 256)
	require.True(t, closed)
	require.Equal(t, [][]byte{[]byte("41"), []byte("1")}, frames)
}

// TestPollQueueDrainSemantics covers the pollQueue primitive directly:
// FIFO order, batching, byte cap, blocking, close.
func TestPollQueueDrainSemantics(t *testing.T) {
	q := newPollQueue()
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	// Enqueue 3 small frames; drain returns all under a generous cap.
	q.enqueue([]byte("a"))
	q.enqueue([]byte("bb"))
	q.enqueue([]byte("ccc"))
	frames, closed := q.drain(ctx, 1<<20)
	require.False(t, closed)
	require.Equal(t, [][]byte{[]byte("a"), []byte("bb"), []byte("ccc")}, frames)

	// Byte cap: enqueue 3 frames totalling 3+1+3+1+3 = 11 bytes incl
	// separators; with maxBytes=6 we expect the first two frames only.
	q.enqueue([]byte("xxx"))
	q.enqueue([]byte("yyy"))
	q.enqueue([]byte("zzz"))
	frames, _ = q.drain(ctx, 7) // 3 + 1 + 3 = 7 fits two; third would push past
	require.Equal(t, [][]byte{[]byte("xxx"), []byte("yyy")}, frames)

	// Remaining frame surfaces on the next drain.
	frames, _ = q.drain(ctx, 1024)
	require.Equal(t, [][]byte{[]byte("zzz")}, frames)

	// Blocking: drain with empty queue waits for enqueue.
	wait := make(chan [][]byte, 1)
	go func() {
		f, _ := q.drain(ctx, 1024)
		wait <- f
	}()
	time.Sleep(20 * time.Millisecond)
	q.enqueue([]byte("late"))
	select {
	case f := <-wait:
		require.Equal(t, [][]byte{[]byte("late")}, f)
	case <-time.After(500 * time.Millisecond):
		t.Fatal("drain did not wake")
	}

	// Close releases blocked drain with closed=true and empty frames.
	wait2 := make(chan struct{})
	go func() {
		f, c := q.drain(ctx, 1024)
		require.Empty(t, f)
		require.True(t, c)
		close(wait2)
	}()
	time.Sleep(20 * time.Millisecond)
	q.close()
	select {
	case <-wait2:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("drain did not wake on close")
	}

	// Post-close enqueue is a no-op.
	q.enqueue([]byte("ignored"))
	frames, closed = q.drain(ctx, 1024)
	require.True(t, closed)
	require.Empty(t, frames)
}

// TestPollingConnectInvalidNamespace verifies that a polling CONNECT
// with a malformed namespace yields a CONNECT_ERROR frame to an
// in-flight long-poll and tears the session down.
func TestPollingConnectInvalidNamespace(t *testing.T) {
	resetSIOGlobals(t)
	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	sid, _, _ := pollOpen(t, c)

	// Start the long-poll BEFORE POST so the CONNECT_ERROR enqueued by
	// the dispatch path is delivered to a live GET; otherwise
	// disconnected() removes the session from the pool before the next
	// GET can attach.
	pollResult := make(chan []byte, 1)
	go func() {
		body, _ := pollGet(t, c, sid)
		pollResult <- body
	}()
	time.Sleep(50 * time.Millisecond)

	// Namespace containing a space - rejected by isValidNamespace.
	_, st := pollPost(t, c, sid, []byte("40/bad ns,"))
	require.Equal(t, http.StatusOK, st)

	select {
	case body := <-pollResult:
		require.Contains(t, string(body), "Invalid namespace",
			"expected CONNECT_ERROR with 'Invalid namespace' in drain, got %q", body)
	case <-time.After(2 * time.Second):
		t.Fatal("long-poll did not return after invalid CONNECT")
	}

	// Subsequent GET sees unknown sid: the session was torn down.
	_, status := pollGet(t, c, sid)
	require.Equal(t, http.StatusBadRequest, status)
}

// TestPollingConnectOversizeNamespace verifies that a namespace one byte over
// MaxNamespaceLength gets CONNECT_ERROR and never reaches the New callback.
func TestPollingConnectOversizeNamespace(t *testing.T) {
	resetSIOGlobals(t)
	var connected atomic.Int32
	_, c, td := newPollingTestServer(t, func(_ *Websocket) { connected.Add(1) })
	defer td()

	sid, _, _ := pollOpen(t, c)

	pollResult := make(chan []byte, 1)
	go func() {
		body, _ := pollGet(t, c, sid)
		pollResult <- body
	}()
	time.Sleep(50 * time.Millisecond)

	ns := "/" + strings.Repeat("a", MaxNamespaceLength)
	require.Equal(t, MaxNamespaceLength+1, len(ns))
	_, st := pollPost(t, c, sid, []byte("40"+ns+","))
	require.Equal(t, http.StatusOK, st)

	select {
	case body := <-pollResult:
		require.Contains(t, string(body), "Invalid namespace",
			"expected CONNECT_ERROR with 'Invalid namespace' in drain, got %q", body)
	case <-time.After(2 * time.Second):
		t.Fatal("long-poll did not return after oversize CONNECT")
	}
	require.Zero(t, connected.Load(), "New callback ran for a rejected CONNECT")

	_, status := pollGet(t, c, sid)
	require.Equal(t, http.StatusBadRequest, status)
}

// TestPollingConnectInvalidAuth verifies that a polling CONNECT with a
// non-object auth payload is rejected with CONNECT_ERROR and disconnect.
func TestPollingConnectInvalidAuth(t *testing.T) {
	resetSIOGlobals(t)
	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	sid, _, _ := pollOpen(t, c)

	pollResult := make(chan []byte, 1)
	go func() {
		body, _ := pollGet(t, c, sid)
		pollResult <- body
	}()
	time.Sleep(50 * time.Millisecond)

	// Auth payload is a JSON array, not an object: rejected.
	_, st := pollPost(t, c, sid, []byte(`40[1,2,3]`))
	require.Equal(t, http.StatusOK, st)

	select {
	case body := <-pollResult:
		require.Contains(t, string(body), "Invalid auth payload",
			"expected CONNECT_ERROR with auth message in drain, got %q", body)
	case <-time.After(2 * time.Second):
		t.Fatal("long-poll did not return after invalid CONNECT")
	}
}

// TestPollingBatchedPostStopsAfterCallbackDisconnect verifies that when the
// first CONNECT packet in an RS-separated polling POST is rejected by the
// deferred New callback, later packets in that same POST are not dispatched.
func TestPollingBatchedPostStopsAfterCallbackDisconnect(t *testing.T) {
	resetSIOGlobals(t)

	helloCh := make(chan []byte, 1)
	On("hello", func(p *EventPayload) {
		select {
		case helloCh <- append([]byte(nil), p.Data...):
		default:
		}
	})

	_, c, td := newPollingTestServer(t, func(kws *Websocket) {
		if string(kws.HandshakeAuth()) == `{"token":"deny"}` {
			kws.Close()
		}
	})
	defer td()

	sid, _, _ := pollOpen(t, c)

	body := append([]byte(`40{"token":"deny"}`), eioPacketSeparator)
	body = append(body, []byte(`42["hello","world"]`)...)

	resp, status := pollPost(t, c, sid, body)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "ok", string(resp))

	select {
	case data := <-helloCh:
		t.Fatalf("batched event dispatched after callback disconnect: %q", data)
	case <-time.After(150 * time.Millisecond):
	}
}

// Broadcast and Fire must not reach a polling session before its CONNECT is admitted.
func TestPollingBroadcastSkipsSessionBeforeConnect(t *testing.T) {
	resetSIOGlobals(t)

	var member atomic.Pointer[Websocket]
	On(EventConnect, func(p *EventPayload) {
		member.Store(p.Kws)
	})
	var fired []string
	var firedMu sync.Mutex
	On("audit", func(p *EventPayload) {
		firedMu.Lock()
		fired = append(fired, p.Kws.GetUUID())
		firedMu.Unlock()
	})

	_, c, td := newPollingTestServer(t, func(kws *Websocket) {
		if string(kws.HandshakeAuth()) != `{"token":"member"}` {
			kws.Close()
		}
	})
	defer td()

	memberSid, _, _ := pollOpen(t, c)
	_, _ = pollPost(t, c, memberSid, []byte(`40{"token":"member"}`))
	require.Eventually(t, func() bool { return member.Load() != nil }, 2*time.Second, 10*time.Millisecond)
	_, _ = pollGet(t, c, memberSid) // drain the CONNECT ack

	// The guest opens a session and never sends CONNECT.
	guestSid, _, status := pollOpen(t, c)
	require.Equal(t, http.StatusOK, status)

	Broadcast([]byte(`"secret"`))
	member.Load().Broadcast([]byte(`"secret"`), false)
	Fire("audit", []byte(`"x"`))

	body, _ := pollGet(t, c, memberSid)
	require.Equal(t, 2, bytes.Count(body, []byte(`42["message","secret"]`)), "member drain: %q", body)
	firedMu.Lock()
	require.Equal(t, []string{member.Load().GetUUID()}, fired, "Fire must skip the session before CONNECT")
	firedMu.Unlock()

	var guest *Websocket
	for _, s := range pool.snapshot() {
		if w, ok := s.(*Websocket); ok && w != member.Load() {
			guest = w
		}
	}
	require.NotNil(t, guest)

	// The refused CONNECT leaves only the ack and DISCONNECT in its queue.
	_, status = pollPost(t, c, guestSid, []byte(`40{"token":"wrong"}`))
	require.Equal(t, http.StatusOK, status)
	frames, closed := guest.pollQ.drain(context.Background(), PollingMaxBufferSize)
	require.True(t, closed)
	body = bytes.Join(frames, []byte{eioPacketSeparator})
	require.NotContains(t, string(body), `42["message"`, "refused session queued a broadcast: %q", body)
	require.Contains(t, string(body), `40{"sid":`)
	require.Contains(t, string(body), string([]byte{eioMessage, sioDisconnect}))
}

// A POST that resolved the session before a refused CONNECT tore it down must reach no listener.
func TestPollingPostQueuedBehindRefusedConnectNotDispatched(t *testing.T) {
	resetSIOGlobals(t)

	var transfers atomic.Int32
	On(EventConnect, func(ep *EventPayload) { ep.Kws.Close() })
	On("transfer", func(_ *EventPayload) { transfers.Add(1) })

	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	sid, _, _ := pollOpen(t, c)
	sessions := pool.snapshot()
	require.Len(t, sessions, 1)
	kws, ok := sessions[0].(*Websocket)
	require.True(t, ok)

	_, status := pollPost(t, c, sid, []byte(`40{"token":"wrong"}`))
	require.Equal(t, http.StatusOK, status)
	require.False(t, kws.IsAlive())

	// Replay a POST that passed the sid lookup before that.
	app := fiber.New()
	fctx := &fasthttp.RequestCtx{}
	fctx.Request.Header.SetMethod(fiber.MethodPost)
	fctx.Request.SetBodyString(`42["transfer",1]`)
	ctx := app.AcquireCtx(fctx)
	defer app.ReleaseCtx(ctx)
	require.NoError(t, ingestPolling(ctx, kws))

	require.Equal(t, http.StatusBadRequest, fctx.Response.StatusCode())
	require.Contains(t, string(fctx.Response.Body()), `"code":1`)
	require.Zero(t, transfers.Load())
}

func TestPollingConnectLosesToFiredHandshakeTimer(t *testing.T) {
	resetSIOGlobals(t)

	var callbacks, disconnects atomic.Int32
	disconnectErr := make(chan error, 1)
	On(EventDisconnect, func(p *EventPayload) {
		disconnects.Add(1)
		disconnectErr <- p.Error
	})

	_, c, td := newPollingTestServer(t, func(_ *Websocket) { callbacks.Add(1) })
	defer td()

	sid, _, _ := pollOpen(t, c)
	sessions := pool.snapshot()
	require.Len(t, sessions, 1)
	kws, ok := sessions[0].(*Websocket)
	require.True(t, ok)

	// A timer that has fired and is parked just before its tear-down.
	kws.handshakeTimer.Load().Stop()
	fired, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	kws.handshakeTimer.Store(time.AfterFunc(0, func() {
		defer close(done)
		close(fired)
		<-release
		kws.disconnected(ErrHandshakeClosed)
	}))
	<-fired
	require.True(t, kws.IsAlive())

	_, status := pollPost(t, c, sid, []byte("40\x1e42[\"chat\"]"))
	require.Equal(t, http.StatusOK, status)
	close(release)
	<-done

	require.Zero(t, callbacks.Load(), "New callback ran although the handshake deadline had fired")
	require.False(t, kws.IsAlive())
	require.ErrorIs(t, <-disconnectErr, ErrHandshakeClosed)
	require.EqualValues(t, 1, disconnects.Load())
}

// TestPollingConnectFiresOnceOnRepeat verifies the connectFired CAS
// gates EventConnect to fire exactly once even if the client sends
// multiple SIO CONNECT packets.
func TestPollingConnectFiresOnceOnRepeat(t *testing.T) {
	resetSIOGlobals(t)

	var fires int32
	On(EventConnect, func(_ *EventPayload) { atomic.AddInt32(&fires, 1) })

	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	sid, _, _ := pollOpen(t, c)
	_, _ = pollPost(t, c, sid, []byte(`40`))
	_, _ = pollPost(t, c, sid, []byte(`40`))
	_, _ = pollPost(t, c, sid, []byte(`40{"x":1}`))

	require.Eventually(t, func() bool { return atomic.LoadInt32(&fires) >= 1 },
		2*time.Second, 10*time.Millisecond)
	time.Sleep(50 * time.Millisecond) // settle any in-flight extras
	require.EqualValues(t, 1, atomic.LoadInt32(&fires),
		"EventConnect must fire exactly once across repeated CONNECT packets")
}

// TestPollingConnectNoAuth verifies the auth-absent path yields a nil
// HandshakeAuth on the EventConnect payload.
func TestPollingConnectNoAuth(t *testing.T) {
	resetSIOGlobals(t)

	authCh := make(chan json.RawMessage, 1)
	On(EventConnect, func(p *EventPayload) {
		select {
		case authCh <- p.HandshakeAuth:
		default:
		}
	})

	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	sid, _, _ := pollOpen(t, c)
	_, _ = pollPost(t, c, sid, []byte(`40`))

	select {
	case auth := <-authCh:
		require.Nil(t, auth, "expected nil HandshakeAuth for connect without auth")
	case <-time.After(2 * time.Second):
		t.Fatal("EventConnect did not fire")
	}
}

// TestPollingBinaryInbound verifies that a "b<base64>" packet on POST
// decodes and surfaces as EventMessage with the raw bytes.
func TestPollingBinaryInbound(t *testing.T) {
	resetSIOGlobals(t)

	gotCh := make(chan []byte, 1)
	On(EventMessage, func(p *EventPayload) {
		select {
		case gotCh <- append([]byte(nil), p.Data...):
		default:
		}
	})

	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	sid, _, _ := pollOpen(t, c)
	_, _ = pollPost(t, c, sid, []byte(`40`))

	// "hello" base64-encoded with the "b" prefix.
	post := append([]byte("b"), []byte("aGVsbG8=")...)
	_, st := pollPost(t, c, sid, post)
	require.Equal(t, http.StatusOK, st)

	select {
	case data := <-gotCh:
		require.Equal(t, "hello", string(data))
	case <-time.After(2 * time.Second):
		t.Fatal("binary inbound not surfaced as EventMessage")
	}
}

func TestPollingCloseStopsDispatchBeforeTeardown(t *testing.T) {
	resetSIOGlobals(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	releaseClose := sync.OnceFunc(func() { close(release) })
	On(EventClose, func(*EventPayload) {
		close(entered)
		<-release
	})
	var chats atomic.Int32
	On("chat", func(*EventPayload) { chats.Add(1) })
	sessions := make(chan *Websocket, 1)
	_, c, td := newPollingTestServer(t, func(kws *Websocket) { sessions <- kws })
	defer td()
	defer releaseClose()

	sid, _, _ := pollOpen(t, c)
	_, st := pollPost(t, c, sid, []byte(`40`))
	require.Equal(t, http.StatusOK, st)
	kws := <-sessions

	closed := make(chan struct{})
	go func() {
		kws.Close()
		close(closed)
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("EventClose did not fire")
	}

	body, st := pollPost(t, c, sid, []byte(`42["chat"]`))
	require.Equal(t, http.StatusBadRequest, st)
	require.Contains(t, string(body), `"code":1`)
	require.Zero(t, chats.Load())

	releaseClose()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not return")
	}
}

func TestPollingUndecodableBinaryCountsTowardMaxBatchPackets(t *testing.T) {
	resetSIOGlobals(t)

	var decodeErrors, overflows atomic.Int32
	On(EventError, func(p *EventPayload) {
		if errors.Is(p.Error, ErrBatchPacketsExceeded) {
			overflows.Add(1)
		} else {
			decodeErrors.Add(1)
		}
	})

	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	sid, _, _ := pollOpen(t, c)
	_, st := pollPost(t, c, sid, []byte(`40`))
	require.Equal(t, http.StatusOK, st)

	_, st = pollPost(t, c, sid, bytes.Repeat([]byte("b=\x1e"), 4*MaxBatchPackets))
	require.Equal(t, http.StatusOK, st)
	require.EqualValues(t, MaxBatchPackets, decodeErrors.Load())
	require.EqualValues(t, 1, overflows.Load())
}

// TestPollingBatchedBinaryStopsAfterDisconnect verifies that when a binary
// polling packet listener closes the session, later packets in the same
// RS-separated POST body are not dispatched.
func TestPollingBatchedBinaryStopsAfterDisconnect(t *testing.T) {
	resetSIOGlobals(t)

	gotBinary := make(chan []byte, 1)
	helloCh := make(chan []byte, 1)
	On(EventMessage, func(p *EventPayload) {
		select {
		case gotBinary <- append([]byte(nil), p.Data...):
		default:
		}
		p.Kws.Close()
	})
	On("hello", func(p *EventPayload) {
		select {
		case helloCh <- append([]byte(nil), p.Data...):
		default:
		}
	})

	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	sid, _, _ := pollOpen(t, c)
	_, _ = pollPost(t, c, sid, []byte(`40`))

	body := append([]byte("b"), []byte(base64.StdEncoding.EncodeToString([]byte("hello")))...)
	body = append(body, eioPacketSeparator)
	body = append(body, []byte(`42["hello","world"]`)...)

	resp, status := pollPost(t, c, sid, body)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "ok", string(resp))

	select {
	case data := <-gotBinary:
		require.Equal(t, "hello", string(data))
	case <-time.After(2 * time.Second):
		t.Fatal("binary inbound not surfaced as EventMessage")
	}

	select {
	case data := <-helloCh:
		t.Fatalf("batched event dispatched after binary disconnect: %q", data)
	case <-time.After(150 * time.Millisecond):
	}
}

// TestPollingEventRejectedBeforeConnect verifies that a Socket.IO EVENT
// POSTed before the SIO CONNECT handshake is dropped and tears the
// session down instead of invoking user handlers.
func TestPollingEventRejectedBeforeConnect(t *testing.T) {
	resetSIOGlobals(t)

	fired := make(chan struct{}, 1)
	disc := make(chan error, 1)
	On("privilegedEvent", func(_ *EventPayload) {
		select {
		case fired <- struct{}{}:
		default:
		}
	})
	On(EventDisconnect, func(p *EventPayload) {
		select {
		case disc <- p.Error:
		default:
		}
	})

	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	sid, _, _ := pollOpen(t, c)
	_, st := pollPost(t, c, sid, []byte(`42["privilegedEvent",{"action":"admin"}]`))
	require.Equal(t, http.StatusOK, st)

	select {
	case <-fired:
		t.Fatal("event fired before connect")
	case <-time.After(200 * time.Millisecond):
	}
	select {
	case err := <-disc:
		require.ErrorIs(t, err, ErrPollingBeforeConnect)
	case <-time.After(2 * time.Second):
		t.Fatal("expected disconnect for pre-connect event")
	}
}

// TestPollingBinaryRejectedBeforeConnect verifies that a binary polling
// payload POSTed before the SIO CONNECT handshake is dropped and tears
// the session down instead of surfacing as an EventMessage.
func TestPollingBinaryRejectedBeforeConnect(t *testing.T) {
	resetSIOGlobals(t)

	msg := make(chan struct{}, 1)
	disc := make(chan error, 1)
	On(EventMessage, func(_ *EventPayload) {
		select {
		case msg <- struct{}{}:
		default:
		}
	})
	On(EventDisconnect, func(p *EventPayload) {
		select {
		case disc <- p.Error:
		default:
		}
	})

	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	sid, _, _ := pollOpen(t, c)
	_, st := pollPost(t, c, sid, []byte("baGVsbG8="))
	require.Equal(t, http.StatusOK, st)

	select {
	case <-msg:
		t.Fatal("binary message fired before connect")
	case <-time.After(200 * time.Millisecond):
	}
	select {
	case err := <-disc:
		require.ErrorIs(t, err, ErrPollingBeforeConnect)
	case <-time.After(2 * time.Second):
		t.Fatal("expected disconnect for pre-connect binary payload")
	}
}

// EIO-level packets before CONNECT end the session with ErrPollingBeforeConnect.
func TestPollingEIOPacketRejectedBeforeConnect(t *testing.T) {
	for _, packet := range []string{"3", "1", "2", "4", "5", "6", "xGARBAGE"} {
		t.Run(packet, func(t *testing.T) {
			resetSIOGlobals(t)

			pong := make(chan struct{}, 1)
			unknown := make(chan struct{}, 1)
			disc := make(chan error, 1)
			connected := make(chan struct{}, 1)
			On(EventPong, func(_ *EventPayload) {
				select {
				case pong <- struct{}{}:
				default:
				}
			})
			On(EventError, func(p *EventPayload) {
				if errors.Is(p.Error, ErrUnknownEIOPacket) {
					select {
					case unknown <- struct{}{}:
					default:
					}
				}
			})
			On(EventDisconnect, func(p *EventPayload) {
				select {
				case disc <- p.Error:
				default:
				}
			})

			_, c, td := newPollingTestServer(t, func(_ *Websocket) {
				select {
				case connected <- struct{}{}:
				default:
				}
			})
			defer td()

			sid, _, _ := pollOpen(t, c)
			_, st := pollPost(t, c, sid, []byte(packet))
			require.Equal(t, http.StatusOK, st)

			select {
			case err := <-disc:
				require.ErrorIs(t, err, ErrPollingBeforeConnect)
			case <-time.After(2 * time.Second):
				t.Fatalf("session survived EIO packet %q before connect", packet)
			}
			select {
			case <-pong:
				t.Fatal("EventPong fired before connect")
			case <-unknown:
				t.Fatal("unknown EIO packet dispatched before connect")
			case <-connected:
				t.Fatal("user callback ran without a CONNECT")
			default:
			}

			// The rejected session is gone: a CONNECT sent afterwards
			// must not revive it.
			_, st = pollPost(t, c, sid, []byte("40"))
			require.Equal(t, http.StatusBadRequest, st)
		})
	}
}

// A client may not answer "3" before CONNECT, so the server must not PING it yet.
func TestPollingNoPingBeforeConnect(t *testing.T) {
	resetSIOGlobals(t)
	prevInterval, prevHS := PingInterval, HandshakeTimeout
	PingInterval, HandshakeTimeout = 20*time.Millisecond, 0
	defer func() { PingInterval, HandshakeTimeout = prevInterval, prevHS }()

	connected := make(chan struct{}, 1)
	On(EventConnect, func(_ *EventPayload) { connected <- struct{}{} })

	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	sid, _, _ := pollOpen(t, c)
	sessions := pool.snapshot()
	require.Len(t, sessions, 1)
	kws, ok := sessions[0].(*Websocket)
	require.True(t, ok)
	// Past PingInterval: only the CONNECT guard keeps this tick from queuing a PING.
	time.Sleep(PingInterval)
	kws.heartbeatTick()
	_, st := pollPost(t, c, sid, []byte("40"))
	require.Equal(t, http.StatusOK, st)
	select {
	case <-connected:
	case <-time.After(2 * time.Second):
		t.Fatal("EventConnect did not fire")
	}

	body, _ := pollGet(t, c, sid)
	frames := splitPollFrames(body)
	require.NotEmpty(t, frames)
	require.True(t, bytes.HasPrefix(frames[0], []byte("40{")), "PING queued before the CONNECT ack: %q", body)

	// The heartbeat resumes once connected.
	body, _ = pollGet(t, c, sid)
	require.True(t, bytes.HasPrefix(body, []byte("2")), "no PING after CONNECT: %q", body)
}

func TestPollingHeartbeatEndsSessionWithoutConnect(t *testing.T) {
	resetSIOGlobals(t)
	prevInterval, prevTimeout, prevHS := PingInterval, PingTimeout, HandshakeTimeout
	PingInterval, PingTimeout, HandshakeTimeout = 20*time.Millisecond, 20*time.Millisecond, 0
	defer func() { PingInterval, PingTimeout, HandshakeTimeout = prevInterval, prevTimeout, prevHS }()

	disc := make(chan error, 1)
	On(EventDisconnect, func(p *EventPayload) { disc <- p.Error })

	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	pollOpen(t, c)
	select {
	case err := <-disc:
		require.ErrorIs(t, err, ErrHeartbeatTimeout)
	case <-time.After(2 * time.Second):
		t.Fatal("idle unconnected session was not reaped")
	}
}

// TestPollingBatchedConnectAfterRejectIgnored verifies that a CONNECT
// batched behind a pre-connect event in the same RS-separated POST body
// is not processed: rejecting the first frame tears the session down, so
// the parse loop stops and the user callback never runs for a client
// that was already refused.
func TestPollingBatchedConnectAfterRejectIgnored(t *testing.T) {
	resetSIOGlobals(t)

	fired := make(chan struct{}, 1)
	connected := make(chan struct{}, 1)
	callbackRan := make(chan struct{}, 1)
	On("privilegedEvent", func(_ *EventPayload) {
		select {
		case fired <- struct{}{}:
		default:
		}
	})
	On(EventConnect, func(_ *EventPayload) {
		select {
		case connected <- struct{}{}:
		default:
		}
	})

	_, c, td := newPollingTestServer(t, func(_ *Websocket) {
		select {
		case callbackRan <- struct{}{}:
		default:
		}
	})
	defer td()

	sid, _, _ := pollOpen(t, c)

	body := append([]byte(`42["privilegedEvent",{"action":"admin"}]`), eioPacketSeparator)
	body = append(body, []byte(`40`)...)
	_, st := pollPost(t, c, sid, body)
	require.Equal(t, http.StatusOK, st)

	select {
	case <-fired:
		t.Fatal("event fired before connect")
	case <-time.After(200 * time.Millisecond):
	}
	select {
	case <-connected:
		t.Fatal("batched CONNECT processed after pre-connect rejection")
	default:
	}
	select {
	case <-callbackRan:
		t.Fatal("user callback ran for a rejected polling session")
	default:
	}
}

// TestPollingEmitWithAckRoundTrip verifies a server-initiated
// EmitWithAck round-trips its callback id over polling: the event
// frame is delivered on a GET, and the client's POST of the matching
// "43<id>[result]" frame fires the callback.
func TestPollingEmitWithAckRoundTrip(t *testing.T) {
	resetSIOGlobals(t)

	kwsCh := make(chan *Websocket, 1)
	On(EventConnect, func(p *EventPayload) {
		select {
		case kwsCh <- p.Kws:
		default:
		}
	})

	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	sid, _, _ := pollOpen(t, c)
	_, _ = pollPost(t, c, sid, []byte(`40`))

	var kws *Websocket
	select {
	case kws = <-kwsCh:
	case <-time.After(2 * time.Second):
		t.Fatal("never connected")
	}
	// Drain the connect ack.
	_, _ = pollGet(t, c, sid)

	ackCh := make(chan []byte, 1)
	kws.EmitWithAck("question", []byte(`"q"`), func(ack []byte) {
		select {
		case ackCh <- append([]byte(nil), ack...):
		default:
		}
	})

	body, _ := pollGet(t, c, sid)
	// Find "42<id>[\"question\",\"q\"]" frame and parse the id.
	frames := splitPollFrames(body)
	var ackID string
	for _, f := range frames {
		if len(f) >= 2 && f[0] == eioMessage && f[1] == sioEvent {
			rest := string(f[2:])
			brk := strings.IndexByte(rest, '[')
			require.GreaterOrEqual(t, brk, 1, "no ack id present in %q", f)
			ackID = rest[:brk]
			break
		}
	}
	require.NotEmpty(t, ackID, "could not find event frame in drain: %q", body)

	// Client replies with "43<id>[\"answer\"]".
	_, st := pollPost(t, c, sid, []byte(fmt.Sprintf(`43%s["answer"]`, ackID)))
	require.Equal(t, http.StatusOK, st)

	select {
	case ack := <-ackCh:
		require.Contains(t, string(ack), "answer")
	case <-time.After(2 * time.Second):
		t.Fatal("ack callback did not fire")
	}
}

// TestPollingBatchedEmitsRSSeparated verifies that several Emits issued
// before any GET are batched into a single response separated by RS.
func TestPollingBatchedEmitsRSSeparated(t *testing.T) {
	resetSIOGlobals(t)

	kwsCh := make(chan *Websocket, 1)
	On(EventConnect, func(p *EventPayload) {
		select {
		case kwsCh <- p.Kws:
		default:
		}
	})

	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	sid, _, _ := pollOpen(t, c)
	_, _ = pollPost(t, c, sid, []byte(`40`))
	var kws *Websocket
	select {
	case kws = <-kwsCh:
	case <-time.After(2 * time.Second):
		t.Fatal("EventConnect did not fire")
	}
	// Drain the connect ack first.
	_, _ = pollGet(t, c, sid)

	kws.EmitEvent("a", []byte(`1`))
	kws.EmitEvent("b", []byte(`2`))
	kws.EmitEvent("c", []byte(`3`))

	body, _ := pollGet(t, c, sid)
	frames := splitPollFrames(body)
	require.GreaterOrEqual(t, len(frames), 3,
		"expected >= 3 batched frames, got %d in %q", len(frames), body)
}

// TestPollingMaxBufferSizeRejected verifies oversized POST bodies are
// rejected with engine.io code 3.
func TestPollingMaxBufferSizeRejected(t *testing.T) {
	resetSIOGlobals(t)

	prev := PollingMaxBufferSize
	PollingMaxBufferSize = 64
	defer func() { PollingMaxBufferSize = prev }()

	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	sid, _, _ := pollOpen(t, c)
	body := append([]byte("42[\"big\",\""), bytes.Repeat([]byte{'x'}, 200)...)
	body = append(body, []byte("\"]")...)
	resp, st := pollPost(t, c, sid, body)
	require.Equal(t, http.StatusBadRequest, st)
	require.Contains(t, string(resp), `"code":3`)
}

// TestPollingMaxBufferSizeTearsDown verifies that an oversize POST body
// not only returns 400 but also disconnects the session, matching the
// WebSocket SetReadLimit behaviour. Without this, an attacker could
// keep sessions alive by repeatedly posting oversize bodies.
func TestPollingMaxBufferSizeTearsDown(t *testing.T) {
	resetSIOGlobals(t)

	prev := PollingMaxBufferSize
	PollingMaxBufferSize = 64
	t.Cleanup(func() { PollingMaxBufferSize = prev })

	disconnectErr := make(chan error, 1)
	On(EventDisconnect, func(p *EventPayload) {
		select {
		case disconnectErr <- p.Error:
		default:
		}
	})

	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	sid, _, _ := pollOpen(t, c)
	body := append([]byte("42[\"big\",\""), bytes.Repeat([]byte{'x'}, 200)...)
	body = append(body, []byte("\"]")...)
	resp, st := pollPost(t, c, sid, body)
	require.Equal(t, http.StatusBadRequest, st)
	require.Contains(t, string(resp), `"code":3`)

	select {
	case err := <-disconnectErr:
		require.ErrorIs(t, err, ErrPollingBodyTooLarge)
	case <-time.After(2 * time.Second):
		t.Fatal("oversize POST did not tear session down")
	}

	// Subsequent GET sees the session gone.
	_, status := pollGet(t, c, sid)
	require.Equal(t, http.StatusBadRequest, status)
}

// TestPollingMaxBufferSizeCountsDecodedBody pins that the limit is applied to
// what Body() returns, not to what arrived on the wire. A Content-Encoding body
// is decompressed into a buffer bounded by the app's BodyLimit, so a small
// compressed POST can expand past PollingMaxBufferSize - which is why
// ingestPolling takes postGate before materialising it.
func TestPollingMaxBufferSizeCountsDecodedBody(t *testing.T) {
	resetSIOGlobals(t)

	prev := PollingMaxBufferSize
	PollingMaxBufferSize = 64
	t.Cleanup(func() { PollingMaxBufferSize = prev })

	disconnectErr := make(chan error, 1)
	On(EventDisconnect, func(p *EventPayload) {
		select {
		case disconnectErr <- p.Error:
		default:
		}
	})

	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	sid, _, _ := pollOpen(t, c)

	plain := append([]byte(`42["big","`), bytes.Repeat([]byte{'x'}, 4096)...)
	plain = append(plain, []byte(`"]`)...)

	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	_, err := zw.Write(plain)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	require.Less(t, compressed.Len(), PollingMaxBufferSize,
		"the compressed body must fit under the limit for this test to mean anything")

	url := "http://test/?EIO=4&transport=polling&sid=" + sid
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(compressed.Bytes()))
	require.NoError(t, err)
	req.Header.Set(fiber.HeaderContentEncoding, "gzip")
	resp, err := c.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	respBody, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	require.Contains(t, string(respBody), `"code":3`)

	select {
	case err := <-disconnectErr:
		require.ErrorIs(t, err, ErrPollingBodyTooLarge)
	case <-time.After(2 * time.Second):
		t.Fatal("oversize decompressed POST did not tear session down")
	}
}

// c.Body returns the text of an error in the place of a body it cannot read or
// decode. That text must not be taken for packets, and the session ends.
func TestPollingUnreadableBodyTearsDown(t *testing.T) {
	const limit = 32 << 10
	huge := strings.Repeat("6", limit+1)
	gzipped := func(s string) string { return string(fasthttp.AppendGzipBytes(nil, []byte(s))) }
	for _, tt := range []struct {
		name, body, coding string
		want               error
	}{
		{"gzip over BodyLimit", gzipped(huge), "gzip", ErrPollingBodyTooLarge},
		{"stream over BodyLimit", huge, "", ErrPollingBodyTooLarge},
		{"truncated gzip", gzipped(`42["n"]`)[:15], "gzip", io.ErrUnexpectedEOF},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resetSIOGlobals(t)
			prevEnable := EnablePolling
			EnablePolling = true
			t.Cleanup(func() { EnablePolling = prevEnable })
			disconnectErr := make(chan error, 1)
			On(EventDisconnect, func(p *EventPayload) { disconnectErr <- p.Error })
			app := fiber.New(fiber.Config{BodyLimit: limit, StreamRequestBody: true})
			app.All("/", New(func(*Websocket) {}))

			_, sid := pollAs(t, app, http.MethodGet, "", "", "")
			pollAs(t, app, http.MethodPost, sid, "40", "")
			status, body := pollAs(t, app, http.MethodPost, sid, tt.body, "", fiber.HeaderContentEncoding, tt.coding)
			require.Equal(t, http.StatusBadRequest, status)
			require.Contains(t, body, `"code":3`)
			require.ErrorIs(t, await(t, disconnectErr), tt.want)
		})
	}
}

// A POST body may have one gzip or deflate coding. Others are refused before
// they are decoded, and the session goes on.
func TestPollingContentEncoding(t *testing.T) {
	resetSIOGlobals(t)

	var events atomic.Int32
	On("n", func(*EventPayload) { events.Add(1) })
	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()
	sid, _, _ := pollOpen(t, c)
	pollPost(t, c, sid, []byte("40"))

	plain := []byte(`42["n"]`)
	gzipped := fasthttp.AppendGzipBytes(nil, plain)
	for _, tt := range []struct {
		codings    []string // one header line each
		body       []byte
		wantStatus int
		wantAccept string
	}{
		{[]string{"br"}, fasthttp.AppendBrotliBytes(nil, plain), 400, "gzip, deflate"},
		{[]string{"gzip", "gzip"}, fasthttp.AppendGzipBytes(nil, gzipped), 400, "gzip, deflate"},
		{[]string{"identity, ,X-Gzip"}, gzipped, 200, ""},
		{[]string{"deflate"}, fasthttp.AppendDeflateBytes(nil, plain), 200, ""},
	} {
		req, err := http.NewRequest(http.MethodPost, "http://test/?EIO=4&transport=polling&sid="+sid, bytes.NewReader(tt.body))
		require.NoError(t, err)
		req.Header["Content-Encoding"] = tt.codings
		res, err := c.Do(req)
		require.NoError(t, err)
		body, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		require.NoError(t, res.Body.Close())

		require.Equal(t, tt.wantStatus, res.StatusCode, tt.codings)
		require.Equal(t, tt.wantAccept, res.Header.Get("Accept-Encoding"), tt.codings)
		require.Equal(t, tt.wantStatus == 400, strings.Contains(string(body), `"code":3`), tt.codings)
	}
	require.EqualValues(t, 2, events.Load())
}

// TestPollingErrorBodyAllCodes covers the pollingErrorBody mapping for
// every documented engine.io error code.
func TestPollingErrorBodyAllCodes(t *testing.T) {
	cases := []struct {
		code   int
		status int
		want   string
	}{
		{0, http.StatusBadRequest, "Transport unknown"},
		{1, http.StatusBadRequest, "Session ID unknown"},
		{2, http.StatusBadRequest, "Bad handshake method"},
		{3, http.StatusBadRequest, "Bad request"},
		{4, http.StatusForbidden, "Forbidden"},
		{5, http.StatusBadRequest, "Unsupported protocol version"},
		{99, http.StatusBadRequest, "Unknown error"},
	}
	for _, tc := range cases {
		st, body := pollingErrorBody(tc.code)
		require.Equal(t, tc.status, st)
		require.Contains(t, body, tc.want, "code=%d body=%q", tc.code, body)
		require.Contains(t, body, fmt.Sprintf(`"code":%d`, tc.code))
	}
}

// TestPollQueueOversizeFrameEmittedAlone covers the docstring guarantee:
// a single frame larger than maxBytes is emitted alone instead of
// blocking forever.
func TestPollQueueOversizeFrameEmittedAlone(t *testing.T) {
	q := newPollQueue()
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	big := bytes.Repeat([]byte{'x'}, 4096)
	q.enqueue(big)
	frames, _ := q.drain(ctx, 256) // maxBytes is 256, but the frame is 4096
	require.Len(t, frames, 1)
	require.Equal(t, big, frames[0])
}

// A frame that a fan-out shares counts with the head it still lacks.
func TestPollQueueDrainCountsEventHead(t *testing.T) {
	q := newPollQueue()
	q.head = []byte("42/n,")
	for range 3 {
		q.enqueue([]byte(`["e"]`))
	}
	frames, _ := q.drain(context.Background(), 31) // 10+1+10+1+10 is one too many
	require.Len(t, frames, 2)
}

// TestPollingHandshakeTimeoutEnforced verifies a polling client that
// opens a session and never POSTs SIO CONNECT is torn down within the
// configured HandshakeTimeout, parity with the WebSocket path.
func TestPollingHandshakeTimeoutEnforced(t *testing.T) {
	resetSIOGlobals(t)

	prev := HandshakeTimeout
	HandshakeTimeout = 80 * time.Millisecond
	defer func() { HandshakeTimeout = prev }()

	disconnected := make(chan error, 1)
	On(EventDisconnect, func(p *EventPayload) {
		select {
		case disconnected <- p.Error:
		default:
		}
	})

	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	sid, _, _ := pollOpen(t, c)

	// Do not POST "40". Wait for the handshake timer to fire.
	select {
	case err := <-disconnected:
		require.ErrorIs(t, err, ErrHandshakeClosed)
	case <-time.After(2 * time.Second):
		t.Fatal("polling handshake timer did not tear session down")
	}

	// Subsequent GET sees the session gone.
	_, status := pollGet(t, c, sid)
	require.Equal(t, http.StatusBadRequest, status)
}

// TestPollingHeartbeatTimeoutTearsDown verifies that a polling session
// torn down with ErrHeartbeatTimeout (as the heartbeat timer does when
// the client stops responding) cleans up the session, drains any
// in-flight long-poll, and rejects subsequent GETs with engine.io code
// 1.
//
// We invoke disconnected directly rather than waiting for the real
// heartbeat enforcer, mirroring the same pattern used by
// TestSocketIOHeartbeat to avoid racing previously-spawned pong
// goroutines on the package-level PingInterval/PingTimeout globals.
func TestPollingHeartbeatTimeoutTearsDown(t *testing.T) {
	resetSIOGlobals(t)

	disconnectErr := make(chan error, 1)
	On(EventDisconnect, func(p *EventPayload) {
		select {
		case disconnectErr <- p.Error:
		default:
		}
	})

	kwsCh := make(chan *Websocket, 1)
	On(EventConnect, func(p *EventPayload) {
		select {
		case kwsCh <- p.Kws:
		default:
		}
	})

	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	sid, _, _ := pollOpen(t, c)
	_, _ = pollPost(t, c, sid, []byte(`40`))
	var kws *Websocket
	select {
	case kws = <-kwsCh:
	case <-time.After(2 * time.Second):
		t.Fatal("EventConnect did not fire")
	}
	// Drain the connect ack first so the next GET will block on the
	// queue and be released by disconnected.
	_, _ = pollGet(t, c, sid)

	// Start an in-flight long-poll, then simulate a heartbeat timeout
	// from another goroutine (the production heartbeat timer does the
	// same on PingInterval+PingTimeout expiry).
	pollResp := make(chan int, 1)
	go func() {
		_, st := pollGet(t, c, sid)
		pollResp <- st
	}()
	time.Sleep(50 * time.Millisecond)
	kws.disconnected(ErrHeartbeatTimeout)

	select {
	case err := <-disconnectErr:
		require.ErrorIs(t, err, ErrHeartbeatTimeout)
	case <-time.After(2 * time.Second):
		t.Fatal("EventDisconnect did not fire with ErrHeartbeatTimeout")
	}

	// The blocked long-poll wakes up and returns code 1 (empty buffer
	// + closed flag).
	select {
	case st := <-pollResp:
		require.Equal(t, http.StatusBadRequest, st,
			"long-poll should report unknown sid after heartbeat timeout")
	case <-time.After(2 * time.Second):
		t.Fatal("long-poll did not return after heartbeat timeout")
	}

	// Subsequent GET also reports unknown sid.
	_, status := pollGet(t, c, sid)
	require.Equal(t, http.StatusBadRequest, status)
}

// TestPollingGateReleasedBeforeBodyWrite verifies that the long-poll
// gate is released BEFORE the response body is written, so a slow client
// (or any post-drain blocking) does not strand legitimate retry GETs.
func TestPollingGateReleasedBeforeBodyWrite(t *testing.T) {
	resetSIOGlobals(t)

	kwsCh := make(chan *Websocket, 1)
	On(EventConnect, func(p *EventPayload) {
		select {
		case kwsCh <- p.Kws:
		default:
		}
	})

	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	sid, _, _ := pollOpen(t, c)
	_, _ = pollPost(t, c, sid, []byte(`40`))
	var kws *Websocket
	select {
	case kws = <-kwsCh:
	case <-time.After(2 * time.Second):
		t.Fatal("EventConnect did not fire")
	}
	_, _ = pollGet(t, c, sid) // drain CONNECT ack

	// Start a long-poll, then enqueue a frame and immediately fire a
	// second GET. The first GET should already have released the gate
	// after drain, so the second GET should not be rejected with code 3.
	first := make(chan int, 1)
	go func() {
		_, st := pollGet(t, c, sid)
		first <- st
	}()
	time.Sleep(50 * time.Millisecond)
	kws.EmitEvent("ping", []byte(`1`))
	require.Equal(t, http.StatusOK, <-first)

	// Now emit again and immediately fire two parallel polls. The
	// gate's early-release should let one of them succeed without
	// blocking on the other.
	kws.EmitEvent("ping", []byte(`2`))
	g1 := make(chan int, 1)
	g2 := make(chan int, 1)
	go func() {
		_, st := pollGet(t, c, sid)
		g1 <- st
	}()
	go func() {
		_, st := pollGet(t, c, sid)
		g2 <- st
	}()
	// One returns 200 (drained the queued frame), the other may return
	// either 200 (drained empty after timeout) or 400 (concurrent gate).
	// The invariant we test: the WINNER is unblocked promptly. Both
	// channels MUST be drained so the goroutines do not outlive the
	// test (writing to a closed t via require would race the runtime).
	deadline := time.After(MaxPollWait + 2*time.Second)
	for got := 0; got < 2; got++ {
		select {
		case st := <-g1:
			require.Contains(t, []int{http.StatusOK, http.StatusBadRequest}, st)
		case st := <-g2:
			require.Contains(t, []int{http.StatusOK, http.StatusBadRequest}, st)
		case <-deadline:
			t.Fatalf("only %d/2 GETs completed; gate likely still held", got)
		}
	}
}

// TestPollingBinaryOutboundEncoded verifies that Emit(data, BinaryMessage)
// on a polling session encodes the bytes as the engine.io v4 polling
// "b<base64>" text packet rather than enqueuing raw binary.
func TestPollingBinaryOutboundEncoded(t *testing.T) {
	resetSIOGlobals(t)

	kwsCh := make(chan *Websocket, 1)
	On(EventConnect, func(p *EventPayload) {
		select {
		case kwsCh <- p.Kws:
		default:
		}
	})

	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	sid, _, _ := pollOpen(t, c)
	_, _ = pollPost(t, c, sid, []byte(`40`))
	var kws *Websocket
	select {
	case kws = <-kwsCh:
	case <-time.After(2 * time.Second):
		t.Fatal("EventConnect did not fire")
	}
	_, _ = pollGet(t, c, sid) // drain CONNECT ack

	payload := []byte{0xDE, 0xAD, 0xBE, 0xEF}
	kws.Emit(payload, BinaryMessage)

	body, _ := pollGet(t, c, sid)
	frames := splitPollFrames(body)
	var sawBinary bool
	for _, f := range frames {
		if len(f) > 1 && f[0] == 'b' {
			dec := make([]byte, base64.StdEncoding.DecodedLen(len(f)-1))
			n, derr := base64.StdEncoding.Decode(dec, f[1:])
			require.NoError(t, derr)
			require.Equal(t, payload, dec[:n])
			sawBinary = true
			break
		}
	}
	require.Truef(t, sawBinary, "expected b<base64> frame in drain, got %q", body)
}

// TestPollingQueueOverflowDrop verifies that with DropFramesOnOverflow
// true and PollQueueMaxFrames small, excess emits drop the offending
// frame and surface ErrSendQueueOverflow without tearing the session
// down.
func TestPollingQueueOverflowDrop(t *testing.T) {
	resetSIOGlobals(t)

	// Restore via t.Cleanup (runs AFTER all defers, so AFTER td()
	// shuts down the test server and AFTER resetSIOGlobals waited for
	// every session to release). Plain defer here would restore globals
	// BEFORE a heartbeat tick has actually finished, racing it on
	// PollQueueMaxFrames / DropFramesOnOverflow.
	prevCap, prevDrop := PollQueueMaxFrames, DropFramesOnOverflow
	PollQueueMaxFrames = 4
	DropFramesOnOverflow = true
	t.Cleanup(func() {
		PollQueueMaxFrames = prevCap
		DropFramesOnOverflow = prevDrop
	})

	overflow := make(chan struct{}, 16)
	On(EventError, func(p *EventPayload) {
		if errors.Is(p.Error, ErrSendQueueOverflow) {
			select {
			case overflow <- struct{}{}:
			default:
			}
		}
	})

	kwsCh := make(chan *Websocket, 1)
	On(EventConnect, func(p *EventPayload) {
		select {
		case kwsCh <- p.Kws:
		default:
		}
	})

	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	sid, _, _ := pollOpen(t, c)
	_, _ = pollPost(t, c, sid, []byte(`40`))
	var kws *Websocket
	select {
	case kws = <-kwsCh:
	case <-time.After(2 * time.Second):
		t.Fatal("EventConnect did not fire")
	}
	_, _ = pollGet(t, c, sid)

	// Emit more frames than the queue can hold. Without GETs to drain
	// them, the queue saturates after PollQueueMaxFrames.
	for i := 0; i < 20; i++ {
		kws.EmitEvent("e", []byte(`1`))
	}

	require.Eventually(t, func() bool { return len(overflow) > 0 },
		2*time.Second, 10*time.Millisecond,
		"expected ErrSendQueueOverflow event after exceeding cap")
	require.True(t, kws.IsAlive(),
		"DropFramesOnOverflow=true must keep the session alive")
}

// TestPollingQueueOverflowDisconnect verifies that with the default
// DropFramesOnOverflow=false, exceeding PollQueueMaxFrames tears the
// session down with ErrSendQueueClosed.
func TestPollingQueueOverflowDisconnect(t *testing.T) {
	resetSIOGlobals(t)

	// See TestPollingQueueOverflowDrop for why t.Cleanup is required
	// instead of a plain defer.
	prevCap := PollQueueMaxFrames
	PollQueueMaxFrames = 4
	t.Cleanup(func() { PollQueueMaxFrames = prevCap })

	disconnectErr := make(chan error, 1)
	On(EventDisconnect, func(p *EventPayload) {
		select {
		case disconnectErr <- p.Error:
		default:
		}
	})

	kwsCh := make(chan *Websocket, 1)
	On(EventConnect, func(p *EventPayload) {
		select {
		case kwsCh <- p.Kws:
		default:
		}
	})

	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	sid, _, _ := pollOpen(t, c)
	_, _ = pollPost(t, c, sid, []byte(`40`))
	var kws *Websocket
	select {
	case kws = <-kwsCh:
	case <-time.After(2 * time.Second):
		t.Fatal("EventConnect did not fire")
	}
	_, _ = pollGet(t, c, sid)

	for i := 0; i < 20; i++ {
		kws.EmitEvent("e", []byte(`1`))
	}

	select {
	case err := <-disconnectErr:
		require.ErrorIs(t, err, ErrSendQueueClosed)
	case <-time.After(2 * time.Second):
		t.Fatal("queue overflow did not disconnect session")
	}
}

func TestPollingQueueOverflowDuringCallbackFiresDisconnectAfterwards(t *testing.T) {
	resetSIOGlobals(t)
	prevCap := PollQueueMaxFrames
	PollQueueMaxFrames = 4
	t.Cleanup(func() { PollQueueMaxFrames = prevCap })

	var mu sync.Mutex
	var order []string
	var errs []error
	On(EventDisconnect, func(p *EventPayload) {
		mu.Lock()
		order = append(order, "disconnect")
		errs = append(errs, p.Error)
		mu.Unlock()
	})
	_, c, td := newPollingTestServer(t, func(kws *Websocket) {
		for i := 0; i < 20 && kws.IsAlive(); i++ {
			kws.EmitEvent("e", []byte(`1`))
		}
		mu.Lock()
		order = append(order, "accept returned")
		mu.Unlock()
	})
	defer td()

	sid, _, _ := pollOpen(t, c)
	_, _ = pollPost(t, c, sid, []byte(`40`))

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

// TestPollingHandshakeTimerStoppedAfterConnect verifies the polling
// HandshakeTimeout AfterFunc is stopped as soon as SIO CONNECT arrives, so the
// closure does not pin the *Websocket on the runtime timer heap after the
// handshake has completed.
func TestPollingHandshakeTimerStoppedAfterConnect(t *testing.T) {
	resetSIOGlobals(t)

	prevHS := HandshakeTimeout
	HandshakeTimeout = 5 * time.Second
	t.Cleanup(func() { HandshakeTimeout = prevHS })

	disconnected := make(chan struct{}, 1)
	On(EventDisconnect, func(_ *EventPayload) {
		select {
		case disconnected <- struct{}{}:
		default:
		}
	})

	kwsCh := make(chan *Websocket, 1)
	On(EventConnect, func(p *EventPayload) {
		select {
		case kwsCh <- p.Kws:
		default:
		}
	})

	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	sid, _, _ := pollOpen(t, c)
	_, _ = pollPost(t, c, sid, []byte(`40`))
	var kws *Websocket
	select {
	case kws = <-kwsCh:
	case <-time.After(2 * time.Second):
		t.Fatal("EventConnect did not fire")
	}
	timer := kws.handshakeTimer.Load()
	require.NotNil(t, timer, "polling session should schedule handshakeTimer")

	kws.Close()
	<-disconnected

	// Stop returns false in two cases: timer was already stopped, OR it had
	// already fired and run its closure. Calling Stop here after CONNECT and
	// Close discriminates: if the CONNECT path stopped the timer, this returns
	// false and the AfterFunc closure never gets a chance to run. We assert
	// both: timer.Stop()==false AND no second EventDisconnect fired.
	require.False(t, timer.Stop(),
		"handshakeTimer should be stopped after SIO CONNECT")
	select {
	case <-disconnected:
		t.Fatal("handshakeTimer fired after Close; timer was not stopped")
	case <-time.After(50 * time.Millisecond):
		// expected: no second disconnect event
	}
}

// TestPollingCallbackPanicCleansUp verifies that a panic in the user callback
// during the first SIO CONNECT runs disconnected() so the heartbeat timer
// and pool entry do not leak.
func TestPollingCallbackPanicCleansUp(t *testing.T) {
	resetSIOGlobals(t)

	_, c, td := newPollingTestServer(t, func(_ *Websocket) {
		panic("intentional callback panic")
	})
	defer td()

	sid, _, status := pollOpen(t, c)
	require.Equal(t, http.StatusOK, status)
	_, status = pollPost(t, c, sid, []byte(`40`))
	require.Equal(t, http.StatusOK, status)

	require.Eventually(t, func() bool {
		for _, w := range pool.all() {
			if k, ok := w.(*Websocket); ok && k.pollQ != nil {
				return false
			}
		}
		return true
	}, 2*time.Second, 10*time.Millisecond,
		"pool should not retain polling session after callback panic")
}

// A panicking EventConnect listener ends the polling session; nothing behind it runs.
func TestPollingConnectListenerPanicRefusesClient(t *testing.T) {
	resetSIOGlobals(t)

	On(EventConnect, func(_ *EventPayload) {
		panic("intentional EventConnect panic")
	})
	var later, events, errs atomic.Int32
	On(EventConnect, func(_ *EventPayload) { later.Add(1) })
	On("members", func(_ *EventPayload) { events.Add(1) })
	On(EventError, func(_ *EventPayload) { errs.Add(1) })
	disconnectErr := make(chan error, 1)
	On(EventDisconnect, func(p *EventPayload) {
		select {
		case disconnectErr <- p.Error:
		default:
		}
	})

	_, c, td := newPollingTestServer(t, func(_ *Websocket) {})
	defer td()

	sid, _, status := pollOpen(t, c)
	require.Equal(t, http.StatusOK, status)
	_, status = pollPost(t, c, sid, []byte("40\x1e42[\"members\"]"))
	require.Equal(t, http.StatusOK, status)

	select {
	case err := <-disconnectErr:
		require.ErrorContains(t, err, `listener panic on "connect"`)
	case <-time.After(2 * time.Second):
		t.Fatal("EventDisconnect did not fire after EventConnect listener panic")
	}

	// The session is gone: a later POST on the same sid meets an unknown sid.
	_, status = pollPost(t, c, sid, []byte(`42["members"]`))
	require.Equal(t, http.StatusBadRequest, status)

	require.Zero(t, events.Load(), "event dispatched for a client no listener accepted")
	require.Zero(t, later.Load(), "EventConnect listener ran after the session ended")
	require.Equal(t, int32(1), errs.Load(), "the panic must be reported exactly once")
	require.Empty(t, pool.all(), "pool should not retain polling session after EventConnect panic")
}

// TestPollingTransportMismatch verifies that a polling request whose sid
// resolves to a WebSocket-only session returns engine.io code 3.
func TestPollingTransportMismatch(t *testing.T) {
	resetSIOGlobals(t)
	prev := EnablePolling
	EnablePolling = true
	defer func() { EnablePolling = prev }()

	// Build a fake WS-only entry by registering a plain *Websocket without
	// pollQ under a known Engine.IO sid.
	const sid = "deadbeef-0000-0000-0000-000000000001"
	kws := &Websocket{UUID: "deadbeef-0000-0000-0000-000000000002", eioSID: sid}
	kws.isAlive.Store(true)
	kws.registerEIOSession()
	defer kws.releaseEIOSession()
	pool.set(kws)
	defer pool.delete(kws.UUID)

	app := fiber.New()
	ln := fasthttputil.NewInmemoryListener()
	app.Get("/", New(func(_ *Websocket) {}))
	go func() { _ = app.Listener(ln) }()
	defer func() { _ = app.Shutdown(); _ = ln.Close() }()

	c := &http.Client{Transport: &http.Transport{
		DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
			return ln.Dial()
		},
	}, Timeout: 5 * time.Second}

	url := fmt.Sprintf("http://test/?EIO=4&transport=polling&sid=%s", sid)
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	resp, err := c.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	require.Contains(t, string(body), `"code":3`)
}

// The pool UUID (socket.id, SetUUID) must not attach a polling request.
func TestPollingUUIDIsNotSessionID(t *testing.T) {
	resetSIOGlobals(t)

	var fired atomic.Int32
	On("whoami", func(*EventPayload) { fired.Add(1) })

	uuids := make(chan string, 2)
	_, client, closeFn := newPollingTestServer(t, func(kws *Websocket) {
		uuids <- kws.GetUUID()
		require.NoError(t, kws.SetUUID("alice"))
		uuids <- kws.GetUUID()
	})
	defer closeFn()

	sid, _, status := pollOpen(t, client)
	require.Equal(t, http.StatusOK, status)
	_, status = pollPost(t, client, sid, []byte("40"))
	require.Equal(t, http.StatusOK, status)

	for range 2 {
		uuid := <-uuids
		require.NotEqual(t, sid, uuid)

		body, status := pollPost(t, client, uuid, []byte(`42["whoami"]`))
		require.Equal(t, http.StatusBadRequest, status)
		require.Contains(t, string(body), `"code":1`)
		body, status = pollGet(t, client, uuid)
		require.Equal(t, http.StatusBadRequest, status)
		require.Contains(t, string(body), `"code":1`)
	}
	require.Zero(t, fired.Load())

	_, status = pollPost(t, client, sid, []byte(`42["whoami"]`))
	require.Equal(t, http.StatusOK, status)
	require.EqualValues(t, 1, fired.Load())
	body, status := pollGet(t, client, sid)
	require.Equal(t, http.StatusOK, status)
	require.Contains(t, string(body), `40{"sid":`)
}

// pollAs sends one polling request through app.Test; without a sid it opens a
// session and returns the sid in place of the body.
func pollAs(t *testing.T, app *fiber.App, method, sid, body, origin string, header ...string) (int, string) {
	t.Helper()
	return pollAt(t, app, "/", method, sid, body, append(header, fiber.HeaderOrigin, origin)...)
}

func pollAt(t *testing.T, app *fiber.App, target, method, sid, body string, header ...string) (int, string) {
	t.Helper()
	target += "?EIO=4&transport=polling"
	if sid != "" {
		target += "&sid=" + sid
	}
	req, err := http.NewRequest(method, target, strings.NewReader(body))
	require.NoError(t, err)
	for i := 0; i+1 < len(header); i += 2 {
		if header[i+1] != "" {
			req.Header.Set(header[i], header[i+1])
		}
	}
	resp, err := app.Test(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	if sid == "" && resp.StatusCode == http.StatusOK {
		var open eioOpenPacket
		require.NoError(t, json.Unmarshal(out[1:], &open))
		return resp.StatusCode, open.SID
	}
	return resp.StatusCode, string(out)
}

func TestPollingHonorsConfigNext(t *testing.T) {
	resetSIOGlobals(t)
	prevEnable := EnablePolling
	EnablePolling = true
	t.Cleanup(func() { EnablePolling = prevEnable })

	var callbacks, events atomic.Int32
	On("whoami", func(*EventPayload) { events.Add(1) })
	app := fiber.New()
	app.All("/", New(func(*Websocket) { callbacks.Add(1) }, fws.Config{
		Next: func(c fiber.Ctx) bool { return c.Get("X-Member") == "" },
	}), func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusUnauthorized) })

	status, _ := pollAs(t, app, http.MethodGet, "", "", "")
	require.Equal(t, fiber.StatusUnauthorized, status)
	status, sid := pollAs(t, app, http.MethodGet, "", "", "", "X-Member", "1")
	require.Equal(t, http.StatusOK, status)

	for _, body := range []string{"40", `42["whoami"]`} {
		status, _ = pollAs(t, app, http.MethodPost, sid, body, "")
		require.Equal(t, fiber.StatusUnauthorized, status)
	}
	status, _ = pollAs(t, app, http.MethodGet, sid, "", "")
	require.Equal(t, fiber.StatusUnauthorized, status)
	require.Zero(t, callbacks.Load())

	for _, body := range []string{"40", `42["whoami"]`} {
		status, _ = pollAs(t, app, http.MethodPost, sid, body, "", "X-Member", "1")
		require.Equal(t, http.StatusOK, status)
	}
	require.EqualValues(t, 1, callbacks.Load())
	require.EqualValues(t, 1, events.Load())
}

// A page of another site can make a browser send a GET that has the user's
// cookies but no Origin. Listeners must not act on the session it opens.
func TestPollingOpenWithoutOriginFiresNothing(t *testing.T) {
	resetSIOGlobals(t)
	prevEnable, prevTimeout := EnablePolling, HandshakeTimeout
	EnablePolling, HandshakeTimeout = true, 50*time.Millisecond
	t.Cleanup(func() { EnablePolling, HandshakeTimeout = prevEnable, prevTimeout })

	const allowed = "https://app.example"
	var fired atomic.Int32
	On(EventDisconnect, func(*EventPayload) { fired.Add(1) })
	On(EventError, func(*EventPayload) { fired.Add(1) })
	app := fiber.New()
	app.All("/", New(func(*Websocket) {}, fws.Config{Origins: []string{allowed}}))

	for _, tt := range []struct {
		origin, packets string
		want            int32
	}{
		{"", "", 0},
		{allowed, "", 2},    // both events of the handshake timeout
		{"", "40\x1e41", 1}, // the POST showed its Origin
	} {
		fired.Store(0)
		_, sid := pollAs(t, app, http.MethodGet, "", "", tt.origin)
		kws, ok := getEIOSession(sid)
		require.True(t, ok)
		if tt.packets != "" {
			pollAs(t, app, http.MethodPost, sid, tt.packets, allowed)
		}
		waitClosed(t, kws, 3*time.Second)
		require.Equal(t, tt.want, fired.Load(), "opened with Origin %q, sent %q", tt.origin, tt.packets)
	}
}

// All sessions of the process share one table, but a sid must not take a client
// past the checks of the endpoint that issued it.
func TestPollingSidStaysAtItsEndpoint(t *testing.T) {
	resetSIOGlobals(t)
	prevEnable := EnablePolling
	EnablePolling = true
	t.Cleanup(func() { EnablePolling = prevEnable })

	newHandler := func(config ...fws.Config) fiber.Handler { return New(func(*Websocket) {}, config...) }
	shared := newHandler()
	app, other := fiber.New(), fiber.New()
	app.All("/shared", shared)
	other.All("/shared", shared)
	skipping := fws.Config{Next: func(c fiber.Ctx) bool { return c.Get("X-Skip") != "" }}
	app.All("/chain", newHandler(skipping), shared)
	app.Get("/methods", newHandler(skipping))
	app.Post("/methods", newHandler(skipping))

	for _, tt := range []struct {
		opened string
		app    *fiber.App
		sentTo string
		skip   string
		want   int
	}{
		{"http://a.example/shared", app, "http://a.example/shared", "", http.StatusOK},
		{"http://a.example/shared", other, "http://a.example/shared", "", http.StatusBadRequest},
		{"http://a.example/shared", app, "http://b.example/shared", "", http.StatusBadRequest},
		{"http://a.example/shared", app, "http://a.example/methods", "", http.StatusBadRequest},
		{"http://a.example/chain", app, "http://a.example/chain", "", http.StatusOK},
		{"http://a.example/chain", app, "http://a.example/chain", "1", http.StatusBadRequest},
		{"http://a.example/methods", app, "http://a.example/methods", "", http.StatusOK},
	} {
		_, sid := pollAt(t, app, tt.opened, http.MethodGet, "", "")
		status, _ := pollAt(t, tt.app, tt.sentTo, http.MethodPost, sid, "40", "X-Skip", tt.skip)
		require.Equal(t, tt.want, status, "%s, then %s %s", tt.opened, tt.sentTo, tt.skip)
	}
}

// Fiber runs the Use chain for a request it refused to read and then answers it
// itself, so nobody would use the session it opens.
func TestPollingSkipsRefusedRequest(t *testing.T) {
	resetSIOGlobals(t)
	prevEnable := EnablePolling
	EnablePolling = true
	t.Cleanup(func() { EnablePolling = prevEnable })

	app := fiber.New(fiber.Config{BodyLimit: 1})
	app.Use(New(func(*Websocket) {}))
	req, err := http.NewRequest(http.MethodGet, "/?EIO=4&transport=polling", strings.NewReader("too large"))
	require.NoError(t, err)
	_, err = app.Test(req)
	require.Error(t, err) // the refusal, which Test reports instead of the answer
	require.Empty(t, pool.all())
}

// A Next or a middleware that lets only upgrades through keeps a route for
// WebSocket, so a request with the upgrade headers must not be served as polling.
func TestPollingRefusesUpgradeRequests(t *testing.T) {
	resetSIOGlobals(t)
	prevEnable := EnablePolling
	EnablePolling = true
	t.Cleanup(func() { EnablePolling = prevEnable })

	upgradesOnly, both := fiber.New(), fiber.New()
	upgradesOnly.All("/", New(func(*Websocket) {}, fws.Config{
		Next: func(c fiber.Ctx) bool { return !fws.IsWebSocketUpgrade(c) },
	}), func(fiber.Ctx) error { return fiber.ErrUpgradeRequired })
	both.All("/", New(func(*Websocket) {}))

	for _, tt := range []struct {
		app                 *fiber.App
		connection, upgrade string
		want                int
	}{
		{upgradesOnly, "keep-alive", "", http.StatusUpgradeRequired},
		{upgradesOnly, "Upgrade", "websocket", http.StatusBadRequest},
		{both, "Upgrade", "websocket/13", http.StatusBadRequest},
		{both, "upgrade", "", http.StatusOK}, // some proxies send this with every request
	} {
		status, _ := pollAs(t, tt.app, http.MethodGet, "", "", "", "Connection", tt.connection, "Upgrade", tt.upgrade)
		require.Equal(t, tt.want, status, "Connection: %s, Upgrade: %s", tt.connection, tt.upgrade)
	}
}

func TestPollingHonorsConfigOrigins(t *testing.T) {
	resetSIOGlobals(t)
	prevEnable := EnablePolling
	EnablePolling = true
	t.Cleanup(func() { EnablePolling = prevEnable })

	const allowed, foreign = "https://app.example", "https://evil.example"
	var callbacks, events atomic.Int32
	On("whoami", func(*EventPayload) { events.Add(1) })
	newApp := func(cfg fws.Config) *fiber.App {
		app := fiber.New()
		app.All("/", New(func(*Websocket) { callbacks.Add(1) }, cfg))
		return app
	}

	origins := []string{allowed}
	app := newApp(fws.Config{Origins: origins})
	origins[0] = foreign

	status, body := pollAs(t, app, http.MethodGet, "", "", foreign)
	require.Equal(t, http.StatusForbidden, status)
	require.Contains(t, body, `"code":4`)

	status, sid := pollAs(t, app, http.MethodGet, "", "", "")
	require.Equal(t, http.StatusOK, status)
	for _, origin := range []string{foreign, "null", ""} {
		status, body = pollAs(t, app, http.MethodPost, sid, "40", origin)
		require.Equal(t, http.StatusForbidden, status, "origin %q", origin)
		require.Contains(t, body, `"code":4`)
	}
	require.Zero(t, callbacks.Load())

	status, _ = pollAs(t, app, http.MethodPost, sid, "40", "HTTPS://APP.EXAMPLE")
	require.Equal(t, http.StatusOK, status)
	require.EqualValues(t, 1, callbacks.Load())

	status, _ = pollAs(t, app, http.MethodPost, sid, `42["whoami"]`, foreign)
	require.Equal(t, http.StatusForbidden, status)
	status, _ = pollAs(t, app, http.MethodGet, sid, "", foreign)
	require.Equal(t, http.StatusForbidden, status)
	require.Zero(t, events.Load())
	status, _ = pollAs(t, app, http.MethodPost, sid, `42["whoami"]`, allowed)
	require.Equal(t, http.StatusOK, status)
	require.EqualValues(t, 1, events.Load())

	lenient := newApp(fws.Config{Origins: []string{allowed}, AllowEmptyOrigin: true})
	status, sid = pollAs(t, lenient, http.MethodGet, "", "", "")
	require.Equal(t, http.StatusOK, status)
	status, _ = pollAs(t, lenient, http.MethodPost, sid, "40", foreign)
	require.Equal(t, http.StatusForbidden, status)
	status, _ = pollAs(t, lenient, http.MethodPost, sid, "40", "")
	require.Equal(t, http.StatusOK, status)
	require.EqualValues(t, 2, callbacks.Load())

	wildcard := newApp(fws.Config{Origins: []string{allowed, "*"}})
	status, sid = pollAs(t, wildcard, http.MethodGet, "", "", foreign)
	require.Equal(t, http.StatusOK, status)
	status, _ = pollAs(t, wildcard, http.MethodPost, sid, "40", "")
	require.Equal(t, http.StatusOK, status)
	require.EqualValues(t, 3, callbacks.Load())
}

// TestPollingRejectsLineBreaksInBase64 verifies that a binary packet with
// CR or LF in its base64 is rejected like any other character outside the
// alphabet (RFC 4648 section 3.3): encoding/base64 skips those two.
func TestPollingRejectsLineBreaksInBase64(t *testing.T) {
	resetSIOGlobals(t)
	var decodeErr error
	On(EventMessage, func(ep *EventPayload) { t.Errorf("listener got %q", ep.Data) })
	On(EventError, func(ep *EventPayload) { decodeErr = ep.Error })
	_, client, teardown := newPollingTestServer(t, func(*Websocket) {})
	defer teardown()

	sid, _, _ := pollOpen(t, client)
	_, status := pollPost(t, client, sid, []byte("40\x1ebAQ\r\nID"))
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, base64.CorruptInputError(2), decodeErr)
}
