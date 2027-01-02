---
id: opa
---

# OPA

![Release](https://img.shields.io/github/v/tag/gofiber/contrib?filter=*opa*)
[![Discord](https://img.shields.io/discord/704680098577514527?style=flat&label=%F0%9F%92%AC%20discord&color=00ACD7)](https://gofiber.io/discord)
![Test](https://github.com/gofiber/contrib/workflows/Test%20opa/badge.svg)

[Open Policy Agent](https://github.com/open-policy-agent/opa) support for Fiber.


**Compatible with Fiber v3.**

## Go version support

We only support the latest two versions of Go. Visit [https://go.dev/doc/devel/release](https://go.dev/doc/devel/release) for more information.

## Install

```sh
go get -u github.com/gofiber/fiber/v3
go get -u github.com/gofiber/contrib/v3/opa
```

## Signature

```go
opa.New(config opa.Config) fiber.Handler

```

## Config

| Property              | Type                | Description                                                  | Default                                                             |
|:----------------------|:--------------------|:-------------------------------------------------------------|:--------------------------------------------------------------------|
| RegoQuery             | `string`            | Required - Rego query                                        | -                                                                   |
| RegoPolicy            | `io.Reader`         | Required - Rego policy                                       | -                                                                   |
| IncludeQueryString    | `bool`              | Include query string as input to rego policy                 | `false`                                                             |
| DeniedStatusCode      | `int`               | Http status code to return when policy denies request        | `400`                                                               |
| DeniedResponseMessage | `string`            | Http response body text to return when policy denies request | `""`                                                                |
| IncludeHeaders        | `[]string`          | Include headers as input to rego policy                      | -                                                                   |
| InputCreationMethod   | `InputCreationFunc` | Use your own function to provide input for OPA               | `func defaultInput(ctx fiber.Ctx) (map[string]interface{}, error)` |
| AllowAmbiguousSlashes | `bool`              | Keep the middleware from reading `%2F`, `%5C`, `\` and `//` in the path as separators | `false`                                  |

## Types

```go
type InputCreationFunc func(c fiber.Ctx) (map[string]interface{}, error)
```

## Usage

OPA Fiber middleware sends the following example data to the policy engine as input:

```json
{
  "method": "GET",
  "path": "/somePath",
  "query": {
    "name": ["John Doe"]
  },
  "headers": {
    "Accept": "application/json",
    "Content-Type": "application/json"
  }
}
```

`path` is the path as the client sent it. The policy is evaluated again with every other spelling of it that the router or a handler may work with, and has to allow all of them:

- without trailing slashes, unless `fiber.Config.StrictRouting` is set and the route itself ends in a slash
- in lower case, as a whole and in the constant parts of the route alone, unless `CaseSensitive` is set
- with only those bytes escaped that a path cannot hold raw
- with `%2F`, `%5C`, backslashes and `//` read as separators, as they are in a file name

So write policy paths lower-case, without trailing slashes and without other escapes, such as `/r&d` and `/%c3%bcber`. A path is refused with `DeniedStatusCode` without asking the policy if such a separator leads to a `..` segment, if a param is `..` itself, if it has too many spellings or, with `UnescapePath`, if it has a line feed. An `InputCreationMethod` that sets `path` to `ctx.Path()` gets the same check.

If params are ids that can hold an escaped slash, such as `group%2Fapp`, and nothing uses them as file names, set `AllowAmbiguousSlashes`. A wildcard or param that starts or ends inside a segment can hold a slash there: `/dl-*` matches both `/dl-x` and `/dl-/x`. So a handler that uses it as a file name has to check the value itself.

Unless `DisableHeadAutoRegister` is set, the router answers `HEAD` with the handlers of `GET` routes, so a `HEAD` request is evaluated again with `method` set to `GET` and needs both allowed, even on a route with its own `HEAD` handler; this applies when `method` is `ctx.Method()`. Clients that only send `HEAD`, such as health checks, need `GET` allowed too, or set `DisableHeadAutoRegister`.

`Domain` routes match on `ctx.Hostname()` in lower case and without trailing dots. Where the input spells the host another way, the policy is evaluated again with this name and has to allow both: in a listed `Host`, with `TrustProxy` in a listed `X-Forwarded-Host`, and in a value an `InputCreationMethod` sets to `ctx.Host()` or `ctx.Hostname()`. If a trusted proxy forwards another host than the one in `Host`, the policy has to allow both in `Host`. Write policy hosts lower-case, without port and trailing dots; a policy that allows `host:port` has to allow the host alone too, and one that compares `Origin` with `Host` has to leave the port out.

A header listed in `IncludeHeaders` that the request carries on more than one line is refused with `DeniedStatusCode`, because handlers can read another line than the policy saw. The typical case is `X-Forwarded-For` behind a proxy that adds a line of its own instead of appending to the existing one. `Cookie` lines are joined with `; ` instead. Where `ctx.Cookies` reads them differently, the policy is evaluated again with the line as handlers read it and has to allow both: without spaces around names and values, without the quotes around a value, and without a cookie that holds any other quote or a backslash. If more than one of `Host`, `X-Forwarded-Host` and `Cookie` is read another way, the policy has to allow every combination. Only an `X-Forwarded-Host` with exactly the text of `Host` is always read along with it, so that a policy can compare the two. A header the server keeps as one value, such as `User-Agent` (the last line) or two identical `Content-Type` lines, is not refused, since the policy and handlers read that value.

`ctx.Bind()` matches names more loosely than a policy does: `TENANT`, `tenant[]`, `ten[]ant` and, for a field of an embedded struct `Common`, `Common.tenant` fill the same field as `tenant`, and a header `Common.X-Tenant` the same as `X-Tenant`. A rule on `input.query.tenant` misses them, so refuse names you do not expect in `input.query`, or read such values with `ctx.Query`, and read headers the policy decides on with `ctx.Get`.

With `DeniedStatusCode` 401, a denial carries `WWW-Authenticate: Bearer realm="Restricted"`, and with 407 the same challenge in `Proxy-Authenticate`, unless the response already has one. If your app uses another authentication scheme, set your own challenge in a handler before this middleware.

With `DeniedStatusCode` 405, a denial carries `Allow`, unless the response already has it. To fill it, the policy is evaluated again with `method` set to each of the app's `RequestMethods`, and the ones it allows are listed, also when no route serves them; the list is empty if it allows none or the request is refused without asking it. This needs an input whose `method` is `ctx.Method()`. With an `InputCreationMethod` that leaves it out, set `Allow` yourself in a handler before this middleware.

With `DeniedStatusCode` 426, set the `Upgrade` header a 426 requires in a handler before this middleware, which keeps it; the middleware cannot know the protocol.

A denial and an error of the middleware carry `Cache-Control: no-store`, so that a shared cache does not serve them to clients the policy allows.

When the policy cannot be evaluated, the client gets a 500 with `Error evaluating rego policy` and the `ErrorHandler` gets a `*fiber.Error` with the same text. OPA's error can quote values the policy computed, so it is only logged.

```go
package main

import (
    "bytes"

    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/contrib/v3/opa"
)

func main() {
    app := fiber.New()
    module := `
package example.authz

default allow := false

allow if {
    input.method == "GET"
}
`

    cfg := opa.Config{
        RegoQuery:             "data.example.authz.allow",
        RegoPolicy:            bytes.NewBufferString(module),
        IncludeQueryString:    true,
        DeniedStatusCode:      fiber.StatusForbidden,
        DeniedResponseMessage: "status forbidden",
        IncludeHeaders:        []string{"Authorization"},
        InputCreationMethod:   func(ctx fiber.Ctx) (map[string]interface{}, error) {
            return map[string]interface{}{
                "method": ctx.Method(),
                "path": ctx.Path(),
            }, nil
        },
    }
    app.Use(opa.New(cfg))

    app.Get("/", func(ctx fiber.Ctx) error {
        return ctx.SendStatus(200)
    })

    app.Listen(":8080")
}
```
