package circuitbreaker_test

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gofiber/contrib/v3/circuitbreaker"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
	"github.com/gofiber/fiber/v3/middleware/cache"
	recoverer "github.com/gofiber/fiber/v3/middleware/recover"
	"github.com/gofiber/fiber/v3/middleware/timeout"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// fakeClock is the only source of time the circuit breaker reads when it is
// handed to Config.Clock, so advancing it drives recovery directly instead of
// standing in for a timer the test cannot reach.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// AdvanceToParity advances at least one second, stopping on a second whose
// Unix value has the requested parity. TestGetStateStatsIsNotTorn uses it to
// encode which transition a timestamp belongs to.
func (c *fakeClock) AdvanceToParity(parity int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for {
		c.t = c.t.Add(time.Second)
		if c.t.Unix()%2 == parity {
			return
		}
	}
}

// noTimeout lets a handler block for as long as a test needs it to, which the
// background requests rely on. Everything a test waits for itself is bounded by
// waitBound instead, so a breaker that wrongly admits or never answers a
// request fails the test with a diagnostic rather than hanging the suite.
var noTimeout = fiber.TestConfig{Timeout: 0, FailOnTimeout: false}

const waitBound = 10 * time.Second

// newApp mounts cb in front of an "/ok" route that succeeds and a "/fail"
// route that answers 500, which the default IsFailure counts as a failure.
func newApp(cb *circuitbreaker.CircuitBreaker) *fiber.App {
	app := fiber.New()
	app.Use(circuitbreaker.Middleware(cb))
	app.Get("/ok", func(c fiber.Ctx) error {
		return c.SendString("OK")
	})
	app.Get("/fail", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusInternalServerError)
	})
	return app
}

func get(t *testing.T, app *fiber.App, target string) *http.Response {
	t.Helper()
	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, target, nil),
		fiber.TestConfig{Timeout: waitBound, FailOnTimeout: true})
	require.NoError(t, err)
	return resp
}

// bgRequest is a request running on its own goroutine. Assertions stay on the
// test goroutine: require's FailNow is only defined there.
type bgRequest struct {
	done chan struct{}
	resp *http.Response
	err  error
}

func inBackground(app *fiber.App, target string) *bgRequest {
	r := &bgRequest{done: make(chan struct{})}
	go func() {
		defer close(r.done)
		r.resp, r.err = app.Test(httptest.NewRequest(fiber.MethodGet, target, nil), noTimeout)
	}()
	return r
}

func (r *bgRequest) wait(t *testing.T) *http.Response {
	t.Helper()
	select {
	case <-r.done:
	case <-time.After(waitBound):
		t.Fatal("a background request never completed")
	}
	require.NoError(t, r.err)
	return r.resp
}

// awaitEntry waits for a handler to report that it was admitted. Bounding the
// wait keeps a refused probe a test failure rather than a hang.
func awaitEntry(t *testing.T, entered <-chan struct{}, msg string) {
	t.Helper()
	select {
	case <-entered:
	case <-time.After(waitBound):
		t.Fatal(msg)
	}
}

// releaser closes a handler's release channel exactly once, on the test's way
// out if an assertion did not get there first.
func releaser(t *testing.T, release chan struct{}) func() {
	t.Helper()
	done := sync.OnceFunc(func() { close(release) })
	t.Cleanup(done)
	return done
}

// trip drives the circuit open through the middleware.
func trip(t *testing.T, app *fiber.App, failures int) {
	t.Helper()
	for i := 0; i < failures; i++ {
		get(t, app, "/fail")
	}
}

func TestOpensAfterFailureThreshold(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	cb := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold: 3,
		Timeout:          time.Minute,
		Clock:            clock.Now,
	})
	app := newApp(cb)

	trip(t, app, 2)
	require.Equal(t, circuitbreaker.StateClosed, cb.GetState(), "two failures of three must not open the circuit")

	trip(t, app, 1)
	require.Equal(t, circuitbreaker.StateOpen, cb.GetState())
	require.True(t, cb.IsOpen())
}

func TestOpenRejectsWithOnOpen(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	var openCalls int
	cb := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold: 1,
		Timeout:          time.Minute,
		Clock:            clock.Now,
		OnOpen: func(c fiber.Ctx) error {
			openCalls++
			return c.SendStatus(fiber.StatusServiceUnavailable)
		},
	})
	app := newApp(cb)

	trip(t, app, 1)
	require.Zero(t, openCalls, "OnOpen answers a refused request; it does not fire when the circuit opens")

	resp := get(t, app, "/ok")
	require.Equal(t, fiber.StatusServiceUnavailable, resp.StatusCode)
	require.Equal(t, 1, openCalls)
}

func TestRefusalsStayOutOfSharedCaches(t *testing.T) {
	t.Parallel()

	cb := circuitbreaker.New(circuitbreaker.Config{OnOpen: func(c fiber.Ctx) error {
		return c.SendString("fallback")
	}})
	app := fiber.New()
	app.Use(cache.New(), circuitbreaker.Middleware(cb))
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("OK") })

	cb.ForceOpen()
	get(t, app, "/")
	cb.ForceClose()
	body, err := io.ReadAll(get(t, app, "/").Body)
	require.NoError(t, err)
	require.Equal(t, "OK", string(body), "the fallback outlived the open circuit")
}

func TestRecoversToHalfOpenOnTheClock(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	cb := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold: 1,
		Timeout:          30 * time.Second,
		Clock:            clock.Now,
	})
	app := newApp(cb)

	trip(t, app, 1)
	require.Equal(t, circuitbreaker.StateOpen, cb.GetState())

	clock.Advance(29 * time.Second)
	require.Equal(t, circuitbreaker.StateOpen, cb.GetState(), "the circuit must stay open until the timeout elapses")

	clock.Advance(time.Second)
	require.Equal(t, circuitbreaker.StateHalfOpen, cb.GetState(), "the boundary instant counts as elapsed")
}

func TestHalfOpenProbeClosesTheCircuit(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	var closeCalls int
	cb := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold: 1,
		SuccessThreshold: 2,
		Timeout:          time.Minute,
		Clock:            clock.Now,
		OnClose: func(c fiber.Ctx) error {
			closeCalls++
			return nil
		},
	})
	app := newApp(cb)

	trip(t, app, 1)
	clock.Advance(time.Minute)

	resp := get(t, app, "/ok")
	require.Equal(t, fiber.StatusOK, resp.StatusCode, "a half-open probe reaches the handler")
	require.Equal(t, circuitbreaker.StateHalfOpen, cb.GetState(), "one success of two keeps the trial open")
	require.Zero(t, closeCalls)

	resp = get(t, app, "/ok")
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Equal(t, circuitbreaker.StateClosed, cb.GetState())
	require.Equal(t, 1, closeCalls, "OnClose runs for the probe that closed the circuit")

	// OnClose runs after the handler has answered, so a callback that writes
	// nothing must leave that answer untouched.
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, "OK", string(body), "the closing probe keeps the protected handler's response")
}

func TestHalfOpenFailureReopens(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	cb := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold: 5,
		Timeout:          time.Minute,
		Clock:            clock.Now,
	})
	app := newApp(cb)

	trip(t, app, 5)
	clock.Advance(time.Minute)
	require.Equal(t, circuitbreaker.StateHalfOpen, cb.GetState())

	get(t, app, "/fail")
	require.Equal(t, circuitbreaker.StateOpen, cb.GetState(), "one failed probe ends the trial regardless of the threshold")

	clock.Advance(time.Minute)
	require.Equal(t, circuitbreaker.StateHalfOpen, cb.GetState(), "reopening starts a fresh recovery deadline")
}

func TestHalfOpenAdmitsAtMostMaxConcurrent(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	var halfOpenCalls int64
	cb := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold:      1,
		SuccessThreshold:      99, // never close, so the window stays open
		HalfOpenMaxConcurrent: 2,
		Timeout:               time.Minute,
		Clock:                 clock.Now,
		OnHalfOpen: func(c fiber.Ctx) error {
			atomic.AddInt64(&halfOpenCalls, 1)
			return c.SendStatus(fiber.StatusTooManyRequests)
		},
	})

	entered := make(chan struct{}, 8)
	release := make(chan struct{})
	app := fiber.New()
	app.Use(circuitbreaker.Middleware(cb))
	app.Get("/block", func(c fiber.Ctx) error {
		entered <- struct{}{}
		<-release
		return c.SendString("OK")
	})
	app.Get("/fail", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusInternalServerError)
	})

	trip(t, app, 1)
	clock.Advance(time.Minute)

	releaseAll := releaser(t, release)

	// Fill both slots and keep them held.
	held := []*bgRequest{inBackground(app, "/block"), inBackground(app, "/block")}
	awaitEntry(t, entered, "the first probe of two was not admitted")
	awaitEntry(t, entered, "the second probe of two was not admitted")

	resp := get(t, app, "/block")
	require.Equal(t, fiber.StatusTooManyRequests, resp.StatusCode, "a third concurrent probe is refused")
	require.Equal(t, int64(1), atomic.LoadInt64(&halfOpenCalls))

	releaseAll()
	for _, r := range held {
		r.wait(t)
	}
}

func TestStalledProbeDoesNotPinHalfOpen(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	cb := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold:      1,
		SuccessThreshold:      1,
		HalfOpenMaxConcurrent: 1,
		Timeout:               time.Minute,
		Clock:                 clock.Now,
	})

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	unblock := releaser(t, release)

	app := newApp(cb)
	app.Get("/stalled", func(c fiber.Ctx) error {
		entered <- struct{}{}
		<-release
		return c.SendStatus(fiber.StatusInternalServerError)
	})

	trip(t, app, 1)
	clock.Advance(time.Minute)

	stalled := inBackground(app, "/stalled")
	awaitEntry(t, entered, "the first probe was not admitted")

	clock.Advance(time.Minute - time.Nanosecond)
	require.Equal(t, fiber.StatusTooManyRequests, get(t, app, "/ok").StatusCode, "the slot is held for Timeout")

	clock.Advance(time.Nanosecond)
	require.Equal(t, fiber.StatusOK, get(t, app, "/ok").StatusCode, "after Timeout the slot is lent to the next probe")
	require.Equal(t, circuitbreaker.StateClosed, cb.GetState(), "whose success closes the circuit")

	unblock()
	stalled.wait(t)
	require.Equal(t, circuitbreaker.StateClosed, cb.GetState(), "the stalled probe's own outcome is stale by now")
}

// Discarding an overdue outcome would keep a circuit whose handler is always
// slower than Timeout from ever closing.
func TestOverdueProbeLosesItsSlotButStillCounts(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	cb := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold:      1,
		SuccessThreshold:      2,
		HalfOpenMaxConcurrent: 1,
		Timeout:               time.Minute,
		Clock:                 clock.Now,
	})

	overdueIn := make(chan struct{}, 1)
	overdueOut := make(chan struct{})
	successorIn := make(chan struct{}, 1)
	successorOut := make(chan struct{})
	releaseOverdue := releaser(t, overdueOut)
	releaseSuccessor := releaser(t, successorOut)

	app := newApp(cb)
	app.Get("/overdue", func(c fiber.Ctx) error {
		overdueIn <- struct{}{}
		<-overdueOut
		return c.SendString("OK")
	})
	app.Get("/successor", func(c fiber.Ctx) error {
		successorIn <- struct{}{}
		<-successorOut
		return c.SendString("OK")
	})

	trip(t, app, 1)
	clock.Advance(time.Minute)

	overdue := inBackground(app, "/overdue")
	awaitEntry(t, overdueIn, "the first probe was not admitted")

	clock.Advance(time.Minute)
	successor := inBackground(app, "/successor")
	awaitEntry(t, successorIn, "the overdue probe's slot was not lent on")

	releaseOverdue()
	overdue.wait(t)
	require.Equal(t, fiber.StatusTooManyRequests, get(t, app, "/ok").StatusCode,
		"the overdue probe returned a slot it no longer held, admitting more probes than HalfOpenMaxConcurrent")
	require.Equal(t, circuitbreaker.StateHalfOpen, cb.GetState(), "one success of two keeps the trial open")

	releaseSuccessor()
	successor.wait(t)
	require.Equal(t, circuitbreaker.StateClosed, cb.GetState(), "the overdue probe's success counts towards SuccessThreshold")
}

func TestHalfOpenSlotsExpireIndependently(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	cb := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold:      1,
		SuccessThreshold:      99, // never close, so the window stays open
		HalfOpenMaxConcurrent: 2,
		Timeout:               time.Minute,
		Clock:                 clock.Now,
	})

	entered := make(chan struct{}, 4)
	firstOut := make(chan struct{})
	holdOut := make(chan struct{})
	releaseFirst := releaser(t, firstOut)
	releaseHeld := releaser(t, holdOut)

	app := newApp(cb)
	app.Get("/first", func(c fiber.Ctx) error {
		entered <- struct{}{}
		<-firstOut
		return c.SendString("OK")
	})
	app.Get("/hold", func(c fiber.Ctx) error {
		entered <- struct{}{}
		<-holdOut
		return c.SendString("OK")
	})

	trip(t, app, 1)
	clock.Advance(time.Minute)

	first := inBackground(app, "/first")
	awaitEntry(t, entered, "the first probe was not admitted")

	clock.Advance(59 * time.Second)
	second := inBackground(app, "/hold")
	awaitEntry(t, entered, "the second probe was not admitted")

	clock.Advance(time.Second)
	third := inBackground(app, "/hold")
	awaitEntry(t, entered, "the first probe's slot did not expire Timeout after its own admission")
	require.Equal(t, fiber.StatusTooManyRequests, get(t, app, "/ok").StatusCode, "the second probe's slot has not expired")

	releaseFirst()
	first.wait(t)
	require.Equal(t, fiber.StatusTooManyRequests, get(t, app, "/ok").StatusCode,
		"the expired probe freed a slot it no longer held")

	releaseHeld()
	second.wait(t)
	third.wait(t)
}

// TestHalfOpenSlotsAreNotLeakedAcrossWindows pins the guarantee that a probe
// which outlives its half-open window cannot free a slot in a later one.
//
// The stale release has to land while the new window is already at capacity,
// which is the only moment the two behaviours differ: a release that ignores
// which window its slot came from decrements the new window's count and lets
// an extra probe in.
func TestHalfOpenSlotsAreNotLeakedAcrossWindows(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	cb := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold:      1,
		SuccessThreshold:      99, // never close, so a window ends only by failing
		HalfOpenMaxConcurrent: 2,
		Timeout:               time.Minute,
		Clock:                 clock.Now,
	})

	strandedIn := make(chan struct{}, 1)
	strandedOut := make(chan struct{})
	filledIn := make(chan struct{}, 4)
	filledOut := make(chan struct{})

	app := fiber.New()
	app.Use(circuitbreaker.Middleware(cb))
	app.Get("/stranded", func(c fiber.Ctx) error {
		strandedIn <- struct{}{}
		<-strandedOut
		return c.SendString("OK")
	})
	app.Get("/hold", func(c fiber.Ctx) error {
		filledIn <- struct{}{}
		<-filledOut
		return c.SendString("OK")
	})
	app.Get("/probe", func(c fiber.Ctx) error {
		return c.SendString("OK")
	})
	app.Get("/fail", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusInternalServerError)
	})

	releaseStranded := releaser(t, strandedOut)
	releaseFilled := releaser(t, filledOut)

	trip(t, app, 1)
	clock.Advance(time.Minute)
	require.Equal(t, circuitbreaker.StateHalfOpen, cb.GetState())

	// A probe takes a slot in this window and stays in flight.
	stranded := inBackground(app, "/stranded")
	awaitEntry(t, strandedIn, "the stranded probe was not admitted")

	// End the window underneath it: the second slot is free, so this failing
	// probe is admitted and reopens the circuit.
	get(t, app, "/fail")
	require.Equal(t, circuitbreaker.StateOpen, cb.GetState())

	// A new window, filled to capacity by two fresh probes.
	clock.Advance(time.Minute)
	require.Equal(t, circuitbreaker.StateHalfOpen, cb.GetState())
	filled := []*bgRequest{inBackground(app, "/hold"), inBackground(app, "/hold")}
	awaitEntry(t, filledIn, "the new half-open window admitted fewer probes than HalfOpenMaxConcurrent")
	awaitEntry(t, filledIn, "the new half-open window admitted fewer probes than HalfOpenMaxConcurrent")

	// Now let the stranded probe finish. Its slot belonged to the window that
	// has already ended, so returning it must not free one of these two.
	releaseStranded()
	stranded.wait(t)

	resp := get(t, app, "/probe")
	require.Equal(t, fiber.StatusTooManyRequests, resp.StatusCode,
		"a slot from the previous half-open window was returned into this one, admitting more probes than HalfOpenMaxConcurrent")

	releaseFilled()
	for _, r := range filled {
		r.wait(t)
	}
}

func TestForceOpenIsSticky(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	cb := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold: 5,
		Timeout:          time.Minute,
		Clock:            clock.Now,
	})
	app := newApp(cb)

	cb.ForceOpen()
	require.Equal(t, circuitbreaker.StateOpen, cb.GetState())

	clock.Advance(10 * time.Minute)
	require.Equal(t, circuitbreaker.StateOpen, cb.GetState(), "a forced-open circuit does not recover on the timeout")

	resp := get(t, app, "/ok")
	require.Equal(t, fiber.StatusServiceUnavailable, resp.StatusCode)

	cb.Reset()
	require.Equal(t, circuitbreaker.StateClosed, cb.GetState(), "only an explicit close ends a forced open")
}

func TestForceOpenOverridesAnOpenCircuitsRecovery(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	cb := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold: 1,
		Timeout:          time.Minute,
		Clock:            clock.Now,
	})
	app := newApp(cb)

	trip(t, app, 1)
	cb.ForceOpen() // already open, but now pinned

	clock.Advance(10 * time.Minute)
	require.Equal(t, circuitbreaker.StateOpen, cb.GetState())
}

func TestForceCloseAndReset(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		close func(*circuitbreaker.CircuitBreaker)
	}{
		{"ForceClose", func(cb *circuitbreaker.CircuitBreaker) { cb.ForceClose() }},
		{"Reset", func(cb *circuitbreaker.CircuitBreaker) { cb.Reset() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			clock := newFakeClock()
			cb := circuitbreaker.New(circuitbreaker.Config{
				FailureThreshold: 2,
				Interval:         10 * time.Second,
				Timeout:          time.Minute,
				Clock:            clock.Now,
			})
			app := newApp(cb)

			trip(t, app, 2)
			require.Equal(t, circuitbreaker.StateOpen, cb.GetState())

			clock.Advance(5 * time.Second)
			tc.close(cb)

			require.Equal(t, circuitbreaker.StateClosed, cb.GetState())

			stats := cb.GetStateStats()
			require.Equal(t, int64(0), stats["failures"])
			require.Equal(t, int64(0), stats["successes"])
			require.Equal(t, clock.Now(), stats["lastStateChange"])
			require.Equal(t, clock.Now().Add(10*time.Second), stats["expiry"], "closing starts a new failure-count window")

			resp := get(t, app, "/ok")
			require.Equal(t, fiber.StatusOK, resp.StatusCode, "a closed circuit passes requests through")
		})
	}
}

func TestSetTimeoutAppliesToAnOpenCircuit(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	cb := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold: 1,
		Timeout:          time.Hour,
		Clock:            clock.Now,
	})
	app := newApp(cb)

	trip(t, app, 1)
	clock.Advance(time.Minute)
	require.Equal(t, circuitbreaker.StateOpen, cb.GetState())

	// The deadline is derived from the timeout, so shortening it recovers a
	// circuit that is already open.
	cb.SetTimeout(30 * time.Second)
	require.Equal(t, circuitbreaker.StateHalfOpen, cb.GetState())
}

func TestIntervalDropsFailuresBetweenWindows(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	cb := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold: 3,
		Interval:         10 * time.Second,
		Timeout:          time.Minute,
		Clock:            clock.Now,
	})
	app := newApp(cb)

	require.Equal(t, clock.Now().Add(10*time.Second), cb.GetStateStats()["expiry"],
		"New derives the first window from the configured clock")

	trip(t, app, 2)
	require.Equal(t, int64(2), cb.Metrics()["failures"])

	// The boundary instant counts as elapsed, so the next failure starts over.
	clock.Advance(10 * time.Second)
	trip(t, app, 1)
	require.Equal(t, int64(1), cb.Metrics()["failures"], "the window elapsed, so the earlier failures are forgotten")
	require.Equal(t, circuitbreaker.StateClosed, cb.GetState())

	trip(t, app, 2)
	require.Equal(t, circuitbreaker.StateOpen, cb.GetState(), "three failures inside one window still open the circuit")
}

func TestSuccessStartsTheFailureCountOver(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		interval time.Duration
		want     circuitbreaker.State
	}{
		{"without Interval only failures in a row count", 0, circuitbreaker.StateClosed},
		{"with Interval every failure of the window counts", time.Hour, circuitbreaker.StateOpen},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cb := circuitbreaker.New(circuitbreaker.Config{
				FailureThreshold: 3,
				Interval:         tc.interval,
				Timeout:          time.Hour,
			})
			app := newApp(cb)

			trip(t, app, 2)
			get(t, app, "/ok")
			trip(t, app, 1)
			require.Equal(t, tc.want, cb.GetState())
		})
	}
}

func TestFailuresInARowOpenTheCircuitAfterASuccess(t *testing.T) {
	t.Parallel()

	cb := circuitbreaker.New(circuitbreaker.Config{FailureThreshold: 3, Timeout: time.Hour})
	app := newApp(cb)

	trip(t, app, 2)
	get(t, app, "/ok")
	get(t, app, "/missing")
	trip(t, app, 2)
	// A route miss is neutral, so it does not vouch for the dependency either.
	get(t, app, "/missing")
	require.Equal(t, circuitbreaker.StateClosed, cb.GetState())

	trip(t, app, 1)
	require.Equal(t, circuitbreaker.StateOpen, cb.GetState())
}

func TestStaleSuccessKeepsTheFailureCount(t *testing.T) {
	t.Parallel()

	cb := circuitbreaker.New(circuitbreaker.Config{FailureThreshold: 3, Timeout: time.Hour})
	app := newApp(cb)
	entered, release := make(chan struct{}), make(chan struct{})
	free := releaser(t, release)
	app.Get("/slow", func(c fiber.Ctx) error {
		close(entered)
		<-release
		return c.SendString("OK")
	})

	slow := inBackground(app, "/slow")
	awaitEntry(t, entered, "the slow request was never admitted")
	cb.Reset()
	trip(t, app, 2)
	free()
	slow.wait(t)

	require.Equal(t, int64(2), cb.Metrics()["failures"])
}

func TestIntervalWindowIsNotDroppedEarly(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	cb := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold: 3,
		Interval:         10 * time.Second,
		Timeout:          time.Minute,
		Clock:            clock.Now,
	})
	app := newApp(cb)

	trip(t, app, 2)
	clock.Advance(9 * time.Second)
	trip(t, app, 1)

	require.Equal(t, circuitbreaker.StateOpen, cb.GetState(), "failures inside the window accumulate")
}

func TestCustomFailureDetection(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	// Count 404 as a failure and ignore 500, the opposite of the default.
	cb := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold: 2,
		Timeout:          time.Minute,
		Clock:            clock.Now,
		IsFailure: func(c fiber.Ctx, err error) bool {
			return c.Response().StatusCode() == fiber.StatusNotFound
		},
	})

	app := fiber.New()
	app.Use(circuitbreaker.Middleware(cb))
	app.Get("/missing", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusNotFound)
	})
	app.Get("/fail", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusInternalServerError)
	})

	trip(t, app, 5)
	require.Equal(t, circuitbreaker.StateClosed, cb.GetState(), "500 is not a failure under this detector")

	for i := 0; i < 2; i++ {
		get(t, app, "/missing")
	}
	require.Equal(t, circuitbreaker.StateOpen, cb.GetState(), "404 is a failure under this detector")
}

func TestClientErrorsAreNotFailures(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	cb := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold: 2,
		Timeout:          time.Minute,
		Clock:            clock.Now,
	})
	app := newApp(cb)
	app.Get("/bad-request", func(c fiber.Ctx) error {
		return fiber.ErrBadRequest
	})
	app.Get("/wrapped", func(c fiber.Ctx) error {
		return fmt.Errorf("lookup: %w", fiber.ErrNotFound)
	})
	app.Get("/unavailable", func(c fiber.Ctx) error {
		return fiber.ErrServiceUnavailable
	})
	app.Get("/error", func(c fiber.Ctx) error {
		return errors.New("dependency down")
	})

	for i := 0; i < 5; i++ {
		require.Equal(t, fiber.StatusNotFound, get(t, app, "/no-such-route").StatusCode)
		require.Equal(t, fiber.StatusBadRequest, get(t, app, "/bad-request").StatusCode)
		require.Equal(t, fiber.StatusNotFound, get(t, app, "/wrapped").StatusCode)

		resp, err := app.Test(httptest.NewRequest(fiber.MethodPost, "/ok", nil))
		require.NoError(t, err)
		require.Equal(t, fiber.StatusMethodNotAllowed, resp.StatusCode)
	}
	require.Equal(t, circuitbreaker.StateClosed, cb.GetState(), "4xx errors are not failures of the service")

	get(t, app, "/unavailable")
	get(t, app, "/error")
	require.Equal(t, circuitbreaker.StateOpen, cb.GetState(), "a 5xx error and a plain error still are")

	clock.Advance(time.Minute)
	require.Equal(t, fiber.StatusNotFound, get(t, app, "/no-such-route").StatusCode)
	require.Equal(t, circuitbreaker.StateHalfOpen, cb.GetState(), "a route miss neither fails nor passes the probe")
}

func TestClientErrorsDoNotCloseHalfOpen(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	cb := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold:      1,
		SuccessThreshold:      1,
		HalfOpenMaxConcurrent: 1,
		Timeout:               time.Minute,
		Clock:                 clock.Now,
	})
	app := newApp(cb)
	app.Get("/bad-request", func(c fiber.Ctx) error {
		return fiber.ErrBadRequest
	})
	app.Get("/not-found", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusNotFound)
	})
	app.Get("/not-implemented", func(c fiber.Ctx) error {
		return fiber.ErrNotImplemented
	})

	trip(t, app, 1)
	clock.Advance(time.Minute)

	// Each 4xx probe gives its slot back, so the next one is admitted rather than refused with 429
	for i := 0; i < 5; i++ {
		require.Equal(t, fiber.StatusNotFound, get(t, app, "/no-such-route").StatusCode)
		require.Equal(t, fiber.StatusBadRequest, get(t, app, "/bad-request").StatusCode)
		require.Equal(t, fiber.StatusNotFound, get(t, app, "/not-found").StatusCode)
		require.Equal(t, fiber.StatusNotImplemented, get(t, app, "/not-implemented").StatusCode)
	}
	require.Equal(t, circuitbreaker.StateHalfOpen, cb.GetState(), "4xx probes say nothing about recovery")

	get(t, app, "/fail")
	require.Equal(t, circuitbreaker.StateOpen, cb.GetState(), "a failing backend still reopens the circuit")

	clock.Advance(time.Minute)
	require.Equal(t, fiber.StatusOK, get(t, app, "/ok").StatusCode)
	require.Equal(t, circuitbreaker.StateClosed, cb.GetState(), "a real success still closes it")
}

// Requests that all end with a 4xx must not keep everybody else out of a half-open circuit.
func TestNeutralProbesMakeRoomForOthers(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	cb := circuitbreaker.New(circuitbreaker.Config{FailureThreshold: 1, Timeout: time.Minute, Clock: clock.Now})
	app := newApp(cb)
	entered, release := make(chan struct{}), make(chan struct{})
	app.Get("/slow", func(fiber.Ctx) error {
		entered <- struct{}{}
		<-release
		return fiber.ErrNotFound
	})
	// probe has up to limit requests admitted at once, ends them with a 404 after d and returns how many they were.
	probe := func(limit int, d time.Duration) int {
		var admitted []*bgRequest
		for refused := false; !refused && len(admitted) < limit; {
			r := inBackground(app, "/slow")
			select {
			case <-entered:
				admitted = append(admitted, r)
			case <-r.done:
				refused = true
			case <-time.After(waitBound):
				t.Fatal("a request was neither admitted nor refused")
			}
		}
		clock.Advance(d)
		for range admitted {
			release <- struct{}{}
		}
		for _, r := range admitted {
			r.wait(t)
		}
		return len(admitted)
	}

	trip(t, app, 1)
	clock.Advance(time.Minute)
	require.Equal(t, 1, probe(9, time.Second))
	probe(1, time.Minute)
	require.Equal(t, 2, probe(9, time.Second), "one more at once, but none for a probe that left a slot free")
	require.Equal(t, 3, probe(9, time.Second), "another one after a Timeout of neutral probes")
	require.Equal(t, 3, probe(9, time.Second), "and none before the next Timeout is full")

	get(t, app, "/fail")
	clock.Advance(time.Minute)
	require.Equal(t, 1, probe(9, time.Second), "the next half-open state starts over")
}

// Nor must requests that outlast their slot, which would hand it on to the next one of the same client.
func TestOverdueNeutralProbeMakesRoomForOthers(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	cb := circuitbreaker.New(circuitbreaker.Config{FailureThreshold: 1, Timeout: time.Minute, Clock: clock.Now})
	app := newApp(cb)
	entered, firstOut, secondOut := make(chan struct{}), make(chan struct{}), make(chan struct{})
	for path, out := range map[string]chan struct{}{"/first": firstOut, "/second": secondOut} {
		app.Get(path, func(fiber.Ctx) error {
			entered <- struct{}{}
			<-out
			return fiber.ErrNotFound
		})
	}
	releaseFirst, releaseSecond := releaser(t, firstOut), releaser(t, secondOut)

	trip(t, app, 1)
	clock.Advance(time.Minute)
	first := inBackground(app, "/first")
	awaitEntry(t, entered, "the first probe was not admitted")
	clock.Advance(time.Minute)
	second := inBackground(app, "/second")
	awaitEntry(t, entered, "the overdue probe's slot was not lent on")

	releaseFirst()
	first.wait(t)
	require.Equal(t, fiber.StatusOK, get(t, app, "/ok").StatusCode)
	releaseSecond()
	second.wait(t)
}

func TestBindErrorsAreNeutral(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	cb := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold:      2,
		SuccessThreshold:      1,
		HalfOpenMaxConcurrent: 1,
		Timeout:               time.Minute,
		Clock:                 clock.Now,
	})
	app := newApp(cb)
	app.Post("/items", func(c fiber.Ctx) error {
		var item struct{ ID int }
		if err := c.Bind().Body(&item); err != nil {
			return err
		}
		return c.SendStatus(fiber.StatusCreated)
	})
	app.Post("/wrapped", func(c fiber.Ctx) error {
		var item struct{ ID int }
		if err := c.Bind().Body(&item); err != nil {
			return fmt.Errorf("decode item: %w", err)
		}
		return c.SendStatus(fiber.StatusCreated)
	})
	app.Post("/joined", func(c fiber.Ctx) error {
		var q, b struct {
			ID int `query:"id" json:"id"`
		}
		return errors.Join(c.Bind().Query(&q), c.Bind().Body(&b))
	})
	app.Get("/resp-header", func(c fiber.Ctx) error {
		c.Set("X-Count", "many")
		var h struct {
			Count int `respHeader:"X-Count"`
		}
		return c.Bind().RespHeader(&h)
	})
	postMalformed := func(target string) int {
		req := httptest.NewRequest(fiber.MethodPost, target, strings.NewReader("{not json"))
		req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
		resp, err := app.Test(req)
		require.NoError(t, err)
		return resp.StatusCode
	}

	for range 5 {
		require.Equal(t, fiber.StatusInternalServerError, postMalformed("/items"), "the default ErrorHandler answers a bind error with 500")
		require.Equal(t, fiber.StatusInternalServerError, postMalformed("/wrapped"))
		require.Equal(t, fiber.StatusInternalServerError, postMalformed("/joined?id=abc"))
	}
	require.Equal(t, circuitbreaker.StateClosed, cb.GetState(), "malformed bodies are not failures of the service")

	get(t, app, "/resp-header")
	get(t, app, "/resp-header")
	require.Equal(t, circuitbreaker.StateOpen, cb.GetState(), "a response header that fails to bind still is")

	clock.Advance(time.Minute)
	for range 5 {
		require.Equal(t, fiber.StatusInternalServerError, postMalformed("/items"), "a malformed probe gives its slot back without reopening")
	}
	require.Equal(t, circuitbreaker.StateHalfOpen, cb.GetState(), "malformed probes say nothing about recovery")

	require.Equal(t, fiber.StatusOK, get(t, app, "/ok").StatusCode)
	require.Equal(t, circuitbreaker.StateClosed, cb.GetState(), "a real success still closes it")
}

func TestBindErrorJoinedWithServerErrorFails(t *testing.T) {
	t.Parallel()

	var noErr error
	for _, serverErr := range []error{
		fiber.ErrServiceUnavailable,
		errors.New("insert audit row: timeout"),
		fmt.Errorf("audit: %w %w", noErr, noErr),
	} {
		cb := circuitbreaker.New(circuitbreaker.Config{FailureThreshold: 1, Timeout: time.Minute})
		app := newApp(cb)
		app.Post("/items", func(c fiber.Ctx) error {
			var item struct{ ID int }
			return errors.Join(c.Bind().Body(&item), serverErr)
		})
		req := httptest.NewRequest(fiber.MethodPost, "/items", strings.NewReader("{not json"))
		req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
		_, err := app.Test(req)
		require.NoError(t, err)
		require.Equal(t, circuitbreaker.StateOpen, cb.GetState(), "a server error next to a bind error still fails: %v", serverErr)
	}
}

func TestNilErrorsCountAsServerErrors(t *testing.T) {
	t.Parallel()

	var nilErr *fiber.Error
	var nilBindErr *fiber.BindError
	for _, handlerErr := range []error{nilErr, fmt.Errorf("lookup: %w", nilErr), nilBindErr, &fiber.BindError{Source: fiber.BindSourceBody, Err: nilErr}, (*url.Error)(nil)} {
		for _, tc := range []struct {
			isFailure func(fiber.Ctx, error) bool
			want      circuitbreaker.State
		}{
			{want: circuitbreaker.StateOpen},
			{isFailure: func(fiber.Ctx, error) bool { return false }, want: circuitbreaker.StateClosed},
		} {
			cb := circuitbreaker.New(circuitbreaker.Config{FailureThreshold: 1, Timeout: time.Minute, IsFailure: tc.isFailure})
			panics := make(chan any, 1)
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				defer func() {
					if r := recover(); r != nil {
						panics <- r
					}
				}()
				return c.Next()
			})
			app.Use(circuitbreaker.Middleware(cb))
			app.Get("/", func(fiber.Ctx) error {
				return handlerErr
			})

			get(t, app, "/")
			select {
			case r := <-panics:
				t.Fatalf("%#v: %v", handlerErr, r)
			default:
			}
			require.Equal(t, tc.want, cb.GetState(), "%#v", handlerErr)
		}
	}
}

func TestCustomIsFailureCountsANilFiberErrorInABindErrorAsSuccess(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	cb := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold: 1,
		Timeout:          time.Minute,
		Clock:            clock.Now,
		IsFailure:        func(fiber.Ctx, error) bool { return false },
	})
	cb.ReportFailure()
	clock.Advance(2 * time.Minute)
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("panic: %v", r)
			}
		}()
		return c.Next()
	})
	app.Use(circuitbreaker.Middleware(cb))
	app.Get("/", func(fiber.Ctx) error {
		return &fiber.BindError{Source: fiber.BindSourceBody, Err: (*fiber.Error)(nil)}
	})

	get(t, app, "/")
	require.Equal(t, circuitbreaker.StateClosed, cb.GetState())
}

func TestARequestThatComesBackIsJudgedOnce(t *testing.T) {
	t.Parallel()

	for name, prefix := range map[string]string{
		"routing restarted":      "/restart",
		"registered twice":       "/twice",
		"registered in two apps": "/adapted",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			clock := newFakeClock()
			config := circuitbreaker.Config{FailureThreshold: 2, Timeout: time.Minute, Clock: clock.Now}
			cb, other := circuitbreaker.New(config), circuitbreaker.New(config)
			app := newApp(cb)
			app.Use(circuitbreaker.Middleware(other))
			app.Get("/restart/:name", func(c fiber.Ctx) error {
				c.Path("/" + c.Params("name"))
				return c.RestartRouting()
			})
			app.Get("/twice/ok", circuitbreaker.Middleware(cb), func(fiber.Ctx) error { return nil })
			app.Get("/twice/fail", circuitbreaker.Middleware(cb), func(fiber.Ctx) error { return fiber.ErrBadGateway })
			app.Use("/adapted", adaptor.HTTPHandler(http.StripPrefix("/adapted", adaptor.FiberApp(newApp(cb)))))

			get(t, app, prefix+"/fail")
			require.Equal(t, circuitbreaker.StateClosed, cb.GetState(), "one request is one failure")
			get(t, app, prefix+"/fail")
			require.Equal(t, circuitbreaker.StateOpen, cb.GetState())
			require.Equal(t, circuitbreaker.StateOpen, other.GetState(), "another circuit breaker judges the request too")

			clock.Advance(time.Minute)
			require.Equal(t, fiber.StatusOK, get(t, app, prefix+"/ok").StatusCode, "a probe must not be refused for its own slot")
			require.Equal(t, circuitbreaker.StateClosed, cb.GetState())
		})
	}
}

func TestARestartOfAJudgedRequestIsJudgedAgain(t *testing.T) {
	t.Parallel()

	cb := circuitbreaker.New(circuitbreaker.Config{FailureThreshold: 1, Timeout: time.Minute})
	app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, _ error) error {
		c.Path("/fail")
		return c.RestartRouting()
	}})
	app.Use(circuitbreaker.Middleware(cb))
	app.Get("/fail", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusInternalServerError) })

	require.Equal(t, fiber.StatusInternalServerError, get(t, app, "/missing").StatusCode)
	require.Equal(t, circuitbreaker.StateOpen, cb.GetState())
}

// refuse reports a connection reset before any request arrived, as fasthttp does.
func refuse(t *testing.T, app *fiber.App) {
	t.Helper()
	fctx := &fasthttp.RequestCtx{}
	app.Server().ErrorHandler(fctx, &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET})
	require.Equal(t, fiber.StatusBadGateway, fctx.Response.StatusCode())
}

func TestRequestsRefusedByTheServerAreNeutral(t *testing.T) {
	t.Parallel()

	for name, isFailure := range map[string]func(fiber.Ctx, error) bool{
		"default": nil,
		"status": func(c fiber.Ctx, err error) bool {
			return err != nil || c.Response().StatusCode() >= fiber.StatusInternalServerError
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			clock := newFakeClock()
			cb := circuitbreaker.New(circuitbreaker.Config{
				FailureThreshold:      2,
				SuccessThreshold:      1,
				HalfOpenMaxConcurrent: 1,
				Timeout:               time.Minute,
				Clock:                 clock.Now,
				IsFailure:             isFailure,
			})
			app := newApp(cb)
			app.Handler()

			for range 5 {
				refuse(t, app)
			}
			require.Equal(t, circuitbreaker.StateClosed, cb.GetState(), "a request the server refused is not a failure of the service")

			trip(t, app, 2)
			clock.Advance(time.Minute)
			for range 5 {
				refuse(t, app)
			}
			require.Equal(t, circuitbreaker.StateHalfOpen, cb.GetState(), "a refused probe neither fails nor passes")

			require.Equal(t, fiber.StatusOK, get(t, app, "/ok").StatusCode)
			require.Equal(t, circuitbreaker.StateClosed, cb.GetState())
		})
	}
}

// timeout.New answers and leaves the handler running, so c is no longer the circuit breaker's to touch.
func TestTimedOutRequestsAreFailures(t *testing.T) {
	t.Parallel()

	limited := func(h fiber.Handler) fiber.Handler {
		return timeout.New(h, timeout.Config{
			Timeout:   time.Millisecond,
			OnTimeout: func(fiber.Ctx) error { return fiber.ErrRequestTimeout },
		})
	}
	byHand := func(h fiber.Handler) fiber.Handler {
		inner := fiber.New()
		inner.Get("/", h)
		return func(c fiber.Ctx) error {
			inner.Handler()(c.RequestCtx())
			return nil
		}
	}
	same := func(h fiber.Handler) fiber.Handler { return h }
	for name, wrap := range map[string]struct {
		breaker, handler func(fiber.Handler) fiber.Handler
	}{
		"behind the circuit breaker":      {same, limited},
		"in an app run by hand":           {same, func(h fiber.Handler) fiber.Handler { return byHand(limited(h)) }},
		"in front of the circuit breaker": {limited, same},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cb := circuitbreaker.New(circuitbreaker.Config{IsFailure: func(fiber.Ctx, error) bool {
				t.Error("IsFailure was given a c that the handler may still be using")
				return false
			}})
			release, judged, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			answered := releaser(t, release)
			app := fiber.New()
			app.Get("/", wrap.breaker(func(c fiber.Ctx) error {
				defer close(judged)
				return circuitbreaker.Middleware(cb)(c)
			}), wrap.handler(func(c fiber.Ctx) error {
				defer close(done)
				for i := 0; ; i++ {
					select {
					case <-release:
						return nil
					default: // still using the request
						c.Status(fiber.StatusOK)
						c.Locals(i%2, i)
					}
				}
			}))

			get(t, app, "/")
			answered()
			<-done
			<-judged
			require.Equal(t, int64(1), cb.Metrics()["failures"])
		})
	}
}

// A timeout.New in front can give up after the handler has answered, while IsFailure runs.
func TestTimeoutDuringIsFailureIsAFailure(t *testing.T) {
	t.Parallel()

	answered, judged := make(chan struct{}), make(chan struct{})
	cb := circuitbreaker.New(circuitbreaker.Config{IsFailure: func(fiber.Ctx, error) bool {
		<-answered
		return false
	}})
	app := fiber.New()
	app.Get("/", timeout.New(func(c fiber.Ctx) error {
		defer close(judged)
		return circuitbreaker.Middleware(cb)(c)
	}, timeout.Config{Timeout: time.Millisecond}), func(c fiber.Ctx) error { return c.SendString("OK") })

	get(t, app, "/")
	close(answered)
	<-judged
	require.Equal(t, int64(1), cb.Metrics()["failures"])
}

// The recover middleware in front answers with a 500, which the circuit breaker does not see.
func TestPanicsAreFailures(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	cb := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold: 2,
		Timeout:          time.Minute,
		Clock:            clock.Now,
		IsFailure:        func(fiber.Ctx, error) bool { return false },
	})
	app := fiber.New()
	app.Use(recoverer.New(), circuitbreaker.Middleware(cb), func(fiber.Ctx) error { panic("no") })
	app.Handler()

	for range 5 {
		refuse(t, app)
	}
	require.Equal(t, circuitbreaker.StateClosed, cb.GetState(), "a request the server refused is not a failure of the service")

	for range 2 {
		require.Equal(t, fiber.StatusInternalServerError, get(t, app, "/").StatusCode)
	}
	require.Equal(t, circuitbreaker.StateOpen, cb.GetState())

	clock.Advance(time.Minute)
	require.Equal(t, fiber.StatusInternalServerError, get(t, app, "/").StatusCode)
	require.Equal(t, circuitbreaker.StateOpen, cb.GetState(), "the probe failed")
}

// TestDefaultOnCloseDoesNotAdvanceChainTwice guards the regression where a
// default OnClose that called c.Next() advanced the chain past the middleware
// that had already answered, reaching the protected handler a second time.
func TestDefaultOnCloseDoesNotAdvanceChainTwice(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	cb := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold: 1,
		SuccessThreshold: 1,
		Timeout:          time.Minute,
		Clock:            clock.Now,
		// OnClose deliberately left nil so New installs the default.
	})

	var protectedCalls int
	app := fiber.New()
	app.Use(circuitbreaker.Middleware(cb))
	app.Get("/fail", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusInternalServerError)
	})
	app.Get("/ok", func(c fiber.Ctx) error {
		return c.SendString("OK")
	}, func(c fiber.Ctx) error {
		protectedCalls++
		return c.SendString("protected")
	})

	trip(t, app, 1)
	clock.Advance(time.Minute)

	resp := get(t, app, "/ok")
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Equal(t, circuitbreaker.StateClosed, cb.GetState(), "the probe closed the circuit, so OnClose ran")
	require.Zero(t, protectedCalls, "the default OnClose must not advance the handler chain")
}

func TestHealthHandler(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	cb := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold: 1,
		Timeout:          time.Minute,
		Clock:            clock.Now,
	})

	app := fiber.New()
	app.Get("/health", cb.HealthHandler())
	protected := fiber.New()
	protected.Use(circuitbreaker.Middleware(cb))
	protected.Get("/fail", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusInternalServerError)
	})

	resp := get(t, app, "/health")
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Contains(t, resp.Header.Get(fiber.HeaderContentType), fiber.MIMEApplicationJSON)

	trip(t, protected, 1)

	resp = get(t, app, "/health")
	require.Equal(t, fiber.StatusServiceUnavailable, resp.StatusCode)

	// Recovery is visible through the health endpoint without any traffic.
	clock.Advance(time.Minute)
	resp = get(t, app, "/health")
	require.Equal(t, fiber.StatusOK, resp.StatusCode, "half-open is not unhealthy")
}

func TestMetricsCountRequestsAndRejections(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	cb := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold: 1,
		Timeout:          time.Minute,
		Clock:            clock.Now,
	})
	app := newApp(cb)

	trip(t, app, 1) // one admitted request that failed
	get(t, app, "/ok")
	get(t, app, "/ok") // two refused

	metrics := cb.Metrics()
	require.Equal(t, circuitbreaker.StateOpen, metrics["state"])
	require.Equal(t, int64(3), metrics["totalRequests"])
	require.Equal(t, int64(2), metrics["rejectedRequests"])
}

func TestConcurrentFailuresOpenOnce(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	cb := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold: 5,
		Timeout:          time.Minute,
		Clock:            clock.Now,
	})
	app := newApp(cb)

	fired := make([]*bgRequest, 0, 20)
	for i := 0; i < 20; i++ {
		fired = append(fired, inBackground(app, "/fail"))
	}
	for _, r := range fired {
		r.wait(t)
	}

	require.Equal(t, circuitbreaker.StateOpen, cb.GetState())
	require.Equal(t, int64(20), cb.Metrics()["totalRequests"])
}

func TestConcurrentProbesCloseTheCircuitOnce(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	var closeCalls int64
	cb := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold:      1,
		SuccessThreshold:      2,
		HalfOpenMaxConcurrent: 4,
		Timeout:               time.Minute,
		Clock:                 clock.Now,
		OnClose: func(c fiber.Ctx) error {
			atomic.AddInt64(&closeCalls, 1)
			return nil
		},
	})
	app := newApp(cb)

	trip(t, app, 1)
	clock.Advance(time.Minute)

	fired := make([]*bgRequest, 0, 20)
	for i := 0; i < 20; i++ {
		fired = append(fired, inBackground(app, "/ok"))
	}
	for _, r := range fired {
		r.wait(t)
	}

	require.Equal(t, circuitbreaker.StateClosed, cb.GetState())
	require.Equal(t, int64(1), atomic.LoadInt64(&closeCalls), "only the probe that crossed the threshold closes the circuit")
}

// The deprecated protocol keeps working for callers that have not moved to
// Middleware yet.
func TestDeprecatedProtocolStillDrivesTheCircuit(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	cb := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold:      2,
		SuccessThreshold:      1,
		HalfOpenMaxConcurrent: 1,
		Timeout:               time.Minute,
		Clock:                 clock.Now,
	})

	allowed, state := cb.AllowRequest()
	require.True(t, allowed)
	require.Equal(t, circuitbreaker.StateClosed, state)

	cb.ReportFailure()
	cb.ReportFailure()
	require.Equal(t, circuitbreaker.StateOpen, cb.GetState())

	allowed, state = cb.AllowRequest()
	require.False(t, allowed)
	require.Equal(t, circuitbreaker.StateOpen, state)

	clock.Advance(time.Minute)

	allowed, state = cb.AllowRequest()
	require.True(t, allowed, "the one half-open slot is available")
	require.Equal(t, circuitbreaker.StateHalfOpen, state)

	allowed, _ = cb.AllowRequest()
	require.False(t, allowed, "the slot is still held until it is released")

	cb.ReleaseSemaphore()
	allowed, _ = cb.AllowRequest()
	require.True(t, allowed, "releasing the slot admits the next probe")

	cb.ReportSuccess()
	require.Equal(t, circuitbreaker.StateClosed, cb.GetState())
}

func TestStopIsANoOp(t *testing.T) {
	t.Parallel()

	cb := circuitbreaker.New(circuitbreaker.Config{Clock: newFakeClock().Now})
	cb.Stop()
	require.Equal(t, circuitbreaker.StateClosed, cb.GetState(), "Stop leaves a usable circuit breaker")
}

func TestDefaultsAreApplied(t *testing.T) {
	t.Parallel()

	cb := circuitbreaker.New(circuitbreaker.Config{})
	stats := cb.GetStateStats()

	require.Equal(t, circuitbreaker.DefaultConfig.FailureThreshold, stats["failureThreshold"])
	require.Equal(t, circuitbreaker.DefaultConfig.SuccessThreshold, stats["successThreshold"])
	require.Equal(t, circuitbreaker.DefaultConfig.Timeout, stats["openDuration"])
	require.Equal(t, circuitbreaker.StateClosed, stats["state"])
	require.True(t, stats["expiry"].(time.Time).IsZero(), "a zero Interval sets no window")
}

// TestGetStateStatsIsNotTorn pins that the reported state and the timestamps
// describing it come from the same moment.
//
// The gap between reading the state and reading its metadata cannot be entered
// on demand through the interface, so the test makes a torn pairing detectable
// instead: every transition to open lands on an even second and every
// transition to closed on an odd one, so "closed" reported with an even
// lastStateChange is proof the two halves came from different moments.
func TestGetStateStatsIsNotTorn(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	cb := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold: 1,
		Timeout:          time.Hour, // recovery must not move the state here
		Clock:            clock.Now,
	})
	app := newApp(cb)

	// The circuit starts closed at the clock's base instant, whose parity is
	// arbitrary; close it once on an odd second so the starting pairing obeys
	// the rule the reader checks.
	clock.AdvanceToParity(1)
	cb.ForceClose()

	const rounds = 400
	torn := make(chan string, 1)
	stop := make(chan struct{})
	readerDone := make(chan struct{})

	go func() {
		defer close(readerDone)
		for {
			select {
			case <-stop:
				return
			default:
			}

			stats := cb.GetStateStats()
			state, _ := stats["state"].(circuitbreaker.State)
			changed, _ := stats["lastStateChange"].(time.Time)
			parity := changed.Unix() % 2

			switch state {
			case circuitbreaker.StateOpen:
				if parity != 0 {
					select {
					case torn <- "open reported with a lastStateChange from a close":
					default:
					}
					return
				}
			case circuitbreaker.StateClosed:
				if parity != 1 {
					select {
					case torn <- "closed reported with a lastStateChange from an open":
					default:
					}
					return
				}
			}
		}
	}()

	for i := 0; i < rounds; i++ {
		clock.AdvanceToParity(0)
		get(t, app, "/fail") // opens on an even second
		clock.AdvanceToParity(1)
		cb.ForceClose() // closes on an odd second
	}

	close(stop)
	<-readerDone

	select {
	case msg := <-torn:
		t.Fatalf("GetStateStats returned a torn snapshot: %s", msg)
	default:
	}
}

// TestGetStateStatsSettlesDueRecovery pins that reading the stats applies a
// recovery that has come due, and reports it with the timestamps that belong
// to it - the branch where the read has to take the write lock.
func TestGetStateStatsSettlesDueRecovery(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	cb := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold: 1,
		Interval:         time.Minute,
		Timeout:          30 * time.Second,
		Clock:            clock.Now,
	})
	app := newApp(cb)

	trip(t, app, 1)
	openedAt := clock.Now()
	require.Equal(t, circuitbreaker.StateOpen, cb.GetStateStats()["state"])
	require.Equal(t, openedAt, cb.GetStateStats()["lastStateChange"])

	clock.Advance(30 * time.Second)
	recoveredAt := clock.Now()

	stats := cb.GetStateStats()
	require.Equal(t, circuitbreaker.StateHalfOpen, stats["state"], "the stats read settles a due recovery")
	require.Equal(t, recoveredAt, stats["lastStateChange"], "and reports the moment it happened")
	require.Equal(t, 30*time.Second, stats["openDuration"])
	require.Equal(t, int64(0), stats["failures"], "entering half-open clears the counters")
}

// TestStaleSuccessDoesNotCloseTheCircuit pins that only a probe from the
// current half-open window can vouch for recovery.
//
// A request admitted while the circuit was closed may still be in flight when
// other traffic opens the circuit and the recovery deadline passes. Its
// success says nothing about the state of the dependency now, so it must
// neither close the circuit nor fire OnClose.
func TestStaleSuccessDoesNotCloseTheCircuit(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	var closeCalls int64
	cb := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold: 1,
		SuccessThreshold: 1,
		Timeout:          time.Minute,
		Clock:            clock.Now,
		OnClose: func(c fiber.Ctx) error {
			atomic.AddInt64(&closeCalls, 1)
			return nil
		},
	})

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	releaseSlow := releaser(t, release)

	app := fiber.New()
	app.Use(circuitbreaker.Middleware(cb))
	app.Get("/slow", func(c fiber.Ctx) error {
		entered <- struct{}{}
		<-release
		return c.SendString("OK")
	})
	app.Get("/ok", func(c fiber.Ctx) error {
		return c.SendString("OK")
	})
	app.Get("/fail", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusInternalServerError)
	})

	// Admitted while closed, and still running for the rest of the test.
	slow := inBackground(app, "/slow")
	awaitEntry(t, entered, "the slow request was not admitted while closed")

	// Other traffic opens the circuit underneath it, and the deadline passes.
	get(t, app, "/fail")
	require.Equal(t, circuitbreaker.StateOpen, cb.GetState())
	clock.Advance(time.Minute)

	// Its success must not be mistaken for a recovery probe.
	releaseSlow()
	require.Equal(t, fiber.StatusOK, slow.wait(t).StatusCode)

	require.Equal(t, circuitbreaker.StateHalfOpen, cb.GetState(),
		"a success from a request admitted while closed must not close the circuit")
	require.Equal(t, int64(0), atomic.LoadInt64(&closeCalls),
		"OnClose must not fire for a request that was never a half-open probe")

	// A genuine probe still closes it.
	require.Equal(t, fiber.StatusOK, get(t, app, "/ok").StatusCode)
	require.Equal(t, circuitbreaker.StateClosed, cb.GetState())
	require.Equal(t, int64(1), atomic.LoadInt64(&closeCalls))
}

// TestProbeFromAnEndedWindowDoesNotCloseTheCircuit is the other half of
// matching a success to its admission: a probe admitted to one half-open
// window can still be running when that window ends and a later one begins.
// It was testing a state the circuit has already left, so its success must not
// close the new window.
func TestProbeFromAnEndedWindowDoesNotCloseTheCircuit(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	var closeCalls int64
	cb := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold:      1,
		SuccessThreshold:      1,
		HalfOpenMaxConcurrent: 2, // room for the stranded probe and the one that ends the window
		Timeout:               time.Minute,
		Clock:                 clock.Now,
		OnClose: func(c fiber.Ctx) error {
			atomic.AddInt64(&closeCalls, 1)
			return nil
		},
	})

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	releaseStranded := releaser(t, release)

	app := fiber.New()
	app.Use(circuitbreaker.Middleware(cb))
	app.Get("/stranded", func(c fiber.Ctx) error {
		entered <- struct{}{}
		<-release
		return c.SendString("OK")
	})
	app.Get("/ok", func(c fiber.Ctx) error {
		return c.SendString("OK")
	})
	app.Get("/fail", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusInternalServerError)
	})

	trip(t, app, 1)
	clock.Advance(time.Minute)
	require.Equal(t, circuitbreaker.StateHalfOpen, cb.GetState())

	// A probe of this window that stays in flight.
	stranded := inBackground(app, "/stranded")
	awaitEntry(t, entered, "the stranded probe was not admitted")

	// End the window, then open a fresh one.
	get(t, app, "/fail")
	require.Equal(t, circuitbreaker.StateOpen, cb.GetState())
	clock.Advance(time.Minute)
	require.Equal(t, circuitbreaker.StateHalfOpen, cb.GetState())

	// The stranded probe belongs to the window that has ended.
	releaseStranded()
	require.Equal(t, fiber.StatusOK, stranded.wait(t).StatusCode)

	require.Equal(t, circuitbreaker.StateHalfOpen, cb.GetState(),
		"a probe from an ended window must not close the window that replaced it")
	require.Equal(t, int64(0), atomic.LoadInt64(&closeCalls))

	// A probe of the current window still closes it.
	require.Equal(t, fiber.StatusOK, get(t, app, "/ok").StatusCode)
	require.Equal(t, circuitbreaker.StateClosed, cb.GetState())
	require.Equal(t, int64(1), atomic.LoadInt64(&closeCalls))
}

// TestStaleFailureDoesNotReopenTheCircuit is the failure-path mirror of
// TestStaleSuccessDoesNotCloseTheCircuit. A request admitted while the circuit
// was closed may still be in flight when other traffic opens the circuit and
// the recovery deadline passes. Its failure describes a circuit that no longer
// exists, so it must not abort the half-open trial before a real probe runs.
func TestStaleFailureDoesNotReopenTheCircuit(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	cb := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold: 1,
		SuccessThreshold: 1,
		Timeout:          time.Minute,
		Clock:            clock.Now,
	})

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	releaseSlow := releaser(t, release)

	app := fiber.New()
	app.Use(circuitbreaker.Middleware(cb))
	app.Get("/slowfail", func(c fiber.Ctx) error {
		entered <- struct{}{}
		<-release
		return c.SendStatus(fiber.StatusInternalServerError)
	})
	app.Get("/ok", func(c fiber.Ctx) error {
		return c.SendString("OK")
	})
	app.Get("/fail", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusInternalServerError)
	})

	// Admitted while closed, and still running for the rest of the test.
	slow := inBackground(app, "/slowfail")
	awaitEntry(t, entered, "the slow request was not admitted while closed")

	// Other traffic opens the circuit underneath it, and the deadline passes.
	get(t, app, "/fail")
	require.Equal(t, circuitbreaker.StateOpen, cb.GetState())
	clock.Advance(time.Minute)

	// Its failure must not end a trial that has not run.
	releaseSlow()
	slow.wait(t)

	require.Equal(t, circuitbreaker.StateHalfOpen, cb.GetState(),
		"a failure from a request admitted while closed must not reopen the circuit")

	// The trial is still available, so a genuine probe decides.
	require.Equal(t, fiber.StatusOK, get(t, app, "/ok").StatusCode)
	require.Equal(t, circuitbreaker.StateClosed, cb.GetState())
}

// An outcome can outlive not just the state that admitted it but a whole
// open-and-recover cycle, arriving back in a closed circuit that looks like the
// one it left. The probe that closed that circuit judged the dependency more
// recently, so a failure from before the outage must not undo it - otherwise
// every recovery can be bounced straight back open by the backlog behind it.
func TestStaleFailureCannotReopenARecoveredCircuit(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	cb := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold: 1,
		SuccessThreshold: 1,
		Timeout:          time.Minute,
		Clock:            clock.Now,
	})

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	releaseSlow := releaser(t, release)

	app := fiber.New()
	app.Use(circuitbreaker.Middleware(cb))
	app.Get("/slow", func(c fiber.Ctx) error {
		entered <- struct{}{}
		<-release
		return c.SendStatus(fiber.StatusInternalServerError)
	})
	app.Get("/ok", func(c fiber.Ctx) error {
		return c.SendString("OK")
	})
	app.Get("/fail", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusInternalServerError)
	})

	// Admitted while closed, and still running for the rest of the test.
	slow := inBackground(app, "/slow")
	awaitEntry(t, entered, "the slow request was not admitted while closed")

	// The circuit opens, comes due, and a genuine probe closes it again.
	get(t, app, "/fail")
	require.Equal(t, circuitbreaker.StateOpen, cb.GetState())
	clock.Advance(time.Minute)
	require.Equal(t, fiber.StatusOK, get(t, app, "/ok").StatusCode)
	require.Equal(t, circuitbreaker.StateClosed, cb.GetState(), "a probe closed the circuit")

	// Only now does the request admitted before any of that fail.
	releaseSlow()
	slow.wait(t)

	require.Equal(t, circuitbreaker.StateClosed, cb.GetState(),
		"a failure admitted before the circuit opened must not reopen it after a probe recovered it")
	require.Equal(t, fiber.StatusOK, get(t, app, "/ok").StatusCode,
		"the recovered circuit still serves traffic")
}

// TestStaleFailuresCannotStarveRecovery is why the failure path matters more
// than symmetry. Each stale failure that reopens the circuit also resets the
// deadline, so a backlog of them can hold the circuit open indefinitely and
// never let a probe through.
func TestStaleFailuresCannotStarveRecovery(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	cb := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold: 1,
		SuccessThreshold: 1,
		Timeout:          time.Minute,
		Clock:            clock.Now,
	})

	const backlog = 5
	entered := make(chan struct{}, backlog)
	release := make(chan struct{})
	releaseAll := releaser(t, release)

	app := fiber.New()
	app.Use(circuitbreaker.Middleware(cb))
	app.Get("/slowfail", func(c fiber.Ctx) error {
		entered <- struct{}{}
		<-release
		return c.SendStatus(fiber.StatusInternalServerError)
	})
	app.Get("/ok", func(c fiber.Ctx) error {
		return c.SendString("OK")
	})
	app.Get("/fail", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusInternalServerError)
	})

	// A backlog of requests admitted while closed, all still in flight.
	stale := make([]*bgRequest, 0, backlog)
	for i := 0; i < backlog; i++ {
		stale = append(stale, inBackground(app, "/slowfail"))
	}
	for i := 0; i < backlog; i++ {
		awaitEntry(t, entered, "a backlog request was not admitted while closed")
	}

	get(t, app, "/fail")
	require.Equal(t, circuitbreaker.StateOpen, cb.GetState())
	clock.Advance(time.Minute)

	// The whole backlog fails at once, after the deadline.
	releaseAll()
	for _, r := range stale {
		r.wait(t)
	}

	require.Equal(t, circuitbreaker.StateHalfOpen, cb.GetState(),
		"a backlog of stale failures must not keep pushing the recovery deadline out")
	require.Equal(t, fiber.StatusOK, get(t, app, "/ok").StatusCode,
		"a probe must still be admitted")
	require.Equal(t, circuitbreaker.StateClosed, cb.GetState())
}

// TestProbeFailingAfterSiblingClosedIsIgnored covers the state half of the
// matching rule, which the generation check alone does not: a probe of a
// half-open window can still be running when a sibling probe closes the
// circuit. Its failure belongs to a trial that is over, so it must not reopen
// a circuit that has just recovered.
func TestProbeFailingAfterSiblingClosedIsIgnored(t *testing.T) {
	t.Parallel()

	clock := newFakeClock()
	cb := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold:      1,
		SuccessThreshold:      1,
		HalfOpenMaxConcurrent: 2, // room for the stranded probe and the one that closes
		Timeout:               time.Minute,
		Clock:                 clock.Now,
	})

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	releaseStranded := releaser(t, release)

	app := fiber.New()
	app.Use(circuitbreaker.Middleware(cb))
	app.Get("/slowfail", func(c fiber.Ctx) error {
		entered <- struct{}{}
		<-release
		return c.SendStatus(fiber.StatusInternalServerError)
	})
	app.Get("/ok", func(c fiber.Ctx) error {
		return c.SendString("OK")
	})
	app.Get("/fail", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusInternalServerError)
	})

	trip(t, app, 1)
	clock.Advance(time.Minute)
	require.Equal(t, circuitbreaker.StateHalfOpen, cb.GetState())

	// A probe of this window that stays in flight and will fail.
	stranded := inBackground(app, "/slowfail")
	awaitEntry(t, entered, "the stranded probe was not admitted")

	// A sibling probe of the same window succeeds and closes the circuit.
	require.Equal(t, fiber.StatusOK, get(t, app, "/ok").StatusCode)
	require.Equal(t, circuitbreaker.StateClosed, cb.GetState())

	// The stranded probe now fails, against a circuit that has recovered.
	releaseStranded()
	stranded.wait(t)

	require.Equal(t, circuitbreaker.StateClosed, cb.GetState(),
		"a probe failing after its trial ended must not reopen the recovered circuit")

	// And a genuine failure still opens it, so the gate has not gone too far.
	get(t, app, "/fail")
	require.Equal(t, circuitbreaker.StateOpen, cb.GetState())
}
