---
id: failsafe
---

# Failsafe

![Release](https://img.shields.io/github/v/tag/gofiber/contrib?filter=*failsafe*)
[![Discord](https://img.shields.io/discord/704680098577514527?style=flat&label=%F0%9F%92%AC%20discord&color=00ACD7)](https://gofiber.io/discord)
![Test](https://github.com/gofiber/contrib/workflows/Test%20Failsafe/badge.svg)

Overload protection for [Fiber](https://github.com/gofiber/fiber) with [failsafe-go](https://github.com/failsafe-go/failsafe-go) policies. One middleware runs an adaptive limiter, a bulkhead, a rate limiter, and an adaptive throttler or a circuit breaker, always in a safe order.

**Compatible with Fiber v3.**

## Go version support

We only support the latest two versions of Go. Visit [https://go.dev/doc/devel/release](https://go.dev/doc/devel/release) for more information.

## Install

```sh
go get -u github.com/gofiber/fiber/v3
go get -u github.com/gofiber/contrib/v3/failsafe
```

## Signature

```go
failsafe.New(config failsafe.Config) fiber.Handler
```

`New` panics if the config has no policy, or if it has both an `AdaptiveThrottler` and a `CircuitBreaker`. Those two do the same job, and the outer one would count the inner one's refusals as failures.

## Config

Build the policies with failsafe-go's own builders, and set one field for each.

| Property | Type | Description | Default |
|:---------|:-----|:------------|:--------|
| Next | `func(fiber.Ctx) bool` | Skips the middleware when it returns true. | `nil` |
| RateLimiter | `ratelimiter.RateLimiter[any]` | Limits how often requests start. | `nil` |
| Bulkhead | `bulkhead.Bulkhead[any]` | Limits how many requests run at once. | `nil` |
| AdaptiveLimiter | `failsafe.AdaptiveLimiter` | Limits how many requests run at once, and learns the limit from how long successful requests take. Accepts an `adaptivelimiter.AdaptiveLimiter[any]` or an `adaptivelimiter.PriorityLimiter[any]`. | `nil` |
| AdaptiveThrottler | `adaptivethrottler.AdaptiveThrottler[any]` | Refuses a growing share of requests as more of them fail. Doesn't accept failsafe-go's prioritized throttler yet. | `nil` |
| CircuitBreaker | `circuitbreaker.CircuitBreaker[any]` | Refuses every request for a while after too many failed. | `nil` |
| IsFailure | `func(fiber.Ctx, error) bool` | Reports whether a request failed, for `AdaptiveThrottler` and `CircuitBreaker`. | A 5xx status except 501. An error counts as the status that Fiber's default `ErrorHandler` gives it, but input that doesn't bind as a 400 |
| Priority | `func(fiber.Ctx) priority.Priority` | Sets the request's priority, for a prioritized `AdaptiveLimiter`. | `nil` |
| UsageTracker | `priority.UsageTracker` | The tracker of the `AdaptiveLimiter`'s prioritizer, if it has one. | `nil` |
| OnReject | `func(fiber.Ctx, error) error` | Answers a refused request. Returning `nil` without writing a response sends an empty `200`. | `429` for the rate limiter, `503` for the rest |

Two `failsafe.New` calls with the same policy share its limits. Servers don't share them, and neither do prefork children.

This package has the same name as failsafe-go's root package, which you only need to write listeners such as `OnFull`. Import one of the two under another name then.

## Default Config

```go
var ConfigDefault = Config{
	IsFailure: func(c fiber.Ctx, err error) bool {
		// True for a 5xx status except 501. An error counts as the status that
		// Fiber answers it with by default, but input that doesn't bind as a 400.
	},
	OnReject: func(_ fiber.Ctx, err error) error {
		// fiber.ErrTooManyRequests for the rate limiter,
		// fiber.ErrServiceUnavailable for the rest.
	},
}
```

It has no policy, so `New` doesn't accept it as it is. Your own functions can call the ones in it, as the last example does.

## Examples

### Protect an app, and stop calling a dependency that fails

```go
package main

import (
	"log"
	"time"

	"github.com/failsafe-go/failsafe-go/adaptivelimiter"
	"github.com/failsafe-go/failsafe-go/circuitbreaker"
	"github.com/gofiber/contrib/v3/failsafe"
	"github.com/gofiber/fiber/v3"
)

func main() {
	app := fiber.New()

	app.Use(failsafe.New(failsafe.Config{
		// Learns how many requests the app can run at once: 20 to 1,000, starting at 100.
		AdaptiveLimiter: adaptivelimiter.NewBuilder[any]().WithLimits(20, 1000, 100).Build(),
		Next: func(c fiber.Ctx) bool {
			return c.Path() == "/healthz"
		},
	}))

	// Opens when at least half of 20 or more payments fail within 10 seconds.
	payments := circuitbreaker.NewBuilder[any]().
		WithFailureRateThreshold(0.5, 20, 10*time.Second).
		WithDelay(5 * time.Second).
		Build()

	app.Post("/pay", failsafe.New(failsafe.Config{CircuitBreaker: payments}), func(c fiber.Ctx) error {
		return c.SendString("paid")
	})

	log.Fatal(app.Listen(":3000"))
}
```

### Refuse low-priority requests first

```go
package main

import (
	"context"
	"log"
	"time"

	"github.com/failsafe-go/failsafe-go/adaptivelimiter"
	"github.com/failsafe-go/failsafe-go/priority"
	"github.com/gofiber/contrib/v3/failsafe"
	"github.com/gofiber/fiber/v3"
)

func main() {
	app := fiber.New()

	prioritizer := adaptivelimiter.NewPrioritizer()
	// Calibrations decide which priorities to refuse. Without them, priorities do nothing.
	ctx, stop := context.WithCancel(context.Background())
	prioritizer.ScheduleCalibrations(ctx, 50*time.Millisecond)
	app.Hooks().OnPreShutdown(func() error { stop(); return nil })

	app.Use(failsafe.New(failsafe.Config{
		AdaptiveLimiter: adaptivelimiter.NewBuilder[any]().
			WithLimits(20, 1000, 100).
			WithQueueing(2, 10).
			WithMaxWaitTime(time.Second).
			BuildPrioritized(prioritizer),
		// From the route or the app's own authentication, not a header the client controls.
		Priority: func(c fiber.Ctx) priority.Priority {
			if c.Path() == "/checkout" {
				return priority.High
			}
			return priority.Low
		},
	}))

	app.Get("/", func(c fiber.Ctx) error {
		return c.SendString("Hello, World!")
	})

	log.Fatal(app.Listen(":3000"))
}
```

### Choose what counts as a failure

```go
package main

import (
	"database/sql"
	"errors"
	"log"
	"time"

	"github.com/failsafe-go/failsafe-go/circuitbreaker"
	"github.com/gofiber/contrib/v3/failsafe"
	"github.com/gofiber/fiber/v3"
)

func main() {
	app := fiber.New(fiber.Config{
		ErrorHandler: func(c fiber.Ctx, err error) error {
			if errors.Is(err, sql.ErrNoRows) {
				err = fiber.ErrNotFound
			}
			return fiber.DefaultErrorHandler(c, err)
		},
	})

	app.Use(failsafe.New(failsafe.Config{
		CircuitBreaker: circuitbreaker.NewBuilder[any]().
			WithFailureRateThreshold(0.5, 20, 10*time.Second).
			WithDelay(5 * time.Second).
			Build(),
		IsFailure: func(c fiber.Ctx, err error) bool {
			// The ErrorHandler above answers this error with a 404.
			return !errors.Is(err, sql.ErrNoRows) && failsafe.ConfigDefault.IsFailure(c, err)
		},
	}))

	app.Get("/users/:id", func(fiber.Ctx) error {
		return sql.ErrNoRows // As a query for an unknown user would.
	})

	log.Fatal(app.Listen(":3000"))
}
```

## How it works

### The order is fixed

A request meets the policies in this order. The first one to refuse it hands it to `OnReject`, and the handler never runs.

1. **Rate limiter.** It comes first, so a request that waits for its turn doesn't hold a slot.
2. **Bulkhead.** It comes before the adaptive limiter, so waiting for a slot doesn't look like a slow handler.
3. **Adaptive limiter.** It comes before the last step, which would otherwise count its refusals as failures.
4. **Adaptive throttler or circuit breaker.** It comes last, so it only sees what the handler did.

A wrong order is costly. In a test, a breaker outside the adaptive limiter counted the limiter's refusals as failures and stayed open 93% of the time. A healthy but overloaded handler fell from 486 to 46 requests/s.

### What the adaptive limiter learns from

It learns only from requests that succeeded: not refused, no error returned, and a status below 400. Refusals and quick errors are over in microseconds, so hardly any run at once, and the limit would shrink to match.

In a test, a limiter that learned from everything refused 85% of healthy requests in the first minute after a two-minute outage. One that learned only from successes refused none.

The limiter charges only those requests to their user, too. If its prioritizer has a `UsageTracker`, set it in the config as well, and `failsafe` charges the rest. Without that, a user whose requests all fail looks idle, and under overload the others are refused first.

### What counts as a failure

Only the throttler and the breaker care whether a request failed. Everything that isn't a failure counts as a success, so a 404 can help close a half-open breaker.

- By default, a 501 and input that doesn't bind are no failures, because the request caused them. Fiber answers a `Content-Encoding` that it can't decode with a 501. A bind error joined with any other error is judged by that one.
- `IsFailure` gets the handler's own error, before the app's `ErrorHandler` answers it. A middleware in between that answers errors itself, such as core's `logger`, leaves it only the status.
- Set your own rules there, not on a policy's builder. The policy decides after `IsFailure`, so `HandleErrors` can only narrow it. `HandleIf` and `HandleResult` also see every success, as a nil result and a nil error.
- For a handler that core's `timeout` gave up on, it always gets `fiber.ErrServiceUnavailable`, even if `OnTimeout` picked another status. The handler may still be running then, so read `c` only when there is no error.
- A handler can also return a timeout error itself, for example when its own shorter deadline ends. `IsFailure` then gets only what `OnTimeout` made of it, so a 408 is not a failure. Answer with a 5xx in `OnTimeout`, count the 408 in `IsFailure`, or add `timeout` before `failsafe`.
- A panic is a failure, and it frees every slot that the request held. `IsFailure` is not asked, unless `recover` runs between `failsafe` and the handler and makes it an error.

### What happens to refused requests

- `OnReject` gets failsafe-go's error, so `errors.Is(err, circuitbreaker.ErrOpen)` works. If the request's context ended while it waited, `OnReject` gets the context's error.
- By default the refusal goes to the app's `ErrorHandler`, like any other error. There is no `Retry-After` header, because only the breaker knows when to try again.
- A refused request carries `Cache-Control: no-store` unless the handler sets another value.
- `OnReject` can call `c.Next()` to let the request through, for example to log what a new limit would refuse before you enforce it.

### Using more than one

An outer `failsafe` counts a refusal by an inner one as a success, not as a failure. A flood of refusals can still hide real failures from an outer breaker, so put the breaker in the same config as the limits, or further in.

Give a limit that you only try out a `failsafe` of its own, and add it before the others. The requests that it lets through skip the other policies in its own config, and an outer `failsafe` counts them as successes even if the handler fails.

### Which requests skip the policies

Only those for which `Next` returns true.

Fiber also runs `Use` middleware and handlers for a request that its server refuses, such as one over `BodyLimit`. That request meets the policies like any other, but it is never a failure. Behind `adaptor.FiberApp`, the same goes for a request without a route, if an earlier middleware set an error status.

## When to use something else

- **A limit per client.** `RateLimiter` is one bucket for everyone, so a single client can use it up. Core's [`limiter`](https://docs.gofiber.io/middleware/limiter) counts per IP or per key.
- **Only a circuit breaker.** [`circuitbreaker`](../circuitbreaker/README.md) needs no further dependency.
- **Refusing by CPU load.** That is [`loadshed`](../loadshed/README.md).
- **Retries and hedges.** They are left out on purpose, as they would run a handler more than once for one request. For outgoing requests, use the retries of Fiber's client.

## Limits

- **Streams and WebSockets.** A request stops counting when its handler returns, which is before a stream or a WebSocket ends. With a bulkhead of 1, five streams ran at once, and so did five hijacked connections, which is how WebSockets work.
- **Core's `timeout`.** A handler that it gave up on stops counting too, even while it keeps running. With a bulkhead of 1, three of them ran at once. Add `timeout` before `failsafe` to hold the slot until the handler is really done.
- **Handlers that hang.** A half-open breaker lets a few trial requests in and refuses everyone else until those are done, however long they take. Give every call that a handler makes a deadline.
- **Slow clients.** With `StreamRequestBody`, a request holds its slot while the handler waits for the client to send the body. Set `ReadTimeout` to limit that, below the `timeout` if you use one, because a request that timed out is a failure. For a trial request, `failsafe` waits for the body first, but only for the start of a large one.
- **`c.RestartRouting`.** It runs the middleware again while the first run still holds its slot. The request then needs a second slot, and with queueing on it can end up waiting for itself. Restart the routing in a middleware before `failsafe`, or skip the second run with `Next`.
- **`loadshed`, `cache` and `idempotency`.** Add them before `failsafe`. After it, the throttler or breaker counts each 5xx that they answer without the handler as a failure: `loadshed`'s 503, `cache`'s 504 for `only-if-cached`, and a 5xx that `idempotency` sends again. The last two store an answer that `OnReject` writes, so let it return an error.
- **Errors that the app answers with a 4xx.** "Not found" errors and a validator's own errors count as failures, because the app's `ErrorHandler` only runs after `failsafe`. Exclude them with `IsFailure`.
- **Mixed routes.** An adaptive limiter learns one normal response time. Routes with very different speeds need a limiter each.
- **Defaults of the builders.** `adaptivelimiter.NewWithDefaults` starts at 20 requests at once and stops at 200. In a test, a healthy app that needed 100 at once refused half its requests in the first minute. Quiet traffic also shrinks the limit, down to 5 when requests come one at a time, so set all three with `WithLimits(min, max, initial)`. `circuitbreaker.NewWithDefaults` opens after a single failure and stays open for a minute.
- **Waiting.** Once queueing is on, requests wait as long as it takes unless `WithMaxWaitTime` is set, even after the client has left. Prioritized limiters always queue. Keep the wait below a `timeout` in front of `failsafe`: the rate limiter doesn't take back the permit of a wait that was cut short.
- **Adaptive limiter and deadlines.** Requests that time out teach it nothing. If an overload shows only as timeouts, the limit stays where it is until requests succeed again. Pick a maximum at which requests still finish before the deadline.
- **Priorities need `ScheduleCalibrations`.** Without it they do nothing, and limiters that share a prioritizer refuse nothing at all. In a test, 56% of high-priority and 55% of low-priority requests got through, against 98% and 12% with it.
- **Priorities need tuning.** With failsafe-go's default queue, 38% of high-priority and 30% of low-priority requests got through. With `WithQueueing(2, 10)` it was 100% and 41%, and p99 rose from 128 to about 230 ms. Both were calibrated every 50 ms.
- **Cost.** One or two policies add about 0.6 to 1.5 µs and 20 to 39 allocations per request.
- **Versions.** failsafe-go is still pre-1.0, and its types are part of `Config`, so its breaking changes become ours. This module stays on v0.x until failsafe-go reaches 1.0.
