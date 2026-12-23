---
id: openfeature
---

# OpenFeature

![Release](https://img.shields.io/github/v/tag/gofiber/contrib?filter=*openfeature*)
[![Discord](https://img.shields.io/discord/704680098577514527?style=flat&label=%F0%9F%92%AC%20discord&color=00ACD7)](https://gofiber.io/discord)
![Test](https://github.com/gofiber/contrib/workflows/Test%20OpenFeature/badge.svg)

Feature flag middleware for [Fiber](https://github.com/gofiber/fiber), built on the [OpenFeature SDK](https://github.com/open-feature/go-sdk). You can roll a feature out gradually or switch it off without deploying. `New` tells every flag check who the request is from, and `RequireFlag` puts routes behind a flag. The flags come from an [OpenFeature provider](https://openfeature.dev/ecosystem?instant_search%5BrefinementList%5D%5Btype%5D%5B0%5D=Provider&instant_search%5BrefinementList%5D%5Btechnology%5D%5B0%5D=Go), so changing vendors doesn't touch your handlers.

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

This package and the SDK's are both called `openfeature`. The examples import this one as `fiberopenfeature` and keep `openfeature` for the SDK.

`New` panics if the config has no `EvaluationContext`, and `RequireFlag` panics if the flag key is empty.

## Config

| Property | Type | Description | Default |
|:---------|:-----|:------------|:--------|
| Next | `func(fiber.Ctx) bool` | Skips the middleware when it returns true. | `nil` |
| EvaluationContext | `func(fiber.Ctx) openfeature.EvaluationContext` | Returns the targeting key, such as a user ID, and the attributes that flags can use. | Required |

## FlagConfig

| Property | Type | Description | Default |
|:---------|:-----|:------------|:--------|
| Next | `func(fiber.Ctx) bool` | Skips the check and lets the request through when it returns true. | `nil` |
| Client | `openfeature.IClient` | Evaluates the flag. Set it to use a domain's provider, for example `openfeature.NewClient("checkout")`. | `openfeature.NewDefaultClient()` |
| EvaluationContext | `func(fiber.Ctx) openfeature.EvaluationContext` | Adds to what `New` has set, for this check only. If both set the targeting key or the same attribute, this one wins. | `nil` |
| Options | `[]openfeature.Option` | SDK options for this check: `openfeature.WithHooks` and `openfeature.WithHookHints`. Put all hooks in one `WithHooks`, because a second one replaces the first. | `nil` |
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

If a route depends on several flags, add a `RequireFlag` for each.

### Read a flag in a handler

`RequireFlag` is for on/off flags. In a handler, use the SDK's client, which reads any kind of flag for the user that `New` set:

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

The third argument is what you get when the provider has no value. If you need the error too, use a method such as `client.StringValue`. `client.StringValueDetails` also returns the variant and the reason.

With the last argument, you can add attributes for one check. They don't go through `New`, so copy strings from `c` with `strings.Clone` first.

### Roll a flag out by company

Providers decide who is in a rollout by the targeting key, which is usually the user's ID. You can set a different one for a single flag:

```go
app.Get("/reports", fiberopenfeature.RequireFlag("new-reports", fiberopenfeature.FlagConfig{
	// Everyone in a company gets the new reports at the same time.
	EvaluationContext: func(c fiber.Ctx) openfeature.EvaluationContext {
		return openfeature.NewEvaluationContext(fiber.Locals[string](c, "companyID"), nil)
	},
}), newReports)
```

### Include visitors who aren't signed in

Without a targeting key, a provider can't tell visitors apart for a gradual rollout. Give each visitor a random one:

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

The 404 doesn't tell you whether the flag is off or the provider failed. To find out, add the SDK's logging hook. It logs every failure and, at debug level, every result with its reason:

```go
openfeature.AddHooks(hooks.NewLoggingHook(false, slog.Default()))
```

`hooks` is `github.com/open-feature/go-sdk/openfeature/hooks`. Pass `true` to log the evaluation context as well.

## How OpenFeature features work with Fiber

| Feature | With Fiber |
|:--------|:-----------|
| Targeting | `New` sets the evaluation context of the request, and `FlagConfig.EvaluationContext` adds to it for one check. Attributes that are the same for every request, such as the region, can go into `openfeature.SetEvaluationContext`. If the same attribute is set in several places, a hook wins, then the check, the client, the request and the SDK. |
| Flag types | `RequireFlag` takes on/off flags. [Handlers can read every type](#read-a-flag-in-a-handler). |
| Domains | Set `FlagConfig.Client` to the domain's client, for example `openfeature.NewClient("checkout")`. |
| Hooks | Add them to every check with `openfeature.AddHooks`, to one client's checks with `client.AddHooks`, or to a single `RequireFlag` with `Options`. |
| Tracking | Call `client.Track` with `c.Context()` to record an event for the user of the request. Providers keep the event's name and details, so copy strings from `c` with `strings.Clone` first. |
| Provider states | `Default` decides until the provider is ready, and again after a fatal error. The SDK still asks a provider that is stale or reports an error, because it may have kept its flags. |
| Events | Use `openfeature.AddHandler`, for example to log when the provider loses the connection to its vendor. |
| Shutdown | Call `openfeature.Shutdown` from `app.Hooks().OnPostShutdown`, so the provider can send what it still holds. Fiber only runs that hook on a graceful shutdown, for example with `ListenConfig.GracefulContext`. |

## How it works

### Who a flag check is for

- Pass `c.Context()` to the SDK. It has the user that `New` set, as well as the request's deadline and trace.
- Avoid passing `c` itself. The SDK finds the same user in it, but not the deadline or the trace. A provider that calls its vendor can also end up reading `c` after Fiber has reused it for another request.
- Add `New` after your authentication and before the first flag check. A flag that is the same for everyone, such as a kill switch, works without `New`.
- Each `New` adds to the ones before it, so a route can add its own attributes, such as a tenant from its path. If two set the same attribute, the later one wins. After `c.RestartRouting()`, the attributes from the first run are still there.
- Some middleware, such as [`otel`](../otel/README.md) and core's `timeout`, cancels the request's context when the handler is done. To check flags after that, call `context.WithoutCancel(c.Context())` while the handler is still running and pass on the result, directly to a goroutine or through `c.Locals` to a WebSocket. In core's `sse`, use `stream.Context()`.

### What the provider gets

- Everything that `EvaluationContext` returns goes to the provider, which may send it to the vendor. The middleware adds nothing, so an email or IP address only leaves your app if you add it.
- You can return values from `c` as they are. The middleware copies strings, including those in slices and maps, because providers may keep them after the request, for example to report who saw which variant. Strings in other types, such as structs, are not copied, so use `strings.Clone` for those.

### When the provider has no value

- If a flag can't be evaluated, `RequireFlag` treats it as off, so an outage or a typo in the flag key closes the route. The response is the same 404, without the provider's error.
- Set `Default: true` for a feature that everyone already has, so an outage at the vendor doesn't take it away.
- To switch such a feature off, make the flag return `false`. Some providers also let you disable the flag itself, but then it has no value, and `Default: true` keeps the route open.
- Set an `ErrorHandler` to answer failures in another way, for example with a 503. The SDK reports no error when no provider is set or the flag is disabled, so `Default` still decides in those cases.
- If your provider calls its vendor for every check, set a short timeout on the provider. When the vendor hangs, every request waits that long before `Default` decides.

### Hiding a route completely

- By default, a closed route answers like an unknown one in Fiber: it returns `fiber.ErrNotFound`, which goes through the app's `ErrorHandler`. If your app ends with its own handler for unknown routes, use that as `Disabled` too.
- On a single route, `RequireFlag` only covers that route's method, so `POST /beta` still gets a 405 that lists `GET` and `HEAD`. To hide the path for every method, use `app.Use("/beta", fiberopenfeature.RequireFlag("beta"))` or put the flag on a group. This doesn't work with `SkipUnmatchedRoutes`, which answers the 405 first.

### Caches

- Add `RequireFlag` before core's [`cache`](https://docs.gofiber.io/middleware/cache). The other way round, users whose flag is off can get the cached page. If the app is behind a CDN, also set the cache's `DisableCacheControl`. Without it, cached pages are marked as `public`, and the CDN can give them to everyone.
- If a page differs by flag, send it with `Cache-Control: private`. Otherwise core's `cache` or a CDN can give one user's version to another.

### Cost

With two attributes, `New` adds about 0.8 µs and 12 allocations to a request, not counting your own function. `RequireFlag` adds about 1.2 µs and 10 allocations with the in-memory provider.
