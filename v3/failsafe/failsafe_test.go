package failsafe_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"syscall"
	"testing"
	"time"

	"github.com/failsafe-go/failsafe-go/adaptivelimiter"
	"github.com/failsafe-go/failsafe-go/adaptivethrottler"
	"github.com/failsafe-go/failsafe-go/bulkhead"
	"github.com/failsafe-go/failsafe-go/circuitbreaker"
	"github.com/failsafe-go/failsafe-go/ratelimiter"
	"github.com/gofiber/contrib/v3/failsafe"
	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// The AdaptiveLimiter field takes failsafe-go's plain and prioritized version.
var (
	_ failsafe.AdaptiveLimiter = adaptivelimiter.AdaptiveLimiter[any](nil)
	_ failsafe.AdaptiveLimiter = adaptivelimiter.PriorityLimiter[any](nil)
)

// The policies below refuse every request.

func spentRateLimiter() ratelimiter.RateLimiter[any] {
	limiter := ratelimiter.NewBursty[any](1, time.Hour)
	limiter.TryAcquirePermit()
	return limiter
}

func fullBulkhead() bulkhead.Bulkhead[any] {
	full := bulkhead.New[any](1)
	full.TryAcquirePermit()
	return full
}

func fullLimiter() adaptivelimiter.AdaptiveLimiter[any] {
	limiter := adaptivelimiter.NewBuilder[any]().WithLimits(1, 1, 1).Build()
	limiter.TryAcquirePermit()
	return limiter
}

// failingThrottler refuses with a probability of 0.99999, the closest it gets to always.
func failingThrottler() adaptivethrottler.AdaptiveThrottler[any] {
	throttler := adaptivethrottler.NewBuilder[any]().
		WithFailureRateThreshold(0, 1, time.Hour).WithMaxRejectionRate(1).Build()
	for range 100_000 {
		throttler.RecordFailure()
	}
	return throttler
}

func openBreaker() circuitbreaker.CircuitBreaker[any] {
	breaker := newBreaker(1)
	breaker.Open()
	return breaker
}

func newBreaker(failures uint) circuitbreaker.CircuitBreaker[any] {
	return circuitbreaker.NewBuilder[any]().WithFailureThreshold(failures).WithDelay(time.Hour).Build()
}

func ok(c fiber.Ctx) error { return c.SendString("ok") }

func get(t *testing.T, app *fiber.App, path string) (int, string) {
	t.Helper()
	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, path, nil),
		fiber.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(body)
}

func TestEachPolicyRefusesBeforeTheHandler(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		config failsafe.Config
		status int
		err    error
	}{
		"rate limiter":       {failsafe.Config{RateLimiter: spentRateLimiter()}, 429, ratelimiter.ErrExceeded},
		"bulkhead":           {failsafe.Config{Bulkhead: fullBulkhead()}, 503, bulkhead.ErrFull},
		"adaptive limiter":   {failsafe.Config{AdaptiveLimiter: fullLimiter()}, 503, adaptivelimiter.ErrExceeded},
		"adaptive throttler": {failsafe.Config{AdaptiveThrottler: failingThrottler()}, 503, adaptivethrottler.ErrExceeded},
		"circuit breaker":    {failsafe.Config{CircuitBreaker: openBreaker()}, 503, circuitbreaker.ErrOpen},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ran := false
			handler := func(fiber.Ctx) error { ran = true; return nil }
			var refusal error
			custom := tc.config
			custom.OnReject = func(c fiber.Ctx, err error) error {
				refusal = err
				return c.Status(fiber.StatusTeapot).SendString("busy")
			}
			app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, err error) error {
				fiberErr, _ := errors.AsType[*fiber.Error](err)
				return c.Status(fiberErr.Code).SendString("app's own")
			}})
			app.Get("/default", failsafe.New(tc.config), handler)
			app.Get("/custom", failsafe.New(custom), handler)

			status, body := get(t, app, "/default")
			require.Equal(t, tc.status, status)
			require.Equal(t, "app's own", body)

			status, body = get(t, app, "/custom")
			require.Equal(t, fiber.StatusTeapot, status)
			require.Equal(t, "busy", body)
			require.ErrorIs(t, refusal, tc.err)
			require.False(t, ran)
		})
	}
}

func TestPoliciesRunInAFixedOrder(t *testing.T) {
	t.Parallel()
	var refusal error
	config := failsafe.Config{
		RateLimiter:     spentRateLimiter(),
		Bulkhead:        fullBulkhead(),
		AdaptiveLimiter: fullLimiter(),
		CircuitBreaker:  openBreaker(),
		OnReject:        func(_ fiber.Ctx, err error) error { refusal = err; return nil },
	}
	refusedBy := func(want error) {
		t.Helper()
		app := fiber.New()
		app.Get("/", failsafe.New(config), ok)
		get(t, app, "/")
		require.ErrorIs(t, refusal, want)
	}
	refusedBy(ratelimiter.ErrExceeded)
	config.RateLimiter = nil
	refusedBy(bulkhead.ErrFull)
	config.Bulkhead = nil
	refusedBy(adaptivelimiter.ErrExceeded)
	config.AdaptiveLimiter = nil
	refusedBy(circuitbreaker.ErrOpen)
}

func TestNewPanicsOnABadConfig(t *testing.T) {
	t.Parallel()
	require.PanicsWithValue(t, "failsafe middleware: set at least one policy", func() {
		failsafe.New(failsafe.Config{})
	})
	require.PanicsWithValue(t, "failsafe middleware: set AdaptiveThrottler or CircuitBreaker, not both", func() {
		failsafe.New(failsafe.Config{
			AdaptiveThrottler: adaptivethrottler.NewWithDefaults[any](),
			CircuitBreaker:    newBreaker(1),
		})
	})
}

func TestSkippedRequestsUseNothing(t *testing.T) {
	t.Parallel()
	limiter := ratelimiter.NewBursty[any](1, time.Hour)
	app := fiber.New()
	app.Use(failsafe.New(failsafe.Config{
		RateLimiter: limiter,
		Next:        func(c fiber.Ctx) bool { return c.Path() == "/healthz" },
	}))
	app.Get("/healthz", ok)

	status, _ := get(t, app, "/healthz")
	require.Equal(t, fiber.StatusOK, status)

	// What fasthttp does when a request cannot be read: Fiber runs the Use chain with the status set.
	app.Handler()
	unreadable := &fasthttp.RequestCtx{}
	app.Server().ErrorHandler(unreadable, &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET})
	require.Equal(t, fiber.StatusBadGateway, unreadable.Response.StatusCode())

	require.True(t, limiter.TryAcquirePermit(), "the only permit is still there")
}

func TestARequestWhoseContextEndsWhileItWaitsIsRefused(t *testing.T) {
	t.Parallel()
	full := bulkhead.NewBuilder[any](1).WithMaxWaitTime(time.Hour).Build()
	full.TryAcquirePermit()
	var refusal error
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		ctx, cancel := context.WithCancel(c.Context())
		cancel()
		c.SetContext(ctx)
		return c.Next()
	})
	app.Use(failsafe.New(failsafe.Config{Bulkhead: full, OnReject: func(c fiber.Ctx, err error) error {
		refusal = err
		return failsafe.ConfigDefault.OnReject(c, err)
	}}))
	app.Get("/", ok)
	status, _ := get(t, app, "/")
	require.Equal(t, fiber.StatusServiceUnavailable, status)
	require.ErrorIs(t, refusal, context.Canceled)
	full.ReleasePermit()
	require.True(t, full.TryAcquirePermit(), "the wait took no slot")
}
