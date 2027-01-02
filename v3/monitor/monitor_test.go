package monitor

import (
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	recovermw "github.com/gofiber/fiber/v3/middleware/recover"
	"github.com/gofiber/fiber/v3/middleware/timeout"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMonitorRouteAndNegotiation(t *testing.T) {
	m, err := newMiddleware()
	require.NoError(t, err)
	app := fiber.New()
	app.Get("/metrics", m.handler())

	tests := []struct {
		name        string
		path        string
		accept      string
		contentType string
		contains    string
	}{
		{name: "default html", path: "/metrics", contentType: fiber.MIMETextHTML, contains: "Fiber Monitor"},
		{name: "trailing slash", path: "/metrics/", accept: "*/*", contentType: fiber.MIMETextHTML, contains: "Fiber Monitor"},
		{name: "html preferred", path: "/metrics", accept: "text/html,application/json", contentType: fiber.MIMETextHTML, contains: "Fiber Monitor"},
		{name: "json", path: "/metrics", accept: fiber.MIMEApplicationJSON, contentType: fiber.MIMEApplicationJSON, contains: `"http"`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			req := httptest.NewRequest(fiber.MethodGet, test.path, nil)
			if test.accept != "" {
				req.Header.Set(fiber.HeaderAccept, test.accept)
			}
			resp, requestErr := app.Test(req)
			require.NoError(t, requestErr)
			defer func() { assert.NoError(t, resp.Body.Close()) }()
			body, readErr := io.ReadAll(resp.Body)
			require.NoError(t, readErr)
			assert.Equal(t, fiber.StatusOK, resp.StatusCode)
			assert.Contains(t, resp.Header.Get(fiber.HeaderContentType), test.contentType)
			assert.Equal(t, "no-store", resp.Header.Get(headerCacheControl))
			assert.Equal(t, "nosniff", resp.Header.Get(headerXContentTypeOptions))
			assert.Contains(t, string(body), test.contains)
		})
	}
	assert.Zero(t, m.requests.Load(), "monitor endpoint requests must not be counted")
}

func TestAcceptSelectsRepresentation(t *testing.T) {
	app := fiber.New()
	app.Get("/metrics", New())

	const (
		htmlType = fiber.MIMETextHTMLCharsetUTF8
		jsonType = fiber.MIMEApplicationJSONCharsetUTF8
	)
	for accept, want := range map[string]string{
		"":                                htmlType,
		"*/*":                             htmlType,
		"text/html":                       htmlType,
		"text/*":                          htmlType,
		"text/html;charset=utf-8":         htmlType,
		"text/html, application/json":     htmlType,
		"application/json;q=0.5, */*":     htmlType,
		"image/png":                       htmlType,
		"application/json":                jsonType,
		"application/*":                   jsonType,
		"application/json; charset=utf-8": jsonType,
		"application/json;charset=UTF-8, */*;q=0.1":                       jsonType,
		"text/html;q=0.5, application/json":                               jsonType,
		"text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8": htmlType,
	} {
		t.Run(accept, func(t *testing.T) {
			req := httptest.NewRequest(fiber.MethodGet, "/metrics", nil)
			if accept != "" {
				req.Header.Set(fiber.HeaderAccept, accept)
			}
			resp, err := app.Test(req)
			require.NoError(t, err)
			assert.NoError(t, resp.Body.Close())
			assert.Equal(t, want, resp.Header.Get(fiber.HeaderContentType))
		})
	}
}

func TestJSONUsesFinalSnapshotShape(t *testing.T) {
	m, err := newMiddleware()
	require.NoError(t, err)
	app := fiber.New()
	app.Get("/metrics", m.handler())

	req := httptest.NewRequest(fiber.MethodGet, "/metrics", nil)
	req.Header.Set(fiber.HeaderAccept, fiber.MIMEApplicationJSON)
	resp, err := app.Test(req)
	require.NoError(t, err)
	defer func() { assert.NoError(t, resp.Body.Close()) }()
	var current snapshot
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(body, &current))
	assert.False(t, current.CollectedAt.IsZero())
	assert.NotNil(t, current.Collection.Errors)
	assert.Nil(t, current.HTTP.RPS)
	assert.Nil(t, current.HTTP.Latency.P50NS)
	assert.Nil(t, current.Process.CPUPercent)
	assert.Nil(t, current.System.NetworkReceiveBPS)
	assert.False(t, current.Runtime.GCPauseMetricsEnabled)
	assert.Nil(t, current.Runtime.GCPauseLastNS)
	assert.Nil(t, current.Runtime.GCPauseWindowNS)
	assert.Nil(t, current.Runtime.GCPauseTotalNS)
	for _, field := range []string{
		`"collected_at"`,
		`"collection"`,
		`"process"`,
		`"runtime"`,
		`"system"`,
		`"http"`,
		`"pid"`,
		`"os"`,
		`"tcp_connections"`,
		`"heap_sys_bytes"`,
		`"gc_pause_window_ns"`,
		`"memory_available_bytes"`,
		`"disk_fstype"`,
		`"1xx"`,
	} {
		assert.Contains(t, string(body), field)
	}
	assert.Equal(t, "0", current.PID.Requests)
}

func TestMonitorMethodHandling(t *testing.T) {
	m, err := newMiddleware()
	require.NoError(t, err)
	app := fiber.New()
	app.Use("/metrics", m.handler())

	headResp, err := app.Test(httptest.NewRequest(fiber.MethodHead, "/metrics", nil))
	require.NoError(t, err)
	assert.NoError(t, headResp.Body.Close())
	assert.Equal(t, fiber.StatusOK, headResp.StatusCode)

	postResp, err := app.Test(httptest.NewRequest(fiber.MethodPost, "/metrics", nil))
	require.NoError(t, err)
	assert.NoError(t, postResp.Body.Close())
	assert.Equal(t, fiber.StatusMethodNotAllowed, postResp.StatusCode)
	assert.Equal(t, "GET, HEAD", postResp.Header.Get(headerAllow))
	assert.Zero(t, m.requests.Load())
}

func TestAPIOnlyAlwaysReturnsJSON(t *testing.T) {
	m, err := newMiddleware(Config{APIOnly: true})
	require.NoError(t, err)
	app := fiber.New()
	app.Get("/metrics", m.handler())

	req := httptest.NewRequest(fiber.MethodGet, "/metrics", nil)
	req.Header.Set(fiber.HeaderAccept, fiber.MIMETextHTML)
	resp, err := app.Test(req)
	require.NoError(t, err)
	defer func() { assert.NoError(t, resp.Body.Close()) }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, fiber.StatusOK, resp.StatusCode)
	assert.Contains(t, resp.Header.Get(fiber.HeaderContentType), fiber.MIMEApplicationJSON)
	assert.Contains(t, string(body), `"process"`)
}

func TestNextPassesThroughAndRecordsBusinessRequests(t *testing.T) {
	m, err := newMiddleware(Config{Next: func(c fiber.Ctx) bool { return c.Path() != "/metrics" }})
	require.NoError(t, err)
	app := fiber.New()
	app.Use(m.handler())
	app.Get("/ok", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusNoContent) })

	business, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/ok", nil))
	require.NoError(t, err)
	assert.NoError(t, business.Body.Close())
	assert.Equal(t, fiber.StatusNoContent, business.StatusCode)

	dashboard, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/metrics", nil))
	require.NoError(t, err)
	assert.NoError(t, dashboard.Body.Close())
	assert.Equal(t, fiber.StatusOK, dashboard.StatusCode)

	assert.Equal(t, uint64(1), m.requests.Load())
	assert.Equal(t, uint64(1), m.status2.Load())
	assert.Equal(t, uint64(1), m.latency.snapshotAndReset().count)
}

func TestBusinessRequestStatusClassification(t *testing.T) {
	m := mustInstrumentingMiddleware(t)
	app := fiber.New()
	app.Use(m.handler())
	app.Get("/ok", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusNoContent) })
	app.Get("/redirect", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusFound) })
	app.Get("/fiber-error", func(fiber.Ctx) error { return fiber.ErrNotFound })
	app.Get("/generic-error", func(fiber.Ctx) error { return errors.New("boom") })

	for _, path := range []string{"/ok", "/redirect", "/fiber-error", "/generic-error"} {
		resp, requestErr := app.Test(httptest.NewRequest(fiber.MethodGet, path, nil))
		require.NoError(t, requestErr)
		assert.NoError(t, resp.Body.Close())
	}
	assert.Equal(t, uint64(4), m.requests.Load())
	assert.Zero(t, m.inFlight.Load())
	assert.Equal(t, uint64(1), m.status2.Load())
	assert.Equal(t, uint64(1), m.status3.Load())
	assert.Equal(t, uint64(1), m.status4.Load())
	assert.Equal(t, uint64(1), m.status5.Load())
	assert.Equal(t, uint64(4), m.latency.snapshotAndReset().count)
}

func TestCustomErrorHandlerStatusIsRecorded(t *testing.T) {
	m := mustInstrumentingMiddleware(t)
	app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, _ error) error {
		return c.Status(fiber.StatusUnprocessableEntity).SendString("custom response")
	}})
	app.Use(m.handler())
	app.Get("/error", func(fiber.Ctx) error { return errors.New("boom") })

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/error", nil))
	require.NoError(t, err)
	defer func() { assert.NoError(t, resp.Body.Close()) }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, fiber.StatusUnprocessableEntity, resp.StatusCode)
	assert.Equal(t, "custom response", string(body))
	assert.Equal(t, uint64(1), m.status4.Load())
	assert.Zero(t, m.status5.Load())
}

// A chain restarted after monitor returns its error to whoever restarted it, and each instance counts the request once.
// Monitor is done with the request when middleware in front of it restarts routing, also if the chain panicked.
func TestRestartedRouting(t *testing.T) {
	for path, counted := range map[string]int{"/after": 1, "/in-front": 2, "/panics": 1} {
		t.Run(path, func(t *testing.T) {
			first, second := mustInstrumentingMiddleware(t), mustInstrumentingMiddleware(t)
			handled := 0
			app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, err error) error {
				if handled++; handled < 10 { // without a limit, a failure would overflow the stack
					c.Path("/error")
					_ = c.RestartRouting()
				}
				return fiber.DefaultErrorHandler(c, err)
			}})
			app.Use(func(c fiber.Ctx) error {
				if path == "/after" || c.Path() != path {
					return c.Next()
				}
				func() {
					defer func() { assert.Equal(t, path == "/panics", recover() != nil) }()
					assert.NoError(t, c.Next())
				}()
				c.Path("/missing")
				return c.RestartRouting()
			}, first.handler(), second.handler())
			app.Get("/panics", func(fiber.Ctx) error { panic("handler") })
			app.Get("/after", func(c fiber.Ctx) error {
				c.Path("/missing")
				err := c.RestartRouting()
				assert.ErrorIs(t, err, fiber.ErrNotFound)
				return err
			})

			resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, path, nil))
			require.NoError(t, err)
			assert.NoError(t, resp.Body.Close())
			assert.Equal(t, fiber.StatusNotFound, resp.StatusCode)
			assert.Equal(t, counted, handled)
			for _, m := range []*middleware{first, second} {
				assert.Equal(t, uint64(counted), m.status4.Load())
			}
		})
	}
}

// A timed-out handler goes on using its request, also when the error handler restarted routing to it. Middleware in front
// gets the error of the timeout, also if the error handler kept it or returned another one.
func TestRestartedChainTimesOut(t *testing.T) {
	for _, returns := range []func(error) error{
		func(err error) error { return err },
		func(error) error { return nil },
		func(error) error { return fiber.ErrNotFound },
	} {
		m := mustInstrumentingMiddleware(t)
		app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, _ error) error {
			c.Path("/slow")
			return returns(c.RestartRouting())
		}})
		app.Use(func(c fiber.Ctx) error {
			err := c.Next()
			assert.Equal(t, fiber.ErrServiceUnavailable, err)
			return err
		}, m.handler())
		var status int
		var mark any
		answered, done := make(chan struct{}), make(chan struct{})
		app.Get("/slow", timeout.New(func(c fiber.Ctx) error {
			defer close(done)
			<-answered
			status, mark = c.Response().StatusCode(), c.Locals(handlingErrorKey{m})
			return nil
		}, timeout.Config{Timeout: 10 * time.Millisecond}))

		resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/missing", nil))
		close(answered)
		require.NoError(t, err)
		assert.NoError(t, resp.Body.Close())
		assert.Equal(t, fiber.StatusServiceUnavailable, resp.StatusCode)
		assert.Equal(t, uint64(1), m.status5.Load())
		<-done
		assert.Equal(t, fiber.StatusOK, status, "the response was written to")
		assert.NotNil(t, mark, "the locals were written to")
	}
}

// Fiber runs the Use chain for a request it refused to read, and then the error handler, once, for the refusal.
func TestRefusedRequestIsLeftToFiber(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	fails := func(fiber.Ctx) error { return fiber.ErrForbidden }
	answers := func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusNoContent) }
	timesOut := timeout.New(func(fiber.Ctx) error { <-release; return nil }, timeout.Config{Timeout: 10 * time.Millisecond})
	tooLarge := []error{fiber.ErrRequestEntityTooLarge}
	for name, tc := range map[string]struct {
		path              string
		transferEncoding  []string
		next              fiber.Handler
		handled           []error
		requests, status4 uint64
	}{
		"chain fails":        {path: "/", next: fails, handled: tooLarge, requests: 1, status4: 1},
		"chain answers":      {path: "/", next: answers, handled: tooLarge, requests: 1, status4: 1},
		"chain times out":    {path: "/", next: timesOut, requests: 1}, // the client gets the 503
		"refused with a 5xx": {path: "/", transferEncoding: []string{"gzip", "chunked"}, next: answers, handled: []error{fiber.ErrNotImplemented}},
		"monitor endpoint":   {path: "/metrics", next: fails, handled: tooLarge},
	} {
		t.Run(name, func(t *testing.T) {
			m, err := newMiddleware(Config{Next: func(c fiber.Ctx) bool { return c.Path() != "/metrics" }})
			require.NoError(t, err)
			var handled []error
			app := fiber.New(fiber.Config{BodyLimit: 1, ErrorHandler: func(c fiber.Ctx, err error) error {
				assert.Empty(t, c.GetRespHeader(headerCacheControl), "the dashboard was served")
				if handled = append(handled, err); len(handled) < 10 {
					_ = c.RestartRouting()
				}
				return fiber.DefaultErrorHandler(c, err)
			}})
			app.Use(m.handler(), tc.next)

			req := httptest.NewRequest(fiber.MethodGet, tc.path, strings.NewReader("too large"))
			req.TransferEncoding = tc.transferEncoding
			_, err = app.Test(req)
			require.Error(t, err, "Test reports the read error of a refused request")
			assert.Equal(t, tc.handled, handled)
			assert.Equal(t, tc.requests, m.requests.Load())
			assert.Equal(t, tc.status4, m.status4.Load())
		})
	}
}

func TestFiberTimeoutIsRecordedAsTimeout(t *testing.T) {
	m := mustInstrumentingMiddleware(t)
	app := fiber.New()
	app.Use(m.handler())
	app.Get("/slow", timeout.New(func(c fiber.Ctx) error {
		select {
		case <-c.Context().Done():
			return c.Context().Err()
		case <-time.After(2 * time.Second):
			return c.SendString("too late")
		}
	}, timeout.Config{Timeout: 20 * time.Millisecond}))

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/slow", nil))
	require.NoError(t, err)
	assert.NoError(t, resp.Body.Close())
	assert.Equal(t, fiber.StatusServiceUnavailable, resp.StatusCode)
	assert.Equal(t, uint64(1), m.status5.Load())
	assert.Zero(t, m.status2.Load())
	assert.Zero(t, m.status4.Load())
}

func TestFiberTimeoutReturnsTheTimeoutError(t *testing.T) {
	m := mustInstrumentingMiddleware(t)
	errs := make(chan error, 1)
	// Released only after the test: a handler done before the deadline could win timeout's select.
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		err := c.Next()
		errs <- err
		return err
	})
	app.Use(m.handler())
	app.Get("/slow", timeout.New(func(c fiber.Ctx) error {
		<-release
		return c.SendString("late")
	}, timeout.Config{Timeout: 10 * time.Millisecond}))
	app.Get("/bad", func(fiber.Ctx) error { return fiber.ErrBadRequest })

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/slow", nil))
	require.NoError(t, err)
	assert.NoError(t, resp.Body.Close())
	assert.Equal(t, fiber.StatusServiceUnavailable, resp.StatusCode)
	assert.ErrorIs(t, <-errs, fiber.ErrServiceUnavailable)

	resp, err = app.Test(httptest.NewRequest(fiber.MethodGet, "/bad", nil))
	require.NoError(t, err)
	assert.NoError(t, resp.Body.Close())
	assert.Equal(t, fiber.StatusBadRequest, resp.StatusCode)
	assert.NoError(t, <-errs)
}

func TestRecoveredPanicDoesNotLeakInFlight(t *testing.T) {
	m := mustInstrumentingMiddleware(t)
	app := fiber.New()
	app.Use(m.handler(), recovermw.New())
	app.Get("/panic", func(fiber.Ctx) error { panic("boom") })

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/panic", nil))
	require.NoError(t, err)
	assert.NoError(t, resp.Body.Close())
	assert.Equal(t, fiber.StatusInternalServerError, resp.StatusCode)
	assert.Zero(t, m.inFlight.Load())
	assert.Equal(t, uint64(1), m.requests.Load())
	assert.Equal(t, uint64(1), m.status5.Load())
	assert.Equal(t, uint64(1), m.latency.snapshotAndReset().count)
}

func TestConcurrentBusinessRequests(t *testing.T) {
	m := mustInstrumentingMiddleware(t)
	app := fiber.New()
	app.Use(m.handler())
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })

	const requests = 100
	var group sync.WaitGroup
	errorsCh := make(chan error, requests*2)
	for range requests {
		group.Add(1)
		go func() {
			defer group.Done()
			resp, requestErr := app.Test(httptest.NewRequest(fiber.MethodGet, "/", nil))
			if requestErr != nil {
				errorsCh <- requestErr
				return
			}
			if closeErr := resp.Body.Close(); closeErr != nil {
				errorsCh <- closeErr
			}
		}()
	}
	group.Wait()
	close(errorsCh)
	for requestErr := range errorsCh {
		assert.NoError(t, requestErr)
	}
	assert.Equal(t, uint64(requests), m.requests.Load())
	assert.Equal(t, uint64(requests), m.status2.Load())
	assert.Zero(t, m.inFlight.Load())
	assert.Equal(t, uint64(requests), m.latency.snapshotAndReset().count)
}

func TestBusinessHotPathDoesNotUseCollectionMutex(t *testing.T) {
	m := mustInstrumentingMiddleware(t)
	app := fiber.New()
	app.Use(m.handler())
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })

	m.collectMu.Lock()
	done := make(chan error, 1)
	go func() {
		resp, requestErr := app.Test(httptest.NewRequest(fiber.MethodGet, "/", nil))
		if requestErr == nil {
			requestErr = resp.Body.Close()
		}
		done <- requestErr
	}()
	select {
	case requestErr := <-done:
		m.collectMu.Unlock()
		assert.NoError(t, requestErr)
	case <-time.After(500 * time.Millisecond):
		m.collectMu.Unlock()
		t.Fatal("business request blocked on collection mutex")
	}
}

func mustInstrumentingMiddleware(t testing.TB) *middleware {
	t.Helper()
	m, err := newMiddleware(Config{Next: func(fiber.Ctx) bool { return true }})
	require.NoError(t, err)
	return m
}
