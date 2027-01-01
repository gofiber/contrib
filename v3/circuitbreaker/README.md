---
id: circuitbreaker
---

# Circuit Breaker

![Release](https://img.shields.io/github/v/tag/gofiber/contrib?filter=*circuitbreaker*)
[![Discord](https://img.shields.io/discord/704680098577514527?style=flat&label=%F0%9F%92%AC%20discord&color=00ACD7)](https://gofiber.io/discord)
![Test](https://github.com/gofiber/contrib/workflows/Test%20CircuitBreaker/badge.svg)

A **Circuit Breaker** is a software design pattern used to prevent system failures when a service is experiencing high failures or slow responses. It helps improve system resilience by **stopping requests** to an unhealthy service and **allowing recovery** once it stabilizes.

**Compatible with Fiber v3.**

## Go version support

We only support the latest two versions of Go. Visit [https://go.dev/doc/devel/release](https://go.dev/doc/devel/release) for more information.

## How It Works

1. **Closed State:**  
   - Requests are allowed to pass normally.  
   - Failures are counted.  
   - If failures reach a defined **threshold**, the circuit switches to **Open** state.  
   - A success starts the count over, unless an `Interval` is set.  

2. **Open State:**  
   - Requests are **blocked immediately** to prevent overload.  
   - The circuit stays open for a **timeout period** before moving to **Half-Open**.  
   - Recovery is derived from the clock rather than scheduled in the background, so it is
     applied by the first request or state read that arrives after the timeout has elapsed.
     A circuit with no traffic keeps reporting `open` until something asks.  

3. **Half-Open State:**  
   - Allows a limited number of requests to test service recovery.  
   - `HalfOpenMaxConcurrent` bounds how many of those probes run at once; the rest are
     refused by `OnHalfOpen`.  
   - A probe holds its slot for `Timeout` at most. Each slot expires on its own, after which
     the next request is admitted as a probe in its place, so a probe that never finishes
     cannot keep the circuit half-open. The outcome of a late probe still counts if the
     circuit is still in the same half-open state when it finishes.  
   - If enough requests **succeed** (`SuccessThreshold`), the circuit resets to **Closed**.  
   - If a single request **fails**, the circuit returns to **Open**.

Client errors are **neutral** in every state: a request that `IsFailure` does not count
and that ends with a 4xx status (a returned `*fiber.Error` below 500, such as a route miss
or `fiber.ErrBadRequest`, or a 4xx response status) counts neither as a failure nor as a
success. In half-open it gives its probe slot back, so the next request probes instead. When
neutral probes take up every slot, one more request may probe right away, and another at least
every `Timeout`, so a client whose requests all end this way cannot keep the others out.
A 501, Fiber's answer to a `Content-Encoding` it cannot decode, is neutral too.
A `*fiber.BindError` from binding the request (not `RespHeader`), custom binders included, is
neutral too, although the default error handler answers it with 500. That holds when it is
returned as is, wrapped with `%w`, or joined (`errors.Join`) with other request bind errors only;
joined with any other error it counts like that error. A custom binder that fails on a
dependency should return a 5xx `*fiber.Error`, so that the failure still counts. Other errors a
client can cause, such as struct validator or `c.FormFile` errors, still count as failures; to
make them neutral, return a 4xx `*fiber.Error` for them (from the validator, for example). An
`IsFailure` that does not count them makes them successes instead.

A request Fiber's server refused before routing, such as a connection reset before the request
arrived, is neutral whatever its status: no route runs for it, and `IsFailure` is not asked.
It is recognised by an error status already set on a request no route handler serves
(`c.Endpoint()` is nil), which includes paths only `Use` middleware such as `proxy.Balancer` or
`static` answers. A middleware placed before this one that sets a 4xx or 5xx status and calls
`Next` makes such a request neutral whatever a later handler answers, and one that resets the
status below 400 makes a refused request count, so register the circuit breaker before them.

A request whose handler panicked is a failure, and `IsFailure` is not asked. So is one that timed
out, whatever it was answered with, because the handler may still be using `c`. Register
`timeout.New` behind the circuit breaker, on the route: in front of it, time lost before the
breaker counts as well. A handler that returns a timeout error before the deadline is judged by
what `OnTimeout` makes of it, so answer with a 5xx there.

A request that comes back while it is being served, through `c.RestartRouting` or because the same
circuit breaker is registered twice, is admitted and judged once.

Register `cache` and `idempotency` before the circuit breaker. Behind it, a 5xx they answer without
the handler counts as a failure: `cache`'s 504 for `only-if-cached`, or an answer `idempotency`
repeats. In front of it, `idempotency` stores what `OnOpen` and `OnHalfOpen` write and repeats it
after the circuit has closed, so let them return an error instead.

## Benefits of Using a Circuit Breaker

✅ **Prevents cascading failures** in microservices.  
✅ **Improves system reliability** by avoiding repeated failed requests.  
✅ **Reduces load on struggling services** and allows recovery.  

## Install

```bash
go get -u github.com/gofiber/fiber/v3
go get -u github.com/gofiber/contrib/v3/circuitbreaker
```

## Signature

```go
// Build a circuit breaker, then mount it in front of the routes it protects.
circuitbreaker.New(config circuitbreaker.Config) *circuitbreaker.CircuitBreaker
circuitbreaker.Middleware(cb *circuitbreaker.CircuitBreaker) fiber.Handler
```

`Middleware` admits a request, runs the handler chain, reports the outcome and releases
the half-open slot it took, so none of that has to be paired up by hand. `AllowRequest`,
`ReleaseSemaphore`, `ReportSuccess` and `ReportFailure` remain available for callers that
already drive the circuit themselves, but they are **deprecated**: a half-open slot taken
through `AllowRequest` is held until `ReleaseSemaphore` returns it, the next state change
reclaims it, or `Timeout` has passed since it was taken.

## Config

| Property | Type | Description | Default |
|:---------|:-----|:------------|:--------|
| FailureThreshold | `int` | Number of failures required to open the circuit: in a row, or within one `Interval` if that is set | `5` |
| Timeout | `time.Duration` | How long the circuit stays open before a probe is allowed, and the longest a probe keeps its half-open slot | `5 * time.Second` |
| SuccessThreshold | `int` | Number of successful probes required to close the circuit | `1` |
| HalfOpenMaxConcurrent | `int` | Max concurrent probes in half-open state; a few more while neutral ones take up all of them | `1` |
| Interval | `time.Duration` | Period after which failure counts reset in closed state; successes do not reset them. Zero means that a success resets the count, so the circuit opens after `FailureThreshold` failures in a row. | `0` |
| IsFailure | `func(c fiber.Ctx, err error) bool` | Decides whether a served request counts as a failure; it is not asked for a request the server refused before routing, nor for one that timed out or whose handler panicked. An outcome it does not count that ends with a 4xx status, a 501 or a request `*fiber.BindError` is neutral; a bind error that carries a `*fiber.Error` is judged by that one. | `Status >= 500` except 501, taken from a returned `*fiber.Error` or else from the response; any other returned error except a request `*fiber.BindError` |
| Clock | `func() time.Time` | Reads the current time. Recovery is derived from it, so substituting a clock drives the circuit through every state without waiting. | `time.Now` |
| OnOpen | `func(fiber.Ctx) error` | Answers a request **refused because the circuit is open** | `503 response` |
| OnHalfOpen | `func(fiber.Ctx) error` | Answers a request **refused because half-open is already at `HalfOpenMaxConcurrent`** | `429 response` |
| OnClose | `func(fiber.Ctx) error` | Runs after the successful probe that **closed** the circuit, once the handler has already answered. Its return value is discarded. | `no-op` |

### About the callbacks

`OnOpen` and `OnHalfOpen` write the response for a request the circuit breaker refused
itself; `OnClose` writes nothing. A refused request carries `Cache-Control: no-store` unless
the handler sets another value. None of them is a transition observer, and none fires
when the circuit merely changes state:

- `OnOpen` fires for each request *refused while* open — not at the moment the circuit opens.
- `OnHalfOpen` fires for each probe *refused while* half-open — not when half-open is entered.
- `OnClose` fires once, after the probe whose success closed the circuit — and it is a
  **notification, not a response writer**. The protected handler has already written the
  response by then, and Fiber writes eagerly, so a `Send`, `JSON` or `Status` call in
  `OnClose` **replaces the handler's answer** even though the error it returns is
  discarded. Record the recovery; do not write to the response, and do not advance the
  handler chain.

## Operator controls

| Method | Effect |
|:-------|:-------|
| `GetState()` / `IsOpen()` | Current state, with any due recovery applied first |
| `Metrics()` / `GetStateStats()` | Counters, and the thresholds and timestamps behind them |
| `HealthHandler()` | A Fiber handler answering 503 while open, 200 otherwise |
| `ForceOpen()` | Opens the circuit **and keeps it open** |
| `ForceClose()` / `Reset()` | Returns the circuit to closed and starts a new failure-count window |
| `SetTimeout(d)` | Changes the recovery timeout, including for a circuit that is already open |

`ForceOpen` is sticky: unlike a circuit that opened on failures, a forced-open circuit does
**not** recover on its own when `Timeout` elapses. Call `ForceClose` or `Reset` to end it.

## Circuit Breaker Usage in Fiber (Example)

This guide explains how to use a Circuit Breaker in a Fiber application at different levels, from basic setup to advanced customization.

### 1. Basic Setup

A **global** Circuit Breaker protects all routes.

> **Warning:** every route behind a breaker goes offline when it opens, and any client that can make one of these routes fail, for example with an input that ends in a `500`, can open it. While the circuit is half-open, a single failed probe opens it again. Prefer one breaker per dependency, on the routes that use it (see [section 8](#8-advanced-multiple-circuit-breakers-for-different-services)), and answer bad input with a `4xx`, which does not count as a failure. Without an `Interval`, a success on any of these routes also starts the count over, so a healthy route can keep the circuit closed while another one fails.

**Example: Applying Circuit Breaker to All Routes**

```go
package main

import (
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/contrib/v3/circuitbreaker"
)

func main() {
    app := fiber.New()
    
    // Create a new Circuit Breaker with custom configuration
    cb := circuitbreaker.New(circuitbreaker.Config{
        FailureThreshold: 3,               // Failures in a row before opening the circuit
        Timeout:          5 * time.Second, // Wait time before retrying
        SuccessThreshold: 2,               // Required successes to move back to closed state
    })

    // Apply Circuit Breaker to ALL routes
    app.Use(circuitbreaker.Middleware(cb))

    // Sample Route
    app.Get("/", func(c fiber.Ctx) error {
        return c.SendString("Hello, world!")
    })

    // Optional: Expose health check endpoint
    app.Get("/health/circuit", cb.HealthHandler())

    // Optional: Expose metrics about the circuit breaker:
    app.Get("/metrics/circuit", func(c fiber.Ctx) error {
          return c.JSON(cb.GetStateStats())
    })

    app.Listen(":3000")
}
```

> The circuit breaker starts nothing in the background, so it needs no shutdown step.
> `cb.Stop()` is **deprecated** and does nothing; it is kept only so existing callers
> still compile.

### 2. Route & Route-Group Specific Circuit Breaker

Apply the Circuit Breaker **only to specific routes**.

```go
app.Get("/protected", circuitbreaker.Middleware(cb), func(c fiber.Ctx) error {
    return c.SendString("Protected service running")
})
```
Apply the Circuit Breaker **only to specific routes groups**.

```go
app := route.Group("/api")
app.Use(circuitbreaker.Middleware(cb))

// All routes in this group will be protected
app.Get("/users", getUsersHandler)
app.Post("/users", createUserHandler)
```

### 3. Circuit Breaker with Custom Failure Handling

Customize the response when the circuit **opens**.

```go
cb := circuitbreaker.New(circuitbreaker.Config{
    FailureThreshold: 3,
    Timeout:   10 * time.Second,
    OnOpen: func(c fiber.Ctx) error {
        return c.Status(fiber.StatusServiceUnavailable).
            JSON(fiber.Map{"error": "Circuit Open: Service unavailable"})
    },
    OnHalfOpen: func(c fiber.Ctx) error {
        return c.Status(fiber.StatusTooManyRequests).
            JSON(fiber.Map{"error": "Circuit Half-Open: Retrying service"})
    },
    // OnClose runs after the protected handler has answered, so writing here
    // would replace its response. Record the recovery instead.
    OnClose: func(c fiber.Ctx) error {
        log.Printf("circuit closed: %s recovered", c.Path())
        return nil
    },
})

// Apply to a specific route
app.Get("/custom", circuitbreaker.Middleware(cb), func(c fiber.Ctx) error {
    return c.SendString("This service is protected by a Circuit Breaker")
})
```

✅ Now, when failures exceed the threshold, ***custom error responses** will be sent.

### 4. Circuit Breaker for External API Calls

Use a Circuit Breaker **when calling an external API.**

```go

app.Get("/external-api", circuitbreaker.Middleware(cb), func(c fiber.Ctx) error {
    // Simulating an external API call
    resp, err := fiber.Get("https://example.com/api")
    if err != nil {
        return fiber.NewError(fiber.StatusInternalServerError, "External API failed")
    }
    return c.SendString(resp.Body())
})
```

✅ If the external API fails repeatedly, **the circuit breaker prevents further calls.**

### 5. Circuit Breaker with Concurrent Requests Handling

**Limit how many probes run at once** while the circuit is recovering.

```go
cb := circuitbreaker.New(circuitbreaker.Config{
    FailureThreshold:      3,
    Timeout:               5 * time.Second,
    SuccessThreshold:      2,
    HalfOpenMaxConcurrent: 2, // Allow only 2 concurrent probes in half-open
})

app.Get("/half-open-limit", circuitbreaker.Middleware(cb), func(c fiber.Ctx) error {
    time.Sleep(2 * time.Second) // Simulating slow response
    return c.SendString("Half-Open: Limited concurrent requests")
})
```

✅ When in **half-open** state, only **2 concurrent requests are allowed**.

### 6. Circuit Breaker with Custom Metrics

Integrate **Prometheus metrics** and **structured logging**.

```go
cb := circuitbreaker.New(circuitbreaker.Config{
    FailureThreshold: 5,
    Timeout:   10 * time.Second,
    OnOpen: func(c fiber.Ctx) error {
        log.Println("Circuit Breaker Opened!")
        prometheus.Inc("circuit_breaker_open_count")
        return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{"error": "Service Down"})
    },
})
```

✅ Logs when the circuit opens & increments Prometheus metrics.

### 7. Circuit Breaker with Failure Count Reset Interval

Use `Interval` to reset the failure count once the interval has elapsed in the closed state. The reset is applied lazily: the next failure reported after the interval has elapsed starts a fresh count instead of carrying the old one over. Successes do not reset the count while `Interval` is set. Without `Interval`, a success in the closed state resets it, and only failures in a row reach the threshold.

```go
cb := circuitbreaker.New(circuitbreaker.Config{
	FailureThreshold: 5,
	Timeout:          10 * time.Second,
	Interval:         30 * time.Second, // Reset failure count every 30 seconds
})

app.Use(circuitbreaker.Middleware(cb))
```

✅ If 4 failures occur and the next failure is reported more than 30 seconds after the window started, the count restarts at 1 instead of reaching the threshold. The circuit only opens when 5 failures accumulate within one 30-second window.

### 8. Advanced: Multiple Circuit Breakers for Different Services

Use different Circuit Breakers for different services.

```go

dbCB := circuitbreaker.New(circuitbreaker.Config{FailureThreshold: 5, Timeout: 10 * time.Second})
apiCB := circuitbreaker.New(circuitbreaker.Config{FailureThreshold: 3, Timeout: 5 * time.Second})

app.Get("/db-service", circuitbreaker.Middleware(dbCB), func(c fiber.Ctx) error {
    return c.SendString("DB service request")
})

app.Get("/api-service", circuitbreaker.Middleware(apiCB), func(c fiber.Ctx) error {
    return c.SendString("External API service request")
})
```

✅ Each service has its own failure threshold & timeout.
