package failsafe_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	failsafego "github.com/failsafe-go/failsafe-go"
	"github.com/failsafe-go/failsafe-go/adaptivelimiter"
	"github.com/failsafe-go/failsafe-go/adaptivethrottler"
	"github.com/failsafe-go/failsafe-go/bulkhead"
	"github.com/failsafe-go/failsafe-go/circuitbreaker"
	"github.com/failsafe-go/failsafe-go/priority"
	"github.com/failsafe-go/failsafe-go/ratelimiter"
	"github.com/gofiber/contrib/v3/failsafe"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/recover"
	"github.com/gofiber/fiber/v3/middleware/timeout"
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

// quickLearner starts at 100 and moves after every request it learns from.
func quickLearner() adaptivelimiter.AdaptiveLimiter[any] {
	return adaptivelimiter.NewBuilder[any]().WithLimits(1, 200, 100).
		WithRecentWindow(time.Microsecond, time.Microsecond, 1).Build()
}

// fieldErrors is a slice, like the validator package's errors, so Go cannot compare it.
type fieldErrors []string

func (fieldErrors) Error() string { return "invalid fields" }

func ok(c fiber.Ctx) error { return c.SendString("ok") }

func letThrough(c fiber.Ctx, _ error) error { return c.Next() }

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
	app.Use(func(c fiber.Ctx) error {
		if strings.HasPrefix(c.Path(), "/status-set") {
			c.Status(fiber.StatusNotFound)
		}
		return c.Next()
	})
	app.Use(failsafe.New(failsafe.Config{
		RateLimiter: limiter,
		Next:        func(c fiber.Ctx) bool { return c.Path() == "/healthz" },
	}))
	app.Get("/healthz", ok)
	app.Get("/status-set", ok)
	app.Use("/status-set-for-use", ok)

	status, _ := get(t, app, "/healthz")
	require.Equal(t, fiber.StatusOK, status)

	require.True(t, limiter.TryAcquirePermit(), "the only permit is still there")
	for _, path := range []string{"/status-set", "/status-set-for-use", "/no-route"} {
		status, _ = get(t, app, path)
		require.Equal(t, fiber.StatusTooManyRequests, status, "%s is no reason to skip", path)
	}
}

// Fiber runs the Use chain for a request that its server could not read, with the status set.
func TestARequestTheServerCouldNotReadMeetsThePolicies(t *testing.T) {
	t.Parallel()
	breaker := newBreaker(100)
	app := fiber.New(fiber.Config{BodyLimit: 1})
	var seen, runs int
	app.Use(func(c fiber.Ctx) error { seen = c.Response().StatusCode(); return c.Next() })
	app.Use(recover.New(), failsafe.New(failsafe.Config{
		RateLimiter: ratelimiter.NewBursty[any](2, time.Hour), CircuitBreaker: breaker,
		IsFailure: func(fiber.Ctx, error) bool { return true },
	}))
	app.Use(func(fiber.Ctx) error {
		if runs++; runs == 2 {
			panic("boom")
		}
		return nil
	})
	for range 3 {
		_, err := app.Test(httptest.NewRequest(fiber.MethodPost, "/", strings.NewReader("over the limit")))
		require.ErrorIs(t, err, fasthttp.ErrBodyTooLarge)
		require.Equal(t, fiber.StatusRequestEntityTooLarge, seen)
	}
	require.Equal(t, 2, runs, "there were two permits")
	require.Equal(t, uint(1), breaker.Metrics().Executions())
	require.Zero(t, breaker.Metrics().Failures(), "the status is the server's, not a handler's")
}

func TestWhatCountsAsAFailure(t *testing.T) {
	t.Parallel()
	answer := func(status int) fiber.Handler {
		return func(c fiber.Ctx) error { return c.SendStatus(status) }
	}
	fail := func(err error) fiber.Handler {
		return func(fiber.Ctx) error { return err }
	}
	badQuery := &fiber.BindError{Source: fiber.BindSourceQuery, Err: io.EOF}
	for name, tc := range map[string]struct {
		handler fiber.Handler
		failed  bool
	}{
		"200":                         {answer(200), false},
		"404":                         {answer(404), false},
		"499":                         {answer(499), false},
		"500":                         {answer(500), true},
		"501":                         {answer(501), false},
		"503":                         {answer(503), true},
		"fiber 404":                   {fail(fiber.ErrNotFound), false},
		"fiber 500":                   {fail(fiber.ErrInternalServerError), true},
		"fiber 501":                   {fail(fiber.ErrNotImplemented), false},
		"wrapped fiber 404":           {fail(fmt.Errorf("load: %w", fiber.ErrNotFound)), false},
		"fiber 400 around a cause":    {fail(fmt.Errorf("%w: %w", fiber.ErrBadRequest, io.EOF)), false},
		"unexpected error":            {fail(io.ErrUnexpectedEOF), true},
		"error Go cannot compare":     {fail(fieldErrors{"name"}), true},
		"nil fiber error":             {fail((*fiber.Error)(nil)), true},
		"nil bind error":              {fail((*fiber.BindError)(nil)), true},
		"nil error that panics":       {fail((*url.Error)(nil)), true},
		"fiber 400 around a nil":      {fail(fmt.Errorf("%w: %w", fiber.ErrBadRequest, (*url.Error)(nil))), false},
		"two bind errors":             {fail(errors.Join(badQuery, badQuery)), false},
		"bind error and another one":  {fail(errors.Join(badQuery, io.EOF)), true},
		"response header not binding": {fail(&fiber.BindError{Source: fiber.BindSourceRespHeader, Err: io.EOF}), true},
		"malformed body": {func(c fiber.Ctx) error {
			var in struct{ A int }
			return c.Bind().JSON(&in)
		}, false},
		"panic": {func(fiber.Ctx) error { panic(fiber.ErrNotFound) }, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			breaker := newBreaker(100)
			throttler := adaptivethrottler.NewBuilder[any]().WithFailureRateThreshold(0, 1, time.Hour).Build()
			for _, config := range []failsafe.Config{{CircuitBreaker: breaker}, {AdaptiveThrottler: throttler}} {
				app := fiber.New()
				app.Get("/", recover.New(), failsafe.New(config), tc.handler)
				get(t, app, "/")
			}
			require.Equal(t, uint(1), breaker.Metrics().Executions())
			require.Equal(t, tc.failed, breaker.Metrics().Failures() == 1)
			throttler.TryAcquirePermit() // updates the rate
			require.Equal(t, tc.failed, throttler.RejectionRate() > 0)
		})
	}
}

// With StreamRequestBody a handler waits for the client to send the body, which may take forever.
func TestATrialRequestWaitsForItsBody(t *testing.T) {
	t.Parallel()
	breaker := newBreaker(1)
	app := fiber.New(fiber.Config{StreamRequestBody: true, BodyLimit: 6})
	app.Use(failsafe.New(failsafe.Config{CircuitBreaker: breaker}))
	app.Get("/", ok)
	app.Post("/", func(c fiber.Ctx) error {
		body, err := io.ReadAll(c.BodyStream())
		return errors.Join(err, c.Send(body))
	})
	handler := app.Handler()
	post := func(body io.Reader) <-chan string {
		answer := make(chan string, 1)
		go func() {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(fiber.MethodPost)
			ctx.Request.SetBodyStream(body, -1)
			handler(ctx)
			answer <- string(ctx.Response.Body())
		}()
		return answer
	}
	send := func(client *io.PipeWriter, part string) { // returns once it was read
		_, err := io.WriteString(client, part)
		require.NoError(t, err)
	}
	refused := fiber.ErrServiceUnavailable.Message

	breaker.Open()
	body, client := io.Pipe()
	require.Equal(t, refused, <-post(io.MultiReader(body)), "an open breaker refuses at once")

	breaker.HalfOpen()
	answer := post(io.MultiReader(body)) // like the server's own stream, this is no io.Closer
	send(client, "begin")
	require.NoError(t, client.CloseWithError(io.ErrUnexpectedEOF))
	require.Equal(t, refused, <-answer, "the client gave up")

	body, client = io.Pipe()
	answer = post(io.MultiReader(body))
	send(client, "begin")
	status, _ := get(t, app, "/")
	require.Equal(t, fiber.StatusOK, status, "the only permit is still there")
	send(client, ", past the limit")
	require.NoError(t, client.Close())
	require.Equal(t, "begin, past the limit", <-answer)

	breaker.HalfOpen()
	body, client = io.Pipe()
	answer = post(body)
	send(client, "a stream of the app's own")
	require.NoError(t, client.Close())
	require.Equal(t, "a stream of the app's own", <-answer)
}

func TestAFailingAnswerReachesTheClientUnchanged(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, _ error) error {
		return c.SendString("replaced")
	}})
	app.Use(failsafe.New(failsafe.Config{CircuitBreaker: newBreaker(100)}))
	app.Get("/", func(c fiber.Ctx) error {
		return c.Status(fiber.StatusInternalServerError).SendString("handler's own")
	})
	status, body := get(t, app, "/")
	require.Equal(t, fiber.StatusInternalServerError, status)
	require.Equal(t, "handler's own", body)
}

// The app's ErrorHandler may answer an error with a 404, but it runs after the
// middleware, so only IsFailure can tell that the app is fine.
func TestIsFailureSeesTheHandlersOwnError(t *testing.T) {
	t.Parallel()
	errNoRows := errors.New("no rows")
	for name, tc := range map[string]struct {
		isFailure func(fiber.Ctx, error) bool
		failures  uint
	}{
		"default": {nil, 2},
		"custom": {func(c fiber.Ctx, err error) bool {
			return !errors.Is(err, errNoRows) && failsafe.ConfigDefault.IsFailure(c, err)
		}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			breaker := newBreaker(100)
			var handled error
			app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, err error) error {
				handled = err
				return c.SendStatus(fiber.StatusNotFound)
			}})
			app.Use(failsafe.New(failsafe.Config{CircuitBreaker: breaker, IsFailure: tc.isFailure}))
			app.Get("/missing", func(fiber.Ctx) error { return errNoRows })
			app.Get("/broken", func(fiber.Ctx) error { return io.ErrUnexpectedEOF })
			get(t, app, "/missing")
			require.Equal(t, errNoRows, handled, "Fiber gets the handler's own error")
			get(t, app, "/broken")
			require.Equal(t, tc.failures, breaker.Metrics().Failures())
		})
	}
}

func TestRefusalsAreNotFailures(t *testing.T) {
	t.Parallel()
	answer500 := func(c fiber.Ctx, _ error) error { return c.SendStatus(fiber.StatusInternalServerError) }
	for name, handlers := range map[string]func(breaker circuitbreaker.CircuitBreaker[any]) []any{
		"same middleware": func(breaker circuitbreaker.CircuitBreaker[any]) []any {
			return []any{failsafe.New(failsafe.Config{Bulkhead: fullBulkhead(), CircuitBreaker: breaker}), ok}
		},
		"nested": func(breaker circuitbreaker.CircuitBreaker[any]) []any {
			return []any{
				failsafe.New(failsafe.Config{CircuitBreaker: breaker}),
				failsafe.New(failsafe.Config{Bulkhead: fullBulkhead()}), ok,
			}
		},
		"nested with its own answer": func(breaker circuitbreaker.CircuitBreaker[any]) []any {
			return []any{
				failsafe.New(failsafe.Config{CircuitBreaker: breaker}),
				failsafe.New(failsafe.Config{Bulkhead: fullBulkhead(), OnReject: answer500}), ok,
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			breaker := newBreaker(1)
			app := fiber.New()
			chain := handlers(breaker)
			app.Get("/", chain[0], chain[1:]...)
			status, _ := get(t, app, "/")
			require.GreaterOrEqual(t, status, fiber.StatusInternalServerError)
			require.True(t, breaker.IsClosed())
			require.Zero(t, breaker.Metrics().Failures())
		})
	}
}

// A retry in between runs the inner failsafe again, and only the last run counts.
func TestARefusalIsForgottenWhenTheRequestRunsAgain(t *testing.T) {
	t.Parallel()
	outer, inner := newBreaker(100), openBreaker()
	runs := 0
	app := fiber.New()
	app.Use(failsafe.New(failsafe.Config{CircuitBreaker: outer}))
	app.Use(func(c fiber.Ctx) error {
		if runs++; runs > 1 {
			return c.Next()
		}
		if err := c.Next(); err == nil {
			return nil
		}
		inner.Close()
		return c.RestartRouting()
	})
	app.Get("/", failsafe.New(failsafe.Config{CircuitBreaker: inner}), func(fiber.Ctx) error { return io.ErrUnexpectedEOF })
	status, _ := get(t, app, "/")
	require.Equal(t, fiber.StatusInternalServerError, status)
	require.Equal(t, uint(1), inner.Metrics().Failures())
	require.NotZero(t, outer.Metrics().Failures(), "the retry reached the handler, which failed")
}

func TestARefusalIsForgottenWhenTheNextRunIsSkipped(t *testing.T) {
	t.Parallel()
	outer := newBreaker(100)
	app := fiber.New()
	app.Use(failsafe.New(failsafe.Config{
		CircuitBreaker: outer,
		Next:           func(c fiber.Ctx) bool { return c.Path() == "/fallback" },
	}))
	app.Use("/main", func(c fiber.Ctx) error {
		if err := c.Next(); err == nil {
			return nil
		}
		c.Path("/fallback")
		return c.RestartRouting()
	})
	app.Get("/main", failsafe.New(failsafe.Config{CircuitBreaker: openBreaker()}), ok)
	app.Get("/fallback", func(fiber.Ctx) error { return io.ErrUnexpectedEOF })
	status, _ := get(t, app, "/main")
	require.Equal(t, fiber.StatusInternalServerError, status)
	require.Equal(t, uint(1), outer.Metrics().Failures(), "the fallback failed")
}

func TestAdaptiveLimiterLearnsOnlyFromSuccesses(t *testing.T) {
	t.Parallel()
	nested := failsafe.New(failsafe.Config{Bulkhead: fullBulkhead()})
	cached := failsafe.New(failsafe.Config{
		Bulkhead: fullBulkhead(),
		OnReject: func(c fiber.Ctx, _ error) error { return c.SendString("cached") },
	})
	for name, tc := range map[string]struct {
		breaker  circuitbreaker.CircuitBreaker[any]
		handlers []any
		learns   bool
	}{
		"success":                     {handlers: []any{ok}, learns: true},
		"breaker open":                {breaker: openBreaker(), handlers: []any{ok}},
		"nested refusal":              {handlers: []any{nested, ok}},
		"nested refusal answered 200": {handlers: []any{cached, ok}},
		"error":                       {handlers: []any{func(fiber.Ctx) error { return io.ErrUnexpectedEOF }}},
		"500":                         {handlers: []any{func(c fiber.Ctx) error { return c.SendStatus(500) }}},
		"401":                         {handlers: []any{func(c fiber.Ctx) error { return c.SendStatus(401) }}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			limiter := quickLearner()
			config := failsafe.Config{AdaptiveLimiter: limiter, CircuitBreaker: tc.breaker}
			app := fiber.New()
			app.Get("/", failsafe.New(config), tc.handlers...)
			for range 50 {
				get(t, app, "/")
			}
			require.Equal(t, tc.learns, limiter.Limit() != 100, "limit is %d", limiter.Limit())
			require.Zero(t, limiter.Inflight())
		})
	}
}

// countingTracker counts how often each user is charged.
type countingTracker struct {
	priority.UsageTracker
	charges map[string]int
}

func (t countingTracker) RecordUsage(user string, _ int64) { t.charges[user]++ }

func TestAUserIsChargedOnceForEveryRequestThatRan(t *testing.T) {
	t.Parallel()
	for name, handler := range map[string]fiber.Handler{
		"success":       ok,
		"404":           func(fiber.Ctx) error { return fiber.ErrNotFound },
		"panic":         func(fiber.Ctx) error { panic("boom") },
		"context ended": ok,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tracker := countingTracker{priority.NewUsageTracker(time.Hour, 10), map[string]int{}}
			prioritizer := adaptivelimiter.NewPrioritizerBuilder().WithUsageTracker(tracker).Build()
			app := fiber.New()
			app.Use(recover.New(), func(c fiber.Ctx) error {
				ctx, cancel := context.WithCancel(priority.ContextWithUser(c.Context(), c.Get("X-User")))
				defer cancel()
				if name == "context ended" {
					cancel()
				}
				c.SetContext(ctx)
				return c.Next()
			})
			app.Get("/", failsafe.New(failsafe.Config{
				AdaptiveLimiter: adaptivelimiter.NewBuilder[any]().BuildPrioritized(prioritizer), UsageTracker: tracker,
			}), handler)
			ctx := &fasthttp.RequestCtx{}
			for _, user := range []string{"alice", "bobby"} { // the second request reuses the memory of the first
				ctx.Request.Header.Set("X-User", user)
				app.Handler()(ctx)
			}
			require.Equal(t, map[string]int{"alice": 1, "bobby": 1}, tracker.charges)
		})
	}
}

func TestAPanicFreesEverySlot(t *testing.T) {
	t.Parallel()
	full := bulkhead.New[any](1)
	limiter := adaptivelimiter.NewBuilder[any]().WithLimits(1, 1, 1).Build()
	breaker := circuitbreaker.NewBuilder[any]().WithFailureThresholdRatio(2, 2).WithDelay(time.Hour).Build()
	breaker.HalfOpen()
	app := fiber.New()
	app.Use(recover.New(), failsafe.New(failsafe.Config{
		Bulkhead: full, AdaptiveLimiter: limiter, CircuitBreaker: breaker,
	}))
	app.Get("/", func(fiber.Ctx) error { panic("boom") })
	status, _ := get(t, app, "/")
	require.Equal(t, fiber.StatusInternalServerError, status)
	require.True(t, full.TryAcquirePermit(), "bulkhead slot")
	require.Zero(t, limiter.Inflight(), "limiter slot")
	require.Equal(t, uint(1), breaker.Metrics().Failures())
	for range 2 {
		require.True(t, breaker.TryAcquirePermit(), "half-open trial")
	}
	require.False(t, breaker.TryAcquirePermit(), "a trial was freed twice")
}

// Like an error, it must not fail a trial if the request was admitted before the breaker opened.
func TestALatePanicDoesNotCount(t *testing.T) {
	t.Parallel()
	breaker := newBreaker(1)
	app := fiber.New()
	app.Use(recover.New(), failsafe.New(failsafe.Config{CircuitBreaker: breaker}))
	app.Get("/", func(fiber.Ctx) error {
		breaker.HalfOpen()
		panic("boom")
	})
	get(t, app, "/")
	require.True(t, breaker.IsHalfOpen())
}

func TestPriorityReachesTheLimiterAndTheHandler(t *testing.T) {
	t.Parallel()
	var limiterSaw, handlerSaw priority.Priority
	limiter := adaptivelimiter.NewBuilder[any]().WithLimits(1, 1, 1).
		OnLimitExceeded(func(e failsafego.ExecutionEvent[any]) { limiterSaw = priority.FromContext(e.Context()) }).
		Build()
	app := fiber.New()
	app.Use(failsafe.New(failsafe.Config{
		AdaptiveLimiter: limiter,
		Priority:        func(fiber.Ctx) priority.Priority { return priority.VeryHigh },
	}))
	app.Get("/", func(c fiber.Ctx) error { handlerSaw = priority.FromContext(c.Context()); return nil })
	get(t, app, "/")
	require.Equal(t, priority.VeryHigh, handlerSaw)
	limiter.TryAcquirePermit()
	get(t, app, "/")
	require.Equal(t, priority.VeryHigh, limiterSaw)
}

// A refusal is about the load at that moment, so a cache must not serve it later.
func TestARefusalIsNotStored(t *testing.T) {
	for name, tc := range map[string]struct {
		onReject func(fiber.Ctx, error) error
		want     string
	}{
		"default":  {nil, "no-store"},
		"OnReject": {func(c fiber.Ctx, _ error) error { return c.SendString("busy") }, "no-store"},
		"OnReject with a value of its own": {func(c fiber.Ctx, _ error) error {
			c.Set(fiber.HeaderCacheControl, "max-age=1")
			return c.SendString("busy")
		}, "max-age=1"},
	} {
		app := fiber.New()
		app.Use(failsafe.New(failsafe.Config{Bulkhead: fullBulkhead(), OnReject: tc.onReject}))
		resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/", nil))
		if err != nil {
			t.Fatal(err)
		}
		if got := resp.Header.Get(fiber.HeaderCacheControl); got != tc.want {
			t.Errorf("%s: Cache-Control %q, want %q", name, got, tc.want)
		}
	}
}

// Letting refused requests through and only logging them is a way to try limits out.
func TestOnRejectCanLetTheRequestThrough(t *testing.T) {
	t.Parallel()
	breaker := newBreaker(100)
	runs := 0
	app := fiber.New()
	app.Use(failsafe.New(failsafe.Config{
		Bulkhead: fullBulkhead(), OnReject: letThrough,
	}))
	app.Use(failsafe.New(failsafe.Config{CircuitBreaker: breaker}))
	app.Get("/", func(fiber.Ctx) error { runs++; return io.ErrUnexpectedEOF })
	status, _ := get(t, app, "/")
	require.Equal(t, fiber.StatusInternalServerError, status)
	require.Equal(t, 1, runs)
	require.Equal(t, uint(1), breaker.Metrics().Failures(), "the inner breaker still counts the failure")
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

// The middleware cancels a context of its own to keep the limiter from learning. It must not be the handler's.
func TestTheHandlersContextIsNeverCancelled(t *testing.T) {
	t.Parallel()
	var kept context.Context
	app := fiber.New()
	app.Use(failsafe.New(failsafe.Config{
		AdaptiveLimiter: adaptivelimiter.NewWithDefaults[any](),
		Priority:        func(fiber.Ctx) priority.Priority { return priority.High },
	}))
	app.Get("/", func(c fiber.Ctx) error { kept = c.Context(); return io.ErrUnexpectedEOF })
	get(t, app, "/")
	require.NoError(t, kept.Err())
}

func TestManyRequestsAtOnce(t *testing.T) {
	t.Parallel()
	slots := bulkhead.New[any](4)
	limiter := adaptivelimiter.NewBuilder[any]().WithLimits(1, 4, 4).Build()
	breaker := newBreaker(1000)
	var ran, refused atomic.Int32
	app := fiber.New()
	app.Use(failsafe.New(failsafe.Config{
		Bulkhead: slots, AdaptiveLimiter: limiter, CircuitBreaker: breaker,
		OnReject: func(c fiber.Ctx, err error) error {
			refused.Add(1)
			return failsafe.ConfigDefault.OnReject(c, err)
		},
	}))
	app.Get("/", func(c fiber.Ctx) error {
		if ran.Add(1)%2 == 0 {
			return io.ErrUnexpectedEOF
		}
		return c.SendString("ok")
	})
	app.Handler()
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			for range 20 {
				_, _ = app.Test(httptest.NewRequest(fiber.MethodGet, "/", nil), fiber.TestConfig{Timeout: 10 * time.Second})
			}
		})
	}
	wg.Wait()
	require.Equal(t, int32(400), ran.Load()+refused.Load())
	require.Zero(t, limiter.Inflight())
	for range 4 {
		require.True(t, slots.TryAcquirePermit())
	}
}

// timeout.New answers and leaves the handler running, so c is no longer the middleware's to touch.
func TestAHandlerThatOutlivesItsTimeout(t *testing.T) {
	t.Parallel()
	next := func(c fiber.Ctx) error { return c.Next() }
	for name, tc := range map[string]struct {
		between   fiber.Handler
		onTimeout fiber.Handler
		status    int
		returned  error
		byHand    bool // in an app of its own, which the handler runs on the same RequestCtx
	}{
		"directly inside": {next, nil, 503, fiber.ErrServiceUnavailable, false},
		"behind a swallowed error": {
			func(c fiber.Ctx) error { _ = c.Next(); return nil }, nil, 503, nil, false,
		},
		"let through by OnReject": {
			failsafe.New(failsafe.Config{Bulkhead: fullBulkhead(), OnReject: letThrough}), nil, 503, fiber.ErrServiceUnavailable, false,
		},
		"answered with a 408": {
			next, func(fiber.Ctx) error { return fiber.ErrRequestTimeout }, 408, fiber.ErrRequestTimeout, false,
		},
		"in an app run by hand": {next, nil, 503, nil, true},
		"in an app run by hand, let through by OnReject": {
			failsafe.New(failsafe.Config{Bulkhead: fullBulkhead(), OnReject: letThrough}), nil, 503, nil, true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			breaker := newBreaker(100)
			limiter := quickLearner()
			var judged, returned error
			answered, done := make(chan struct{}), make(chan struct{})
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error { returned = c.Next(); return returned })
			app.Use(failsafe.New(failsafe.Config{
				AdaptiveLimiter: limiter, CircuitBreaker: breaker,
				IsFailure: func(c fiber.Ctx, err error) bool {
					judged = err
					return failsafe.ConfigDefault.IsFailure(c, err)
				},
			}), tc.between)
			handler := timeout.New(func(c fiber.Ctx) error {
				defer close(done)
				for i := 0; ; i++ {
					select {
					case <-answered:
						return nil
					default: // still using the request
						c.Status(fiber.StatusOK)
						c.Locals(i, i)
						c.Locals(i - 1)
					}
				}
			}, timeout.Config{Timeout: time.Millisecond, OnTimeout: tc.onTimeout})
			if tc.byHand {
				inner := fiber.New()
				inner.Get("/", handler)
				handler = func(c fiber.Ctx) error { inner.Handler()(c.RequestCtx()); return nil }
			}
			app.Get("/", handler)
			status, _ := get(t, app, "/")
			close(answered)
			<-done
			require.Equal(t, tc.status, status)
			require.Equal(t, fiber.ErrServiceUnavailable, judged)
			if !tc.byHand { // whether Fiber reports that timeout further out depends on its version
				require.Equal(t, tc.returned, returned)
			}
			require.Equal(t, uint(1), breaker.Metrics().Failures())
			require.Equal(t, 100, limiter.Limit())
		})
	}
}

// Added before failsafe, timeout.New leaves the slot with the handler until it is really done.
func TestTimeoutOutsideKeepsTheSlotWithTheHandler(t *testing.T) {
	t.Parallel()
	slots := bulkhead.New[any](1)
	breaker := newBreaker(100)
	release := make(chan struct{})
	app := fiber.New()
	app.Use(timeout.New(func(c fiber.Ctx) error { return c.Next() }, timeout.Config{Timeout: 50 * time.Millisecond}))
	app.Use(failsafe.New(failsafe.Config{Bulkhead: slots, CircuitBreaker: breaker}))
	app.Get("/", func(fiber.Ctx) error { <-release; return fiber.ErrNotFound })
	status, _ := get(t, app, "/")
	require.Equal(t, fiber.StatusServiceUnavailable, status)
	require.False(t, slots.TryAcquirePermit(), "the handler still runs")
	close(release)
	require.NoError(t, slots.AcquirePermit(t.Context()))
	require.Equal(t, uint(1), breaker.Metrics().Failures(), "it answered too late")
}

// BenchmarkFailsafe backs the cost the README states.
func BenchmarkFailsafe(b *testing.B) {
	limiter := func() adaptivelimiter.AdaptiveLimiter[any] {
		return adaptivelimiter.NewBuilder[any]().WithLimits(1, 100, 50).Build()
	}
	for _, bc := range []struct {
		name   string
		config failsafe.Config
	}{
		{"none", failsafe.Config{Bulkhead: bulkhead.New[any](1), Next: func(fiber.Ctx) bool { return true }}},
		{"bulkhead", failsafe.Config{Bulkhead: bulkhead.New[any](100)}},
		{"circuit breaker", failsafe.Config{CircuitBreaker: newBreaker(5)}},
		{"adaptive limiter", failsafe.Config{AdaptiveLimiter: limiter()}},
		{"adaptive limiter and circuit breaker", failsafe.Config{AdaptiveLimiter: limiter(), CircuitBreaker: newBreaker(5)}},
		{"adaptive limiter and priority", failsafe.Config{
			AdaptiveLimiter: limiter(), Priority: func(fiber.Ctx) priority.Priority { return priority.High },
		}},
	} {
		b.Run(bc.name, func(b *testing.B) {
			app := fiber.New()
			app.Use(failsafe.New(bc.config))
			app.Get("/", ok)
			handler := app.Handler()
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(fiber.MethodGet)
			ctx.Request.SetRequestURI("/")
			b.ReportAllocs()
			for b.Loop() {
				ctx.ResetUserValues()
				handler(ctx)
			}
		})
	}
}
