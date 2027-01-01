package loadshed

import (
	"context"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gofiber/fiber/v3"
)

// waitForSample polls the criteria's cached value until the background
// sampler has written a real sample (i.e., not NaN). The NaN sentinel is
// set by startSampler itself, so this helper never clobbers an
// already-populated cache — if the sampler has already completed a sample
// before this function is called, it returns immediately.
func waitForSample(t *testing.T, criteria *CPULoadCriteria) {
	t.Helper()

	// Ensure the sampler is running (triggers lazy start if needed).
	criteria.once.Do(criteria.startSampler)

	interval := criteria.Interval
	if interval <= 0 {
		interval = time.Second
	}

	require.Eventually(
		t,
		func() bool {
			v := math.Float64frombits(criteria.cached.Load())
			return !math.IsNaN(v)
		},
		5*interval,
		10*time.Millisecond,
		"timed out waiting for background sampler to populate cached metric",
	)
}

type MockCPUPercentGetter struct {
	MockedPercentage []float64
}

func (m *MockCPUPercentGetter) PercentWithContext(_ context.Context, _ time.Duration, _ bool) ([]float64, error) {
	return m.MockedPercentage, nil
}

// PanickingGetter panics on every call (for testing panic recovery).
type PanickingGetter struct{}

func (*PanickingGetter) PercentWithContext(_ context.Context, _ time.Duration, _ bool) ([]float64, error) {
	panic("boom")
}

// ErrorGetter always returns an error (for testing fail-open on errors).
type ErrorGetter struct{}

func (*ErrorGetter) PercentWithContext(_ context.Context, _ time.Duration, _ bool) ([]float64, error) {
	return nil, context.DeadlineExceeded
}

// EmptyGetter returns an empty slice (for testing fail-open on empty results).
type EmptyGetter struct{}

func (*EmptyGetter) PercentWithContext(_ context.Context, _ time.Duration, _ bool) ([]float64, error) {
	return []float64{}, nil
}

// GetterFunc is a CPUPercentGetter for a single test.
type GetterFunc func(interval time.Duration) float64

func (f GetterFunc) PercentWithContext(_ context.Context, interval time.Duration, _ bool) ([]float64, error) {
	return []float64{f(interval)}, nil
}

// CriteriaFunc is a custom LoadCriteria that sheds above 50.
type CriteriaFunc func(ctx context.Context) (float64, error)

func (f CriteriaFunc) Metric(ctx context.Context) (float64, error) { return f(ctx) }

func (CriteriaFunc) ShouldShed(metric float64) bool { return metric > 50 }

func ReturnOK(c fiber.Ctx) error {
	return c.SendStatus(fiber.StatusOK)
}

func Test_Loadshed_LowerThreshold(t *testing.T) {
	app := fiber.New()

	mockGetter := &MockCPUPercentGetter{MockedPercentage: []float64{89.0}}
	criteria := &CPULoadCriteria{
		LowerThreshold: 0.90,
		UpperThreshold: 0.95,
		Interval:       time.Second,
		Getter:         mockGetter,
	}
	var cfg Config
	cfg.Criteria = criteria
	app.Use(New(cfg))
	app.Get("/", ReturnOK)
	t.Cleanup(criteria.Stop)
	waitForSample(t, criteria)

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/", nil))
	assert.Equal(t, nil, err)

	status := resp.StatusCode
	if status != fiber.StatusOK && status != fiber.StatusServiceUnavailable {
		t.Fatalf("Expected status code %d or %d but got %d", fiber.StatusOK, fiber.StatusServiceUnavailable, status)
	}
}

func Test_Loadshed_DefaultCriteriaWhenNil(t *testing.T) {
	cfg := configWithDefaults(Config{})

	// configWithDefaults should clone the default CPULoadCriteria, not share it.
	criteria, ok := cfg.Criteria.(*CPULoadCriteria)
	require.True(t, ok)
	assert.NotSame(t, ConfigDefault.Criteria, criteria)

	def := ConfigDefault.Criteria.(*CPULoadCriteria)
	assert.Equal(t, def.LowerThreshold, criteria.LowerThreshold)
	assert.Equal(t, def.UpperThreshold, criteria.UpperThreshold)
	assert.Equal(t, def.Interval, criteria.Interval)
}

func Test_Loadshed_DefaultCriteriaNoArgs(t *testing.T) {
	cfg := configWithDefaults()

	// The no-args path should also clone, not share the default singleton.
	criteria, ok := cfg.Criteria.(*CPULoadCriteria)
	require.True(t, ok)
	assert.NotSame(t, ConfigDefault.Criteria, criteria)

	def := ConfigDefault.Criteria.(*CPULoadCriteria)
	assert.Equal(t, def.LowerThreshold, criteria.LowerThreshold)
	assert.Equal(t, def.UpperThreshold, criteria.UpperThreshold)
	assert.Equal(t, def.Interval, criteria.Interval)
}

func Test_Loadshed_MiddleValue(t *testing.T) {
	app := fiber.New()

	mockGetter := &MockCPUPercentGetter{MockedPercentage: []float64{93.0}}
	criteria := &CPULoadCriteria{
		LowerThreshold: 0.90,
		UpperThreshold: 0.95,
		Interval:       time.Second,
		Getter:         mockGetter,
	}
	var cfg Config
	cfg.Criteria = criteria
	app.Use(New(cfg))
	app.Get("/", ReturnOK)
	t.Cleanup(criteria.Stop)
	waitForSample(t, criteria)

	rejectedCount := 0
	acceptedCount := 0
	iterations := 100000

	for i := 0; i < iterations; i++ {
		resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/", nil))
		assert.Equal(t, nil, err)

		if resp.StatusCode == fiber.StatusServiceUnavailable {
			rejectedCount++
		} else {
			acceptedCount++
		}
	}

	t.Logf("Accepted: %d, Rejected: %d", acceptedCount, rejectedCount)
	if acceptedCount == 0 || rejectedCount == 0 {
		t.Fatalf("Expected both accepted and rejected requests, but got Accepted: %d, Rejected: %d", acceptedCount, rejectedCount)
	}
}

func Test_Loadshed_UpperThreshold(t *testing.T) {
	app := fiber.New()

	mockGetter := &MockCPUPercentGetter{MockedPercentage: []float64{96.0}}
	criteria := &CPULoadCriteria{
		LowerThreshold: 0.90,
		UpperThreshold: 0.95,
		Interval:       time.Second,
		Getter:         mockGetter,
	}
	var cfg Config
	cfg.Criteria = criteria
	app.Use(New(cfg))
	app.Get("/", ReturnOK)
	t.Cleanup(criteria.Stop)
	waitForSample(t, criteria)

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/", nil))
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusServiceUnavailable, resp.StatusCode)
}

func Test_Loadshed_CustomOnShed(t *testing.T) {
	app := fiber.New()

	mockGetter := &MockCPUPercentGetter{MockedPercentage: []float64{96.0}}
	criteria := &CPULoadCriteria{
		LowerThreshold: 0.90,
		UpperThreshold: 0.95,
		Interval:       time.Second,
		Getter:         mockGetter,
	}
	var cfg Config
	cfg.Criteria = criteria
	cfg.OnShed = func(c fiber.Ctx) error {
		return c.Status(fiber.StatusTooManyRequests).Send([]byte{})
	}

	app.Use(New(cfg))
	app.Get("/", ReturnOK)
	t.Cleanup(criteria.Stop)
	waitForSample(t, criteria)

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/", nil))
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusTooManyRequests, resp.StatusCode)
}

func Test_Loadshed_CustomOnShedWithResponse(t *testing.T) {
	app := fiber.New()

	mockGetter := &MockCPUPercentGetter{MockedPercentage: []float64{96.0}}
	criteria := &CPULoadCriteria{
		LowerThreshold: 0.90,
		UpperThreshold: 0.95,
		Interval:       time.Second,
		Getter:         mockGetter,
	}
	var cfg Config
	cfg.Criteria = criteria

	// This OnShed directly sets a response without returning it
	cfg.OnShed = func(c fiber.Ctx) error {
		c.Status(fiber.StatusTooManyRequests)
		return nil
	}

	app.Use(New(cfg))
	app.Get("/", ReturnOK)
	t.Cleanup(criteria.Stop)
	waitForSample(t, criteria)

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/", nil))
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusTooManyRequests, resp.StatusCode)
}

type alwaysShed struct{}

func (alwaysShed) Metric(context.Context) (float64, error) { return 1, nil }
func (alwaysShed) ShouldShed(float64) bool                 { return true }

// A refusal is about the load at that moment, so a cache must not serve it later.
func Test_Loadshed_RefusalIsNotStored(t *testing.T) {
	busy := func(c fiber.Ctx) error { return c.SendString("busy") }
	for name, tc := range map[string]struct {
		onShed fiber.Handler
		want   string
	}{
		"default": {nil, "no-store"},
		"OnShed":  {busy, "no-store"},
		"OnShed with a value of its own": {func(c fiber.Ctx) error {
			c.Set(fiber.HeaderCacheControl, "max-age=1")
			return busy(c)
		}, "max-age=1"},
	} {
		t.Run(name, func(t *testing.T) {
			app := fiber.New()
			app.Use(New(Config{Criteria: alwaysShed{}, OnShed: tc.onShed}))
			resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/", nil))
			require.NoError(t, err)
			assert.Equal(t, tc.want, resp.Header.Get(fiber.HeaderCacheControl))
		})
	}
}

func Test_Loadshed_CustomOnShedWithNilReturn(t *testing.T) {
	app := fiber.New()

	mockGetter := &MockCPUPercentGetter{MockedPercentage: []float64{96.0}}
	criteria := &CPULoadCriteria{
		LowerThreshold: 0.90,
		UpperThreshold: 0.95,
		Interval:       time.Second,
		Getter:         mockGetter,
	}
	var cfg Config
	cfg.Criteria = criteria

	// OnShed returns nil without setting a response
	cfg.OnShed = func(c fiber.Ctx) error {
		return nil
	}

	app.Use(New(cfg))
	handlerRuns := 0
	app.Get("/", func(c fiber.Ctx) error {
		handlerRuns++
		return ReturnOK(c)
	})
	t.Cleanup(criteria.Stop)
	waitForSample(t, criteria)

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/", nil))
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusOK, resp.StatusCode)
	assert.Equal(t, 0, handlerRuns)
}

func Test_Loadshed_CustomOnShedWithNext(t *testing.T) {
	app := fiber.New()

	mockGetter := &MockCPUPercentGetter{MockedPercentage: []float64{96.0}}
	criteria := &CPULoadCriteria{
		LowerThreshold: 0.90,
		UpperThreshold: 0.95,
		Interval:       time.Second,
		Getter:         mockGetter,
	}
	var cfg Config
	cfg.Criteria = criteria

	// OnShed lets the request through
	cfg.OnShed = func(c fiber.Ctx) error {
		return c.Next()
	}

	app.Use(New(cfg))
	handlerRuns := 0
	app.Get("/", func(c fiber.Ctx) error {
		handlerRuns++
		return ReturnOK(c)
	})
	t.Cleanup(criteria.Stop)
	waitForSample(t, criteria)

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/", nil))
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusOK, resp.StatusCode)
	assert.Equal(t, 1, handlerRuns)
}

func Test_Loadshed_CustomOnShedWithCustomError(t *testing.T) {
	app := fiber.New()

	mockGetter := &MockCPUPercentGetter{MockedPercentage: []float64{96.0}}
	criteria := &CPULoadCriteria{
		LowerThreshold: 0.90,
		UpperThreshold: 0.95,
		Interval:       time.Second,
		Getter:         mockGetter,
	}
	var cfg Config
	cfg.Criteria = criteria

	// OnShed returns a custom error
	cfg.OnShed = func(c fiber.Ctx) error {
		return fiber.NewError(fiber.StatusForbidden, "Custom error message")
	}

	app.Use(New(cfg))
	app.Get("/", ReturnOK)
	t.Cleanup(criteria.Stop)
	waitForSample(t, criteria)

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/", nil))
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusForbidden, resp.StatusCode)
}

func Test_Loadshed_CustomOnShedWithResponseAndCustomError(t *testing.T) {
	app := fiber.New()

	mockGetter := &MockCPUPercentGetter{MockedPercentage: []float64{96.0}}
	criteria := &CPULoadCriteria{
		LowerThreshold: 0.90,
		UpperThreshold: 0.95,
		Interval:       time.Second,
		Getter:         mockGetter,
	}
	var cfg Config
	cfg.Criteria = criteria

	// OnShed sets a response and returns a different error
	// The NewError have higher priority since executed last
	cfg.OnShed = func(c fiber.Ctx) error {
		c.
			Status(fiber.StatusTooManyRequests).
			SendString("Too many requests")

		return fiber.NewError(
			fiber.StatusInternalServerError,
			"Shed happened",
		)
	}

	app.Use(New(cfg))
	app.Get("/", ReturnOK)
	t.Cleanup(criteria.Stop)
	waitForSample(t, criteria)

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/", nil))
	payload, readErr := io.ReadAll(resp.Body)
	defer resp.Body.Close()

	assert.Equal(t, string(payload), "Shed happened")
	assert.Equal(t, nil, err)
	assert.Equal(t, nil, readErr)
	assert.Equal(t, fiber.StatusInternalServerError, resp.StatusCode)
}

func Test_Loadshed_CustomOnShedWithJSON(t *testing.T) {
	app := fiber.New()

	mockGetter := &MockCPUPercentGetter{MockedPercentage: []float64{96.0}}
	criteria := &CPULoadCriteria{
		LowerThreshold: 0.90,
		UpperThreshold: 0.95,
		Interval:       time.Second,
		Getter:         mockGetter,
	}
	var cfg Config
	cfg.Criteria = criteria

	// OnShed returns JSON response
	cfg.OnShed = func(c fiber.Ctx) error {
		return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{
			"error":       "Service is currently unavailable due to high load",
			"retry_after": 30,
		})
	}

	app.Use(New(cfg))
	app.Get("/", ReturnOK)
	t.Cleanup(criteria.Stop)
	waitForSample(t, criteria)

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/", nil))
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusServiceUnavailable, resp.StatusCode)
	assert.Equal(t, "application/json; charset=utf-8", resp.Header.Get("Content-Type"))
}

func Test_Loadshed_MetricEndsWithRequest(t *testing.T) {
	// A metric source that does not answer holds a request until the deadline
	// the application has set. The request is then rejected, not let through.
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		ctx, cancel := context.WithTimeout(c.Context(), 10*time.Millisecond)
		defer cancel()
		c.SetContext(ctx)
		c.Locals("tenant", "a")
		return c.Next()
	})
	var tenant any
	app.Use(New(Config{Criteria: CriteriaFunc(func(ctx context.Context) (float64, error) {
		tenant = ctx.Value("tenant")
		<-ctx.Done()
		return 0, ctx.Err()
	})}))
	app.Get("/", ReturnOK)

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/", nil))
	require.NoError(t, err)
	assert.Equal(t, fiber.StatusServiceUnavailable, resp.StatusCode)
	assert.Equal(t, "a", tenant)
}

func Test_Loadshed_ShutdownThatGaveUp(t *testing.T) {
	// A shutdown cancels the RequestCtx that Metric gets. One that gave up
	// waiting leaves it canceled, which must not let every later request through.
	app := fiber.New()
	entered, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	app.Get("/slow", func(c fiber.Ctx) error {
		close(entered)
		<-c.RequestCtx().Done()
		close(canceled)
		<-release
		return nil
	})
	var isRequestCtx bool
	app.Use(New(Config{Criteria: CriteriaFunc(func(ctx context.Context) (float64, error) {
		_, isRequestCtx = ctx.(interface{ Path() []byte })
		return 100, ctx.Err()
	})}))
	app.Get("/", ReturnOK)
	status := func() int {
		resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/", nil))
		require.NoError(t, err)
		return resp.StatusCode
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true}) }()
	go func() { _, _ = http.Get("http://" + ln.Addr().String() + "/slow") }()
	<-entered
	assert.Equal(t, fiber.StatusServiceUnavailable, status(), "before the shutdown")
	assert.True(t, isRequestCtx)

	ctx, giveUp := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() { stopped <- app.ShutdownWithContext(ctx) }()
	<-canceled
	assert.Equal(t, fiber.StatusOK, status(), "during the shutdown")
	assert.True(t, isRequestCtx)

	giveUp()
	require.ErrorIs(t, <-stopped, context.Canceled)
	assert.Equal(t, fiber.StatusServiceUnavailable, status(), "after the shutdown")
	close(release)
}

func Test_Loadshed_TypedNilCriteria(t *testing.T) {
	// A typed-nil *CPULoadCriteria assigned to the Criteria interface should
	// be treated as unset, and configWithDefaults should clone the default.
	var nilCriteria *CPULoadCriteria
	cfg := configWithDefaults(Config{Criteria: nilCriteria})

	criteria, ok := cfg.Criteria.(*CPULoadCriteria)
	require.True(t, ok)
	assert.NotNil(t, criteria, "typed-nil should be replaced with a cloned default")
	assert.NotSame(t, ConfigDefault.Criteria, criteria)

	def := ConfigDefault.Criteria.(*CPULoadCriteria)
	assert.Equal(t, def.LowerThreshold, criteria.LowerThreshold)
	assert.Equal(t, def.UpperThreshold, criteria.UpperThreshold)
	assert.Equal(t, def.Interval, criteria.Interval)
}

func Test_CPULoadCriteria_StopBeforeStart(t *testing.T) {
	// Stop() called before the sampler has been started should not panic
	// and should prevent the sampler from ever launching.
	criteria := &CPULoadCriteria{
		LowerThreshold: 0.90,
		UpperThreshold: 0.95,
		Interval:       time.Second,
		Getter:         &MockCPUPercentGetter{MockedPercentage: []float64{50.0}},
	}

	// Should not panic.
	criteria.Stop()

	// Metric should still work (returns 0, nil) without starting a sampler.
	metric, err := criteria.Metric(context.Background())
	assert.NoError(t, err)
	assert.Equal(t, float64(0), metric)
}

func Test_CPULoadCriteria_PanickingGetter(t *testing.T) {
	// A getter that panics should not crash the process; the sampler
	// should recover and fail open (cached → 0).
	criteria := &CPULoadCriteria{
		LowerThreshold: 0.90,
		UpperThreshold: 0.95,
		Interval:       100 * time.Millisecond,
		Getter:         &PanickingGetter{},
	}
	t.Cleanup(criteria.Stop)

	// Start the sampler, then use NaN sentinel to detect when it has run.
	criteria.once.Do(criteria.startSampler)
	waitForSample(t, criteria)

	// The sampler should still be alive and returning 0 (fail-open).
	metric, err := criteria.Metric(context.Background())
	assert.NoError(t, err)
	assert.Equal(t, float64(0), metric)
}

func Test_CPULoadCriteria_ErrorGetter(t *testing.T) {
	// A getter that returns errors should fail open (cached → 0).
	criteria := &CPULoadCriteria{
		LowerThreshold: 0.90,
		UpperThreshold: 0.95,
		Interval:       100 * time.Millisecond,
		Getter:         &ErrorGetter{},
	}
	t.Cleanup(criteria.Stop)

	criteria.once.Do(criteria.startSampler)
	waitForSample(t, criteria)

	metric, err := criteria.Metric(context.Background())
	assert.NoError(t, err)
	assert.Equal(t, float64(0), metric)
}

func Test_CPULoadCriteria_EmptyGetter(t *testing.T) {
	// A getter that returns an empty slice should fail open (cached → 0).
	criteria := &CPULoadCriteria{
		LowerThreshold: 0.90,
		UpperThreshold: 0.95,
		Interval:       100 * time.Millisecond,
		Getter:         &EmptyGetter{},
	}
	t.Cleanup(criteria.Stop)

	criteria.once.Do(criteria.startSampler)
	waitForSample(t, criteria)

	metric, err := criteria.Metric(context.Background())
	assert.NoError(t, err)
	assert.Equal(t, float64(0), metric)
}

func Test_CPULoadCriteria_DifferentFailures(t *testing.T) {
	// A getter may fail differently each time. Every failure should fail
	// open (cached → 0), and none should panic in the sampler goroutine.
	criteria := &CPULoadCriteria{}
	for _, getter := range []CPUPercentGetter{&ErrorGetter{}, &EmptyGetter{}, &PanickingGetter{}} {
		criteria.Getter = getter
		criteria.cached.Store(math.Float64bits(100))

		require.NotPanics(t, func() { criteria.sample(context.Background(), time.Second) })
		assert.Equal(t, float64(0), math.Float64frombits(criteria.cached.Load()))
	}
}

func Test_CPULoadCriteria_FollowsLoad(t *testing.T) {
	// The metric is the average over the last Interval and at most one call of
	// the getter old. It does not stay at that of an Interval that is over.
	for _, tc := range []struct{ interval, call time.Duration }{
		{interval: 10 * time.Second, call: time.Second},
		{interval: time.Second, call: 100 * time.Millisecond},
		{interval: 10 * time.Second, call: 3 * time.Second}, // takes longer than it should
	} {
		t.Run(tc.interval.String()+" in calls of "+tc.call.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				// usage is that of a CPU that is busy for two intervals.
				usage := func(from, to time.Duration) float64 {
					busy := min(to, 4*tc.interval) - max(from, 2*tc.interval)
					return 100 * float64(max(busy, 0)) / float64(to-from)
				}
				criteria := &CPULoadCriteria{Interval: tc.interval, Getter: GetterFunc(func(interval time.Duration) float64 {
					from := time.Since(start)
					time.Sleep(max(interval, tc.call))
					return usage(from, time.Since(start))
				})}

				lag := 100 * float64(tc.call) / float64(tc.interval)
				for now := time.Duration(0); now < 6*tc.interval; now = time.Since(start) {
					metric, err := criteria.Metric(context.Background())
					require.NoError(t, err)
					assert.InDelta(t, usage(now-tc.interval, now), metric, lag+1, "after %s", now)
					time.Sleep(tc.interval / 7)
				}
				criteria.Stop()
				time.Sleep(tc.call) // the last call of the getter has to return
			})
		})
	}
}

func Test_CPULoadCriteria_FailedSamples(t *testing.T) {
	// A failed sample lets requests through until the next good one, and is
	// not averaged in. After an Interval without a good one, sampling starts anew.
	synctest.Test(t, func(t *testing.T) {
		const interval, step = 10 * time.Second, time.Second
		asked, percent := make(chan time.Duration), make(chan float64)
		criteria := &CPULoadCriteria{Interval: interval, Getter: GetterFunc(func(interval time.Duration) float64 {
			asked <- interval
			return <-percent
		})}
		criteria.once.Do(criteria.startSampler)
		defer criteria.Stop()

		for i, call := range []struct {
			asked, takes    time.Duration
			percent, metric float64
		}{
			{asked: interval, percent: 80, metric: 80},
			{asked: step, percent: math.NaN(), metric: 0},
			{asked: step, percent: 80, metric: 80},
			{asked: step, takes: interval, percent: math.Inf(1), metric: 0},
			{asked: interval, percent: 20, metric: 20},
		} {
			assert.Equal(t, call.asked, <-asked, "call %d", i)
			time.Sleep(call.takes)
			percent <- call.percent
			synctest.Wait()
			metric, err := criteria.Metric(context.Background())
			require.NoError(t, err)
			assert.Equal(t, call.metric, metric, "call %d", i)
		}
	})
}

func Test_CPULoadCriteria_MetricCancelledContext(t *testing.T) {
	// The CPU usage does not depend on the request, so one whose context has
	// ended is judged like any other.
	criteria := &CPULoadCriteria{
		LowerThreshold: 0.90,
		UpperThreshold: 0.95,
		Interval:       time.Second,
		Getter:         &MockCPUPercentGetter{MockedPercentage: []float64{50.0}},
	}
	t.Cleanup(criteria.Stop)
	waitForSample(t, criteria)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	metric, err := criteria.Metric(ctx)
	assert.NoError(t, err)
	assert.Equal(t, float64(50), metric)
}

func Test_DefaultCPUPercentGetter_IOWaitIsNotBusy(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("iowait is only reported on Linux")
	}

	dir := t.TempDir()
	t.Setenv("HOST_PROC", dir)
	// Fields: user nice system idle iowait irq softirq steal guest guest_nice
	measure := func(stat string) float64 {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o600))
		// A zero interval measures against the previous call.
		got, err := (&DefaultCPUPercentGetter{}).PercentWithContext(context.Background(), 0, false)
		require.NoError(t, err)
		require.Len(t, got, 1)
		return got[0]
	}

	measure("cpu  100 0 100 1000 100 0 0 0 0 0\n")
	assert.InDelta(t, 10, measure("cpu  105 0 105 1000 190 0 0 0 0 0\n"), 0.001)
}
