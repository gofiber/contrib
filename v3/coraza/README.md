---
id: coraza
---

# Coraza

![Release](https://img.shields.io/github/v/tag/gofiber/contrib?filter=*coraza*)
[![Discord](https://img.shields.io/discord/704680098577514527?style=flat&label=%F0%9F%92%AC%20discord&color=00ACD7)](https://gofiber.io/discord)
![Test](https://github.com/gofiber/contrib/workflows/Test%20Coraza/badge.svg)

[Coraza](https://coraza.io/) WAF middleware for Fiber.

**Compatible with Fiber v3.**

## Go version support

We only support the latest two versions of Go. Visit [https://go.dev/doc/devel/release](https://go.dev/doc/devel/release) for more information.

## Install

```sh
go get github.com/gofiber/fiber/v3
go get github.com/gofiber/contrib/v3/coraza
```

## Signature

```go
coraza.New(config ...coraza.Config) fiber.Handler
coraza.NewEngine(config coraza.Config) (*coraza.Engine, error)
```

## Config

| Property | Type | Description | Default |
|:--|:--|:--|:--|
| Next | `func(fiber.Ctx) bool` | Defines a function to skip this middleware when it returns true | `nil` |
| BlockHandler | `func(fiber.Ctx, coraza.InterruptionDetails) error` | Custom handler for blocked requests | `nil` |
| ErrorHandler | `func(fiber.Ctx, coraza.MiddlewareError) error` | Custom handler for middleware failures | `nil` |
| DirectivesFile | `[]string` | Coraza directives files loaded in order | `nil` |
| RootFS | `fs.FS` | Optional filesystem used to resolve `DirectivesFile` | `nil` |
| BlockMessage | `string` | Message returned by the built-in block handler | `"Request blocked by Web Application Firewall"` |
| LogLevel | `fiberlog.Level` | Middleware lifecycle log level | `fiberlog.LevelInfo` in `coraza.ConfigDefault` |
| RequestBodyAccess | `bool` | Enables request body inspection | `true` in `coraza.ConfigDefault` |
| MetricsCollector | `coraza.MetricsCollector` | Optional custom metrics collector | `nil` (falls back to the built-in collector) |

If you want the defaults, start from `coraza.ConfigDefault` and override the fields you need.
For zero-value-backed settings such as `RequestBodyAccess: false`, `LogLevel: fiberlog.LevelTrace`, or resetting `MetricsCollector` to the built-in default, use `ConfigDefault` or the helper methods `WithRequestBodyAccess`, `WithLogLevel`, and `WithMetricsCollector` so the choice remains explicit.
By default, the middleware starts without external rule files. Set `DirectivesFile` to load your Coraza or CRS ruleset.
Request body size follows the Fiber app `BodyLimit`; a body Fiber accepted is handed to Coraza as a whole, where `SecRequestBodyLimit` and `SecRequestBodyLimitAction` apply.
Wildcard entries in `DirectivesFile` are expanded before Coraza initializes. If a wildcard matches no files, initialization fails with an error and the middleware does not start.

## Usage

```go
package main

import (
	"log"

	"github.com/gofiber/contrib/v3/coraza"
	"github.com/gofiber/fiber/v3"
)

func main() {
	app := fiber.New()

	cfg := coraza.ConfigDefault
	cfg.DirectivesFile = []string{"./conf/coraza.conf"}

	app.Use(coraza.New(cfg))

	app.Get("/", func(c fiber.Ctx) error {
		return c.SendString("ok")
	})

	log.Fatal(app.Listen(":3000"))
}
```

## Advanced usage with Engine

Use `NewEngine` when you need explicit lifecycle control, reload support, or observability data.

```go
engineCfg := coraza.ConfigDefault
engineCfg.DirectivesFile = []string{"./conf/coraza.conf"}

engine, err := coraza.NewEngine(engineCfg)
if err != nil {
	log.Fatal(err)
}

app.Use(engine.Middleware(coraza.MiddlewareConfig{
	Next: func(c fiber.Ctx) bool {
		return c.Path() == "/healthz"
	},
	BlockHandler: func(c fiber.Ctx, details coraza.InterruptionDetails) error {
		return c.Status(details.StatusCode).JSON(fiber.Map{
			"blocked": true,
			"message": "request blocked by security policy",
		})
	},
}))
```

`Next`, `BlockHandler` and `ErrorHandler` that a mount leaves `nil` are taken from the engine's `Config`.
To inspect every request on a mount although the `Config` has a `Next`, give it one that returns `false`.

For production deployments, avoid returning rule identifiers or detailed match data to clients.
Prefer a generic error body and log the matched rule metadata server-side when needed.

Note that the built-in block handler sets an `X-WAF-Blocked: true` response header and a
message naming the Web Application Firewall. If you want to avoid WAF fingerprinting,
provide a custom `BlockHandler` (or `BlockMessage`) that returns a neutral response.

## Engine observability

The middleware does not open operational routes for you, but `Engine` exposes data-oriented methods that can be used to build your own endpoints:

- `engine.Reload()`
- `engine.MetricsSnapshot()`
- `engine.Snapshot()`
- `engine.Report()`

`Snapshot()` and `Report()` include server filesystem paths (directive files) and raw
initialization error details. Only expose such endpoints internally or behind
authentication, never to untrusted clients.

`Reload()` swaps in the new WAF instance immediately and then waits until requests still
being inspected by the previous instance finish inspection before closing it. Inspection
ends before downstream handlers run, so the wait is bounded by WAF processing time and it
is safe to call `Reload()` from a handler running behind the middleware.

`BlockRate` is cumulative since process start or the most recent collector reset.
`RecentLatencyMs` and `RecentBlockRate` are EWMA-based recent-trend metrics with a fixed
alpha of `0.2`. The EWMA is weighted per request, not per time unit: roughly the last 20
requests dominate the value, so under high traffic "recent" covers a very short time span
and under low traffic a long one. The measured latency covers the full downstream handler
chain, not just WAF inspection.

## Reverse proxy / trusted proxy notes

When running behind Nginx, Caddy, Traefik, Cloudflare, or any other reverse proxy,
make sure Fiber trusted proxy settings are configured correctly before relying on
`c.IP()` or Coraza rules that depend on `REMOTE_ADDR` or `SERVER_NAME`.

If trusted proxy validation is not configured correctly, spoofed forwarding headers
may cause Coraza to evaluate rules against attacker-controlled client IP values.

## Notes

- Request headers and request bodies are inspected.
- Where Fiber reads a request differently from how it was sent, that reading is inspected as well, in a transaction of its own, and has to pass too: the path in lower case (unless `CaseSensitive` is set), without trailing slashes (under `StrictRouting` also with them) and with `_` for `%2F` and `%5C`, which separate no segments in Fiber; `GET` for `HEAD`; `c.Hostname()` as the host; and the type `c.Bind().Body` decodes a `+json` or `+xml` type as. Write paths in rules and exclusions in lower case, with `t:lowercase` and without a trailing slash, and name both hosts where a trusted proxy sends another `X-Forwarded-Host` than `Host`.
- `c.Bind().JSON` and `c.Bind().XML` decode a body of any type: where handlers use them, deny other types with a rule.
- `c.Bind()` matches names more loosely than rules do: `id[]`, `i[]d` and, for a field of an embedded struct `Common`, `Common.id` (in headers `Common.X-Id`) fill the same field as `id`. A rule on `ARGS:id` or `FILES:id` misses them, so inspect all of `ARGS`, deny unexpected names with a rule on `ARGS_NAMES|FILES_NAMES`, or read such values with `c.Query`, `c.FormValue`, `c.FormFile` and `c.Get`, which take a name as sent.
- A cookie value sent in quotes is in `REQUEST_COOKIES` twice: as sent, and without the quotes as `c.Cookies` returns it.
- `SERVER_ADDR` and `SERVER_PORT` hold the local address of the connection: behind a proxy the one the proxy connected to, and on a unix socket an empty value and `0`.
- Request body size follows the Fiber app `BodyLimit`; a body Fiber accepted is handed to Coraza as a whole, where `SecRequestBodyLimit` and `SecRequestBodyLimitAction` apply. A streamed body (`StreamRequestBody`) beyond `BodyLimit` is refused through `ErrorHandler` with code `waf_request_convert_failed` and status `413`. A request Fiber cannot convert because it is malformed, such as one with a stray `%` in its path, is refused with the same code and status `400`.
- When the request body is inspected, a body with a `Content-Encoding` (`gzip`, `deflate`, `br` or `zstd`) is decoded first. The decoded body replaces the encoded one and `Content-Encoding` is removed from the Fiber request, so handlers read what the WAF inspected; rules still see the header as received. A body that cannot be decoded, or that has more than one coding, is refused through `ErrorHandler` with code `waf_request_body_decode_failed` and status `415`, or `413` when it decodes beyond `BodyLimit` or to an `application/x-www-form-urlencoded` form with more than 10,000 arguments.
- A `multipart/form-data` body is inspected as the form Fiber parses for `c.FormValue`, `c.FormFile` and `c.MultipartForm`, written out under the boundary Coraza reads. A form Fiber cannot parse, one whose `Content-Type` boundary Fiber and Coraza read differently, one with a field name that has control characters other than tab, one with a file part whose filename ends in a path separator or is one Coraza reads differently, such as `filename*` without `filename`, or that has a space in a header name, or one whose content contains its own boundary is refused through `ErrorHandler` with code `waf_multipart_form_invalid` and status `400`. So is one with a part that has no form-data name or a field part with a transfer encoding handlers would have to decode themselves, unless Fiber pre-parsed the form while reading the request. A filename with directories is in `FILES` and `MULTIPART_FILENAME` twice, as sent and as handlers read it. Field parts reach the rules with a written `Content-Disposition: form-data; name="..."` header only, so rules on the headers and parameters they were sent with, such as a `charset`, do not match. The written form can be slightly longer than the received body. When the rules force another body processor, such as `RAW` or `URLENCODED`, it reads the written form followed by the body raw readers get (the body as received, or Fiber's re-serialized form when the form was parsed first), so the body counts about twice against `SecRequestBodyLimit`. Under `ProcessPartial`, a body beyond that limit as received is then inspected from the written form on, so bytes only raw readers get may be cut off; `Reject` or a rule that denies on `INBOUND_DATA_ERROR` closes this. With `URLENCODED`, arguments beyond `SecArgumentsLimit` do not reach `ARGS`, the form's fields counting first; a rule that denies on `ARGUMENTS_LIMIT_REACHED` closes this. A body that fits `SecRequestBodyLimit` as received while what Coraza reads does not is answered `413`: under `Reject` by Coraza, even after a rule switches the engine to `DetectionOnly`, and under `ProcessPartial` by the middleware unless the rule engine is in `DetectionOnly` or off. Coraza applies `ProcessPartial` under `SecRuleEngine DetectionOnly`. Under `ProcessPartial`, a body streamed without a length and parsed before the middleware is blocked this way only when `BodyLimit` does not exceed `SecRequestBodyLimit`; otherwise only its first part is inspected. To close this, keep `BodyLimit` at or below `SecRequestBodyLimit`, use `Reject`, or add a rule that denies on `INBOUND_DATA_ERROR`.
- Other `multipart/*` types get none of these checks, and only `multipart/mixed` is parsed into `ARGS` and `FILES`; refuse them with a rule when a handler reads them, for example through `r.MultipartReader()`.
- An upload Coraza fails to read, for example because `SecUploadDir` is missing or full, is refused through `ErrorHandler` with code `waf_request_processing_failed` and status `500`, unless the rule engine is in `DetectionOnly`. For a JSON or XML body it cannot parse, Coraza only sets `REQBODY_ERROR`: deny on it, as rule `200002` of `coraza.conf-recommended` does.
- Response body inspection is not supported.
- `coraza.New()` starts successfully without external rule files, but it does not load any rules until `DirectivesFile` is configured.
- Invalid configuration causes `coraza.New(...)` to panic during startup, which allows applications to fail fast.

## References

- [Coraza Docs](https://coraza.io/)
- [OWASP Core Rule Set](https://coraza.io/docs/tutorials/coreruleset)
