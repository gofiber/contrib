package websocket

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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

func TestOriginWithoutHeaderNormalizing(t *testing.T) {
	app := fiber.New(fiber.Config{DisableHeaderNormalizing: true})
	app.Get("/ws", New(func(c *Conn) { c.Close() }, Config{Origins: []string{"https://good.example"}, AllowEmptyOrigin: true}))

	for origin, status := range map[string]int{
		"https://good.example": fiber.StatusSwitchingProtocols,
		"https://evil.example": fiber.StatusForbidden,
		"":                     fiber.StatusSwitchingProtocols,
	} {
		req := httptest.NewRequest(fiber.MethodGet, "/ws", nil)
		for _, h := range handshakeRequestHeaders() {
			req.Header.Set(h[0], h[1])
		}
		if origin != "" {
			req.Header["origin"] = []string{origin}
		}
		resp, err := app.Test(req)
		require.NoError(t, err)
		assert.Equal(t, status, resp.StatusCode, "origin %q", origin)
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
			if tc.status == fiber.StatusMethodNotAllowed {
				assert.Equal(t, fiber.MethodGet, resp.Header.Get(fiber.HeaderAllow))
			}
			if tc.status == fiber.StatusUpgradeRequired {
				assert.Equal(t, "websocket", resp.Header.Get(fiber.HeaderUpgrade))
				assert.Equal(t, "Upgrade", resp.Header.Get(fiber.HeaderConnection))
			} else {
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

// Middleware behind c.Next can still refuse the client. Its handler must not run then.
func TestHandlerDoesNotRunWhenMiddlewareReplacesThe101(t *testing.T) {
	for status, after := range map[int]fiber.Handler{
		fiber.StatusUnauthorized: func(fiber.Ctx) error { return fiber.ErrUnauthorized },
		fiber.StatusForbidden:    func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusForbidden) },
		fiber.StatusOK:           func(c fiber.Ctx) error { c.Response().Reset(); return nil },
	} {
		app := fiber.New()
		app.Use(func(c fiber.Ctx) error {
			if err := c.Next(); err != nil {
				return err
			}
			return after(c)
		})
		app.Get("/ws", New(func(c *Conn) {
			defer c.Close()
			_ = c.WriteMessage(TextMessage, []byte("welcome"))
		}))
		conn, err := net.Dial("tcp", listenTestApp(t, app))
		require.NoError(t, err)
		defer conn.Close()
		req := httptest.NewRequest(fiber.MethodGet, "/ws", nil)
		for _, h := range handshakeRequestHeaders() {
			req.Header.Set(h[0], h[1])
		}
		require.NoError(t, req.Write(conn))
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
		answer, err := io.ReadAll(conn) // to the end of the connection
		require.NoError(t, err)
		assert.Contains(t, string(answer), fmt.Sprintf("HTTP/1.1 %d ", status))
		assert.NotContains(t, string(answer), "welcome")
	}
}

type closerFunc func()

func (f closerFunc) Close() error { f(); return nil }

// The connection belongs to whoever holds it, on the app's own server as well
// as on one that serves app.Handler(), like the front app in Fiber's FAQ. The
// request ends with the handler.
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

			c := receive(t, handedOff)
			receive(t, ended) // the handler has returned and its request is over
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
			require.ErrorIs(t, receive(t, readErr), net.ErrClosed)
			_, err = conn.NetConn().Read(make([]byte, 1))
			require.ErrorIs(t, err, io.EOF)
		})
	}
}

// An upgrade does not keep fasthttp from closing connections the application hijacks itself.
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
	require.NoError(t, err)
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

// A refused handshake leaves no HandshakeTimeout deadline behind on a
// keep-alive connection: the next request on it is answered.
func TestRefusedHandshakeLeavesConnectionUsable(t *testing.T) {
	app := fiber.New()
	app.Get("/ws", New(func(*Conn) {}, Config{Origins: []string{"http://allowed"}, HandshakeTimeout: 50 * time.Millisecond}))
	app.Get("/ok", func(c fiber.Ctx) error { return c.SendString("ok") })
	addr := listenTestApp(t, app)

	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer conn.Close()
	br := bufio.NewReader(conn)
	req := "GET /ws HTTP/1.1\r\nHost: x\r\nOrigin: http://evil\r\n"
	for _, h := range handshakeRequestHeaders() {
		req += h[0] + ": " + h[1] + "\r\n"
	}
	_, err = io.WriteString(conn, req+"\r\n")
	require.NoError(t, err)
	resp, err := http.ReadResponse(br, nil)
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	require.Equal(t, fiber.StatusForbidden, resp.StatusCode)

	time.Sleep(150 * time.Millisecond)
	_, err = io.WriteString(conn, "GET /ok HTTP/1.1\r\nHost: x\r\n\r\n")
	require.NoError(t, err)
	resp, err = http.ReadResponse(br, nil)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, "ok", string(body))
}

// The body of a refusal is the ErrorHandler's, not the library's reason.
func TestRefusalBodyIsTheErrorHandlers(t *testing.T) {
	for name, tc := range map[string]struct {
		handler fiber.ErrorHandler
		body    string
	}{
		"default":     {nil, "Forbidden"},
		"status only": {func(c fiber.Ctx, err error) error { c.Status(fiber.StatusForbidden); return nil }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			app := fiber.New(fiber.Config{ErrorHandler: tc.handler})
			app.Get("/ws", New(func(*Conn) {}, Config{Origins: []string{"http://allowed"}}))
			req := httptest.NewRequest(fiber.MethodGet, "/ws", nil)
			for _, h := range handshakeRequestHeaders() {
				req.Header.Set(h[0], h[1])
			}
			req.Header.Set(fiber.HeaderOrigin, "http://evil")
			resp, err := app.Test(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			assert.Equal(t, fiber.StatusForbidden, resp.StatusCode)
			assert.Equal(t, tc.body, string(body))
		})
	}
}

// Empty and repeated Subprotocols entries are dropped; one that is not a token
// fails New instead of every handshake.
func TestSubprotocolsConfig(t *testing.T) {
	app := fiber.New()
	app.Get("/ws", New(func(*Conn) {}, Config{Subprotocols: []string{"", "chat", "chat"}}))
	addr := listenTestApp(t, app)
	dialer := websocket.Dialer{Subprotocols: []string{"chat"}}
	conn, resp, err := dialer.Dial("ws://"+addr+"/ws", nil)
	require.NoError(t, err)
	defer conn.Close()
	defer resp.Body.Close()
	assert.Equal(t, "chat", conn.Subprotocol())

	assert.PanicsWithValue(t, `websocket: Config.Subprotocols entry "my proto" is not an HTTP token`, func() {
		New(func(*Conn) {}, Config{Subprotocols: []string{"my proto"}})
	})
}
