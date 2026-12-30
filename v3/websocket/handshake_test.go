package websocket

import (
	"bufio"
	"bytes"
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
