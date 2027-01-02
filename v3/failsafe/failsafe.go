// Package failsafe protects Fiber handlers from overload with failsafe-go policies.
package failsafe

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"time"

	failsafego "github.com/failsafe-go/failsafe-go"
	"github.com/failsafe-go/failsafe-go/circuitbreaker"
	"github.com/failsafe-go/failsafe-go/priority"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
)

// refusedKey marks a refused request in c.Locals, for a failsafe around this one.
type refusedKey struct{}

// errServerStatus stands in for the error of a handler that wrote a failing status and returned nil.
var errServerStatus = errors.New("failsafe middleware: the handler answered with a failing status")

// New returns a middleware that runs the policies in config before the next handler.
// It panics if config has no policy, or both an AdaptiveThrottler and a CircuitBreaker.
func New(config Config) fiber.Handler {
	cfg := configDefault(config)
	outer, inner := executors(&cfg)

	return func(c fiber.Ctx) error {
		if c.Locals(refusedKey{}) != nil {
			c.Locals(refusedKey{}, nil) // from an earlier run of a request that is retried
		}
		if cfg.Next != nil && cfg.Next(c) {
			return c.Next()
		}

		unread := unreadable(c)
		ctx := c.Context()
		if cfg.Priority != nil {
			ctx = priority.ContextWithPriority(ctx, cfg.Priority(c))
			c.SetContext(ctx)
		}

		var ran, panicked, succeeded bool
		var handlerErr, refusal error
		var admitted circuitbreaker.State
		defer func() {
			if panicked && !unread {
				countPanic(&cfg, admitted)
			}
		}()

		// A copy, as a usage tracker keeps it and the original may be in memory that Fiber reuses.
		user := utils.CopyString(priority.UserFromContext(ctx))

		outerCtx, forget := ctx, func() {}
		if cfg.AdaptiveLimiter != nil {
			if user != "" {
				outerCtx = priority.ContextWithUser(ctx, user)
			}
			outerCtx, forget = context.WithCancel(outerCtx)
			defer forget()
		}
		err := run(outerCtx, outer, func() (any, error) {
			started := time.Now()
			defer func() {
				if succeeded && ctx.Err() == nil {
					return // the adaptive limiter learns from it, and charges its user
				}
				forget() // it drops the timing of a cancelled request, but also the usage
				if cfg.UsageTracker != nil && user != "" {
					cfg.UsageTracker.RecordUsage(user, time.Since(started).Nanoseconds())
				}
			}()
			if refusal = awaitBody(c, cfg.CircuitBreaker); refusal != nil {
				return nil, nil
			}
			refusal = run(ctx, inner, func() (any, error) {
				if cfg.CircuitBreaker != nil {
					admitted = cfg.CircuitBreaker.State()
				}
				ran, panicked = true, true
				handlerErr = c.Next()
				panicked = false
				err, refused := outcome(c, handlerErr)
				if refused || unread { // not the handler's doing
					return nil, nil
				}
				succeeded = err == nil && c.Response().StatusCode() < fiber.StatusBadRequest
				if !cfg.IsFailure(c, err) {
					return nil, nil
				}
				return nil, cmp.Or(err, errServerStatus)
			})
			return nil, nil
		})
		if ran {
			return handlerErr // Fiber gets the handler's own error, unchanged
		}
		// The answer is about the load at this moment, so a cache must not serve it later.
		c.Set(fiber.HeaderCacheControl, "no-store")
		err = cfg.OnReject(c, cmp.Or(refusal, err))
		if !timedOut(c) && !c.IsAbandoned() { // OnReject may have called c.Next
			c.Locals(refusedKey{}, true)
		}
		return err
	}
}

func configDefault(cfg Config) Config {
	if cfg.AdaptiveThrottler != nil && cfg.CircuitBreaker != nil {
		panic("failsafe middleware: set AdaptiveThrottler or CircuitBreaker, not both")
	}
	if cfg.IsFailure == nil {
		cfg.IsFailure = ConfigDefault.IsFailure
	}
	if cfg.OnReject == nil {
		cfg.OnReject = ConfigDefault.OnReject
	}
	return cfg
}

// executors returns one for the policies that decide when a request may start and
// one for those that watch how it ended. Either is nil if it has no policy.
func executors(cfg *Config) (outer, inner failsafego.Executor[any]) {
	var gates []failsafego.Policy[any]
	if cfg.RateLimiter != nil {
		gates = append(gates, cfg.RateLimiter)
	}
	if cfg.Bulkhead != nil {
		gates = append(gates, cfg.Bulkhead)
	}
	if cfg.AdaptiveLimiter != nil {
		gates = append(gates, cfg.AdaptiveLimiter)
	}
	if len(gates) > 0 {
		outer = failsafego.With(gates...)
	}
	switch {
	case cfg.AdaptiveThrottler != nil:
		inner = failsafego.With[any](cfg.AdaptiveThrottler)
	case cfg.CircuitBreaker != nil:
		inner = failsafego.With[any](cfg.CircuitBreaker)
	}
	if outer == nil && inner == nil {
		panic("failsafe middleware: set at least one policy")
	}
	return outer, inner
}

// run calls fn through executor, or directly if there is none.
func run(ctx context.Context, executor failsafego.Executor[any], fn func() (any, error)) error {
	if executor == nil {
		_, err := fn()
		return err
	}
	_, err := executor.WithContext(ctx).Get(fn)
	return err
}

// countPanic records a request whose handler panicked as a failure, which a policy does not do:
// it only frees the permit. Like other outcomes, a panic does not count if the breaker has left
// the state that admitted the request. If it has come back to that state, a late one does count:
// failsafe-go tells the two apart, but does not show it. Catching the panic to have failsafe-go
// count it would cost the handler's part of the stack trace that recover prints.
func countPanic(cfg *Config, admitted circuitbreaker.State) {
	if cfg.AdaptiveThrottler != nil {
		cfg.AdaptiveThrottler.RecordFailure()
	}
	if b := cfg.CircuitBreaker; b != nil && b.State() == admitted && b.TryAcquirePermit() {
		b.RecordFailure() // frees the permit again
	}
}

// awaitBody waits for the body of a request that may become a trial of a half-open breaker, and
// returns ErrOpen if it does not arrive. A trial keeps its permit until the handler returns, and
// with StreamRequestBody the handler waits for a client that may never send the rest.
func awaitBody(c fiber.Ctx, breaker circuitbreaker.CircuitBreaker[any]) error {
	body := c.Request().BodyStream()
	if breaker == nil || body == nil || breaker.IsClosed() {
		return nil
	}
	if breaker.RemainingDelay() > 0 {
		return circuitbreaker.ErrOpen
	}
	if _, ok := body.(io.Closer); ok {
		return nil // not the server's own stream, and putting it back would close it
	}
	// What arrives is kept in memory, so the handler waits for the rest of a large body itself.
	// The extra byte is enough for c.Body to see that a body is over BodyLimit.
	limit := min(c.App().Config().BodyLimit, fiber.DefaultBodyLimit) + 1
	var head bytes.Buffer
	if _, err := io.CopyN(&head, body, int64(limit)); err != nil && !errors.Is(err, io.EOF) {
		return circuitbreaker.ErrOpen
	}
	c.Request().SetBodyStream(io.MultiReader(&head, body), c.Request().Header.ContentLength())
	return nil
}

// outcome returns the error to judge the request by, and whether a failsafe further in refused it.
func outcome(c fiber.Ctx, handlerErr error) (err error, refused bool) {
	if timedOut(c) {
		return fiber.ErrServiceUnavailable, false // even if OnTimeout answers with a 4xx
	}
	if c.IsAbandoned() {
		return handlerErr, false // an event stream is open, and may still be using c
	}
	return handlerErr, c.Locals(refusedKey{}) != nil
}

// timedOut reports whether timeout.New gave up on the handler, which may still be using c.
func timedOut(c fiber.Ctx) bool {
	if c.RequestCtx().LastTimeoutErrorResponse() == nil {
		return false
	}
	c.Abandon() // an app that is run by hand on this RequestCtx has only abandoned a Ctx of its own
	return true
}

// unreadable reports a request that Fiber's server could not read. Fiber still runs Use
// middleware for it, with the status already set and no route, on a RequestCtx of its own.
// That one has no number, while the server numbers a connection's requests from one.
func unreadable(c fiber.Ctx) bool {
	return c.Response().StatusCode() >= fiber.StatusBadRequest &&
		c.RequestCtx().ConnRequestNum() == 0 && c.Endpoint() == nil
}
