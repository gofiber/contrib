---
id: uptime
---

# Uptime

![Release](https://img.shields.io/github/v/tag/gofiber/contrib?filter=*uptime*)
[![Discord](https://img.shields.io/discord/704680098577514527?style=flat&label=%F0%9F%92%AC%20discord&color=00ACD7)](https://gofiber.io/discord)
![Test](https://github.com/gofiber/contrib/workflows/Test%20Uptime/badge.svg)

Uptime middleware for [Fiber](https://github.com/gofiber/fiber) that records
in-process heartbeat history and serves a lightweight status page.

**Compatible with Fiber v3.**

## Preview

![Uptime dashboard, light theme](https://raw.githubusercontent.com/gofiber/contrib/main/v3/uptime/screenshots/dashboard-light.png)

![Uptime dashboard, dark theme](https://raw.githubusercontent.com/gofiber/contrib/main/v3/uptime/screenshots/dashboard-dark.png)

## Install

```sh
go get -u github.com/gofiber/fiber/v3
go get -u github.com/gofiber/contrib/v3/uptime
go get -u github.com/gofiber/storage/redis/v3
```

## Signature

```go
uptime.New(config ...uptime.Config) fiber.Handler
uptime.NewRedisStore(ctx context.Context, cfg uptime.RedisStoreConfig) (storage.Store, error)
uptime.RemoveService(ctx context.Context, store *fiberredis.Storage, keyPrefix, serviceID string) error
```

## Basic usage

```go
package main

import (
	"github.com/gofiber/contrib/v3/uptime"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/log"
	fiberredis "github.com/gofiber/storage/redis/v3"
)

func main() {
	app := fiber.New()
	store := fiberredis.New()
	app.Hooks().OnPostShutdown(func(_ error) error {
		return store.Close()
	})

	app.Use(uptime.New(uptime.Config{
		App:         app,
		Store:       store,
		ServiceID:   "api",
		ServiceName: "API",
	}))

	app.Get("/", func(c fiber.Ctx) error {
		return c.SendString("ok")
	})

	log.Fatal(app.Listen(":3000"))
}
```

Open:

- `http://localhost:3000/uptime`
- `http://localhost:3000/uptime/api/status`

## Endpoint probes

By default, uptime records a heartbeat for the current process identified by
`ServiceID`. You can also configure HTTP endpoints. Each endpoint is shown as a
separate service on the dashboard and in the JSON API.

```go
app.Use(uptime.New(uptime.Config{
	App:   app,
	Store: store,
	Endpoints: []uptime.EndpointConfig{
		{
			ID:                  "api-health",
			Name:                "API Health",
			URL:                 "https://api.example.com/health",
			Method:              "GET",
			Interval:            10 * time.Second,
			Timeout:             3 * time.Second,
			ExpectedStatusCodes: []int{200, 204},
		},
	},
}))
```

When `ExpectedStatusCodes` is empty, any `2xx` or `3xx` response is considered
up. Failed probes do not write heartbeat slots, so the endpoint naturally moves
to yellow, red, or down as slots are missed.

Every instance runs its own probes, so N replicas sharing a `StorageKeyPrefix`
send N times the probe traffic to each target. A slot counts as up when any
replica saw the endpoint up.

Every probe opens a connection of its own, with the settings of
`http.DefaultTransport`, and closes it when the probe ends, so the reported
duration includes connecting. A response with more than 256 KB of headers counts
as a failed request. If the application has replaced `http.DefaultTransport` with
something other than an `*http.Transport`, probes use that as it is. A target
that stops reading can then hold up a probe, and the shutdown, beyond `Timeout`.

The first probe runs when `New` is called, before `app.Listen` has opened the
port. Endpoints pointing at the app's own routes therefore miss their first
slot or two on startup.

`New` panics if the settings of an endpoint would make its probe break RFC 9110:

- `Expect: 100-continue`, because probes have no content.
- `TE` for an `http` URL without `Connection: TE`.
- `Upgrade` without `Connection: Upgrade`.
- The `TRACE` method with credentials: a user name or password in the URL, or an
  `Authorization`, `Proxy-Authorization`, or `Cookie` header.

### Probe result hook

Set `OnProbeResult` to observe completed endpoint checks, including the initial
probe. It requires `Endpoints`; the `ServiceID` process heartbeat produces no
events. Add this field to `uptime.Config` in the example above (import `context`):

```go
OnProbeResult: func(_ context.Context, result uptime.ProbeResult) {
	log.Infof("endpoint=%q success=%t status=%d duration=%s",
		result.EndpointID, result.Success, result.StatusCode, result.Duration)
},
```

The callback runs synchronously: calls for one endpoint are ordered, different
endpoints may call it concurrently. A slow callback delays that endpoint's
recording and shutdown, so return quickly and respect the context, which is
canceled on shutdown. Do not shut down the app from the callback. Panics are
recovered and logged.

`Success` follows `ExpectedStatusCodes`. Failed requests (DNS, connection, TLS,
timeout) report status code zero; probes interrupted by shutdown before a
response report nothing. A result describes the probe, not its persistence.

## Redis

Redis state is stored through `github.com/gofiber/storage/redis/v3`. Create the
Fiber Redis storage in your app and pass it to the uptime config. By default,
that storage package connects to `127.0.0.1:6379` and database `0`.

```go
store := fiberredis.New(fiberredis.Config{
	Addrs:    []string{"127.0.0.1:6379"},
	Password: "",
	Database: 0,
})
app.Hooks().OnPostShutdown(func(_ error) error {
	return store.Close()
})

app.Use(uptime.New(uptime.Config{
	App:              app,
	Store:            store,
	ServiceID:        "api",
	StorageKeyPrefix: "fiber:uptime",
}))
```

The middleware uses `Conn()` from the Fiber Redis storage to run the uptime
queries it needs. Use a dedicated Redis database or a distinct
`StorageKeyPrefix` when multiple environments share the same Redis server. The
caller owns the Redis storage lifecycle. Close the Redis storage after the
Fiber app has shut down, for example from `OnPostShutdown`, so uptime can stop
its background recorders first.

When multiple uptime instances share the same Redis database and
`StorageKeyPrefix`, use the same `Timezone` and heartbeat or probe interval for
the same `ServiceID` or endpoint `ID`. If those settings need to differ, use
distinct service IDs, endpoint IDs, or storage prefixes.

### Using the Redis store without middleware

`NewRedisStore` returns the public
`github.com/gofiber/contrib/v3/uptime/storage.Store`, initialized and ready for
concurrent queries and writes without middleware. Invalid configuration or
initialization failure returns a nil store and an error.

```go
package main

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/gofiber/contrib/v3/uptime"
	fiberredis "github.com/gofiber/storage/redis/v3"
	"github.com/redis/go-redis/v9"
)

func main() {
	client := redis.NewClient(&redis.Options{
		Addr:                  "127.0.0.1:6379",
		ContextTimeoutEnabled: true,
	})
	defer client.Close()
	redisStorage := fiberredis.NewFromConnection(client)
	defer redisStorage.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	store, err := uptime.NewRedisStore(ctx, uptime.RedisStoreConfig{
		Store:            redisStorage,
		StorageKeyPrefix: "fiber:uptime",
		RetentionDays:    90,
	})
	if err != nil {
		log.Print(err)
		return
	}
	services, err := store.ListServices(ctx)
	if err != nil {
		log.Print(err)
		return
	}
	fmt.Printf("%d services\n", len(services))
}
```

Initialization passes the context to Redis; network timeouts still depend on the
client configuration. `ContextTimeoutEnabled`, used above with
`fiberredis.NewFromConnection`, enables go-redis to apply context deadlines to I/O.
Cancellation does not guarantee an immediate return. On initialization failure,
`errors.Is` can inspect both the underlying error and any `ctx.Err()`.

An empty `StorageKeyPrefix` defaults to `fiber:uptime`. Prefix normalization matches the
built-in backend, trimming leading/trailing colons. Zero `RetentionDays` defaults
to 90; negative values or an overflowing TTL are rejected. State expiry follows
[Key expiry](#key-expiry); instance metadata expires after 24 hours. The factory starts
no workers, HTTP service, or automatic maintenance. The store can also be passed
to `Config.Storage`; match its retention setting to the factory's.

:::caution
`UpsertService`, `UpsertInstance`, `WriteHeartbeat`, `RollupDaily`, and `Cleanup`
modify monitoring data. Coordinate changes to records used by an active monitor,
and use its Redis database, key prefix, and retention settings. Multiple queries
do not form a transactionally consistent snapshot.
:::

The caller owns the Fiber Redis storage and any separately borrowed client.
The factory never closes them, even on failure. Close them after all users have stopped.

### Key expiry

Service, sample and daily keys carry a TTL of `RetentionDays + 1` days that is
re-armed on every write. Background maintenance normally removes them long
before that, so the TTL only matters once no process is left to run the
cleanup: a decommissioned service, a changed key prefix, an app that never
comes back. Without it those keys would stay in Redis forever.

The `services` registry set is shared by all instances under a prefix and is
never expired. Service hashes receive a TTL when registered, even before their
first heartbeat. Use `RemoveService` to clear a service and its registry entry.

### Removing a service

When using the built-in Redis `Store` path, the dashboard lists every service
found under `StorageKeyPrefix`, not just the ones in the current config.
Services are never dropped automatically while their retention window keeps
being refreshed, so renaming `ServiceID` or an endpoint `ID`, or removing an
endpoint, leaves the old identifier behind as a row that reports down forever.
Delete it explicitly:

```go
err := uptime.RemoveService(context.Background(), store, "fiber:uptime", "old-endpoint-id")
```

Pass the same `StorageKeyPrefix` the middleware or `NewRedisStore` uses, or `""` for the default.
This removes the service, its history and its raw samples.

Remove the service from your config and restart before calling it. Calling it
while the service is still being recorded takes it off the dashboard for good,
but in-flight heartbeats will recreate partial keys; those carry the TTL above
and expire on their own.

`RemoveService` applies to the built-in Redis path and data written through
`NewRedisStore`. Other custom storage backends may expose their own removal operation.

## Custom storage

For most users, the built-in Redis `Store` path remains the simplest
integration. `Storage` is the advanced extension point for applications
that need a custom persistence backend. Provide an implementation of
`github.com/gofiber/contrib/v3/uptime/storage.Store` through `Storage`:

```go
app.Use(uptime.New(uptime.Config{
	App:       app,
	Storage:   myStore,
	ServiceID: "api",
}))
```

Custom stores must be ready before calling `uptime.New`, safe for concurrent
use, and return from a call when its context ends. The caller owns their
lifecycle and should close underlying resources after the Fiber application has
shut down; uptime does not close custom stores.
`Store` and `Storage` are mutually exclusive, and `StorageKeyPrefix` applies
only to the built-in Redis `Store` path. Redis remains the built-in storage
integration.

## Snapshots and custom UI

The dashboard and JSON API share an in-memory snapshot, limiting backing-store
work on public status routes. It is held for one `SampleInterval`, or for the
shortest interval any service in it is tracked at when an endpoint is probed
faster than that, counted from the end of the refresh that built it. Cache
hits do not recompute `current_status`, so while refreshes succeed it can
trail the live status by that hold time plus the refresh; a failed refresh
keeps the last good snapshot's value.

If a refresh fails, the last snapshot is served with `storage.status` set to
`degraded` and the same fixed `last_error` label the live status uses; the
backing store's own message goes to the log rather than the public payload. A
failed refresh restarts the interval like a successful one, so an outage cannot
turn every request into another attempt against the unavailable store. Before
the first snapshot exists there is nothing to serve: the routes answer `500`
and the failure is held for one `SampleInterval`, at most 5 seconds.

Up to 256 requests wait for a running refresh, until their own context ends or
the refresh has taken 5 seconds. Then they get the last snapshot, and so do all
further requests. It is marked `degraded` once the 5 seconds are over. The
refresh has a context of its own, without the values of the request's context,
and is canceled after 30 seconds.

The same snapshot payload is available at `UI.Path + "/api/status"` for custom
dashboards.

The built-in dashboard polls that endpoint every `SampleInterval`, but no more
often than every 10 seconds. It stops polling while its browser tab is hidden
and refreshes as soon as the tab is visible again, so a forgotten tab does not
keep reading the backing store.

The page shows `Updating` after a click on **Refresh**, and while it replaces
results that are out of date, for example after the tab was hidden for a while.
A request that fails, or is aborted after the polling interval or 30 seconds,
whichever is shorter, marks the dashboard `Not updating` while the last
successful snapshot stays on screen. If the server answers with `401`, `403`, or
a sign-in page, a notice says that it refused the request and offers to reload
the page. `Storage problem` means the API reported a `storage.status` other than
`ok`. When results may be out of date, the headline is in the past tense and
gives the time they are from.

Screen readers are told when the `Live`, `Not updating`, or `Storage problem`
state changes, when a service goes down or comes back, and when a refresh that
the visitor started is done, but not on every automatic refresh.

## Dashboard

The page opens with a headline that says whether anything is down, which
services, and since when. Below it, each service shows its state, uptime,
estimated downtime, last heartbeat, and daily history. Services that are down
come first. Pointing at a day, tapping it, or moving to it with the arrow keys
shows its figures and marks the same day on every other service.

With two or more services, the list can be filtered to those that are down or
had downtime. With eight or more, it can also be searched and sorted.

### Layouts

`UI.Layout` selects the layout that opens first. Every layout shows the same
data.

| Value | Constant | Design |
|:--|:--|:--|
| `lines` | `uptime.LayoutLines` | One timeline for all services, followed by a row for each. Days with downtime drop below the line, and worse days drop further. This is the default. |
| `bars` | `uptime.LayoutBars` | One bar per day for each service, across the full page width. |
| `calendar` | `uptime.LayoutCalendar` | A card for each service with a dated month calendar. |
| `table` | `uptime.LayoutTable` | A compact table, with the headline and filters in a side panel. It suits a long list of services. |
| `classic` | `uptime.LayoutClassic` | The original design of this page: a framed card for each service, with one square per day. |

A switch on the page lets visitors choose another layout for themselves. Set
`DisableLayoutSwitch` to hide it and show `UI.Layout` to everyone:

```go
app.Use(uptime.New(uptime.Config{
	App:       app,
	Store:     store,
	ServiceID: "api",
	UI: uptime.UIConfig{
		Layout:              uptime.LayoutCalendar,
		DisableLayoutSwitch: true,
	},
}))
```

The pictures at the top of this page show `lines`. These are the other layouts
with the same data:

#### Bars

![Uptime dashboard, Bars layout](https://raw.githubusercontent.com/gofiber/contrib/main/v3/uptime/screenshots/dashboard-bars.png)

#### Calendar

![Uptime dashboard, Calendar layout](https://raw.githubusercontent.com/gofiber/contrib/main/v3/uptime/screenshots/dashboard-calendar.png)

#### Table

![Uptime dashboard, Table layout](https://raw.githubusercontent.com/gofiber/contrib/main/v3/uptime/screenshots/dashboard-table.png)

#### Classic

![Uptime dashboard, Classic layout](https://raw.githubusercontent.com/gofiber/contrib/main/v3/uptime/screenshots/dashboard-classic.png)

### Light and dark

The page follows the visitor's system setting until they pick light or dark.
Their theme and layout are stored in their own browser, in `localStorage` under
`uptime:theme` and `uptime:layout`, as long as they differ from the default. The
page never sends them to the server.

### Without JavaScript

If JavaScript is turned off or blocked, or the browser is too old for the page's
script, visitors get a plain table of each service's state, uptime, estimated
downtime, and last heartbeat. Services that are down come first. The text above
the table names them and reports any storage problem.

The page's styles and scripts are inline, so an application that sends a
`Content-Security-Policy` has to allow them on this route. The strictest policy
that works with the default favicon is:

```text
default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; connect-src 'self'; img-src data:
```

## Service details

Selecting a service opens a chart of its uptime by day, a table of its days, and
these figures, all for the same `DaysToShow` window as the history:

- **Uptime**: total up slots divided by total expected slots across valid days,
  rather than an average of daily percentages. It is rounded down, so only a
  perfect record reads `100%`.
- **Checks passed**: the same two totals as counts.
- **Estimated downtime**: the sum of the daily estimated downtime.
- **Days with downtime**: valid days with at least one missed expected slot.
- **Days in a row without downtime**: consecutive perfect days backward from the
  newest valid day, including today when every completed expected slot so far is
  up. Newest no-data days are skipped; an internal no-data gap or imperfect day
  stops the count. `N+` means it reaches the window boundary and the service
  existed before that window, so the run may be longer.

Days without data or expected slots do not contribute to these figures and are
not treated as downtime. With no valid days, the figures read `No data`. The
chart needs at least two valid days, and missing days create gaps in it.

Open services stay open across automatic refreshes. The page address points to
the last one opened, so it can be copied as a link to that service. Reloading
the page closes the others. Charts are rendered only while a service is open.
They use native SVG and Vanilla JavaScript, with zero additional dependencies,
storage queries, or persistent data. The chart's gridlines use round
percentages, it exposes its latest and lowest values to assistive technologies,
and on touch screens a tap or horizontal drag on it shows a day's values.

Each service in the status JSON also includes a `summary` object with
`has_data`, `availability_rate`, `estimated_downtime_seconds`, `affected_days`,
`stable_streak_days`, and `stable_streak_capped`. When `has_data` is false, the
numeric fields are zero and `stable_streak_capped` is false; clients should
display no data rather than 0% availability. These metrics add no latency,
incident, or alerting semantics and require no new configuration.

## Dashboard favicon

The built-in dashboard includes an embedded favicon by default. Set
`UI.FaviconURL` to override it with either a root-relative path served by the
same application or an absolute HTTP(S) URL:

```go
app.Use(uptime.New(uptime.Config{
	App:       app,
	Store:     store,
	ServiceID: "api",
	UI: uptime.UIConfig{
		FaviconURL: "/assets/favicon.svg",
	},
}))
```

Filesystem paths such as `./favicon.ico` are not supported directly.
Expose a local file through a Fiber route or static handler, then configure its
URL. Remote favicon URLs cause each dashboard visitor's browser to contact that
remote host, so a same-origin URL is preferred for private deployments.

## Config

| Property | Type | Description | Default |
|:--|:--|:--|:--|
| App | `*fiber.App` | Fiber app used to register the shutdown hook that closes the uptime runtime. | Required |
| Next | `func(fiber.Ctx) bool` | Skip the uptime handler when true. | `ConfigDefault.Next` (`nil`) |
| ServiceID | `string` | Stable service identifier for the current process. Required only when `Endpoints` is empty. | `""` |
| ServiceName | `string` | Display name. | `ServiceID` |
| ServiceDescription | `string` | Display description. | `""` |
| Endpoints | `[]uptime.EndpointConfig` | Optional HTTP endpoints to probe as tracked services. | `nil` |
| OnProbeResult | `func(context.Context, uptime.ProbeResult)` | Optional callback for completed endpoint probes. Requires `Endpoints`. See [Probe result hook](#probe-result-hook). | `nil` |
| SampleInterval | `time.Duration` | Heartbeat interval. | `3 * time.Second` |
| RetentionDays | `int` | Days to retain daily history; zero uses the default, negative values are invalid. Redis requires at most `106750` days to fit its expiry backstop in `time.Duration`; custom `Storage` has no Redis-specific limit. | `90` |
| DaysToShow | `int` | Number of days shown in snapshots and dashboard, at most `RetentionDays`. | `30` |
| Timezone | `*time.Location` | Timezone for day and slot boundaries. | `time.Local` |
| NodeID | `int64` | Optional node value used for generated instance IDs. | `0` |
| InstanceID | `int64` | Explicit process instance ID. | Generated |
| IDGenerator | `uptime.IDGenerator` | Custom instance ID generator. | `nil` |
| Store | `*fiberredis.Storage` | Fiber Redis storage instance from `github.com/gofiber/storage/redis/v3`. | Required unless `Storage` is set. |
| Storage | `storage.Store` | Custom uptime storage backend. | Required unless `Store` is set. |
| StorageKeyPrefix | `string` | Prefix for uptime Redis keys. Applies only when `Store` is used. | `"fiber:uptime"` |
| UI | `uptime.UIConfig` | Dashboard copy, favicon, [layout](#layouts), and thresholds. `FaviconURL` accepts a root-relative path or absolute HTTP(S) URL. `Layout` is `lines`, `bars`, `calendar`, `table`, or `classic`; `DisableLayoutSwitch` hides the switch. Threshold values are configurable in `(0, 1]`; zero uses the defaults. | Embedded favicon, English UI, `lines` layout with the switch, green at `99.9%`, yellow at `99%` |

### EndpointConfig

| Property | Type | Description | Default |
|:--|:--|:--|:--|
| ID | `string` | Stable endpoint identifier. | Required |
| Name | `string` | Display name. | `ID` |
| Description | `string` | Display description. | `""` |
| URL | `string` | Absolute `http` or `https` URL to probe. | Required |
| Method | `string` | HTTP method used for the probe. | `GET` |
| Headers | `map[string]string` | Optional request headers sent with each probe. | `nil` |
| ExpectedStatusCodes | `[]int` | Status codes that mark the endpoint up. Empty means any `2xx` or `3xx`. | `nil` |
| Interval | `time.Duration` | Endpoint heartbeat interval. | `Config.SampleInterval` |
| Timeout | `time.Duration` | Maximum duration for one probe. | `5 * time.Second` |

## Handler behavior

The Fiber handler serves:

- `/uptime`
- `/uptime/`
- `/uptime/api/status`

`GET` and `HEAD` are supported. Other methods return `405 Method Not Allowed`.
Requests outside `UI.Path`, including unknown uptime subpaths, are passed to the
next handler.

The handler matches request paths against `UI.Path` (default `/uptime`).
When mounted under a Fiber group, a `Use` prefix, or in a sub-app, the match is
relative to that mount point. If `UI.Path` already starts with the mount point,
or the mount point has route parameters, `UI.Path` is the full path. Each mount
serves the page at this one path only.

The middleware does not read request bodies, capture response bodies, or wrap
business handlers. Process heartbeats and endpoint probes are run by background
tickers owned by the uptime runtime.

## Performance notes

Store writes and endpoint probes happen on background tickers, not on every
business request. The dashboard and JSON API answer from the shared
[snapshot](#snapshots-and-custom-ui), so reads from the backing store do not grow
with the number of visitors.

Each response holds the full history of every service, about 220 KB of JSON for
42 services over 30 days, and an open dashboard requests it with every poll.
Fiber's compress middleware reduces that to about 10 KB. Register it before the
uptime middleware, for the whole application or only for this path:

```go
app.Use("/uptime", compress.New())
app.Use(uptime.New(uptime.Config{
	App:       app,
	Store:     store,
	ServiceID: "api",
}))
```

Both routes send `Cache-Control: no-store`, so Fiber's cache middleware and
shared caches do not store their responses.

## Concurrency safety

Uptime middleware instances are safe for concurrent use after construction.
Concurrent requests share one snapshot. Redis commands are issued through the
Fiber Redis storage connection and are safe for concurrent use by the background
recorder and Fiber handlers.

`Config.App` is required so `New` can register a Fiber shutdown hook that stops
the uptime runtime. The caller owns the Redis storage lifecycle and should close
it after the app has shut down, for example from `OnPostShutdown` or a signal
handler that closes Redis after `app.Shutdown` returns. A store call or callback that
ignores its canceled context, such as one of a Redis client without timeouts, holds up
the shutdown for 10 seconds at most.

## Security notes

Mount the dashboard on an internal or protected route when uptime history should
not be public. The middleware does not log request bodies, response bodies,
authorization headers, cookies, or query strings. Endpoint probe response bodies
are closed without being read. Avoid putting secrets in endpoint URLs because
URLs may still appear in upstream infrastructure logs outside this middleware.
