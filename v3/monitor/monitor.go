// Package monitor provides real-time operational metrics for Fiber services.
package monitor

import (
	"errors"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofiber/fiber/v3"
)

const (
	headerCacheControl        = "Cache-Control"
	headerXContentTypeOptions = "X-Content-Type-Options"
	headerAllow               = "Allow"
)

// middleware keeps the business-request path limited to time reads and
// atomics. collectMu protects the mutable collector baselines and histogram
// reset only while a fresh dashboard snapshot is being built; business
// requests never acquire it.
type middleware struct {
	next    func(fiber.Ctx) bool
	apiOnly bool
	refresh time.Duration
	index   string

	requests atomic.Uint64
	inFlight atomic.Uint64
	status1  atomic.Uint64
	status2  atomic.Uint64
	status3  atomic.Uint64
	status4  atomic.Uint64
	status5  atomic.Uint64
	latency  latencyHistogram

	collectMu sync.Mutex
	cache     atomic.Pointer[cacheEntry]
	collector collector
	collectFn func(time.Time) snapshot
	now       func() time.Time
}

// New creates a Fiber handler that serves the dashboard and JSON snapshot on
// whichever route it is mounted. When Config.Next returns true, the request is
// passed downstream and included in the aggregate HTTP metrics instead.
func New(config ...Config) fiber.Handler {
	m, err := newMiddleware(config...)
	if err != nil {
		panic(fmt.Errorf("fiber: monitor middleware error -> %w", err))
	}
	return m.handler()
}

func newMiddleware(config ...Config) (*middleware, error) {
	cfg, err := configDefault(config...).normalized()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	index, err := renderDashboard(cfg)
	if err != nil {
		return nil, err
	}
	m := &middleware{
		next:      cfg.Next,
		apiOnly:   cfg.APIOnly,
		refresh:   cfg.Refresh,
		index:     index,
		collector: newCollector(now, cfg.EnableGCPauseMetrics),
		now:       time.Now,
	}
	m.collectFn = m.collectSnapshot
	return m, nil
}

func (m *middleware) handler() fiber.Handler {
	return func(c fiber.Ctx) error {
		// This preserves monitor's route-agnostic mounting contract. A false
		// Next result identifies the monitor endpoint; a true result passes the
		// request through and records it as application traffic.
		if m.next != nil && m.next(c) {
			return m.instrument(c)
		}
		return m.serveMonitor(c)
	}
}

// handlingErrorKey is the key of the user value that marks a request while m
// counts it and is the one to handle its error.
type handlingErrorKey struct{ m *middleware }

// instrument records the response that Fiber ultimately sends. Fiber normally
// runs the application ErrorHandler only after the whole handler chain returns,
// so invoking it here is necessary to observe custom client-visible statuses.
func (m *middleware) instrument(c fiber.Ctx) error {
	// Routing was restarted. The pass under way counts the request, and the error of
	// this chain goes to whoever restarted it.
	request := c.RequestCtx()
	if request.UserValue(handlingErrorKey{m}) != nil {
		return c.Next()
	}
	request.SetUserValue(handlingErrorKey{m}, true)

	// A request refused with a 5xx (the peer reset the connection, an unsupported
	// transfer coding) tells nothing about the service, so it is not counted.
	refusal := refusalStatus(c)
	if refusal >= fiber.StatusInternalServerError {
		return c.Next()
	}

	// Deferred, as the chain may panic.
	defer func() {
		// The mark stays after a timeout, as the handler may still be using the user values, and after a
		// refusal: Fiber runs the error handler for it next, and that may restart routing.
		if refusal == 0 && request.LastTimeoutErrorResponse() == nil {
			request.SetUserValue(handlingErrorKey{m}, nil)
		}
	}()

	started := time.Now()
	sequence := m.requests.Add(1)
	m.inFlight.Add(1)
	// Keep in-flight balanced when downstream panics. Panic recovery remains the
	// application's responsibility and should be mounted after monitor.
	defer m.inFlight.Add(^uint64(0))

	err := c.Next()
	// For a refusal Fiber runs the error handler, and the headers a run here set would go out with that answer.
	if err != nil && refusal == 0 && request.LastTimeoutErrorResponse() == nil {
		err = c.App().ErrorHandler(c, err)
		if timedOut := request.LastTimeoutErrorResponse(); timedOut != nil {
			// The chain it restarted has timed out, so the response is in use there. Middleware before us gets
			// that error, not another one the error handler may return.
			if fiberErr, ok := errors.AsType[*fiber.Error](err); !ok || fiberErr == nil || fiberErr.Code != timedOut.StatusCode() {
				err = nil
			}
		} else if err != nil {
			_ = c.SendStatus(fiber.StatusInternalServerError) //nolint:errcheck // mirrors Fiber's fallback
		}
	}

	// Fiber's timeout middleware parks its response separately because the timed
	// out handler can still own the live response buffer. Read that response when
	// present so a client-visible timeout status (503 by default) is not classified as a 200.
	var status int
	var result error
	switch timedOut := request.LastTimeoutErrorResponse(); {
	case timedOut != nil:
		status = timedOut.StatusCode()
		// As in Fiber's logger: the timeout error keeps middleware before us off the handler's response.
		result = err
		if err == nil && c.IsAbandoned() { // the error handler did not return that of the chain it restarted
			result = fiber.NewError(status)
		}
	case refusal != 0:
		status = refusal
	default:
		status = c.Response().StatusCode()
	}
	m.recordStatus(status)

	elapsed := max(time.Since(started), 0)
	m.latency.observeSharded(uint64(elapsed.Nanoseconds()), sequence)
	return result
}

// replayPackage is the package of the key Fiber marks a refused request with. Being internal, it
// cannot be imported, so the key is recognised by the package its type belongs to.
var replayPackage = reflect.TypeFor[fiber.App]().PkgPath() + "/internal/errorreplay"

// refusalStatus returns 0, or the status Fiber gave a request the server refused while reading it.
// Fiber runs the Use chain for such a request all the same, with the routes skipped, discards the
// error and the body the chain produced, and sends its own answer with the headers the chain left.
// Call it before the chain runs: the chain may overwrite the status. Middleware in front may have
// done so already, which cannot be told, as Fiber keeps the status nowhere else.
func refusalStatus(c fiber.Ctx) (status int) {
	c.RequestCtx().VisitUserValuesAll(func(key, _ any) {
		if key != nil && reflect.TypeOf(key).PkgPath() == replayPackage {
			status = c.Response().StatusCode()
		}
	})
	return status
}

func (m *middleware) serveMonitor(c fiber.Ctx) error {
	// No route guarding the dashboard ran for a refused request, and the headers set
	// here would go out with Fiber's answer to the refusal.
	if refusalStatus(c) != 0 {
		return c.Next()
	}

	method := c.Method()
	if method != fiber.MethodGet && method != fiber.MethodHead {
		c.Set(headerAllow, "GET, HEAD")
		return fiber.ErrMethodNotAllowed
	}
	if m.apiOnly || c.Accepts(fiber.MIMETextHTMLCharsetUTF8, fiber.MIMEApplicationJSONCharsetUTF8) == fiber.MIMEApplicationJSONCharsetUTF8 {
		return m.serveJSON(c)
	}
	return m.serveHTML(c)
}

func (m *middleware) serveHTML(c fiber.Ctx) error {
	setDashboardHeaders(c)
	c.Set(fiber.HeaderContentType, fiber.MIMETextHTMLCharsetUTF8)
	return c.Status(fiber.StatusOK).SendString(m.index)
}

func (m *middleware) serveJSON(c fiber.Ctx) error {
	setDashboardHeaders(c)
	c.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSONCharsetUTF8)
	current := m.currentSnapshot(m.now())
	return c.Status(fiber.StatusOK).JSON(&current)
}

func setDashboardHeaders(c fiber.Ctx) {
	c.Set(headerCacheControl, "no-store")
	c.Set(headerXContentTypeOptions, "nosniff")
}

func (m *middleware) recordStatus(status int) {
	switch status / 100 {
	case 1:
		m.status1.Add(1)
	case 2:
		m.status2.Add(1)
	case 3:
		m.status3.Add(1)
	case 4:
		m.status4.Add(1)
	case 5:
		m.status5.Add(1)
	}
}
