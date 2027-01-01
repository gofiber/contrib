package failsafe

import (
	"errors"
	"slices"

	failsafego "github.com/failsafe-go/failsafe-go"
	"github.com/failsafe-go/failsafe-go/adaptivelimiter"
	"github.com/failsafe-go/failsafe-go/adaptivethrottler"
	"github.com/failsafe-go/failsafe-go/bulkhead"
	"github.com/failsafe-go/failsafe-go/circuitbreaker"
	"github.com/failsafe-go/failsafe-go/priority"
	"github.com/failsafe-go/failsafe-go/ratelimiter"
	"github.com/gofiber/fiber/v3"
)

// AdaptiveLimiter is an adaptivelimiter.AdaptiveLimiter[any] or an
// adaptivelimiter.PriorityLimiter[any] from failsafe-go.
type AdaptiveLimiter interface {
	failsafego.Policy[any]
	adaptivelimiter.Metrics
}

// Config defines the config for the middleware. It needs at least one policy.
type Config struct {
	// Next skips the middleware when it returns true.
	//
	// Optional. Default: nil
	Next func(c fiber.Ctx) bool

	// RateLimiter limits how often requests start.
	//
	// Optional. Default: nil
	RateLimiter ratelimiter.RateLimiter[any]

	// Bulkhead limits how many requests run at once.
	//
	// Optional. Default: nil
	Bulkhead bulkhead.Bulkhead[any]

	// AdaptiveLimiter limits how many requests run at once, and learns the limit
	// from how long successful requests take.
	//
	// Optional. Default: nil
	AdaptiveLimiter AdaptiveLimiter

	// AdaptiveThrottler refuses a growing share of requests as more of them fail.
	// It cannot be combined with CircuitBreaker.
	//
	// Optional. Default: nil
	AdaptiveThrottler adaptivethrottler.AdaptiveThrottler[any]

	// CircuitBreaker refuses every request for a while after too many failed.
	// It cannot be combined with AdaptiveThrottler.
	//
	// Optional. Default: nil
	CircuitBreaker circuitbreaker.CircuitBreaker[any]

	// IsFailure reports whether a request failed, for AdaptiveThrottler and
	// CircuitBreaker. It gets the handler's own error, before the app's ErrorHandler.
	// If core's timeout gave up on a handler, err is always fiber.ErrServiceUnavailable.
	// The handler may still be using c then, so read c only if err is nil. If the handler
	// returned a timeout error in time, IsFailure gets what OnTimeout made of it.
	// It is not asked about a panic that passes the middleware, which is a failure.
	//
	// Optional. Default: ConfigDefault.IsFailure, which counts a 5xx status except 501.
	// An error counts as the status that Fiber answers it with by default, but input
	// that does not bind as a 400.
	IsFailure func(c fiber.Ctx, err error) bool

	// Priority sets the request's priority, for a prioritized AdaptiveLimiter.
	// Handlers can read it from c.Context().
	//
	// Optional. Default: nil
	Priority func(c fiber.Ctx) priority.Priority

	// UsageTracker is the tracker of AdaptiveLimiter's prioritizer, if it has one. The limiter
	// charges users only for requests that succeed, so the middleware charges them for the rest.
	// A request names its user with priority.ContextWithUser.
	//
	// Optional. Default: nil
	UsageTracker priority.UsageTracker

	// OnReject answers a refused request. err is the error of the policy that refused
	// it, or of the request's context if that ended first. Returning nil without
	// writing a response sends an empty 200.
	//
	// It can let the request through with c.Next, past the other policies in this config.
	// A failsafe around this one then counts a success, even if the handler fails.
	//
	// Optional. Default: ConfigDefault.OnReject, which returns
	// fiber.ErrTooManyRequests for the rate limiter and fiber.ErrServiceUnavailable
	// for the rest.
	OnReject func(c fiber.Ctx, err error) error
}

// ConfigDefault is the default config. It has no policy, so it is only good for
// calling its functions from your own.
var ConfigDefault = Config{
	IsFailure: func(c fiber.Ctx, err error) bool {
		status := outcomeStatus(c, err)
		// A 501 turns down what the client asked for, such as a Content-Encoding that Fiber cannot decode.
		return status >= fiber.StatusInternalServerError && status != fiber.StatusNotImplemented
	},
	OnReject: func(_ fiber.Ctx, err error) error {
		if errors.Is(err, ratelimiter.ErrExceeded) {
			return fiber.ErrTooManyRequests
		}
		return fiber.ErrServiceUnavailable
	},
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

// isRequestBindError reports whether err holds nothing but request input that does not bind.
// A response header that does not bind is the app's mistake.
func isRequestBindError(err error) bool {
	switch e := err.(type) {
	case *fiber.BindError:
		return e.Source != fiber.BindSourceRespHeader
	case interface{ Unwrap() error }:
		return isRequestBindError(e.Unwrap())
	case interface{ Unwrap() []error }:
		errs := e.Unwrap()
		return len(errs) > 0 && !slices.ContainsFunc(errs, func(err error) bool { return !isRequestBindError(err) })
	default:
		return false
	}
}
