---
id: zap
---

# Zap

![Release](https://img.shields.io/github/v/tag/gofiber/contrib?filter=*zap*)
[![Discord](https://img.shields.io/discord/704680098577514527?style=flat&label=%F0%9F%92%AC%20discord&color=00ACD7)](https://gofiber.io/discord)
![Test](https://github.com/gofiber/contrib/workflows/Test%20zap/badge.svg)

[Zap](https://github.com/uber-go/zap) logging support for Fiber.


**Compatible with Fiber v3.**

## Go version support

We only support the latest two versions of Go. Visit [https://go.dev/doc/devel/release](https://go.dev/doc/devel/release) for more information.

## Install

```sh
go get -u github.com/gofiber/fiber/v3
go get -u github.com/gofiber/contrib/v3/zap
go get -u go.uber.org/zap
```

### Signature

```go
zap.New(config ...zap.Config) fiber.Handler
```

### Config

| Property   | Type                       | Description                                                                                                                                                                    | Default                                                                     |
| :--------- | :------------------------- | :----------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | :-------------------------------------------------------------------------- |
| Next       | `func(fiber.Ctx) bool`          | Define a function to skip this middleware when returned true                                                                                                                   | `nil`                                                                       |
| Logger     | `*zap.Logger`              | Add custom zap logger.                                                                                                                                                         | `zap.NewProduction()`                                                      |
| Fields     | `[]string`                 | Add fields that you want to see.                                                                                                                                                  | `[]string{"latency", "status", "method", "url"}`                            |
| FieldsFunc | `func(fiber.Ctx) []zap.Field` | Define a function to add custom fields.                                                                                                                                        | `nil`                                                                       |
| Messages   | `[]string`                 | Custom response messages.                                                                                                                                                      | `[]string{"Server error", "Client error", "Success"}`                       |
| Levels     | `[]zapcore.Level`          | Custom response levels.                                                                                                                                                        | `[]zapcore.Level{zapcore.ErrorLevel, zapcore.WarnLevel, zapcore.InfoLevel}` |
| SkipURIs   | `[]string`                 | Skip logging these URI.                                                                                                                                                        | `[]string{}`                                                                |
| GetResBody | `func(c fiber.Ctx) []byte` | Define a function to get response body when return non-nil.<br />eg: When use compress middleware, resBody is unreadable. you can set GetResBody func to get readable resBody. | `nil`                                                                       |

The `body` and `resBody` fields never read a body stream, and
`bytesReceived` and `bytesSent` never read one to measure it. A request body
that is a stream, or was one until a multipart form was read from it, or whose
`Content-Length` exceeds `BodyLimit` (possible with
`fiber.Config{StreamRequestBody: true}`), is logged with an empty `body`, and
`bytesReceived` is the announced `Content-Length` (`0` when chunked). A
streamed response (`SendStream`, `SendStreamWriter`, `SendFile`) is logged
with an empty `resBody` unless `GetResBody` provides one, and its announced
length as `bytesSent` (`0` when unknown).
For a request Fiber's `timeout` middleware answered, `status` and `resBody` are
those of the response the client received. Its handler may still be using `c`,
so, as in Fiber's logger, the entry leaves out `referer`, `ips`, `ua`,
`queryParams`, `body` and `reqHeaders`, behind a trusted proxy also `ip` and
`host`. `method`, `path`, `url`, `protocol`, `host` and `bytesReceived`, which is
only the announced `Content-Length`, are those the request arrived with.
`FieldsFunc`, `GetResBody` and `SkipResBody` are not called; with `SkipResBody`
set, such an entry has no `resBody`.
As Fiber's logger does, the logger returns the timeout error for such a request,
so middleware registered before it, such as `cache`, leaves that response alone;
an error-handling middleware registered before it should check `c.IsAbandoned()`
before it writes a response. Register the logger before `timeout.New`: after it,
the logger runs before that middleware answers.
The logger runs the application's error handler on an error the chain returned,
so that the entry has the status the client receives. A request is logged once,
also when that error handler or a handler behind the logger calls
`c.RestartRouting()`, and one that `Next` or `SkipURIs` skipped stays out of the
log, whatever path it is rerouted to.
A request the server refused to read, such as one over `BodyLimit`, is logged
with the status of the refusal and the error the `Use` chain returned. Fiber
answers it after the logger has run, so `resBody` is empty and `bytesSent` is `0`.
A multipart form that fasthttp pre-parsed within `BodyLimit` is marshaled back for
`body`, as in Fiber's logger; use `SkipBody` to leave it out. `body` does not
decode a `Content-Encoding`: such a body is logged as received.
`reqHeaders` logs every request header as a field of its own, under its canonical
name such as `User-Agent`. Start the names of your own fields, and the keys of a
JSON encoder, with a lower-case letter, so that no header can have the same name,
and read the entries with a parser that respects case.

### Example

```go
package main

import (
    "log"

    middleware "github.com/gofiber/contrib/v3/zap"
    "github.com/gofiber/fiber/v3"
    "go.uber.org/zap"
)

func main() {
    app := fiber.New()
    logger, _ := zap.NewProduction()
    defer logger.Sync()

    app.Use(middleware.New(middleware.Config{
        Logger: logger,
    }))

    app.Get("/", func(c fiber.Ctx) error {
        return c.SendString("Hello, World!")
    })

    log.Fatal(app.Listen(":3000"))
}
```

## NewLogger

### Signature

```go
zap.NewLogger(config ...zap.LoggerConfig) *zap.LoggerConfig
```

### LoggerConfig

| Property    | Type           | Description                                                                                              | Default                        |
| :---------- | :------------- | :------------------------------------------------------------------------------------------------------- | :----------------------------- |
| CoreConfigs | `[]CoreConfig` | Define Config for zapcore                                                                                | `zap.LoggerConfigDefault` |
| SetLogger   | `*zap.Logger`  | Add custom zap logger. if not nil, `ZapOptions`, `CoreConfigs`, `SetLevel`, `SetOutput` will be ignored. | `nil`                          |
| ExtraKeys   | `[]string`     | Allow users log extra values from context.                                                               | `[]string{}`                   |
| ZapOptions  | `[]zap.Option` | Allow users to configure the zap.Option supplied by zap.                                                 | `[]zap.Option{}`               |

### Example

```go
package main

import (
    "context"

    middleware "github.com/gofiber/contrib/v3/zap"
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/log"
)

func main() {
    app := fiber.New()
    logger := middleware.NewLogger(middleware.LoggerConfig{
        ExtraKeys: []string{"request_id"},
    })
    log.SetLogger(logger)
    defer logger.Sync()

    app.Use(func(c fiber.Ctx) error {
        ctx := context.WithValue(c.Context(), "request_id", "123")
        c.SetContext(ctx)
        return c.Next()
    })
    app.Get("/", func(c fiber.Ctx) error {
        log.WithContext(c.Context()).Info("Hello, World!")
        return c.SendString("Hello, World!")
    })
    log.Fatal(app.Listen(":3000"))
}
```
