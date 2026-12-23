package failsafe

import (
	"errors"

	failsafego "github.com/failsafe-go/failsafe-go"
	"github.com/failsafe-go/failsafe-go/adaptivelimiter"
	"github.com/failsafe-go/failsafe-go/adaptivethrottler"
	"github.com/failsafe-go/failsafe-go/bulkhead"
	"github.com/failsafe-go/failsafe-go/circuitbreaker"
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

	// OnReject answers a refused request. err is the error of the policy that refused
	// it, or of the request's context if that ended first. Returning nil without
	// writing a response sends an empty 200.
	//
	// Optional. Default: ConfigDefault.OnReject, which returns
	// fiber.ErrTooManyRequests for the rate limiter and fiber.ErrServiceUnavailable
	// for the rest.
	OnReject func(c fiber.Ctx, err error) error
}

// ConfigDefault is the default config. It has no policy, so it is only good for
// calling its functions from your own.
var ConfigDefault = Config{
	OnReject: func(_ fiber.Ctx, err error) error {
		if errors.Is(err, ratelimiter.ErrExceeded) {
			return fiber.ErrTooManyRequests
		}
		return fiber.ErrServiceUnavailable
	},
}
