package failsafe

import (
	"errors"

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
	//
	// Optional. Default: ConfigDefault.IsFailure, which counts a 5xx status and any
	// error except a *fiber.Error below 500 and a *fiber.BindError.
	IsFailure func(c fiber.Ctx, err error) bool

	// Priority sets the request's priority, for a prioritized AdaptiveLimiter.
	// Handlers can read it from c.Context().
	//
	// Optional. Default: nil
	Priority func(c fiber.Ctx) priority.Priority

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
		if err == nil {
			return c.Response().StatusCode() >= fiber.StatusInternalServerError
		}
		// A request that does not bind is the client's mistake, a response header is the app's.
		if bindErr, ok := errors.AsType[*fiber.BindError](err); ok {
			return bindErr == nil || bindErr.Source == fiber.BindSourceRespHeader
		}
		if fiberErr, ok := errors.AsType[*fiber.Error](err); ok {
			return fiberErr == nil || fiberErr.Code >= fiber.StatusInternalServerError
		}
		return true
	},
	OnReject: func(_ fiber.Ctx, err error) error {
		if errors.Is(err, ratelimiter.ErrExceeded) {
			return fiber.ErrTooManyRequests
		}
		return fiber.ErrServiceUnavailable
	},
}
