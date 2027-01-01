package websocket

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fasthttp/websocket"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

func TestWebSocketMiddlewareDefaultConfig(t *testing.T) {
	app := setupTestApp(Config{}, nil)
	defer app.Shutdown()

	conn, resp, err := websocket.DefaultDialer.Dial("ws://localhost:3000/ws/message", nil)
	defer conn.Close()
	assert.NoError(t, err)
	assert.Equal(t, 101, resp.StatusCode)
	assert.Equal(t, "websocket", resp.Header.Get("Upgrade"))

	var msg fiber.Map
	err = conn.ReadJSON(&msg)
	assert.NoError(t, err)
	assert.Equal(t, "hello websocket", msg["message"])
}

func TestWebSocketMiddlewareConfigOrigin(t *testing.T) {
	t.Run("allow all origins", func(t *testing.T) {
		app := setupTestApp(Config{
			Origins: []string{"*"},
		}, nil)
		defer app.Shutdown()

		conn, resp, err := websocket.DefaultDialer.Dial("ws://localhost:3000/ws/message", http.Header{
			"Origin": []string{"http://localhost:3000"},
		})
		defer conn.Close()
		assert.NoError(t, err)
		assert.Equal(t, fiber.StatusSwitchingProtocols, resp.StatusCode)
		assert.Equal(t, "websocket", resp.Header.Get("Upgrade"))

		var msg fiber.Map
		err = conn.ReadJSON(&msg)
		assert.Nil(t, err)
		assert.Equal(t, "hello websocket", msg["message"])
	})

	t.Run("allowed origin", func(t *testing.T) {
		app := setupTestApp(Config{
			Origins: []string{"http://localhost:3000"},
		}, nil)
		defer app.Shutdown()
		conn, resp, err := websocket.DefaultDialer.Dial("ws://localhost:3000/ws/message", http.Header{
			"Origin": []string{"http://localhost:3000"},
		})
		defer conn.Close()
		assert.NoError(t, err)
		assert.Equal(t, fiber.StatusSwitchingProtocols, resp.StatusCode)
		assert.Equal(t, "websocket", resp.Header.Get("Upgrade"))

		var msg fiber.Map
		err = conn.ReadJSON(&msg)
		assert.NoError(t, err)
		assert.Equal(t, "hello websocket", msg["message"])
	})

	t.Run("empty origin rejected by default", func(t *testing.T) {
		app := setupTestApp(Config{
			Origins: []string{"http://localhost:3000"},
		}, nil)
		defer app.Shutdown()
		conn, resp, err := websocket.DefaultDialer.Dial("ws://localhost:3000/ws/message", nil)
		if conn != nil {
			defer conn.Close()
		}
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "bad handshake")
		// RFC 6455: a rejected origin is answered with 403 (section 4.2.2) and the
		// supported version is advertised (section 4.4).
		assert.Equal(t, fiber.StatusForbidden, resp.StatusCode)
		assert.Equal(t, "13", resp.Header.Get(fiber.HeaderSecWebSocketVersion))
		assert.Equal(t, "", resp.Header.Get("Upgrade"))

		assert.Nil(t, conn)
	})

	t.Run("empty origin allowed with config", func(t *testing.T) {
		app := setupTestApp(Config{
			Origins:          []string{"http://localhost:3000"},
			AllowEmptyOrigin: true,
		}, nil)
		defer app.Shutdown()
		conn, resp, err := websocket.DefaultDialer.Dial("ws://localhost:3000/ws/message", nil)
		defer conn.Close()
		assert.NoError(t, err)
		assert.Equal(t, fiber.StatusSwitchingProtocols, resp.StatusCode)
		assert.Equal(t, "websocket", resp.Header.Get("Upgrade"))

		var msg fiber.Map
		err = conn.ReadJSON(&msg)
		assert.NoError(t, err)
		assert.Equal(t, "hello websocket", msg["message"])
	})

	t.Run("wildcard in list", func(t *testing.T) {
		app := setupTestApp(Config{
			Origins: []string{"http://localhost:3000", "*"},
		}, nil)
		defer app.Shutdown()
		conn, resp, err := websocket.DefaultDialer.Dial("ws://localhost:3000/ws/message", http.Header{
			"Origin": []string{"http://localhost:5000"},
		})
		if !assert.NoError(t, err) {
			return
		}
		defer conn.Close()
		assert.Equal(t, fiber.StatusSwitchingProtocols, resp.StatusCode)
		assert.Equal(t, "websocket", resp.Header.Get("Upgrade"))

		var msg fiber.Map
		err = conn.ReadJSON(&msg)
		assert.NoError(t, err)
		assert.Equal(t, "hello websocket", msg["message"])
	})

	t.Run("wildcard in list allows empty origin", func(t *testing.T) {
		app := setupTestApp(Config{
			Origins: []string{"http://localhost:3000", "*"},
		}, nil)
		defer app.Shutdown()
		// Explicitly test with no Origin header (nil headers = no Origin sent)
		conn, resp, err := websocket.DefaultDialer.Dial("ws://localhost:3000/ws/message", nil)
		if !assert.NoError(t, err) {
			return
		}
		defer conn.Close()
		assert.Equal(t, fiber.StatusSwitchingProtocols, resp.StatusCode)
		assert.Equal(t, "websocket", resp.Header.Get("Upgrade"))

		var msg fiber.Map
		err = conn.ReadJSON(&msg)
		assert.NoError(t, err)
		assert.Equal(t, "hello websocket", msg["message"])
	})

	t.Run("disallowed origin", func(t *testing.T) {
		app := setupTestApp(Config{
			Origins: []string{"http://localhost:3000"},
		}, nil)
		defer app.Shutdown()
		conn, resp, err := websocket.DefaultDialer.Dial("ws://localhost:3000/ws/message", http.Header{
			"Origin": []string{"http://localhost:5000"},
		})
		defer conn.Close()
		assert.Equal(t, err.Error(), "websocket: bad handshake")
		assert.Equal(t, fiber.StatusForbidden, resp.StatusCode)
		assert.Equal(t, "13", resp.Header.Get(fiber.HeaderSecWebSocketVersion))
		assert.Equal(t, "", resp.Header.Get("Upgrade"))

		assert.Nil(t, conn)
	})
}

func TestWebSocketMiddlewareBufferSize(t *testing.T) {
	app := setupTestApp(Config{
		Origins:         []string{"*"},
		WriteBufferSize: 10,
	}, nil)
	defer app.Shutdown()

	conn, resp, err := websocket.DefaultDialer.Dial("ws://localhost:3000/ws/message", nil)
	defer conn.Close()
	assert.NoError(t, err)
	assert.Equal(t, 101, resp.StatusCode)
	assert.Equal(t, "websocket", resp.Header.Get("Upgrade"))

	var msg fiber.Map
	err = conn.ReadJSON(&msg)
	assert.NoError(t, err)
	assert.Equal(t, "hello websocket", msg["message"])
}

func TestWebSocketConnParams(t *testing.T) {
	app := setupTestApp(Config{}, func(c *Conn) {
		param1 := c.Params("param1")
		param2 := c.Params("param2")
		paramDefault := c.Params("paramDefault", "default")

		assert.Equal(t, "value1", param1)
		assert.Equal(t, "value2", param2)
		assert.Equal(t, "default", paramDefault)

		c.WriteJSON(fiber.Map{
			"message": "hello websocket",
		})
	})
	defer app.Shutdown()

	conn, resp, err := websocket.DefaultDialer.Dial("ws://localhost:3000/ws/message/value1/value2", nil)
	defer conn.Close()
	assert.NoError(t, err)
	assert.Equal(t, 101, resp.StatusCode)
	assert.Equal(t, "websocket", resp.Header.Get("Upgrade"))

	var msg fiber.Map
	err = conn.ReadJSON(&msg)
	assert.NoError(t, err)
	assert.Equal(t, "hello websocket", msg["message"])
}

func TestWebSocketConnQuery(t *testing.T) {
	app := setupTestApp(Config{}, func(c *Conn) {
		query1 := c.Query("query1")
		query2 := c.Query("query2")
		queryDefault := c.Query("queryDefault", "default")

		assert.Equal(t, "value1", query1)
		assert.Equal(t, "value2", query2)
		assert.Equal(t, "default", queryDefault)

		c.WriteJSON(fiber.Map{
			"message": "hello websocket",
		})
	})
	defer app.Shutdown()

	conn, resp, err := websocket.DefaultDialer.Dial("ws://localhost:3000/ws/message?query1=value1&query2=value2", nil)
	defer conn.Close()
	assert.NoError(t, err)
	assert.Equal(t, 101, resp.StatusCode)
	assert.Equal(t, "websocket", resp.Header.Get("Upgrade"))

	var msg fiber.Map
	err = conn.ReadJSON(&msg)
	assert.NoError(t, err)
	assert.Equal(t, "hello websocket", msg["message"])
}

func TestWebSocketConnHeaders(t *testing.T) {
	app := setupTestApp(Config{}, func(c *Conn) {
		header1 := c.Headers("Header1")
		header2 := c.Headers("Header2")
		contentType := c.Headers("Content-Type")
		headerDefault := c.Headers("HeaderDefault", "valueDefault")

		assert.Equal(t, "value1", header1)
		assert.Equal(t, "value2", header2)
		assert.Equal(t, "application/json", contentType)
		assert.Equal(t, "valueDefault", headerDefault)

		c.WriteJSON(fiber.Map{
			"message": "hello websocket",
		})
	})
	defer app.Shutdown()

	conn, resp, err := websocket.DefaultDialer.Dial("ws://localhost:3000/ws/message", http.Header{
		"header1":      []string{"value1"},
		"header2":      []string{"value2"},
		"content-type": []string{"application/json"},
	})
	defer conn.Close()
	assert.NoError(t, err)
	assert.Equal(t, 101, resp.StatusCode)
	assert.Equal(t, "websocket", resp.Header.Get("Upgrade"))

	var msg fiber.Map
	err = conn.ReadJSON(&msg)
	assert.NoError(t, err)
	assert.Equal(t, "hello websocket", msg["message"])
}

func TestWebSocketConnCookies(t *testing.T) {
	app := setupTestApp(Config{}, func(c *Conn) {
		cookie1 := c.Cookies("Cookie1")
		cookie2 := c.Cookies("Cookie2")
		cookieDefault := c.Headers("CookieDefault", "valueDefault")

		assert.Equal(t, "value1", cookie1)
		assert.Equal(t, "value2", cookie2)
		assert.Equal(t, "valueDefault", cookieDefault)

		c.WriteJSON(fiber.Map{
			"message": "hello websocket",
		})
	})
	defer app.Shutdown()

	conn, resp, err := websocket.DefaultDialer.Dial("ws://localhost:3000/ws/message", http.Header{
		"header1": []string{"value1"},
		"header2": []string{"value2"},
		"Cookie":  []string{"Cookie1=value1; Cookie2=value2"},
	})
	defer conn.Close()
	assert.NoError(t, err)
	assert.Equal(t, 101, resp.StatusCode)
	assert.Equal(t, "websocket", resp.Header.Get("Upgrade"))

	var msg fiber.Map
	err = conn.ReadJSON(&msg)
	assert.NoError(t, err)
	assert.Equal(t, "hello websocket", msg["message"])
}

func TestWebSocketConnLocals(t *testing.T) {
	app := setupTestApp(Config{}, func(c *Conn) {
		local1 := c.Locals("local1")
		local2 := c.Locals("local2")

		assert.Equal(t, "value1", local1)
		assert.Equal(t, "value2", local2)

		c.WriteJSON(fiber.Map{
			"message": "hello websocket",
		})
	})
	defer app.Shutdown()

	conn, resp, err := websocket.DefaultDialer.Dial("ws://localhost:3000/ws/message", nil)
	defer conn.Close()
	assert.NoError(t, err)
	assert.Equal(t, 101, resp.StatusCode)
	assert.Equal(t, "websocket", resp.Header.Get("Upgrade"))

	var msg fiber.Map
	err = conn.ReadJSON(&msg)
	assert.NoError(t, err)
	assert.Equal(t, "hello websocket", msg["message"])
}

func TestWebSocketConnLocalsSeeMiddlewareStateAtUpgradeTime(t *testing.T) {
	// Middleware often sets a local for the request and clears it after c.Next;
	// the handler must see the value present while the chain was on the stack.
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals("claims", "admin")
		err := c.Next()
		c.Locals("claims", nil)
		return err
	})
	app.Get("/ws", New(func(c *Conn) {
		_ = c.WriteJSON(fiber.Map{"claims": c.Locals("claims")})
	}))
	go app.Listen(":3000", fiber.ListenConfig{DisableStartupMessage: true})
	defer app.Shutdown()
	require.Eventually(t, func() bool {
		conn, err := net.Dial("tcp", "localhost:3000")
		if err != nil {
			return false
		}
		conn.Close()
		return true
	}, 5*time.Second, 10*time.Millisecond)

	conn, _, err := websocket.DefaultDialer.Dial("ws://localhost:3000/ws", nil)
	require.NoError(t, err)
	defer conn.Close()

	var msg fiber.Map
	require.NoError(t, conn.ReadJSON(&msg))
	assert.Equal(t, "admin", msg["claims"])
}

func TestWebSocketConnIP(t *testing.T) {
	app := setupTestApp(Config{}, func(c *Conn) {
		ip := c.IP()

		assert.Equal(t, "127.0.0.1", ip)

		c.WriteJSON(fiber.Map{
			"message": "hello websocket",
		})
	})
	defer app.Shutdown()

	conn, resp, err := websocket.DefaultDialer.Dial("ws://localhost:3000/ws/message", nil)
	defer conn.Close()
	assert.NoError(t, err)
	assert.Equal(t, 101, resp.StatusCode)
	assert.Equal(t, "websocket", resp.Header.Get("Upgrade"))

	var msg fiber.Map
	err = conn.ReadJSON(&msg)
	assert.NoError(t, err)
	assert.Equal(t, "hello websocket", msg["message"])
}

// TestWebSocketConnIPSafeCopy verifies that conn.IP() returns a safe copy
// that is not corrupted when fasthttp reuses its internal buffer for
// subsequent requests. See: gofiber/fiber#4208, gofiber/contrib#1800
func TestWebSocketConnIPSafeCopy(t *testing.T) {
	const iterations = 5
	ips := make(chan string, iterations)

	app := setupTestApp(Config{}, func(c *Conn) {
		// Read the IP and send it back; the value must remain "127.0.0.1"
		// even after fasthttp recycles the underlying request buffer.
		ips <- c.IP()
		c.WriteJSON(fiber.Map{"ip": c.IP()})
	})
	defer app.Shutdown()

	for i := 0; i < iterations; i++ {
		conn, _, err := websocket.DefaultDialer.Dial("ws://localhost:3000/ws/message", nil)
		require.NoError(t, err)
		var msg fiber.Map
		err = conn.ReadJSON(&msg)
		require.NoError(t, err)
		assert.Equal(t, "127.0.0.1", msg["ip"])
		conn.Close()
	}

	close(ips)
	for ip := range ips {
		assert.Equal(t, "127.0.0.1", ip, "conn.IP() must be a safe copy, not a reference to recycled fasthttp buffer")
	}
}

func TestWebSocketCompressionAfterHandlerReturns(t *testing.T) {
	writeErr := make(chan error, 1)
	handlerReturning := make(chan struct{})
	app := setupTestApp(Config{
		EnableCompression: true,
	}, func(c *Conn) {
		defer close(handlerReturning)
		conn := c.Conn
		go func() {
			<-handlerReturning
			conn.EnableWriteCompression(true)
			if err := conn.SetCompressionLevel(2); err != nil {
				writeErr <- err
				return
			}
			writeErr <- conn.WriteJSON(fiber.Map{"message": "hello websocket"})
		}()
	})
	defer app.Shutdown()

	dialer := websocket.Dialer{
		EnableCompression: true,
	}
	conn, resp, err := dialer.Dial("ws://localhost:3000/ws/message", nil)
	require.NoError(t, err)
	defer conn.Close()
	assert.Equal(t, 101, resp.StatusCode)
	assert.Equal(t, "websocket", resp.Header.Get("Upgrade"))
	assert.Contains(t, resp.Header.Get("Sec-WebSocket-Extensions"), "permessage-deflate")

	var msg fiber.Map
	err = conn.ReadJSON(&msg)
	require.NoError(t, err)
	assert.Equal(t, "hello websocket", msg["message"])

	select {
	case err := <-writeErr:
		assert.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for async compressed write")
	}
}

func setupTestApp(cfg Config, h func(c *Conn)) *fiber.App {
	var handler fiber.Handler
	if h == nil {
		handler = New(func(c *Conn) {
			c.WriteJSON(fiber.Map{
				"message": "hello websocket",
			})
		}, cfg)
	} else {
		handler = New(h, cfg)
	}

	app := fiber.New(fiber.Config{})

	app.Use("/ws", func(c fiber.Ctx) error {
		if IsWebSocketUpgrade(c) {
			fiber.StoreInContext(c, "allowed", true)
			fiber.StoreInContext(c, "local1", "value1")
			fiber.StoreInContext(c, "local2", "value2")
			return c.Next()
		}
		return fiber.ErrUpgradeRequired
	})

	app.Get("/ws/message", handler)
	app.Get("/ws/message/:param1/:param2", handler)
	go app.Listen(":3000", fiber.ListenConfig{DisableStartupMessage: true})

	readyCh := make(chan struct{})

	go func() {
		for {
			conn, err := net.Dial("tcp", "localhost:3000")
			if err != nil {
				continue
			}

			if conn != nil {
				readyCh <- struct{}{}
				conn.Close()
				break
			}
		}
	}()

	<-readyCh

	return app
}

func TestWebSocketIsCloseError(t *testing.T) {
	closeError := IsCloseError(&websocket.CloseError{
		Code: websocket.CloseNormalClosure,
	}, websocket.CloseNormalClosure)
	assert.Equal(t, true, closeError)
}

func TestWebSocketIsUnexpectedCloseError(t *testing.T) {
	closeError := IsUnexpectedCloseError(&websocket.CloseError{
		Code: websocket.CloseNormalClosure,
	}, websocket.CloseAbnormalClosure)
	assert.Equal(t, true, closeError)
}

func TestWebSocketFormatCloseMessage(t *testing.T) {
	closeMsg := FormatCloseMessage(websocket.CloseNormalClosure, "test")

	assert.Equal(t, []byte{0x3, 0xe8, 0x74, 0x65, 0x73, 0x74}, closeMsg)
}

func TestWebsocketRecoverDefaultHandlerShouldNotPanic(t *testing.T) {
	app := setupTestApp(Config{}, func(c *Conn) {
		panic("test panic")
	})
	defer app.Shutdown()

	conn, resp, err := websocket.DefaultDialer.Dial("ws://localhost:3000/ws/message", nil)
	defer conn.Close()
	assert.NoError(t, err)
	assert.Equal(t, 101, resp.StatusCode)
	assert.Equal(t, "websocket", resp.Header.Get("Upgrade"))

	var msg fiber.Map
	err = conn.ReadJSON(&msg)
	assert.NoError(t, err)
	assert.Equal(t, defaultRecoverMessage, msg["error"])
}

func TestWebsocketRecoverDoesNotLeakErrorDetail(t *testing.T) {
	// Nothing derived from the panic may reach the peer, whether it is a string
	// or an error: the operator already has the full value on stderr.
	for _, tc := range []struct {
		name  string
		value any
	}{
		{"error", errors.New("dial tcp 10.0.3.14:5432: connection refused")},
		{"string", "loading /srv/app/conf/tenants.yaml failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := setupTestApp(Config{}, func(*Conn) {
				panic(tc.value)
			})
			defer app.Shutdown()

			conn, _, err := websocket.DefaultDialer.Dial("ws://localhost:3000/ws/message", nil)
			require.NoError(t, err)
			defer conn.Close()

			_, raw, err := conn.ReadMessage()
			require.NoError(t, err)
			assert.JSONEq(t, `{"error":"internal error"}`, string(raw))
		})
	}
}

func TestWebsocketPanicClosesConnection(t *testing.T) {
	app := setupTestApp(Config{}, func(*Conn) {
		panic("test panic")
	})
	defer app.Shutdown()

	conn, resp, err := websocket.DefaultDialer.Dial("ws://localhost:3000/ws/message", nil)
	require.NoError(t, err)
	defer conn.Close()
	assert.Equal(t, fiber.StatusSwitchingProtocols, resp.StatusCode)

	// The recover handler still gets to write its error frame...
	var msg fiber.Map
	require.NoError(t, conn.ReadJSON(&msg))
	assert.Equal(t, defaultRecoverMessage, msg["error"])

	// ...and only then is the socket closed; nothing else closes a hijacked
	// connection. A timeout here means the socket was left open.
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, _, err = conn.ReadMessage()
	require.Error(t, err)
	var netErr net.Error
	assert.False(t, errors.As(err, &netErr) && netErr.Timeout(),
		"panicking handler left the connection open: %v", err)
}

func TestWebsocketRecoverCustomHandlerShouldNotPanic(t *testing.T) {
	app := setupTestApp(Config{
		RecoverHandler: func(conn *Conn) {
			if err := recover(); err != nil {
				conn.WriteJSON(fiber.Map{"customError": "error occurred"})
			}
		},
	}, func(c *Conn) {
		panic("test panic")
	})
	defer app.Shutdown()

	conn, resp, err := websocket.DefaultDialer.Dial("ws://localhost:3000/ws/message", nil)
	defer conn.Close()
	assert.NoError(t, err)
	assert.Equal(t, 101, resp.StatusCode)
	assert.Equal(t, "websocket", resp.Header.Get("Upgrade"))

	var msg fiber.Map
	err = conn.ReadJSON(&msg)
	assert.NoError(t, err)
	assert.Equal(t, "error occurred", msg["customError"])
}

func TestWebSocketMiddlewareOriginCaseInsensitive(t *testing.T) {
	// RFC 6454 section 4 serializes an origin with a case-insensitive scheme
	// and host, so a configured origin must match regardless of its case.
	app := setupTestApp(Config{
		Origins: []string{"HTTP://LocalHost:3000"},
	}, nil)
	defer app.Shutdown()

	conn, resp, err := websocket.DefaultDialer.Dial("ws://localhost:3000/ws/message", http.Header{
		"Origin": []string{"http://localhost:3000"},
	})
	require.NoError(t, err)
	defer conn.Close()
	assert.Equal(t, fiber.StatusSwitchingProtocols, resp.StatusCode)

	var msg fiber.Map
	require.NoError(t, conn.ReadJSON(&msg))
	assert.Equal(t, "hello websocket", msg["message"])
}

func TestNewPanicsOnNilHandler(t *testing.T) {
	assert.Panics(t, func() {
		New(nil)
	})
}

func TestWebSocketNonUpgradeRequestIsUpgradeRequired(t *testing.T) {
	errs := make(chan error, 1)
	app := fiber.New(fiber.Config{
		ErrorHandler: func(c fiber.Ctx, err error) error {
			errs <- err
			return fiber.DefaultErrorHandler(c, err)
		},
	})
	app.Get("/ws", New(func(*Conn) {}))

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/ws", nil))
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, fiber.StatusUpgradeRequired, resp.StatusCode)
	// No upgrader ran, so there is no reason to wrap: the sentinel itself.
	require.Len(t, errs, 1)
	require.Same(t, fiber.ErrUpgradeRequired, <-errs)
}

func TestWebSocketPartialHandshakeIsBadRequest(t *testing.T) {
	app := fiber.New()
	app.Get("/ws", New(func(*Conn) {}))

	// Either signal on its own is a malformed handshake: 400 from the upgrader,
	// not the 426 reserved for requests that never asked to switch protocols.
	cases := map[string][][2]string{
		"upgrade without connection": {{fiber.HeaderUpgrade, "websocket"}},
		"connection without upgrade": {{fiber.HeaderConnection, "Upgrade"}},
		"wrong protocol":             {{fiber.HeaderConnection, "Upgrade"}, {fiber.HeaderUpgrade, "h2c"}},
	}
	for name, headers := range cases {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest(fiber.MethodGet, "/ws", nil)
			for _, h := range headers {
				req.Header.Set(h[0], h[1])
			}
			resp, err := app.Test(req)
			require.NoError(t, err)
			defer resp.Body.Close()

			assert.Equal(t, fiber.StatusBadRequest, resp.StatusCode)
			assert.Equal(t, "13", resp.Header.Get(fiber.HeaderSecWebSocketVersion))
		})
	}
}

func TestIsWebSocketUpgradeSeesEveryHandshakeNewUpgrades(t *testing.T) {
	var asked atomic.Bool
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		asked.Store(IsWebSocketUpgrade(c))
		return c.Next()
	})
	app.Get("/ws", New(func(*Conn) {}))

	cases := map[string]struct {
		lines  [][2]string
		status int
	}{
		"one line each":            {[][2]string{{fiber.HeaderConnection, "keep-alive, Upgrade"}, {fiber.HeaderUpgrade, "websocket"}}, fiber.StatusSwitchingProtocols},
		"connection on line two":   {[][2]string{{fiber.HeaderConnection, "keep-alive"}, {fiber.HeaderConnection, "Upgrade"}, {fiber.HeaderUpgrade, "websocket"}}, fiber.StatusSwitchingProtocols},
		"upgrade on line two":      {[][2]string{{fiber.HeaderConnection, "Upgrade"}, {fiber.HeaderUpgrade, "h2c"}, {fiber.HeaderUpgrade, "websocket"}}, fiber.StatusSwitchingProtocols},
		"no websocket on any line": {[][2]string{{fiber.HeaderConnection, "keep-alive"}, {fiber.HeaderConnection, "Upgrade"}, {fiber.HeaderUpgrade, "h2c"}}, fiber.StatusBadRequest},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest(fiber.MethodGet, "/ws", nil)
			for _, h := range tc.lines {
				req.Header.Add(h[0], h[1])
			}
			req.Header.Set(fiber.HeaderSecWebSocketVersion, "13")
			req.Header.Set(fiber.HeaderSecWebSocketKey, "dGhlIHNhbXBsZSBub25jZQ==")
			resp, err := app.Test(req)
			require.NoError(t, err)
			defer resp.Body.Close()

			assert.Equal(t, tc.status, resp.StatusCode)
			assert.Equal(t, tc.status == fiber.StatusSwitchingProtocols, asked.Load())
		})
	}
}

func TestWebSocketRejectedHandshakeKeepsUpgraderResponse(t *testing.T) {
	app := fiber.New()
	app.Get("/ws", New(func(*Conn) {}))

	// An unsupported version must be answered with the supported one (RFC 6455
	// section 4.4), not flattened into a bare 426.
	req := httptest.NewRequest(fiber.MethodGet, "/ws", nil)
	req.Header.Set(fiber.HeaderConnection, "Upgrade")
	req.Header.Set(fiber.HeaderUpgrade, "websocket")
	req.Header.Set(fiber.HeaderSecWebSocketVersion, "12")
	req.Header.Set(fiber.HeaderSecWebSocketKey, "dGhlIHNhbXBsZSBub25jZQ==")

	resp, err := app.Test(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, fiber.StatusBadRequest, resp.StatusCode)
	assert.Equal(t, "13", resp.Header.Get(fiber.HeaderSecWebSocketVersion))
}

func TestWebSocketRejectedHandshakeReachesErrorHandler(t *testing.T) {
	var handled atomic.Int32
	app := fiber.New(fiber.Config{
		ErrorHandler: func(c fiber.Ctx, err error) error {
			handled.Add(1)
			var fe *fiber.Error
			require.ErrorAs(t, err, &fe)
			return c.Status(fe.Code).JSON(fiber.Map{"reason": fe.Message})
		},
	})
	// A header set by earlier middleware, as a request-id or CORS middleware
	// would. fasthttp's ctx.Error would have reset it away.
	app.Use(func(c fiber.Ctx) error {
		c.Set("X-Request-ID", "req-1")
		return c.Next()
	})
	app.Get("/ws", New(func(*Conn) {}, Config{Origins: []string{"http://allowed"}}))

	req := httptest.NewRequest(fiber.MethodGet, "/ws", nil)
	req.Header.Set(fiber.HeaderConnection, "Upgrade")
	req.Header.Set(fiber.HeaderUpgrade, "websocket")
	req.Header.Set(fiber.HeaderSecWebSocketVersion, "13")
	req.Header.Set(fiber.HeaderSecWebSocketKey, "dGhlIHNhbXBsZSBub25jZQ==")
	req.Header.Set(fiber.HeaderOrigin, "http://evil")

	resp, err := app.Test(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	// The rejection wraps a *fiber.Error with the upgrader's status, so the
	// app's own error formatting, logging and metrics all see it.
	assert.Equal(t, fiber.StatusForbidden, resp.StatusCode)
	assert.Equal(t, int32(1), handled.Load())
	assert.Equal(t, fiber.MIMEApplicationJSONCharsetUTF8, resp.Header.Get(fiber.HeaderContentType))
	assert.Equal(t, "req-1", resp.Header.Get("X-Request-ID"))
	assert.Equal(t, "13", resp.Header.Get(fiber.HeaderSecWebSocketVersion))
}

func TestWebSocketRejectedHandshakeExposesReason(t *testing.T) {
	handshake := func(extra ...[2]string) [][2]string {
		return append([][2]string{
			{fiber.HeaderConnection, "Upgrade"},
			{fiber.HeaderUpgrade, "websocket"},
			{fiber.HeaderSecWebSocketVersion, "13"},
			{fiber.HeaderSecWebSocketKey, "dGhlIHNhbXBsZSBub25jZQ=="},
		}, extra...)
	}
	cases := []struct {
		name    string
		method  string
		headers [][2]string
		cfg     Config
		before  fiber.Handler // middleware in front of the upgrade
		status  int
		// The upgrader's HandshakeError is matched on a keyword, so a reworded
		// message in a dependency bump does not fail the test; reasons this
		// middleware gives itself are matched exactly.
		keyword string
		reason  error
	}{
		{
			name:    "origin not allowed",
			headers: handshake([2]string{fiber.HeaderOrigin, "http://evil"}),
			cfg:     Config{Origins: []string{"http://allowed"}},
			status:  fiber.StatusForbidden,
			keyword: "origin",
		},
		{
			name:    "invalid key",
			headers: handshake([2]string{fiber.HeaderSecWebSocketKey, "not-a-key"}),
			status:  fiber.StatusBadRequest,
			keyword: "Sec-WebSocket-Key",
		},
		{
			name:    "unsupported version",
			headers: handshake([2]string{fiber.HeaderSecWebSocketVersion, "12"}),
			status:  fiber.StatusBadRequest,
			keyword: "version",
		},
		{
			name:    "upgrade without connection",
			headers: [][2]string{{fiber.HeaderUpgrade, "websocket"}},
			status:  fiber.StatusBadRequest,
			keyword: "'Connection' header",
		},
		{
			// The upgrader answers 426; the middleware turns it into 400.
			name:    "connection without upgrade",
			headers: [][2]string{{fiber.HeaderConnection, "Upgrade"}},
			status:  fiber.StatusBadRequest,
			keyword: "'Upgrade' header",
		},
		{
			name:    "method not GET",
			method:  fiber.MethodPost,
			headers: handshake(),
			status:  fiber.StatusMethodNotAllowed,
			keyword: "method",
		},
		{
			name:    "extensions set by the application",
			headers: handshake(),
			before: func(c fiber.Ctx) error {
				c.Set(fiber.HeaderSecWebSocketExtensions, "x-custom")
				return c.Next()
			},
			status: fiber.StatusInternalServerError,
			reason: errApplicationExtensions,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			errs := make(chan error, 1)
			app := fiber.New(fiber.Config{
				ErrorHandler: func(c fiber.Ctx, err error) error {
					errs <- err
					return fiber.DefaultErrorHandler(c, err)
				},
			})
			if tc.before != nil {
				app.Use(tc.before)
			}
			app.All("/ws", New(func(*Conn) {}, tc.cfg))

			method := tc.method
			if method == "" {
				method = fiber.MethodGet
			}
			req := httptest.NewRequest(method, "/ws", nil)
			for _, h := range tc.headers {
				req.Header.Set(h[0], h[1])
			}
			resp, err := app.Test(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)

			// The response is the one a bare *fiber.Error gets: the reason stays
			// out of the body.
			text := utils.StatusMessage(tc.status)
			assert.Equal(t, tc.status, resp.StatusCode)
			assert.Equal(t, text, string(body))
			assert.Equal(t, "13", resp.Header.Get(fiber.HeaderSecWebSocketVersion))

			require.Len(t, errs, 1)
			got := <-errs
			assert.Equal(t, text, got.Error())

			var fe *fiber.Error
			require.ErrorAs(t, got, &fe)
			assert.Equal(t, tc.status, fe.Code)
			assert.Equal(t, text, fe.Message)

			var ue *UpgradeError
			require.ErrorAs(t, got, &ue)
			assert.Equal(t, tc.status, ue.StatusCode())
			require.Error(t, ue.Err)
			if tc.reason != nil {
				assert.ErrorIs(t, got, tc.reason)
				return
			}
			var he websocket.HandshakeError
			require.ErrorAs(t, got, &he)
			assert.Equal(t, he, ue.Err)
			assert.Contains(t, he.Error(), tc.keyword)
		})
	}
}

func TestUpgradeErrorWithoutStatus(t *testing.T) {
	// Built as a literal there is no status: errors.As finds Fiber's 500, the
	// status Fiber answers with, and never a nil *fiber.Error.
	reason := errors.New("reason")
	ue := &UpgradeError{Err: reason}
	err := error(ue)

	assert.Equal(t, utils.StatusMessage(fiber.StatusInternalServerError), err.Error())
	assert.Equal(t, fiber.StatusInternalServerError, ue.StatusCode())
	assert.ErrorIs(t, err, reason)
	var fe *fiber.Error
	require.ErrorAs(t, err, &fe)
	assert.Equal(t, fiber.StatusInternalServerError, fe.Code)

	// A *fiber.Error in the reason does not pick the status either.
	lit := &UpgradeError{Err: fiber.ErrForbidden}
	require.ErrorAs(t, lit, &fe)
	assert.Equal(t, fiber.StatusInternalServerError, fe.Code)
	assert.ErrorIs(t, lit, fiber.ErrForbidden)

	// With neither a status nor a reason only the 500 is left to unwrap, and
	// no nil entry.
	empty := &UpgradeError{}
	assert.Equal(t, []error{fiber.ErrInternalServerError}, empty.Unwrap())
	assert.Equal(t, utils.StatusMessage(fiber.StatusInternalServerError), empty.Error())
	assert.Equal(t, fiber.StatusInternalServerError, empty.StatusCode())

	// A typed-nil *UpgradeError does not panic.
	var typedNil *UpgradeError
	assert.Equal(t, utils.StatusMessage(fiber.StatusInternalServerError), typedNil.Error())
	assert.Equal(t, fiber.StatusInternalServerError, typedNil.StatusCode())
	assert.Nil(t, typedNil.Unwrap())
}

func TestNewUpgradeError(t *testing.T) {
	// A test of an ErrorHandler stands in for a refused handshake with it, so
	// the default ErrorHandler must answer it as it does the middleware's own;
	// a zero status means none, as in a literal.
	cases := map[string]struct {
		status int
		reason error
		want   int
	}{
		"forbidden":   {fiber.StatusForbidden, errors.New("reason"), fiber.StatusForbidden},
		"zero status": {0, errors.New("reason"), fiber.StatusInternalServerError},
		// A *fiber.Error in the reason does not pick the status: the error's own
		// comes first, and without one it is 500.
		"reason with a status":       {0, fiber.ErrForbidden, fiber.StatusInternalServerError},
		"reason with another status": {fiber.StatusBadRequest, fiber.ErrForbidden, fiber.StatusBadRequest},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ue := NewUpgradeError(tc.status, tc.reason)
			assert.Equal(t, tc.want, ue.StatusCode())
			assert.Equal(t, utils.StatusMessage(tc.want), ue.Error())
			assert.ErrorIs(t, ue, tc.reason)

			app := fiber.New()
			app.Get("/", func(fiber.Ctx) error { return ue })
			resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/", nil))
			require.NoError(t, err)
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			assert.Equal(t, tc.want, resp.StatusCode)
			assert.Equal(t, utils.StatusMessage(tc.want), string(body))
		})
	}
}

func TestConnCaptureAllocatesOnlyWhatTheRequestCarries(t *testing.T) {
	// A bare handshake has headers and nothing else, so only the header map
	// exists afterwards; the accessors for the rest answer without one.
	fctx := &fasthttp.RequestCtx{}
	fctx.Request.Header.Set(fiber.HeaderHost, "localhost")

	conn := &Conn{}
	conn.capture(fctx)

	assert.NotNil(t, conn.headers)
	assert.Nil(t, conn.locals)
	assert.Nil(t, conn.queries)
	assert.Nil(t, conn.cookies)
	assert.Equal(t, "", conn.Query("missing"))
	assert.Equal(t, "", conn.Cookies("missing"))
	assert.Nil(t, conn.Locals("missing"))
}

func TestConnCaptureCopiesStringAndByteLocals(t *testing.T) {
	// A Local taken from c.Params or c.Query aliases a buffer the next request reuses.
	buf := []byte("alice")
	fctx := &fasthttp.RequestCtx{}
	fctx.SetUserValue("user", utils.UnsafeString(buf))
	fctx.SetUserValue("raw", buf)

	conn := &Conn{}
	conn.capture(fctx)
	copy(buf, "carol")

	assert.Equal(t, "alice", conn.Locals("user"))
	assert.Equal(t, []byte("alice"), conn.Locals("raw"))
}

func TestConnCaptureKeepsNilByteLocalNil(t *testing.T) {
	fctx := &fasthttp.RequestCtx{}
	fctx.SetUserValue("user", []byte(nil))
	fctx.SetUserValue("empty", []byte{})

	conn := &Conn{}
	conn.capture(fctx)

	user, ok := conn.Locals("user").([]byte)
	require.True(t, ok)
	assert.Nil(t, user)
	empty, ok := conn.Locals("empty").([]byte)
	require.True(t, ok)
	assert.NotNil(t, empty)
}

func TestConnCaptureCopiesNamedStringLocalKeys(t *testing.T) {
	type roomGrant string
	buf := []byte("lobby")
	fctx := &fasthttp.RequestCtx{}
	fctx.SetUserValue(roomGrant(utils.UnsafeString(buf)), true)

	conn := &Conn{}
	conn.capture(fctx)
	copy(buf, "staff")

	assert.Equal(t, true, conn.Locals(roomGrant("lobby")))
	assert.Nil(t, conn.Locals(roomGrant("staff")))
}

func TestConnCaptureCopiesNamedStringAndByteLocals(t *testing.T) {
	type userID string
	type octet uint8
	buf := []byte("alice")
	octets := []octet("alice")
	fctx := &fasthttp.RequestCtx{}
	fctx.SetUserValue("user", userID(utils.UnsafeString(buf)))
	fctx.SetUserValue("raw", json.RawMessage(buf))
	fctx.SetUserValue("octets", octets)
	fctx.SetUserValue("none", json.RawMessage(nil))
	ptr := &struct{ N int }{N: 1}
	fctx.SetUserValue("ptr", ptr)

	conn := &Conn{}
	conn.capture(fctx)
	copy(buf, "carol")
	copy(octets, []octet("carol"))

	assert.Equal(t, userID("alice"), conn.Locals("user"))
	assert.Equal(t, json.RawMessage("alice"), conn.Locals("raw"))
	assert.Equal(t, []octet("alice"), conn.Locals("octets"))
	assert.Nil(t, conn.Locals("none"))
	assert.Same(t, ptr, conn.Locals("ptr"))
}

func TestConnCaptureResolvesRepeatedNamesLikeFiber(t *testing.T) {
	// Middleware in front of the upgrade reads through Fiber; the handler must see the same occurrence.
	app := fiber.New()
	fctx := &fasthttp.RequestCtx{}
	fctx.Request.SetRequestURI("/ws?room=first&room=last&empty=&empty=last")
	fctx.Request.Header.Set(fiber.HeaderCookie, "user=first; user=last; empty=; empty=last")
	fctx.Request.Header.Add("X-User", "first")
	fctx.Request.Header.Add("X-User", "last")
	fctx.Request.Header.Add("X-Empty", "")
	fctx.Request.Header.Add("X-Empty", "second")
	fctx.Request.Header.Add("X-Empty", "last")
	c := app.AcquireCtx(fctx)
	defer app.ReleaseCtx(c)

	conn := &Conn{}
	conn.capture(fctx)

	assert.Equal(t, "first", conn.Query("room"))
	assert.Equal(t, c.Query("room"), conn.Query("room"))
	assert.Equal(t, "", conn.Query("empty"))
	assert.Equal(t, c.Query("empty"), conn.Query("empty"))
	assert.Equal(t, "first", conn.Cookies("user"))
	assert.Equal(t, c.Cookies("user"), conn.Cookies("user"))
	assert.Equal(t, "", conn.Cookies("empty"))
	assert.Equal(t, c.Cookies("empty"), conn.Cookies("empty"))
	assert.Equal(t, "first", conn.Headers("X-User"))
	assert.Equal(t, c.Get("X-User"), conn.Headers("X-User"))
	// Get skips an empty field line.
	assert.Equal(t, "second", conn.Headers("X-Empty"))
	assert.Equal(t, c.Get("X-Empty"), conn.Headers("X-Empty"))
}

// Middleware in front of the upgrade and the handler ask the same question and get the same answer.
func TestConnGettersAnswerLikeFiber(t *testing.T) {
	type get = func(key string, defaultValue ...string) string
	type getters struct{ params, query, cookies, headers get }
	cookieLine := func(g getters) []string { return []string{g.headers("Cookie", "none")} }
	parsesCookies := func(c fiber.Ctx) bool { return c.Cookies("skip") != "" }

	for _, tc := range []struct {
		name   string
		app    fiber.Config
		cfg    Config
		route  string
		path   string
		header http.Header
		read   func(getters) []string
		want   []string
	}{
		{name: "wildcard and case", route: "/ws/:roomID/*", path: "/ws/lobby/a/b", read: func(g getters) []string {
			return []string{g.params("*"), g.params("*1"), g.params("roomid"), g.params("*2", "none")}
		}, want: []string{"a/b", "a/b", "lobby", "none"}},
		{name: "plus", route: "/ws/+", path: "/ws/a/b", read: func(g getters) []string {
			return []string{g.params("+")}
		}, want: []string{"a/b"}},
		{name: "case sensitive", app: fiber.Config{CaseSensitive: true}, route: "/ws/:roomID", path: "/ws/lobby", read: func(g getters) []string {
			return []string{g.params("roomID"), g.params("roomid", "none")}
		}, want: []string{"lobby", "none"}},
		{
			name: "empty values", route: "/ws/:room?", path: "/ws?q=&q=later",
			header: http.Header{"Cookie": {"c=; c=later"}, "X-Team": {""}},
			read: func(g getters) []string {
				return []string{g.params("room", "P"), g.query("q", "Q"), g.cookies("c", "C"), g.headers("X-Team", "H"), g.query("q")}
			},
			want: []string{"P", "Q", "C", "H", ""},
		},
		{name: "cookie lines", header: http.Header{"Cookie": {"theme=dark", "team=red"}}, read: cookieLine, want: []string{"theme=dark"}},
		{name: "cookie as sent", header: http.Header{"Cookie": {`team= "red"`}}, read: cookieLine, want: []string{`team= "red"`}},
		{
			name: "cookies parsed by Next", cfg: Config{Next: parsesCookies},
			header: http.Header{"Cookie": {"theme=dark", "team=red"}}, read: cookieLine, want: []string{"theme=dark"},
		},
		{
			name:   "cookies parsed for the IP",
			app:    fiber.Config{TrustProxy: true, TrustProxyConfig: fiber.TrustProxyConfig{Loopback: true}, ProxyHeader: fiber.HeaderXForwardedFor},
			header: http.Header{"Cookie": {"theme=dark", "team=red"}}, read: cookieLine, want: []string{"theme=dark"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.route == "" {
				tc.route, tc.path = "/ws", "/ws"
			}
			middleware, handler := make(chan []string, 1), make(chan []string, 1)
			app := fiber.New(tc.app)
			app.Get(tc.route, func(c fiber.Ctx) error {
				middleware <- tc.read(getters{c.Params, c.Query, c.Cookies, c.Get})
				return c.Next()
			}, New(func(c *Conn) {
				defer c.Close()
				handler <- tc.read(getters{c.Params, c.Query, c.Cookies, c.Headers})
			}, tc.cfg))

			conn, _, err := websocket.DefaultDialer.Dial("ws://"+listenTestApp(t, app)+tc.path, tc.header)
			require.NoError(t, err)
			defer conn.Close()
			assert.Equal(t, tc.want, <-middleware, "fiber.Ctx")
			assert.Equal(t, tc.want, <-handler, "Conn")
		})
	}
}

func TestConnHeadersLookup(t *testing.T) {
	conn := &Conn{headers: map[string]string{
		"Content-Type":  "application/json",
		"Authorization": "Bearer token",
	}}

	assert.Equal(t, "application/json", conn.Headers("Content-Type"))
	assert.Equal(t, "application/json", conn.Headers("content-type"))
	assert.Equal(t, "application/json", conn.Headers("CONTENT-TYPE"))
	assert.Equal(t, "Bearer token", conn.Headers("authorization"))
	assert.Equal(t, "", conn.Headers("X-Missing"))
	assert.Equal(t, "fallback", conn.Headers("X-Missing", "fallback"))

}

func TestConnCaptureCanonicalizesHeaderNames(t *testing.T) {
	// Middleware can disable normalizing for one request without the server flag;
	// capture canonicalizes the names so lookups stay case-insensitive.
	fctx := &fasthttp.RequestCtx{}
	fctx.Request.Header.DisableNormalizing()
	fctx.Request.Header.Set("x-custom", "value")

	conn := &Conn{}
	conn.capture(fctx)

	assert.Equal(t, "value", conn.Headers("x-custom"))
	assert.Equal(t, "value", conn.Headers("X-Custom"))
	assert.Equal(t, "value", conn.Headers("X-CUSTOM"))
}

func TestConnCaptureKeepsTypedLocalKeys(t *testing.T) {
	type ctxKey struct{}
	fctx := &fasthttp.RequestCtx{}
	fctx.SetUserValue(ctxKey{}, "typed")
	fctx.SetUserValue("plain", "string")

	conn := &Conn{}
	conn.capture(fctx)

	assert.Equal(t, "typed", conn.Locals(ctxKey{}))
	assert.Equal(t, "string", conn.Locals("plain"))
}

func TestConnLocalsByteSliceKey(t *testing.T) {
	conn := &Conn{}

	assert.Equal(t, "value", conn.Locals([]byte("key"), "value"))
	assert.Equal(t, "value", conn.Locals("key"))
	assert.Equal(t, "value", conn.Locals([]byte("key")))
}

func TestConnCaptureSkipsUnhashableLocalKeys(t *testing.T) {
	type holder struct{ v any }
	fctx := &fasthttp.RequestCtx{}
	fctx.SetUserValue([]int{1}, "slice")
	fctx.SetUserValue(holder{v: []int{1}}, "struct holding a slice")
	fctx.SetUserValue("plain", "string")
	fctx.SetUserValue(nil, "nil key")

	conn := &Conn{}
	require.NotPanics(t, func() { conn.capture(fctx) })

	assert.Len(t, conn.locals, 2)
	assert.Equal(t, "nil key", conn.Locals(nil))
	assert.Equal(t, "string", conn.Locals("plain"))
}

func TestConnAccessorsOnEmptyConn(t *testing.T) {
	conn := &Conn{}

	assert.Nil(t, conn.Locals("missing"))
	assert.Equal(t, "", conn.Params("missing"))
	assert.Equal(t, "fallback", conn.Params("missing", "fallback"))
	assert.Equal(t, "", conn.Query("missing"))
	assert.Equal(t, "fallback", conn.Query("missing", "fallback"))
	assert.Equal(t, "", conn.Cookies("missing"))
	assert.Equal(t, "fallback", conn.Cookies("missing", "fallback"))
	assert.Equal(t, "", conn.Headers("missing"))

	// Setting a local on a connection that carried none allocates on demand.
	assert.Equal(t, "value", conn.Locals("key", "value"))
	assert.Equal(t, "value", conn.Locals("key"))
}

func TestCloseCodeValues(t *testing.T) {
	// RFC 6455 section 11.7 plus the later IANA registrations.
	assert.Equal(t, 1000, CloseNormalClosure)
	assert.Equal(t, 1011, CloseInternalServerErr)
	assert.Equal(t, 1012, CloseServiceRestart)
	assert.Equal(t, 1013, CloseTryAgainLater)
	assert.Equal(t, 1015, CloseTLSHandshake)
}

func BenchmarkConnHeaders(b *testing.B) {
	conn := &Conn{headers: map[string]string{
		"Host":                  "localhost:3000",
		"Connection":            "Upgrade",
		"Upgrade":               "websocket",
		"Sec-Websocket-Version": "13",
		"Sec-Websocket-Key":     "dGhlIHNhbXBsZSBub25jZQ==",
		"User-Agent":            "Go-http-client/1.1",
		"Accept-Encoding":       "gzip",
		"Authorization":         "Bearer token",
	}}

	for _, key := range []string{"Authorization", "authorization", "X-Missing"} {
		b.Run(key, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = conn.Headers(key, "fallback")
			}
		})
	}
}

// handshakeRequest is a typical browser upgrade: nine headers, two cookies,
// two query arguments and one local set by earlier middleware.
func handshakeRequest() *fasthttp.RequestCtx {
	fctx := &fasthttp.RequestCtx{}
	fctx.Request.SetRequestURI("/ws?v=1&room=lobby")
	h := &fctx.Request.Header
	h.Set(fiber.HeaderHost, "localhost:3000")
	h.Set(fiber.HeaderConnection, "Upgrade")
	h.Set(fiber.HeaderUpgrade, "websocket")
	h.Set(fiber.HeaderSecWebSocketVersion, "13")
	h.Set(fiber.HeaderSecWebSocketKey, "dGhlIHNhbXBsZSBub25jZQ==")
	h.Set(fiber.HeaderUserAgent, "Mozilla/5.0")
	h.Set(fiber.HeaderAcceptEncoding, "gzip, deflate, br")
	h.Set(fiber.HeaderOrigin, "http://localhost:3000")
	h.Set(fiber.HeaderAuthorization, "Bearer token")
	h.SetCookie("session", "abc123")
	h.SetCookie("theme", "dark")
	fctx.SetUserValue("user", "alice")
	return fctx
}

// BenchmarkNewConn is the per-upgrade cost of building a Conn: the struct plus
// only the maps the request carries.
func BenchmarkNewConn(b *testing.B) {
	fctx := handshakeRequest()
	b.ReportAllocs()
	for b.Loop() {
		conn := &Conn{ip: "127.0.0.1"}
		conn.capture(fctx)
	}
}

func TestReadLimitBoundsDecompressedMessage(t *testing.T) {
	reads := map[string]func(c *Conn) error{
		"ReadMessage": func(c *Conn) error {
			_, msg, err := c.ReadMessage()
			if err == nil {
				err = fmt.Errorf("read %d bytes past the limit", len(msg))
			}
			return err
		},
		"ReadJSON": func(c *Conn) error {
			var msg string
			err := c.ReadJSON(&msg)
			if err == nil {
				err = fmt.Errorf("decoded %d bytes past the limit", len(msg))
			}
			return err
		},
	}
	// A few KiB on the wire, under the limit the library checks; what it
	// inflates to is not.
	payload := []byte(`"` + strings.Repeat("a", 1<<20) + `"`)

	for name, read := range reads {
		t.Run(name, func(t *testing.T) {
			readErr := make(chan error, 1)
			app := setupTestApp(Config{EnableCompression: true}, func(c *Conn) {
				c.SetReadLimit(4096)
				err := read(c)
				readErr <- err
				assert.Same(t, err, read(c), "ErrReadLimit is sticky, as the library's is")
			})
			defer app.Shutdown()

			dialer := websocket.Dialer{EnableCompression: true}
			conn, resp, err := dialer.Dial("ws://localhost:3000/ws/message", nil)
			require.NoError(t, err)
			defer conn.Close()
			require.Contains(t, resp.Header.Get("Sec-WebSocket-Extensions"), "permessage-deflate")

			conn.EnableWriteCompression(true)
			require.NoError(t, conn.WriteMessage(websocket.TextMessage, payload))

			select {
			case err := <-readErr:
				require.ErrorIs(t, err, ErrReadLimit)
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for the handler's read")
			}

			require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
			_, _, err = conn.ReadMessage()
			require.True(t, IsCloseError(err, CloseMessageTooBig), "expected a 1009 close, got %v", err)
		})
	}
}

func TestReadLimitErrorStopsNextReader(t *testing.T) {
	next := make(chan error, 1)
	app := setupTestApp(Config{EnableCompression: true}, func(c *Conn) {
		c.SetReadLimit(4096)
		if _, _, err := c.ReadMessage(); !errors.Is(err, ErrReadLimit) {
			next <- fmt.Errorf("ReadMessage: %w", err)
			return
		}
		_, _, err := c.NextReader()
		next <- err
	})
	defer app.Shutdown()

	dialer := websocket.Dialer{EnableCompression: true}
	conn, _, err := dialer.Dial("ws://localhost:3000/ws/message", nil)
	require.NoError(t, err)
	defer conn.Close()

	conn.EnableWriteCompression(true)
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(strings.Repeat("a", 1<<20))))
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte("next")))

	select {
	case err := <-next:
		require.ErrorIs(t, err, ErrReadLimit, "NextReader returned the message pipelined behind the oversized one")
	case <-time.After(5 * time.Second):
		t.Fatal("NextReader blocked after ErrReadLimit")
	}
}

func TestSentinelErrorsMatchTheLibrary(t *testing.T) {
	for _, pair := range [][2]error{
		{websocket.ErrBadHandshake, ErrBadHandshake},
		{websocket.ErrCloseSent, ErrCloseSent},
		{websocket.ErrReadLimit, ErrReadLimit},
	} {
		require.ErrorIs(t, pair[0], pair[1])
	}
}
