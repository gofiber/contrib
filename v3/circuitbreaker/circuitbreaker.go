package circuitbreaker

import (
	"errors"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofiber/fiber/v3"
)

// State represents the state of the circuit breaker
type State string

const (
	StateClosed   State = "closed"    // Normal operation
	StateOpen     State = "open"      // Requests are blocked
	StateHalfOpen State = "half-open" // Limited requests allowed to check recovery
)

// Config holds the configurable parameters
type Config struct {
	// Failure threshold to trip the circuit
	FailureThreshold int
	// Duration circuit stays open before allowing test requests, and the
	// longest a test request keeps its half-open slot
	Timeout time.Duration
	// Success threshold to close the circuit from half-open
	SuccessThreshold int
	// Maximum concurrent requests allowed in half-open state; a few more while
	// neutral ones (see IsFailure) take up all of them
	HalfOpenMaxConcurrent int
	// Interval for resetting failure counts in closed state; successes do not reset them.
	// Zero means a success resets the count, so only failures in a row open the circuit.
	Interval time.Duration
	// Custom failure detector function (return true if response should count as failure).
	// An outcome it does not count that ends with a 4xx status, a 501 or a request bind error
	// is neutral: neither failure nor success. It is not asked about a request that timed out or
	// whose handler panicked. Both are failures, and after a timeout the handler may still be
	// using c.
	IsFailure func(c fiber.Ctx, err error) bool

	// Clock reads the current time. Recovery is derived from it rather than
	// scheduled, so substituting a clock drives the circuit through every
	// state without waiting.
	//
	// Optional. Default: time.Now
	Clock func() time.Time

	// OnOpen and OnHalfOpen answer a request refused because the circuit is
	// open, or because half-open is already at HalfOpenMaxConcurrent. None of
	// the three fires on a transition alone.
	//
	// OnClose is a notification, not a response writer: it runs after the
	// probe that closed the circuit, by which point the protected handler has
	// already answered. Fiber writes to the response eagerly, so a Send, JSON
	// or Status call here replaces that answer even though the error OnClose
	// returns is discarded. Record the recovery, do not write to the response
	// and do not advance the chain.
	OnOpen     func(fiber.Ctx) error
	OnHalfOpen func(fiber.Ctx) error
	OnClose    func(fiber.Ctx) error
}

// DefaultConfig provides sensible defaults for the circuit breaker
var DefaultConfig = Config{
	FailureThreshold:      5,
	Timeout:               5 * time.Second,
	SuccessThreshold:      1,
	HalfOpenMaxConcurrent: 1,
	Interval:              0,
	Clock:                 time.Now,
	IsFailure: func(c fiber.Ctx, err error) bool {
		return isServerError(outcomeStatus(c, err))
	},
	OnOpen: func(c fiber.Ctx) error {
		return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{
			"error": "service unavailable",
		})
	},
	OnHalfOpen: func(c fiber.Ctx) error {
		return c.Status(fiber.StatusTooManyRequests).JSON(fiber.Map{
			"error": "service under recovery",
		})
	},
	OnClose: func(c fiber.Ctx) error {
		return nil
	},
}

// CircuitBreaker implements the circuit breaker pattern. Requests reach it
// through Middleware; the state machine is not driven from outside.
type CircuitBreaker struct {
	failureCount     atomic.Int64 // Count of failures (atomic)
	successCount     atomic.Int64 // Count of successes in half-open state (atomic)
	totalRequests    atomic.Int64 // Count of total requests (atomic)
	rejectedRequests atomic.Int64 // Count of rejected requests (atomic)

	mutex sync.RWMutex // Protects every field below

	state           State
	lastStateChange time.Time
	openedAt        time.Time // with timeout, the recovery deadline
	forced          bool      // ForceOpen suspends recovery until closed explicitly

	// gen advances on every transition. An outcome is matched against it, so a
	// request that outlived the circuit that admitted it cannot be counted.
	gen uint64

	// probes are the half-open slots taken; each expires Timeout after its own
	// admission and is released by its ticket only.
	probes     []probe
	lastTicket uint64

	// extraSlots come on top of HalfOpenMaxConcurrent until the next transition;
	// neutralTime is how long neutral probes held slots since one was added.
	extraSlots  int
	neutralTime time.Duration

	expiry time.Time // when the failure count is dropped, if Interval is set

	config                Config
	clock                 func() time.Time
	failureThreshold      int
	successThreshold      int
	halfOpenMaxConcurrent int
	timeout               time.Duration
	interval              time.Duration
}

// New initializes a circuit breaker with the given configuration
func New(config Config) *CircuitBreaker {
	// Apply default values for zero values
	if config.FailureThreshold <= 0 {
		config.FailureThreshold = DefaultConfig.FailureThreshold
	}
	if config.Timeout <= 0 {
		config.Timeout = DefaultConfig.Timeout
	}
	if config.SuccessThreshold <= 0 {
		config.SuccessThreshold = DefaultConfig.SuccessThreshold
	}
	if config.HalfOpenMaxConcurrent <= 0 {
		config.HalfOpenMaxConcurrent = DefaultConfig.HalfOpenMaxConcurrent
	}
	if config.Clock == nil {
		config.Clock = DefaultConfig.Clock
	}
	if config.IsFailure == nil {
		config.IsFailure = DefaultConfig.IsFailure
	}
	if config.OnOpen == nil {
		config.OnOpen = DefaultConfig.OnOpen
	}
	if config.OnHalfOpen == nil {
		config.OnHalfOpen = DefaultConfig.OnHalfOpen
	}
	if config.OnClose == nil {
		config.OnClose = DefaultConfig.OnClose
	}

	now := config.Clock()

	var expiry time.Time
	if config.Interval > 0 {
		expiry = now.Add(config.Interval)
	}

	return &CircuitBreaker{
		state:                 StateClosed,
		lastStateChange:       now,
		expiry:                expiry,
		config:                config,
		clock:                 config.Clock,
		failureThreshold:      config.FailureThreshold,
		successThreshold:      config.SuccessThreshold,
		halfOpenMaxConcurrent: config.HalfOpenMaxConcurrent,
		timeout:               config.Timeout,
		interval:              config.Interval,
	}
}

// Middleware wraps the fiber handler with circuit breaker logic
func Middleware(cb *CircuitBreaker) fiber.Handler {
	return func(c fiber.Ctx) error {
		return cb.serve(c, c.Next)
	}
}

// admission records how a request was let in, so its outcome is applied to the
// circuit that admitted it rather than to whatever the circuit has become by
// the time it finishes.
type admission struct {
	state State
	gen   uint64
	at    time.Time // when a probe was admitted
	// any belongs to the deprecated protocol, which reports an outcome with no
	// admission to match it against.
	any bool
}

// current reports whether the circuit is still the one that admitted the
// request. Every transition advances the generation, so matching it is the
// whole test - the state cannot have changed without it. An outcome that fails
// this describes a circuit that no longer exists: the request may have started
// before the circuit opened, have probed a window that has since ended, or
// have outlived a whole open-and-recover cycle whose closing probe already
// judged the dependency more recently.
func (a admission) current(gen uint64) bool {
	return a.any || a.gen == gen
}

// servingKey is the c.Locals key set while cb serves the request.
type servingKey struct{ cb *CircuitBreaker }

// serve admits one request, runs next, reports the outcome and releases the
// half-open slot it took, so no caller has to pair those steps up.
func (cb *CircuitBreaker) serve(c fiber.Ctx, next func() error) error {
	// A handler restarted routing, or cb is registered twice: the pass that admitted the request judges it.
	// Behind the adaptor, an app gets the locals of the one in front in its context.
	if c.Locals(servingKey{cb}) != nil || c.Context().Value(servingKey{cb}) != nil {
		return next()
	}

	allowed, adm, release := cb.admit(cb.clock())
	if !allowed {
		// Otherwise a shared cache could go on serving the refusal after the circuit has closed.
		c.Set(fiber.HeaderCacheControl, "no-store")

		// New never leaves these nil; the guards spare a hand-built one.
		if adm.state == StateHalfOpen && cb.config.OnHalfOpen != nil {
			return cb.config.OnHalfOpen(c)
		}
		if adm.state == StateOpen && cb.config.OnOpen != nil {
			return cb.config.OnOpen(c)
		}
		return c.SendStatus(fiber.StatusServiceUnavailable)
	}
	defer release()

	c.SetLocal(servingKey{cb}, true)
	defer func() {
		if !timedOut(c) && !c.IsAbandoned() { // a handler or an event stream may still be using c
			c.SetLocal(servingKey{cb}, nil)
		}
	}()

	// Fiber replays the Use chain with the refusal's status already set for a request
	// its server could not read; no route runs for it, so it says nothing about the service.
	refused := c.Response().StatusCode() >= http.StatusBadRequest && c.Endpoint() == nil

	panicked := true
	defer func() {
		if panicked && !refused { // a recover in front may answer it, but only after this
			cb.recordFailure(cb.clock(), adm)
		}
	}()
	err := next()
	panicked = false

	// A timeout comes first, as IsFailure must not get a c that the handler may still be using. One in front of
	// the circuit breaker may also end while IsFailure runs.
	if !refused && (timedOut(c) || cb.config.IsFailure(c, err) || timedOut(c)) {
		cb.recordFailure(cb.clock(), adm)
		return err
	}

	// A 4xx or a malformed request describes the request, not the service, so it is neither failure nor success.
	if refused || isClientError(c, err) {
		cb.recordNeutral(cb.clock(), adm)
		return err
	}

	if cb.recordSuccess(cb.clock(), adm) && cb.config.OnClose != nil {
		// The handler has answered; OnClose must not overwrite that.
		_ = cb.config.OnClose(c)
	}
	return err
}

// timedOut reports whether timeout.New gave up on the handler, which may still be using c.
func timedOut(c fiber.Ctx) bool {
	if c.RequestCtx().LastTimeoutErrorResponse() == nil {
		return false
	}
	c.Abandon() // an app that is run by hand on this RequestCtx has only abandoned a Ctx of its own
	return true
}

// isClientError reports an outcome the client caused: a 4xx or a 501, see outcomeStatus.
func isClientError(c fiber.Ctx, err error) bool {
	status := outcomeStatus(c, err)
	return status >= http.StatusBadRequest && !isServerError(status)
}

// isServerError reports a status that blames the service. A 501 turns down what the client asked
// for, such as a Content-Encoding that Fiber cannot decode.
func isServerError(status int) bool {
	return status >= http.StatusInternalServerError && status != http.StatusNotImplemented
}

// outcomeStatus returns the status to judge a request by. For an error that is the one Fiber
// answers it with by default, except that input that does not bind is a 400 and not a 500.
func outcomeStatus(c fiber.Ctx, err error) (status int) {
	if err == nil {
		return c.Response().StatusCode()
	}
	status = fiber.StatusInternalServerError
	defer func() { _ = recover() }() // an error's own methods may panic, as those of a nil pointer do
	if fiberErr, ok := errors.AsType[*fiber.Error](err); ok {
		if fiberErr != nil {
			status = fiberErr.Code
		}
	} else if isRequestBindError(err) {
		status = fiber.StatusBadRequest
	}
	return status
}

// isRequestBindError reports malformed request input; RespHeader binds the server's own response.
// A joined error counts only if every part does, so a server error next to a bind error still fails.
func isRequestBindError(err error) bool {
	for err != nil {
		switch e := err.(type) {
		case *fiber.BindError:
			return e.Source != fiber.BindSourceRespHeader
		case interface{ Unwrap() []error }:
			parts := e.Unwrap()
			for _, part := range parts {
				if !isRequestBindError(part) {
					return false
				}
			}
			return len(parts) > 0
		default:
			err = errors.Unwrap(err)
		}
	}
	return false
}

// admit reports whether one request may proceed, how it was admitted, and the
// release for what it took - a no-op unless it took a probe slot.
//
// Closed and open both decide from the state alone, so the two that carry the
// traffic share the read lock rather than serializing every request. Only
// crossing a transition or taking a probe slot needs exclusive access.
func (cb *CircuitBreaker) admit(now time.Time) (bool, admission, func()) {
	cb.totalRequests.Add(1)

	cb.mutex.RLock()
	state, gen := cb.state, cb.gen
	readOnly := state != StateHalfOpen && !cb.recoveryDueLocked(now)
	cb.mutex.RUnlock()

	if readOnly {
		return cb.admitOnState(state, gen)
	}

	cb.mutex.Lock()
	defer cb.mutex.Unlock()

	cb.recoverLocked(now)

	if cb.state == StateHalfOpen {
		return cb.admitProbeLocked(now)
	}
	return cb.admitOnState(cb.state, cb.gen)
}

// admitOnState admits or refuses on the state alone, which is all a closed or
// open circuit needs, so the caller may have read that state under either lock.
func (cb *CircuitBreaker) admitOnState(state State, gen uint64) (bool, admission, func()) {
	if state == StateOpen {
		cb.rejectedRequests.Add(1)
		return false, admission{state: StateOpen, gen: gen}, func() {}
	}
	return true, admission{state: StateClosed, gen: gen}, func() {}
}

type probe struct {
	ticket   uint64
	admitted time.Time
}

// admitProbeLocked takes a slot of the current half-open window if one is free,
// tagged with a ticket so a probe outliving its slot cannot free a later one.
// Each slot is lent for Timeout at most, so a probe that never returns cannot pin half-open.
func (cb *CircuitBreaker) admitProbeLocked(now time.Time) (bool, admission, func()) {
	cb.probes = slices.DeleteFunc(cb.probes, func(p probe) bool {
		return !now.Before(p.admitted.Add(cb.timeout))
	})
	if len(cb.probes) >= cb.halfOpenMaxConcurrent+cb.extraSlots {
		cb.rejectedRequests.Add(1)
		return false, admission{state: StateHalfOpen}, func() {}
	}

	cb.lastTicket++
	ticket := cb.lastTicket
	cb.probes = append(cb.probes, probe{ticket: ticket, admitted: now})
	return true, admission{state: StateHalfOpen, gen: cb.gen, at: now}, func() { cb.releaseProbe(ticket) }
}

// releaseProbe gives back the slot taken under ticket. A probe whose slot was
// reclaimed has nothing to return: releasing would free a slot another probe holds.
func (cb *CircuitBreaker) releaseProbe(ticket uint64) {
	cb.mutex.Lock()
	defer cb.mutex.Unlock()

	cb.probes = slices.DeleteFunc(cb.probes, func(p probe) bool { return p.ticket == ticket })
}

// recoveryDueLocked reports whether the open to half-open transition has come
// due. Either lock is enough to read it.
func (cb *CircuitBreaker) recoveryDueLocked(now time.Time) bool {
	return cb.state == StateOpen && !cb.forced && !now.Before(cb.openedAt.Add(cb.timeout))
}

// recoverLocked moves an open circuit to half-open once its deadline has
// passed. Nothing schedules it - the first request or state read after the
// deadline applies it - so a circuit with no traffic keeps reporting open.
func (cb *CircuitBreaker) recoverLocked(now time.Time) {
	if !cb.recoveryDueLocked(now) {
		return
	}

	cb.state = StateHalfOpen
	cb.lastStateChange = now
	cb.failureCount.Store(0)
	cb.successCount.Store(0)
	cb.nextGenLocked()
}

// nextGenLocked starts a new generation, freeing every probe slot and leaving
// the admissions of the generation that just ended stale.
func (cb *CircuitBreaker) nextGenLocked() {
	cb.probes = nil
	cb.extraSlots = 0
	cb.neutralTime = 0
	cb.gen++
}

// openLocked opens the circuit on a fresh deadline; a forced open suspends
// recovery until the circuit is closed explicitly.
func (cb *CircuitBreaker) openLocked(now time.Time, forced bool) {
	cb.state = StateOpen
	cb.openedAt = now
	cb.lastStateChange = now
	cb.forced = forced
	cb.failureCount.Store(0)
	cb.nextGenLocked()
}

// closeLocked returns the circuit to normal operation.
func (cb *CircuitBreaker) closeLocked(now time.Time) {
	cb.state = StateClosed
	cb.lastStateChange = now
	cb.forced = false
	cb.openedAt = time.Time{}
	cb.failureCount.Store(0)
	cb.successCount.Store(0)
	if cb.interval > 0 {
		cb.expiry = now.Add(cb.interval)
	}
	cb.nextGenLocked()
}

// recordFailure counts a failure and opens the circuit if that was enough.
//
// A failure from a request the circuit has since moved past is ignored rather
// than treated as a failed probe. Ignoring it cannot make the circuit
// optimistic - only a success closes it, and those are matched the same way -
// while acting on it would end a trial that has not run and push the recovery
// deadline out again, so a backlog of stale failures could starve recovery
// indefinitely.
func (cb *CircuitBreaker) recordFailure(now time.Time, adm admission) {
	cb.mutex.Lock()
	defer cb.mutex.Unlock()

	cb.recoverLocked(now)

	if !adm.current(cb.gen) {
		return
	}

	switch cb.state {
	case StateHalfOpen:
		// One failure ends the trial.
		cb.openLocked(now, false)
	case StateClosed:
		cb.dropExpiredFailuresLocked(now)
		if int(cb.failureCount.Add(1)) >= cb.failureThreshold {
			cb.openLocked(now, false)
		}
	}
}

// recordSuccess counts a success and reports whether this one closed the
// circuit, so OnClose does not depend on a second state read that another
// request could win.
//
// Only a probe of the current half-open window vouches for recovery, by the
// same matching rule the failure path uses.
func (cb *CircuitBreaker) recordSuccess(now time.Time, adm admission) bool {
	// A closed circuit counts no successes. Without an Interval, one ends the
	// run of failures; with one, they age out instead. The read lock is enough:
	// no failure is counted meanwhile, and the load avoids a contended write.
	cb.mutex.RLock()
	closed := cb.state == StateClosed
	if closed && cb.interval <= 0 && adm.current(cb.gen) && cb.failureCount.Load() != 0 {
		cb.failureCount.Store(0)
	}
	cb.mutex.RUnlock()

	if closed {
		return false
	}

	cb.mutex.Lock()
	defer cb.mutex.Unlock()

	cb.recoverLocked(now)

	if cb.state != StateHalfOpen || !adm.current(cb.gen) {
		return false
	}
	if int(cb.successCount.Add(1)) < cb.successThreshold {
		return false
	}

	cb.closeLocked(now)
	return true
}

// recordNeutral adds a half-open slot when probes that say nothing about the
// service take up all of them: the first at once, another after each further
// Timeout they held them. Otherwise a client whose requests all end that way
// could keep everybody else out, and the circuit would never get its answer.
// That includes a probe that outlasted its slot: the next request of that
// client may have taken it over.
func (cb *CircuitBreaker) recordNeutral(now time.Time, adm admission) {
	if adm.state != StateHalfOpen {
		return
	}

	cb.mutex.Lock()
	defer cb.mutex.Unlock()

	if !adm.current(cb.gen) {
		return
	}
	cb.neutralTime += now.Sub(adm.at)
	full := len(cb.probes) >= cb.halfOpenMaxConcurrent+cb.extraSlots
	if full && (cb.extraSlots == 0 || cb.neutralTime >= cb.timeout) {
		cb.extraSlots++
		cb.neutralTime = 0
	}
}

// dropExpiredFailuresLocked forgets accumulated failures once the Interval
// window has elapsed, the boundary instant included.
func (cb *CircuitBreaker) dropExpiredFailuresLocked(now time.Time) {
	if cb.interval <= 0 || cb.expiry.After(now) {
		return
	}
	cb.failureCount.Store(0)
	cb.expiry = now.Add(cb.interval)
}

// stateAt reports the state at now, applying a due recovery first. The common
// case does not need the write lock.
func (cb *CircuitBreaker) stateAt(now time.Time) State {
	cb.mutex.RLock()
	state := cb.state
	due := cb.recoveryDueLocked(now)
	cb.mutex.RUnlock()

	if !due {
		return state
	}

	cb.mutex.Lock()
	defer cb.mutex.Unlock()
	cb.recoverLocked(now)
	return cb.state
}

// GetState returns the current state of the circuit breaker
func (cb *CircuitBreaker) GetState() State {
	return cb.stateAt(cb.clock())
}

// IsOpen returns true if the circuit is open
func (cb *CircuitBreaker) IsOpen() bool {
	return cb.GetState() == StateOpen
}

// Reset resets the circuit breaker to closed, ForceOpen included.
func (cb *CircuitBreaker) Reset() {
	cb.mutex.Lock()
	defer cb.mutex.Unlock()

	cb.closeLocked(cb.clock())
}

// ForceOpen forcibly opens the circuit regardless of failure count, and keeps
// it open: a forced-open circuit does not recover on its own when Timeout
// elapses, only when Reset or ForceClose is called.
func (cb *CircuitBreaker) ForceOpen() {
	cb.mutex.Lock()
	defer cb.mutex.Unlock()

	cb.openLocked(cb.clock(), true)
}

// ForceClose forcibly closes the circuit regardless of current state
func (cb *CircuitBreaker) ForceClose() {
	cb.mutex.Lock()
	defer cb.mutex.Unlock()

	cb.closeLocked(cb.clock())
}

// SetTimeout updates the timeout duration. A circuit that is already open
// recovers on the new deadline, since the deadline is derived, not scheduled.
func (cb *CircuitBreaker) SetTimeout(timeout time.Duration) {
	cb.mutex.Lock()
	defer cb.mutex.Unlock()

	cb.timeout = timeout
}

// Stop releases the circuit breaker's resources.
//
// Deprecated: recovery is derived from the clock rather than scheduled, so
// there is nothing to stop. This does nothing.
func (cb *CircuitBreaker) Stop() {}

// AllowRequest determines if a request is allowed based on circuit state.
//
// Deprecated: use Middleware, which admits, reports and releases as one
// operation. A slot taken here is held until ReleaseSemaphore returns it, the
// next state change reclaims it, or Timeout has passed since it was taken.
func (cb *CircuitBreaker) AllowRequest() (bool, State) {
	allowed, adm, _ := cb.admit(cb.clock())
	return allowed, adm.state
}

// ReleaseSemaphore releases a slot in the half-open semaphore.
//
// Deprecated: use Middleware. This releases a slot in the current half-open
// window, which is not necessarily the one it was taken in.
func (cb *CircuitBreaker) ReleaseSemaphore() {
	cb.mutex.Lock()
	defer cb.mutex.Unlock()

	if len(cb.probes) > 0 {
		cb.probes = slices.Delete(cb.probes, 0, 1)
	}
}

// ReportSuccess increments success count and closes circuit if threshold met.
//
// Deprecated: use Middleware, which reports the outcome of the request it
// admitted and runs OnClose when that success closes the circuit.
func (cb *CircuitBreaker) ReportSuccess() {
	// No admission to match, so the outcome applies to whatever state is
	// current - the behaviour this method has always had.
	cb.recordSuccess(cb.clock(), admission{any: true})
}

// ReportFailure increments failure count and opens circuit if threshold met.
//
// Deprecated: use Middleware, which reports the outcome of the request it
// admitted.
func (cb *CircuitBreaker) ReportFailure() {
	// As with ReportSuccess, there is no admission to match.
	cb.recordFailure(cb.clock(), admission{any: true})
}

// Metrics returns basic metrics about the circuit breaker
func (cb *CircuitBreaker) Metrics() fiber.Map {
	return fiber.Map{
		"state":            cb.GetState(),
		"failures":         cb.failureCount.Load(),
		"successes":        cb.successCount.Load(),
		"totalRequests":    cb.totalRequests.Load(),
		"rejectedRequests": cb.rejectedRequests.Load(),
	}
}

// GetStateStats returns detailed statistics about the circuit breaker.
//
// The state and the fields describing it are read under one lock, so a
// transition racing the read cannot pair the old state with the new
// timestamps.
func (cb *CircuitBreaker) GetStateStats() fiber.Map {
	now := cb.clock()

	cb.mutex.RLock()
	if !cb.recoveryDueLocked(now) {
		defer cb.mutex.RUnlock()
		return cb.statsLocked()
	}
	cb.mutex.RUnlock()

	cb.mutex.Lock()
	defer cb.mutex.Unlock()

	cb.recoverLocked(now)
	return cb.statsLocked()
}

// statsLocked builds the statistics map. Caller holds either lock.
func (cb *CircuitBreaker) statsLocked() fiber.Map {
	return fiber.Map{
		"state":            cb.state,
		"failures":         cb.failureCount.Load(),
		"successes":        cb.successCount.Load(),
		"totalRequests":    cb.totalRequests.Load(),
		"rejectedRequests": cb.rejectedRequests.Load(),
		"lastStateChange":  cb.lastStateChange,
		"openDuration":     cb.timeout,
		"failureThreshold": cb.failureThreshold,
		"successThreshold": cb.successThreshold,
		"expiry":           cb.expiry,
	}
}

// HealthHandler returns a Fiber handler for checking circuit breaker status
func (cb *CircuitBreaker) HealthHandler() fiber.Handler {
	return func(c fiber.Ctx) error {
		state := cb.GetState()

		data := fiber.Map{
			"state":   state,
			"healthy": state == StateClosed,
		}

		if state == StateOpen {
			return c.Status(fiber.StatusServiceUnavailable).JSON(data)
		}

		return c.JSON(data)
	}
}
