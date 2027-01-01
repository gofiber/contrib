package newrelic

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	recoverer "github.com/gofiber/fiber/v3/middleware/recover"
	"github.com/gofiber/fiber/v3/middleware/timeout"
	"github.com/gofiber/utils/v2"
	"github.com/newrelic/go-agent/v3/newrelic"
	"github.com/stretchr/testify/assert"
)

func TestNewRelicAppConfig(t *testing.T) {
	t.Run("Panic occurs when License empty",
		func(t *testing.T) {
			assert.Panics(t, func() {
				New(Config{
					License: "",
					AppName: "",
					Enabled: false,
				})
			})
		})

	t.Run("Run without panic when License not empty",
		func(t *testing.T) {
			assert.NotPanics(t, func() {
				New(Config{
					License: "FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFF",
					AppName: "",
					Enabled: false,
				})
			})
		})

	t.Run("Panic when License is invalid length",
		func(t *testing.T) {
			assert.Panics(t, func() {
				New(Config{
					License: "invalid_key",
					AppName: "",
					Enabled: false,
				})
			})
		})

	t.Run("Run successfully as middleware",
		func(t *testing.T) {
			app := fiber.New()

			cfg := Config{
				License: "FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFF",
				AppName: "",
				Enabled: true,
			}

			app.Use(New(cfg))

			app.Get("/", func(ctx fiber.Ctx) error {
				return ctx.SendStatus(200)
			})

			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.Host = "localhost"
			resp, _ := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})
			assert.Equal(t, http.StatusOK, resp.StatusCode)
		})

	t.Run("Run successfully as middleware",
		func(t *testing.T) {
			app := fiber.New()

			cfg := Config{
				License: "FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFF",
				AppName: "",
				Enabled: true,
			}

			newRelicApp, _ := newrelic.NewApplication(
				newrelic.ConfigAppName(cfg.AppName),
				newrelic.ConfigLicense(cfg.License),
				newrelic.ConfigEnabled(cfg.Enabled),
			)

			cfg.Application = newRelicApp

			app.Use(New(cfg))

			app.Get("/", func(ctx fiber.Ctx) error {
				return ctx.SendStatus(200)
			})

			r := httptest.NewRequest("GET", "/", nil)
			r.Host = "localhost"
			resp, _ := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})
			assert.Equal(t, 200, resp.StatusCode)
		})

	t.Run("Test for invalid URL",
		func(t *testing.T) {
			app := fiber.New()

			cfg := Config{
				License: "0123456789abcdef0123456789abcdef01234567",
				AppName: "",
				Enabled: true,
			}
			app.Use(New(cfg))

			app.Get("/", func(ctx fiber.Ctx) error {
				return ctx.SendStatus(200)
			})

			r := httptest.NewRequest("GET", "/invalid-url", nil)
			r.Host = "localhost"
			resp, _ := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})
			assert.Equal(t, 404, resp.StatusCode)
		})

	t.Run("Test HTTP transport type",
		func(t *testing.T) {
			app := fiber.New()

			cfg := Config{
				License: "0123456789abcdef0123456789abcdef01234567",
				AppName: "",
				Enabled: true,
			}
			app.Use(New(cfg))

			app.Get("/", func(ctx fiber.Ctx) error {
				return ctx.SendStatus(200)
			})

			r := httptest.NewRequest("GET", "/", nil)
			r.Host = "localhost"
			resp, _ := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})
			assert.Equal(t, 200, resp.StatusCode)
		})

	t.Run("Test http transport type (lowercase)",
		func(t *testing.T) {
			app := fiber.New()

			cfg := Config{
				License: "0123456789abcdef0123456789abcdef01234567",
				AppName: "",
				Enabled: true,
			}
			app.Use(New(cfg))

			app.Get("/", func(ctx fiber.Ctx) error {
				return ctx.SendStatus(200)
			})

			r := httptest.NewRequest("GET", "/", nil)
			r.Host = "localhost"
			resp, _ := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})
			assert.Equal(t, 200, resp.StatusCode)
		})

	t.Run("Test HTTPS transport type",
		func(t *testing.T) {
			app := fiber.New()

			cfg := Config{
				License: "0123456789abcdef0123456789abcdef01234567",
				AppName: "",
				Enabled: true,
			}
			app.Use(New(cfg))

			app.Get("/", func(ctx fiber.Ctx) error {
				return ctx.SendStatus(200)
			})

			r := httptest.NewRequest("GET", "/", nil)
			r.Host = "localhost"
			resp, _ := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})
			assert.Equal(t, 200, resp.StatusCode)
		})

	t.Run("Test using existing newrelic application (configured)",
		func(t *testing.T) {
			app := fiber.New()

			newrelicApp, err := newrelic.NewApplication(
				newrelic.ConfigAppName("testApp"),
				newrelic.ConfigLicense("0123456789abcdef0123456789abcdef01234567"),
				newrelic.ConfigEnabled(true),
			)

			cfg := Config{
				Application: newrelicApp,
			}
			app.Use(New(cfg))

			app.Get("/", func(ctx fiber.Ctx) error {
				return ctx.SendStatus(200)
			})

			assert.NoError(t, err)
			assert.NotNil(t, newrelicApp)

			r := httptest.NewRequest("GET", "/", nil)
			r.Host = "localhost"
			resp, _ := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})
			assert.Equal(t, 200, resp.StatusCode)
		})

	t.Run("Assert panic with existing newrelic application (no config)",
		func(t *testing.T) {
			assert.Panics(t, func() {
				app := fiber.New()

				newrelicApp, err := newrelic.NewApplication()

				cfg := Config{
					Application: newrelicApp,
				}
				app.Use(New(cfg))

				app.Get("/", func(ctx fiber.Ctx) error {
					return ctx.SendStatus(200)
				})

				assert.Error(t, err)
				assert.Nil(t, newrelicApp)

				r := httptest.NewRequest("GET", "/", nil)
				resp, _ := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})
				assert.Equal(t, 200, resp.StatusCode)
			})
		})

	t.Run("config should use default error status code handler", func(t *testing.T) {
		// given
		app := fiber.New()

		app.Use(New(Config{
			License: "0123456789abcdef0123456789abcdef01234567",
			AppName: "",
			Enabled: true,
		}))

		app.Get("/", func(ctx fiber.Ctx) error { return errors.New("system error") })

		// when
		r := httptest.NewRequest("GET", "/", nil)
		r.Host = "localhost"
		resp, err := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})
		assert.NoError(t, err)
		assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	})

	t.Run("config should use custom error status code handler when error status code handler is provided", func(t *testing.T) {
		// given
		var (
			app                          = fiber.New()
			errorStatusCodeHandlerCalled = false
		)

		errorStatusCodeHandler := func(c fiber.Ctx, err error) int {
			errorStatusCodeHandlerCalled = true
			return http.StatusInternalServerError
		}

		app.Use(New(Config{
			License:                "0123456789abcdef0123456789abcdef01234567",
			AppName:                "",
			Enabled:                true,
			ErrorStatusCodeHandler: errorStatusCodeHandler,
		}))

		app.Get("/", func(ctx fiber.Ctx) error { return errors.New("system error") })

		// when
		r := httptest.NewRequest("GET", "/", nil)
		r.Host = "localhost"
		resp, err := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})
		assert.NoError(t, err)
		assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
		assert.True(t, errorStatusCodeHandlerCalled)
	})

	t.Run("Skip New Relic execution if next function is set",
		func(t *testing.T) {
			app := fiber.New()

			cfg := Config{
				License: "FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFF",
				AppName: "",
				Enabled: true,
				Next: func(c fiber.Ctx) bool {
					return c.OriginalURL() == "/jump"
				},
			}

			newRelicApp, _ := newrelic.NewApplication(
				newrelic.ConfigAppName(cfg.AppName),
				newrelic.ConfigLicense(cfg.License),
				newrelic.ConfigEnabled(cfg.Enabled),
			)

			cfg.Application = newRelicApp

			app.Use(New(cfg))

			app.Get("/jump", func(ctx fiber.Ctx) error {
				return ctx.SendStatus(200)
			})

			r := httptest.NewRequest("GET", "/jump", nil)
			r.Host = "localhost"
			resp, _ := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})
			assert.Equal(t, 200, resp.StatusCode)
		})

	t.Run("Continue New Relic execution if next function is set",
		func(t *testing.T) {
			app := fiber.New()

			cfg := Config{
				License: "FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFF",
				AppName: "",
				Enabled: true,
				Next: func(c fiber.Ctx) bool {
					return c.OriginalURL() == "/jump"
				},
			}

			newRelicApp, _ := newrelic.NewApplication(
				newrelic.ConfigAppName(cfg.AppName),
				newrelic.ConfigLicense(cfg.License),
				newrelic.ConfigEnabled(cfg.Enabled),
			)

			cfg.Application = newRelicApp

			app.Use(New(cfg))

			app.Get("/", func(ctx fiber.Ctx) error {
				return ctx.SendStatus(200)
			})

			r := httptest.NewRequest("GET", "/", nil)
			r.Host = "localhost"
			resp, _ := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})
			assert.Equal(t, 200, resp.StatusCode)
		})
}

func TestDefaultErrorStatusCodeHandler(t *testing.T) {
	t.Run("should return fiber status code when error is fiber error", func(t *testing.T) {
		// given
		err := &fiber.Error{
			Code: http.StatusNotFound,
		}

		// when
		statusCode := DefaultErrorStatusCodeHandler(nil, err)

		// then
		assert.Equal(t, http.StatusNotFound, statusCode)
	})

	t.Run("should return context status code when there is no error", func(t *testing.T) {
		// given
		app := fiber.New()

		app.Use(New(Config{
			License: "0123456789abcdef0123456789abcdef01234567",
			AppName: "",
			Enabled: true,
		}))

		app.Get("/", func(ctx fiber.Ctx) error {
			err := ctx.SendStatus(http.StatusNotFound)
			assert.Equal(t, http.StatusNotFound, DefaultErrorStatusCodeHandler(ctx, err))
			return err
		})

		// when
		r := httptest.NewRequest("GET", "/", nil)
		r.Host = "localhost"
		resp, err := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})
		assert.NoError(t, err)
		assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	})

	t.Run("should return fiber status code when the fiber error is wrapped", func(t *testing.T) {
		wrapped := map[string]error{
			"single": fmt.Errorf("context: %w", fiber.ErrForbidden),
			"joined": errors.Join(errors.New("cause"), fiber.ErrForbidden),
		}
		for name, wrappedErr := range wrapped {
			t.Run(name, func(t *testing.T) {
				// given
				app := fiber.New()
				app.Get("/", func(ctx fiber.Ctx) error {
					// The response still holds the default 200: only the error carries the code.
					assert.Equal(t, http.StatusForbidden, DefaultErrorStatusCodeHandler(ctx, wrappedErr))
					return wrappedErr
				})

				// when
				resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/", nil))

				// then
				assert.NoError(t, err)
				assert.Equal(t, http.StatusForbidden, resp.StatusCode)
			})
		}
	})

	t.Run("should return 500 when the fiber error is nil", func(t *testing.T) {
		// given
		app := fiber.New()
		app.Get("/", func(ctx fiber.Ctx) error {
			ctx.Status(http.StatusTeapot)
			var fiberErr *fiber.Error
			assert.Equal(t, http.StatusInternalServerError, DefaultErrorStatusCodeHandler(ctx, fiberErr))
			return nil
		})

		// when
		resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/", nil))

		// then
		assert.NoError(t, err)
		assert.Equal(t, http.StatusTeapot, resp.StatusCode)
	})
}

func TestFromContext(t *testing.T) {
	// given
	cfg := Config{
		License: "FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFF",
		AppName: "",
		Enabled: true,
	}
	app := fiber.New()
	app.Use(New(cfg))
	app.Get("/foo", func(ctx fiber.Ctx) error {
		tx := FromContext(ctx)
		assert.NotNil(t, tx)

		if tx != nil {
			segment := tx.StartSegment("foo")
			defer segment.End()
		}

		return ctx.SendStatus(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/foo", http.NoBody)
	req.Host = "localhost"

	// when
	res, err := app.Test(req, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})

	// then
	assert.Nil(t, err)
	assert.Equal(t, http.StatusOK, res.StatusCode)
}

func TestCreateWebRequest(t *testing.T) {
	t.Run("should include only agent consumed headers by default", func(t *testing.T) {
		app := fiber.New()
		app.Get("/", func(ctx fiber.Ctx) error {
			req := createWebRequest(ctx, ctx.Hostname(), ctx.Method(), string(ctx.Request().URI().Scheme()), DefaultRequestHeaderFilter)
			assert.Equal(t, "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01", req.Header.Get("traceparent"))
			assert.Equal(t, "synthetics-payload", req.Header.Get("X-NewRelic-Synthetics"))
			assert.Equal(t, "synthetics-info-payload", req.Header.Get("X-NewRelic-Synthetics-Info"))
			assert.Equal(t, "t=1465798814", req.Header.Get("X-Request-Start"))
			assert.Equal(t, "t=1465798815", req.Header.Get("X-Queue-Start"))
			assert.Empty(t, req.Header.Values("baggage"))
			assert.Empty(t, req.Header.Values("X-Custom"))
			assert.Empty(t, req.Header.Values("Authorization"))
			return ctx.SendStatus(http.StatusNoContent)
		})

		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Host = "example.com"
		r.Header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
		r.Header.Set("X-NewRelic-Synthetics", "synthetics-payload")
		r.Header.Set("X-NewRelic-Synthetics-Info", "synthetics-info-payload")
		r.Header.Set("X-Request-Start", "t=1465798814")
		r.Header.Set("X-Queue-Start", "t=1465798815")
		r.Header.Set("baggage", "userId=42")
		r.Header.Add("X-Custom", "abc")
		r.Header.Add("X-Custom", "def")
		r.Header.Set("Authorization", "Bearer secret")

		resp, err := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})
		assert.NoError(t, err)
		assert.Equal(t, http.StatusNoContent, resp.StatusCode)
	})

	t.Run("should apply request header filter when configured", func(t *testing.T) {
		app := fiber.New()
		app.Get("/", func(ctx fiber.Ctx) error {
			req := createWebRequest(ctx, ctx.Hostname(), ctx.Method(), string(ctx.Request().URI().Scheme()), func(key, _ string) bool {
				return utils.EqualFold(key, "traceparent")
			})
			assert.Equal(t, "trace-value", req.Header.Get("traceparent"))
			assert.Empty(t, req.Header.Values("Authorization"))
			return ctx.SendStatus(http.StatusNoContent)
		})

		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Host = "example.com"
		r.Header.Set("traceparent", "trace-value")
		r.Header.Set("Authorization", "Bearer secret")

		resp, err := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})
		assert.NoError(t, err)
		assert.Equal(t, http.StatusNoContent, resp.StatusCode)
	})
}

func TestFromContext_PassLocalsToContext(t *testing.T) {
	cfg := Config{
		License: "FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFF",
		Enabled: true,
	}
	app := fiber.New(fiber.Config{PassLocalsToContext: true})
	app.Use(New(cfg))
	app.Get("/foo", func(ctx fiber.Ctx) error {
		tx := FromContext(ctx)
		txFromContext := FromContext(ctx.Context())
		assert.NotNil(t, tx)
		assert.NotNil(t, txFromContext)
		return ctx.SendStatus(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/foo", http.NoBody)
	req.Host = "localhost"
	res, err := app.Test(req, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})
	assert.NoError(t, err)
	assert.Equal(t, http.StatusOK, res.StatusCode)
}

func TestCreateTransactionName(t *testing.T) {
	var names []string

	app := fiber.New()
	app.Use(New(Config{
		License: "0123456789abcdef0123456789abcdef01234567",
		Enabled: false,
	}))
	app.Use(func(ctx fiber.Ctx) error {
		names = append(names, FromContext(ctx).Name())
		return ctx.Next()
	})
	app.Get("/", func(ctx fiber.Ctx) error { return ctx.SendStatus(http.StatusOK) })
	app.Get("/users/:id", func(ctx fiber.Ctx) error { return ctx.SendStatus(http.StatusOK) })
	app.Group("/api").Get("/files/*", func(ctx fiber.Ctx) error { return ctx.SendStatus(http.StatusOK) })

	tests := []struct {
		method string
		target string
		status int
		name   string
	}{
		{method: http.MethodGet, target: "/", status: http.StatusOK, name: "GET /"},
		{method: http.MethodGet, target: "/?foo=bar", status: http.StatusOK, name: "GET /"},
		{method: http.MethodGet, target: "/users/1", status: http.StatusOK, name: "GET /users/:id"},
		{method: http.MethodGet, target: "/users/2", status: http.StatusOK, name: "GET /users/:id"},
		{method: http.MethodGet, target: "/api/files/a/b", status: http.StatusOK, name: "GET /api/files/*"},
		{method: http.MethodGet, target: "/no-such-route-1", status: http.StatusNotFound, name: "GET"},
		{method: http.MethodGet, target: "/no-such-route-2", status: http.StatusNotFound, name: "GET"},
		{method: http.MethodPost, target: "/users/1", status: http.StatusMethodNotAllowed, name: "POST"},
	}

	for _, tt := range tests {
		t.Run(tt.method+" "+tt.target, func(t *testing.T) {
			names = names[:0]

			r := httptest.NewRequest(tt.method, tt.target, nil)
			r.Host = "localhost"
			resp, err := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})
			assert.NoError(t, err)
			assert.Equal(t, tt.status, resp.StatusCode)
			assert.Equal(t, []string{tt.name}, names)
		})
	}
}

func TestNoticedErrorOutlivesRequest(t *testing.T) {
	var noticed []newrelic.ErrorInfo
	nrApp, err := newrelic.NewApplication(
		newrelic.ConfigAppName("test"),
		newrelic.ConfigLicense("0123456789abcdef0123456789abcdef01234567"),
		newrelic.ConfigEnabled(true),
		func(cfg *newrelic.Config) { cfg.ServerlessMode.Enabled = true },
		newrelic.ConfigSetErrorGroupCallbackFunction(func(info newrelic.ErrorInfo) string {
			if info.Error != nil {
				noticed = append(noticed, info)
			}
			return ""
		}),
	)
	assert.NoError(t, err)
	t.Cleanup(func() { nrApp.Shutdown(0) })

	buf := []byte("acme")
	tenant := utils.UnsafeString(buf)
	tenantErr := newrelic.Error{Message: tenant, Class: tenant, Attributes: map[string]any{"tenant": tenant}}

	app := fiber.New()
	app.Use(New(Config{Application: nrApp}))
	app.Get("/fiber", func(fiber.Ctx) error {
		return fiber.NewError(http.StatusBadRequest, tenant)
	})
	app.Get("/newrelic", func(fiber.Ctx) error {
		return tenantErr
	})
	app.Get("/wrapped", func(fiber.Ctx) error {
		return fmt.Errorf("lookup: %w", tenantErr)
	})

	for _, target := range []string{"/fiber", "/newrelic", "/wrapped"} {
		resp, err := app.Test(httptest.NewRequest(http.MethodGet, target, http.NoBody))
		assert.NoError(t, err)
		assert.NoError(t, resp.Body.Close())
	}
	copy(buf, "evil")

	var messages, classes []string
	var tenants []any
	for _, info := range noticed {
		messages = append(messages, info.Message)
		classes = append(classes, info.Class)
		value, _ := info.GetErrorAttribute("tenant")
		tenants = append(tenants, value)
	}
	assert.Equal(t, []string{"acme", "acme", "lookup: acme"}, messages)
	assert.Equal(t, []string{"*fiber.Error", "acme", "acme"}, classes)
	assert.Equal(t, []any{nil, "acme", "acme"}, tenants)

	var fiberErr *fiber.Error
	assert.True(t, len(noticed) > 0 && errors.As(noticed[0].Error, &fiberErr))
	assert.Equal(t, fiber.NewError(http.StatusBadRequest, "acme"), fiberErr)
	assert.NotPanics(t, func() { _ = map[error]bool{noticed[0].Error: true} })
}

// The agent keeps what it got of an error until its harvest, and an error may quote the whole request body.
func TestAgentDoesNotKeepWholeError(t *testing.T) {
	const size = 8 << 20
	heap := func() int64 {
		runtime.GC()
		runtime.GC() // what a sync.Pool holds survives the first
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		return int64(stats.HeapAlloc)
	}

	nrApp, _ := newAgent(t, func(cfg *newrelic.Config) { cfg.ErrorCollector.ErrorGroupCallback = nil })
	app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, _ error) error {
		return c.SendStatus(http.StatusTeapot)
	}})
	app.Use(New(Config{Application: nrApp}))
	app.Get("/", func(fiber.Ctx) error {
		text := strings.Repeat("a", size)
		return newrelic.Error{Message: text, Class: text, Attributes: map[string]any{"body": text}}
	})

	before := heap()
	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/", http.NoBody))
	assert.NoError(t, err)
	assert.Equal(t, http.StatusTeapot, resp.StatusCode)
	assert.Less(t, heap()-before, int64(size/2))
}

func TestNoticedErrorHasClassOfCause(t *testing.T) {
	noticed := newNoticedError(fmt.Errorf("lookup: %w", fiber.ErrForbidden), false)
	assert.Equal(t, "*fiber.Error", noticed.ErrorClass())
}

func TestRecordedPanicOutlivesRequest(t *testing.T) {
	kept := strings.Repeat("a", 4095)
	buf := []byte(kept + strings.Repeat("€", 500)) // the first byte of "€" alone would still fit
	panicErr := errors.New(utils.UnsafeString(buf))
	nrApp, reported := newAgent(t, func(cfg *newrelic.Config) { cfg.ErrorCollector.RecordPanics = true })

	var recovered any
	app := fiber.New()
	app.Use(recoverer.New(recoverer.Config{PanicHandler: func(_ fiber.Ctx, r any) error {
		recovered = r
		return nil
	}}), New(Config{Application: nrApp}))
	app.Get("/", func(fiber.Ctx) error { panic(panicErr) })

	_, err := app.Test(httptest.NewRequest(http.MethodGet, "/", http.NoBody))
	assert.NoError(t, err)
	assert.Equal(t, panicErr, recovered)
	copy(buf, "b")
	assert.Equal(t, kept, reported.Message)
	assert.Equal(t, newrelic.PanicErrorClass, reported.Class)
}

// newAgent returns an agent that stays off the network, and the last error it got.
func newAgent(t *testing.T, options ...newrelic.ConfigOption) (*newrelic.Application, *newrelic.ErrorInfo) {
	t.Helper()

	reported := new(newrelic.ErrorInfo)
	nrApp, err := newrelic.NewApplication(append([]newrelic.ConfigOption{
		newrelic.ConfigAppName("test"),
		newrelic.ConfigLicense("0123456789abcdef0123456789abcdef01234567"),
		newrelic.ConfigEnabled(true),
		func(cfg *newrelic.Config) { cfg.ServerlessMode.Enabled = true },
		newrelic.ConfigSetErrorGroupCallbackFunction(func(info newrelic.ErrorInfo) string {
			*reported = info
			return ""
		}),
	}, options...)...)
	assert.NoError(t, err)
	t.Cleanup(func() { nrApp.Shutdown(0) })

	return nrApp, reported
}

// newReportingApp returns an app whose GET / answers with handlerErr, and what New Relic got of it.
func newReportingApp(t *testing.T, handlerErr error) (*fiber.App, *newrelic.ErrorInfo) {
	t.Helper()

	nrApp, reported := newAgent(t)
	app := fiber.New()
	app.Use(New(Config{Application: nrApp}))
	app.Get("/", func(fiber.Ctx) error { return handlerErr })

	return app, reported
}

func TestReportedURLKeepsPort(t *testing.T) {
	app, reported := newReportingApp(t, fiber.ErrForbidden)

	for _, host := range []string{"example.com", "example.com:8080", "[::1]:8080"} {
		r := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
		r.Host = host
		_, err := app.Test(r)
		assert.NoError(t, err)
		assert.Equal(t, "http://"+host+"/", reported.GetRequestURI())
	}
}

// fasthttp's own path resolves an encoded slash and empty segments before "..", and so may name another resource.
func TestReportedPathIsTheRoutedPath(t *testing.T) {
	nrApp, reported := newAgent(t)

	for _, tt := range []struct {
		target, path string
		unescapePath bool
	}{
		{target: "/users/42/..%2f77%2fx/..", path: "/users/42/"},
		{target: "/users/42//..", path: "/users/42/"},
		{target: "/files/a%2fb%20c", path: "/files/a%2Fb%20c"},
		{target: "/files/a%2fb%2520c", path: "/files/a/b%2520c", unescapePath: true},
	} {
		app := fiber.New(fiber.Config{UnescapePath: tt.unescapePath})
		app.Use(New(Config{Application: nrApp}), func(c fiber.Ctx) error {
			assert.Equal(t, tt.path, createWebRequest(c, "", "", "", nil).URL.EscapedPath())
			return fiber.ErrForbidden
		})

		_, err := app.Test(httptest.NewRequest(http.MethodGet, tt.target, http.NoBody))
		assert.NoError(t, err)
		assert.Equal(t, "http://example.com"+tt.path, reported.GetRequestURI())
	}
}

func TestReportedStatusOfPlainError(t *testing.T) {
	app, reported := newReportingApp(t, errors.New("system error"))

	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/", http.NoBody))
	assert.NoError(t, err)
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.Equal(t, "500", reported.GetHttpResponseCode())
}

func TestNilPointerErrorDoesNotPanic(t *testing.T) {
	for class, handlerErr := range map[string]error{
		"*fiber.Error":     (*fiber.Error)(nil),
		"*fiber.BindError": (*fiber.BindError)(nil), // its Unwrap panics too
	} {
		t.Run(class, func(t *testing.T) {
			app, noticed := newReportingApp(t, handlerErr)

			resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/", http.NoBody))
			assert.NoError(t, err)
			assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
			assert.Equal(t, "500", noticed.GetHttpResponseCode())
		})
	}
}

// Looking into an error may meet a nil pointer further down, and the app's ErrorHandler need not look.
func TestWrappedNilPointerDoesNotPanic(t *testing.T) {
	nrApp, reported := newAgent(t)
	app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, _ error) error {
		return c.SendStatus(http.StatusInternalServerError)
	}})
	app.Use(recoverer.New(), New(Config{Application: nrApp}))
	app.Get("/", func(fiber.Ctx) error {
		return fmt.Errorf("lookup: %w", (*url.Error)(nil))
	})

	_, err := app.Test(httptest.NewRequest(http.MethodGet, "/", http.NoBody))
	assert.NoError(t, err)
	assert.Equal(t, "500", reported.Class, "the request was not reported")
}

// A timed-out handler goes on using its request: the status is not read from it, and no callback gets c.
func TestTimedOutRequestIsLeftToItsHandler(t *testing.T) {
	for name, tt := range map[string]struct {
		byHand, panics bool // in an app run by hand, timeout.New abandons that app's Ctx only
		reported       string
	}{
		"same app":                      {reported: "504"},
		"app run by hand":               {byHand: true, reported: "504"},
		"app run by hand, then a panic": {byHand: true, panics: true},
	} {
		t.Run(name, func(t *testing.T) {
			var contextErr error
			var marked bool
			answered, done := make(chan struct{}), make(chan struct{})
			handler := timeout.New(func(c fiber.Ctx) error {
				defer close(done)
				<-c.Context().Done()
				c.Status(http.StatusTeapot)
				<-answered
				contextErr = c.Context().Err()
				c.RequestCtx().VisitUserValuesAll(func(key, value any) {
					if _, ok := key.(recordingKey); ok {
						marked = value != nil
					}
				})
				return nil
			}, timeout.Config{
				Timeout:   10 * time.Millisecond,
				OnTimeout: func(c fiber.Ctx) error { return c.SendStatus(http.StatusGatewayTimeout) },
			})
			if tt.byHand {
				inner := fiber.New()
				inner.Get("/", handler)
				handler = func(c fiber.Ctx) error {
					inner.Handler()(c.RequestCtx())
					return nil
				}
			}

			nrApp, reported := newAgent(t)
			called := false
			app := fiber.New()
			app.Use(recoverer.New(), New(Config{Application: nrApp, ErrorStatusCodeHandler: func(c fiber.Ctx, err error) int {
				called = true
				return DefaultErrorStatusCodeHandler(c, err)
			}}))
			if tt.panics {
				app.Use(func(c fiber.Ctx) error { panic(c.Next()) })
			}
			app.Get("/", handler)

			resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/", http.NoBody))
			close(answered)
			<-done
			assert.NoError(t, err)
			assert.Equal(t, http.StatusGatewayTimeout, resp.StatusCode)
			assert.Equal(t, tt.reported, reported.Class)
			assert.False(t, called, "ErrorStatusCodeHandler got c")
			assert.ErrorIs(t, contextErr, context.DeadlineExceeded, "the handler lost its deadline")
			assert.True(t, marked, "the handler's user values were written to")
		})
	}
}

// A request is recorded once when a handler restarts routing, and not at all if Next skipped it.
func TestRestartedRouting(t *testing.T) {
	restart := func(c fiber.Ctx) error {
		c.Path("/new")
		return c.RestartRouting()
	}
	nrApp, _ := newAgent(t)
	passes := 0
	transactions := make(map[*newrelic.Transaction]bool)
	app := fiber.New(fiber.Config{BodyLimit: 1, ErrorHandler: func(c fiber.Ctx, _ error) error { return restart(c) }})
	app.Use(recoverer.New())
	app.Use(New(Config{Application: nrApp, Next: func(fiber.Ctx) bool { return true }})) // decides for itself only
	app.Use(New(Config{Application: nrApp, Next: func(c fiber.Ctx) bool {
		if c.Path() == "/next-panics" {
			passes++
			panic("failed")
		}
		return c.Path() == "/skipped"
	}}))
	app.Use(func(c fiber.Ctx) error {
		passes++
		if txn := FromContext(c); txn != nil {
			transactions[txn] = true
		}
		return c.Next()
	})
	app.Post("/restarts", restart)
	app.Post("/skipped", restart)
	app.Post("/fails", func(fiber.Ctx) error { return fiber.ErrForbidden })
	app.Post("/panics", func(fiber.Ctx) error { panic("failed") })
	app.Post("/new", func(c fiber.Ctx) error { return c.SendStatus(http.StatusOK) })

	for _, tt := range []struct {
		target, body string
		transactions int
	}{
		{target: "/restarts", transactions: 1},
		{target: "/skipped", transactions: 0},
		// The ErrorHandler restarts these, after the first transaction has ended.
		{target: "/fails", transactions: 2},
		{target: "/panics", transactions: 2},
		{target: "/next-panics", transactions: 1},                // none was started before
		{target: "/refused", body: "too large", transactions: 1}, // recorded with its refusal
	} {
		passes = 0
		clear(transactions)
		_, _ = app.Test(httptest.NewRequest(http.MethodPost, tt.target, strings.NewReader(tt.body)))
		assert.Equal(t, 2, passes, tt.target)
		assert.Len(t, transactions, tt.transactions, tt.target)
	}
}

// Fiber runs the Use chain for a request it refused to read, drops what that answers and answers the refusal.
func TestRefusedRequest(t *testing.T) {
	nrApp, reported := newAgent(t)
	app := fiber.New(fiber.Config{BodyLimit: 1})
	app.Use(New(Config{Application: nrApp}), func(c fiber.Ctx) error {
		return c.SendStatus(http.StatusServiceUnavailable)
	})

	r := httptest.NewRequest(http.MethodPost, "/", http.NoBody)
	r.TransferEncoding = []string{"gzip", "chunked"}
	_, err := app.Test(r)
	assert.Error(t, err, "Test reports the read error of a refused request")
	assert.Empty(t, reported.TransactionName, "a 501 tells nothing about the service")

	_, err = app.Test(httptest.NewRequest(http.MethodPost, "/", strings.NewReader("too large")))
	assert.Error(t, err)
	assert.Equal(t, "413", reported.GetHttpResponseCode())
}
