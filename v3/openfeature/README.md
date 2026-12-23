---
id: openfeature
---

# OpenFeature

![Release](https://img.shields.io/github/v/tag/gofiber/contrib?filter=*openfeature*)
[![Discord](https://img.shields.io/discord/704680098577514527?style=flat&label=%F0%9F%92%AC%20discord&color=00ACD7)](https://gofiber.io/discord)
![Test](https://github.com/gofiber/contrib/workflows/Test%20OpenFeature/badge.svg)

Feature flags for [Fiber](https://github.com/gofiber/fiber) with the [OpenFeature SDK](https://github.com/open-feature/go-sdk), to roll a feature out gradually or switch it off without deploying. `New` tells every flag check who the request is from, and `RequireFlag` puts routes behind a flag. The flags come from an [OpenFeature provider](https://openfeature.dev/ecosystem?instant_search%5BrefinementList%5D%5Btype%5D%5B0%5D=Provider&instant_search%5BrefinementList%5D%5Btechnology%5D%5B0%5D=Go), so you can change vendors without changing your handlers.

**Compatible with Fiber v3.**

## Go version support

We only support the latest two versions of Go. Visit [https://go.dev/doc/devel/release](https://go.dev/doc/devel/release) for more information.

## Install

```sh
go get -u github.com/gofiber/fiber/v3
go get -u github.com/gofiber/contrib/v3/openfeature
go get -u github.com/open-feature/go-sdk
```

## Signatures

```go
fiberopenfeature.New(config fiberopenfeature.Config) fiber.Handler
fiberopenfeature.RequireFlag(flag string, config ...fiberopenfeature.FlagConfig) fiber.Handler
```

This package has the same name as the SDK's. Here it is imported as `fiberopenfeature`, and `openfeature` is the SDK.

`New` panics if the config has no `EvaluationContext`, and `RequireFlag` if the flag key is empty.

## Config

| Property | Type | Description | Default |
|:---------|:-----|:------------|:--------|
| Next | `func(fiber.Ctx) bool` | Skips the middleware when it returns true. | `nil` |
| EvaluationContext | `func(fiber.Ctx) openfeature.EvaluationContext` | Returns what flags may know about the request: a targeting key, such as a user ID, and attributes. | Required |

## FlagConfig

| Property | Type | Description | Default |
|:---------|:-----|:------------|:--------|
| Next | `func(fiber.Ctx) bool` | Skips the check and lets the request through when it returns true. | `nil` |
| Client | `openfeature.IClient` | Evaluates the flag. Set it to use the provider of a domain, for example `openfeature.NewClient("checkout")`. | `openfeature.NewDefaultClient()` |
| EvaluationContext | `func(fiber.Ctx) openfeature.EvaluationContext` | Adds to what `New` has set, for this check only. Where both set the same, this one wins. | `nil` |
| Options | `[]openfeature.Option` | Go to the SDK with this check: `openfeature.WithHooks`, once with all hooks, and `openfeature.WithHookHints`. | `nil` |
| Default | `bool` | Used when the provider has no value for the flag. With `true`, the route stays open. | `false` |
| Disabled | `fiber.Handler` | Answers a request whose flag is off. | Returns `fiber.ErrNotFound` |
| ErrorHandler | `fiber.ErrorHandler` | Answers a request whose flag could not be evaluated. | `nil`, so `Default` decides |

## Examples

### Put routes behind a flag

```go
package main

import (
	"log"

	fiberopenfeature "github.com/gofiber/contrib/v3/openfeature"
	"github.com/gofiber/fiber/v3"
	"github.com/open-feature/go-sdk/openfeature"
	"github.com/open-feature/go-sdk/openfeature/memprovider"
)

func main() {
	// Keeps the flags in memory, to try it out. Use your vendor's provider instead.
	provider := memprovider.NewInMemoryProvider(map[string]memprovider.InMemoryFlag{
		"beta":       {State: memprovider.Enabled, DefaultVariant: "on", Variants: map[string]any{"on": true, "off": false}},
		"new-search": {State: memprovider.Enabled, DefaultVariant: "off", Variants: map[string]any{"on": true, "off": false}},
	})
	if err := openfeature.SetProviderAndWait(provider); err != nil {
		log.Print(err) // The app can start anyway. Flags have their default until the provider works.
	}

	app := fiber.New()

	app.Use(fiberopenfeature.New(fiberopenfeature.Config{
		EvaluationContext: func(c fiber.Ctx) openfeature.EvaluationContext {
			// Set by the app's own authentication, which has to run first.
			userID := fiber.Locals[string](c, "userID")
			return openfeature.NewEvaluationContext(userID, map[string]any{"plan": "pro"})
		},
	}))

	// 404 while the flag is off for this user.
	app.Get("/beta", fiberopenfeature.RequireFlag("beta"), func(c fiber.Ctx) error {
		return c.SendString("beta")
	})

	// Or keep serving the old page.
	app.Get("/search", fiberopenfeature.RequireFlag("new-search", fiberopenfeature.FlagConfig{
		Disabled: func(c fiber.Ctx) error {
			return c.SendString("old search")
		},
	}), func(c fiber.Ctx) error {
		return c.SendString("new search")
	})

	log.Fatal(app.Listen(":3000"))
}
```

A route can need several flags: add a `RequireFlag` for each.

### Read a flag in a handler

`RequireFlag` is for on/off flags. In a handler, the SDK's client reads every kind of flag for the user that `New` set:

```go
client := openfeature.NewDefaultClient()
none := openfeature.EvaluationContext{}

app.Get("/search", func(c fiber.Ctx) error {
	ctx := c.Context()
	return c.JSON(fiber.Map{
		"newRanking": client.Boolean(ctx, "new-ranking", false, none),
		"theme":      client.String(ctx, "theme", "light", none),
		"pageSize":   client.Int(ctx, "page-size", 20, none),
		"titleBoost": client.Float(ctx, "title-boost", 1.5, none),
		"limits":     client.Object(ctx, "limits", nil, none),
	})
})
```

You get the third argument when the provider has no value. To see the error too, use for example `client.StringValue`, or `client.StringValueDetails` for the variant and the reason.

The last argument can add attributes for this check only. They don't go through `New`, so copy strings from `c` there with `strings.Clone`.

### Roll a flag out by company

A rollout goes by the targeting key, usually the user's ID. A single flag can use another one:

```go
app.Get("/reports", fiberopenfeature.RequireFlag("new-reports", fiberopenfeature.FlagConfig{
	// Everyone in a company gets the new reports at the same time.
	EvaluationContext: func(c fiber.Ctx) openfeature.EvaluationContext {
		return openfeature.NewEvaluationContext(fiber.Locals[string](c, "companyID"), nil)
	},
}), newReports)
```

### Include visitors who aren't signed in

Without a targeting key, a provider can't tell visitors apart for a gradual rollout. Give them a random one:

```go
app.Use(fiberopenfeature.New(fiberopenfeature.Config{
	EvaluationContext: func(c fiber.Ctx) openfeature.EvaluationContext {
		if userID := fiber.Locals[string](c, "userID"); userID != "" {
			return openfeature.NewEvaluationContext(userID, nil)
		}
		id := c.Cookies("visitor")
		if id == "" {
			id = utils.UUIDv4()
			c.Cookie(&fiber.Cookie{Name: "visitor", Value: id, MaxAge: 365 * 24 * 60 * 60, HTTPOnly: true, Secure: true})
		}
		// With the prefix, a changed cookie can't pass for a user's ID.
		return openfeature.NewEvaluationContext("visitor-"+id, nil)
	},
}))
```

`utils` is `github.com/gofiber/utils/v2`. Visitors can change the cookie until they get the variant they want, so don't rely on a flag to keep someone out.

### Find out why a route is closed

The 404 doesn't say whether the flag is off or the provider failed. The SDK can log every failure and, at debug level, every result with its reason:

```go
openfeature.AddHooks(hooks.NewLoggingHook(false, slog.Default()))
```

`hooks` is `github.com/open-feature/go-sdk/openfeature/hooks`. With `true`, it logs the evaluation context as well.

## OpenFeature features

| Feature | With Fiber |
|:--------|:-----------|
| Targeting | `New` sets the evaluation context of the request, and `FlagConfig.EvaluationContext` that of one check. What is the same for every request, such as the region, can go into `openfeature.SetEvaluationContext`. If several set the same attribute, a hook wins, then the check, the client, the request and the SDK. |
| Flag types | `RequireFlag` takes on/off flags. [Handlers can read every type](#read-a-flag-in-a-handler). |
| Domains | Set `FlagConfig.Client` to `openfeature.NewClient("checkout")`. |
| Hooks | Add them to every check with `openfeature.AddHooks`, to those of a client with `client.AddHooks`, or to one `RequireFlag` with `Options`. |
| Tracking | Call `client.Track` with `c.Context()`, and the event belongs to the user of the request. Providers keep its name and details, so copy strings from `c` there with `strings.Clone`. |
| Provider states | Until the provider is ready, and after a fatal error, `Default` decides. A provider that is stale or reports an error is still asked, as it may have kept its flags. |
| Events | Use `openfeature.AddHandler`, for example to log when the provider loses its vendor. |
| Shutdown | Call `openfeature.Shutdown` from `app.Hooks().OnPostShutdown`, so that the provider can send what it still holds. The app has to stop gracefully, for example with `ListenConfig.GracefulContext`. |

## How it works

### Who a flag check is for

- Pass `c.Context()` to the SDK. It has the user that `New` set, and also the request's deadline and trace.
- Avoid passing `c` itself. The SDK finds the same user in it, but neither the deadline nor the trace. A provider that calls its vendor may also still read `c` when Fiber already uses it for another request.
- Add `New` after your authentication and before the first flag check. A flag that is the same for everyone, such as a kill switch, works without `New`.
- Each `New` adds to the ones before it, so a route can add what only it knows, such as a tenant from its path. If both set the same attribute, the later one wins. After `c.RestartRouting()`, the attributes from the first run are still there.
- For flag checks after the handler has returned, call `context.WithoutCancel(c.Context())` before it does, and pass on the result: directly to a goroutine, or through `c.Locals` to a WebSocket. Some middleware, such as [`otel`](../otel/README.md) and core's `timeout`, cancels the request's context when the handler is done. In core's `sse`, use `stream.Context()`.

### What the provider gets

- The provider gets everything that `EvaluationContext` returns, and may send it to the vendor. The middleware adds nothing, so an email or IP address only leaves your app if you add it.
- You can return values from `c` as they are. The middleware copies strings, also those in slices and maps, because providers may keep them after the request, for example to report who saw which variant. Copy others yourself, such as strings in a struct, with `strings.Clone`.

### When the provider has no value

- If a flag can't be evaluated, `RequireFlag` treats it as off. An outage or a typo in the flag key closes the route instead of opening it to everyone. The client gets the same 404, without the provider's error.
- Set `Default: true` for a feature that everyone already has, so an outage at the vendor doesn't take it away.
- To switch such a feature off, make the flag return `false`. Some providers let you disable the flag itself, and then it has no value, so `Default: true` keeps the route open.
- Set an `ErrorHandler` to answer failures in another way, for example with a 503. The SDK reports no error when no provider is set or the flag is disabled, so there `Default` still decides.
- If your provider calls its vendor for every check, set a short timeout on the provider. When the vendor hangs, every request waits that long before `Default` decides.

### Hiding a route completely

- By default, a closed route answers as Fiber does for an unknown one: with `fiber.ErrNotFound`, through the app's `ErrorHandler`. If your app has a handler for unknown routes at the end instead, use it as `Disabled` too.
- On a single route, `RequireFlag` only covers that route's method. `POST /beta` still gets a 405 that allows `GET` and `HEAD`. To hide the path for every method, use `app.Use("/beta", fiberopenfeature.RequireFlag("beta"))` or put the flag on a group. This doesn't work with `SkipUnmatchedRoutes`, which answers the 405 first.

### Caches

- Add `RequireFlag` before core's [`cache`](https://docs.gofiber.io/middleware/cache). The other way round, users whose flag is off can get the cached page. If the app is behind a CDN, also set the cache's `DisableCacheControl`. Otherwise it marks cached pages as `public`, and the CDN can give them to everyone.
- If a page differs by flag, send it with `Cache-Control: private`. Otherwise core's `cache` or a CDN can give one user's version to another.

### Cost

With two attributes, `New` adds about 0.8 µs and 12 allocations to a request, not counting your own function. `RequireFlag` adds about 1.2 µs and 10 allocations with the in-memory provider.
