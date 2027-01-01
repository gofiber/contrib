---
id: newrelic
---

# New Relic

![Release](https://img.shields.io/github/v/tag/gofiber/contrib?filter=*newrelic*)
[![Discord](https://img.shields.io/discord/704680098577514527?style=flat&label=%F0%9F%92%AC%20discord&color=00ACD7)](https://gofiber.io/discord)
![Test](https://github.com/gofiber/contrib/workflows/Test%20newrelic/badge.svg)

[New Relic](https://github.com/newrelic/go-agent) support for Fiber.

Only the headers the New Relic agent itself consumes are forwarded to New Relic transactions by default: the distributed tracing headers (`traceparent`, `tracestate`, `newrelic`), the synthetic monitor headers (`X-NewRelic-Synthetics`, `X-NewRelic-Synthetics-Info`) and the queue timing headers (`X-Request-Start`, `X-Queue-Start`). Any other header, including W3C `baggage`, has to be opted into with `RequestHeaderFilter`. The default is exported as `DefaultRequestHeaderFilter`, so a custom filter can build on top of it instead of restating the allowlist.

Transactions are named `{method} {route}`, for example `GET /users/:id`. A request that no route handles (404, 405) is named after its method alone, so clients cannot create new transaction names, and the metrics the agent keeps for each of them, by varying the path. A handler can still rename its transaction with `FromContext(c).SetName(...)`.

A request whose handler calls `c.RestartRouting()` stays in its transaction, and one that `Next` skipped stays skipped. If the app's `ErrorHandler` restarts routing, a second transaction is started, as it runs after the first has ended, but not for a request that timed out or that the server refused to read.

The host and the URL of a transaction are reported with the port the client sent, for example `http://example.com:8080/users/1`. The path is `c.Path()`, the one Fiber routes on, so an encoded slash is reported as `%2F` unless `fiber.Config.UnescapePath` is set.

When a handler returns an error, the recorded status is the code of the `*fiber.Error` it is or wraps, and `500` for any other error, as Fiber's default `ErrorHandler` answers it. The middleware records it before the app's `ErrorHandler` runs, so if yours maps errors to other statuses, set `ErrorStatusCodeHandler` to map them the same way.

A request that timed out, as in Fiber's `timeout` middleware, is recorded with the status the client got. `ErrorStatusCodeHandler` is not called for it, as its handler may still be using `c`.

A request the server refused to read, for example because of its `BodyLimit`, is recorded with the status of that refusal. No transaction is started for a refusal with a 5xx, such as a connection that was reset.

An error returned by a handler is noticed with copies of its message, class and attributes, each cut to 4096 bytes, as the agent keeps them until its next harvest and they may come from request values such as `c.Get(...)`. In an `ErrorGroupCallback`, `ErrorInfo.Error` therefore wraps the handler's error; match it with `errors.Is` or `errors.As`. The agent keeps the handler's error itself only for such a callback, which runs after the request: an error type of your own has to copy the request values it holds with `utils.CopyString`. The message of a panic is copied and cut too if the agent's `ErrorCollector.RecordPanics` is on.

**Compatible with Fiber v3.**

## Go version support

We only support the latest two versions of Go. Visit [https://go.dev/doc/devel/release](https://go.dev/doc/devel/release) for more information.

## Install

```sh
go get -u github.com/gofiber/fiber/v3
go get -u github.com/gofiber/contrib/v3/newrelic
```

## Signature

```go
middleware.New(config middleware.Config) fiber.Handler
middleware.FromContext(ctx any) *nr.Transaction     // nr "github.com/newrelic/go-agent/v3/newrelic"
middleware.DefaultRequestHeaderFilter(key, value string) bool
```

`FromContext` accepts a `fiber.Ctx`, `fiber.CustomCtx`, `*fasthttp.RequestCtx`, or a standard `context.Context` (e.g. the value returned by `c.Context()` when `PassLocalsToContext` is enabled). It returns an `*nr.Transaction` (a New Relic transaction from `github.com/newrelic/go-agent/v3/newrelic`).

## Config

| Property               | Type             | Description                                                 | Default                         |
|:-----------------------|:-----------------|:------------------------------------------------------------|:--------------------------------|
| License                | `string`         | Required - New Relic License Key                            | `""`                            |
| AppName                | `string`         | New Relic Application Name                                  | `fiber-api`                     |
| Enabled                | `bool`           | Enable/Disable New Relic                                    | `false`                         |
| ~~TransportType~~      | ~~`string`~~     | ~~Can be HTTP or HTTPS~~ (Deprecated)                       | ~~`"HTTP"`~~                    |
| Application            | `Application`    | Existing New Relic App                                      | `nil`                           |
| ErrorStatusCodeHandler | `func(c fiber.Ctx, err error) int`    | If you want to change newrelic status code, you can use it. | `DefaultErrorStatusCodeHandler` |
| Next                   | `func(c fiber.Ctx) bool`    | Next defines a function to skip this middleware when returned true.                                                           | `nil`                           |
| RequestHeaderFilter    | `func(key, value string) bool`    | Return `true` to forward a request header to New Relic, `false` to skip it. | `DefaultRequestHeaderFilter` (distributed tracing, synthetics and queue timing headers only) |

## Usage

```go
package main

import (
    "github.com/gofiber/fiber/v3"
    middleware "github.com/gofiber/contrib/v3/newrelic"
)

func main() {
    app := fiber.New()

    app.Get("/", func(ctx fiber.Ctx) error {
        return ctx.SendStatus(200)
    })

    cfg := middleware.Config{
        License:       "FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFF",
        AppName:       "MyCustomApi",
        Enabled:       true,
    }

    app.Use(middleware.New(cfg))

    app.Listen(":8080")
}
```

## Usage with existing New Relic application

```go
package main

import (
    "github.com/gofiber/fiber/v3"
    middleware "github.com/gofiber/contrib/v3/newrelic"
    nr "github.com/newrelic/go-agent/v3/newrelic"
)

func main() {
    nrApp, err := nr.NewApplication(
        nr.ConfigAppName("MyCustomApi"),
        nr.ConfigLicense("FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFF"),
        nr.ConfigEnabled(true),
    )

    app := fiber.New()

    app.Get("/", func(ctx fiber.Ctx) error {
        return ctx.SendStatus(200)
    })
    
    app.Get("/foo", func(ctx fiber.Ctx) error {
        txn := middleware.FromContext(ctx)
        segment := txn.StartSegment("foo segment")
        defer segment.End()
        
        // do foo 

        return nil
    })

    cfg := middleware.Config{
        Application:       nrApp,
    }

    app.Use(middleware.New(cfg))

    app.Listen(":8080")
}
```

## Retrieving the transaction with PassLocalsToContext

When `fiber.Config{PassLocalsToContext: true}` is set, the New Relic transaction stored by the middleware is also available in the underlying `context.Context`. Use `FromContext` with any of the supported context types:

```go
// From a fiber.Ctx (most common usage)
txn := middleware.FromContext(c)

// From the underlying context.Context (useful in service layers or when PassLocalsToContext is enabled)
txn := middleware.FromContext(c.Context())
```
