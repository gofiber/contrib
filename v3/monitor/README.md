---
id: monitor
---

# Monitor

![Release](https://img.shields.io/github/v/tag/gofiber/contrib?filter=*monitor*)
[![Discord](https://img.shields.io/discord/704680098577514527?style=flat&label=%F0%9F%92%AC%20discord&color=00ACD7)](https://gofiber.io/discord)
![Test](https://github.com/gofiber/contrib/workflows/Test%20Monitor/badge.svg)

Monitor is a Fiber middleware that exposes real-time process, Go runtime,
system, and HTTP service metrics through a built-in dashboard and JSON
snapshot.

The v3 monitor dashboard has been redesigned with an embedded,
dependency-free UI and richer runtime and system metrics. Existing
`monitor.New(config...)` usage remains source compatible.

Monitor does not persist metrics, run a background collection loop, or replace
Prometheus, OpenTelemetry, or an APM.

**Compatible with Fiber v3.**

## Preview

![Monitor dashboard with a past incident selected](https://raw.githubusercontent.com/gofiber/contrib/main/v3/monitor/screenshots/dashboard-light.png)

![Monitor dashboard in the dark theme during an incident](https://raw.githubusercontent.com/gofiber/contrib/main/v3/monitor/screenshots/dashboard-dark.png)

Both images show sample data.

## Install

```sh
go get github.com/gofiber/contrib/v3/monitor
```

## Signature

```go
monitor.New(config ...monitor.Config) fiber.Handler
```

## Usage

The existing route-mounted form continues to serve HTML and JSON at whichever
path you choose:

```go
app.Get("/metrics", monitor.New())
```

Request the same endpoint with `Accept: application/json` to receive the raw
snapshot. A route-only mount does not see application traffic, so its HTTP
request metrics remain empty. In that case the dashboard omits the HTTP charts
and shows the setup that would record them.

To collect HTTP metrics for the whole application, mount one monitor instance
app-wide and use `Next` to pass non-monitor requests downstream:

```go
package main

import (
    "github.com/gofiber/contrib/v3/monitor"
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/log"
    "github.com/gofiber/fiber/v3/middleware/recover"
)

func main() {
    app := fiber.New()

    app.Use(monitor.New(monitor.Config{
        Next: func(c fiber.Ctx) bool {
            return c.Path() != "/metrics"
        },
    }))

    app.Get("/", func(c fiber.Ctx) error {
        return c.SendString("Hello, World!")
    })

    log.Fatal(app.Listen(":3000"))
}
```

Open `http://localhost:3000/metrics`. Requests for the monitor endpoint itself
are not included in the HTTP metrics.

For production deployments, protect the endpoint with authentication, network
restrictions, or a reverse proxy. Place endpoint-specific authentication before
monitor:

```go
app.Use("/metrics", authMiddleware)
app.Use(monitor.New(monitor.Config{
    Next: func(c fiber.Ctx) bool { return c.Path() != "/metrics" },
}))
```

When the application uses Fiber's recover middleware, place it after monitor so
recovered panics are observed as `5xx` responses:

```go
app.Use(
    monitor.New(monitor.Config{
        Next: func(c fiber.Ctx) bool {
            return c.Path() != "/metrics"
        },
    }),
    recover.New(),
)
```

For instrumented requests that return an error, monitor invokes the
application's configured Fiber `ErrorHandler` before recording the response.
This makes status metrics match the response sent to the client, including
custom error statuses. The error is therefore consumed at the monitor layer and
does not propagate to middleware mounted before it, except for a request Fiber's
`timeout` middleware answered: as with Fiber's logger, that error is returned, so
middleware mounted before monitor, such as `cache`, leaves that response alone;
an error-handling middleware mounted before it should check `c.IsAbandoned()`
before it writes a response.

A request is counted once, also when the `ErrorHandler` or a handler after
monitor calls `c.RestartRouting()`. If the server refuses to read a request, for
example because its body is over `BodyLimit`, it is counted with the status of
the refusal. Refusals with a `5xx`, such as a reset connection, are not counted,
because they say nothing about the service.

## Config

```go
app.Use(monitor.New(monitor.Config{
    Next: func(c fiber.Ctx) bool { return c.Path() != "/metrics" },
    Title:       "My Service",
    Description: "Live runtime and HTTP statistics.",
    Footer:      "Internal operations dashboard.",
    FaviconURL:  "/assets/favicon.svg",
    Refresh:     3 * time.Second,
}))
```

| Field                  | Type                   | Default             | Description |
| ---------------------- | ---------------------- | ------------------- | ----------- |
| `Next`                 | `func(fiber.Ctx) bool` | `nil`               | Passes matching requests downstream and includes them in HTTP metrics. A false result serves monitor on the current path. |
| `Title`                | `string`               | `Fiber Monitor`     | Document title and dashboard heading. |
| `Description`          | `string`               | See `ConfigDefault` | Text displayed below the heading. |
| `Footer`               | `string`               | See `ConfigDefault` | Text displayed at the bottom of the page. |
| `FaviconURL`           | `string`               | Built-in SVG        | Root-relative path or absolute HTTP(S) URL. |
| `Refresh`              | `time.Duration`        | `3s`                | Browser polling interval and server snapshot cache TTL; values below `1s` are clamped. |
| `APIOnly`              | `bool`                 | `false`             | Returns JSON regardless of the request `Accept` header. |
| `EnableGCPauseMetrics` | `bool`                 | `false`             | Enables exact last/window/total GC pause metrics through `runtime.ReadMemStats`, which briefly stops the Go runtime. |
| `CustomHead`           | `string`               | Deprecated          | Retained for source compatibility and ignored by the embedded dashboard. |
| `FontURL`              | `string`               | Deprecated          | Retained for source compatibility; no external font is loaded. |
| `ChartJSURL`           | `string`               | Deprecated          | Retained for source compatibility; the dashboard draws its own charts. |

Default runtime metrics use `runtime/metrics` and avoid the explicit
stop-the-world snapshot performed by `runtime.ReadMemStats`. With these defaults,
the dashboard charts the number of garbage collections. Applications that need
exact GC pause times and a chart of them can opt in:

```go
app.Use(monitor.New(monitor.Config{
    Next:                 func(c fiber.Ctx) bool { return c.Path() != "/metrics" },
    EnableGCPauseMetrics: true,
}))
```

## Dashboard

The header says whether the service is fine. Below it, the charts share one time
axis, and a details column lists every other value of the snapshot.

### Checks

These checks decide what the header says. The history strip above the charts
marks the readings that caused a problem.

| Check                 | Warning                       | Critical |
| --------------------- | ----------------------------- | -------- |
| 5xx, last minute      | 1% of responses               | 5% of responses and at least 5 failures |
| Restarts, last minute | 3 restarts                    | |
| Failed readings       | 2 interruptions in a minute   | |
| Host CPU              | 90% for 5 readings in a row   | |
| Host memory           | 90%                           | 95% |
| Disk                  | 90%                           | 95% |

If a single reading is critical for 5xx, the header changes at once, and the
check covers the time since that reading instead of the whole minute. The
incident stays in the header while it lasts and fades out after it ends. The
page shows how much time a check covers, for example `5xx, last 24 s`.

Values that hover around a limit do not flip the header. A 5xx warning clears
when the share is a fifth below its limit, and a warning about the host when the
value has stayed below its limit for a minute. With a `Refresh` above 30
seconds, all checks use two refresh intervals instead of a minute.

Restarts and failed readings are only listed while they warn:

- One or two restarts show up as a note in the header. The check is off while
  several processes take turns answering, because a rolling deployment starts
  one new process after another.
- A reading has failed when the monitor does not answer with a snapshot. A
  single interruption changes the header only while it lasts. If another one
  follows within a minute, for example because one of several processes is dead,
  the header keeps showing how many of the last readings failed. When repeated
  restarts explain the failures, it mentions only the restarts.

The first reading after opening the page can cover any length of time since the
last visit, so the 5xx check usually waits for the second one. The header has no
color until then, unless another check warns. A count marked
`about` is an estimate: another open page read a snapshot in between, and this
page cannot tell what was in it. A route-only mount has no 5xx check.

The limits are fixed and meant for someone looking at the page. They do not
replace alerting.

### Charts

- Up to eight charts cover requests, errors, latency, CPU, memory, goroutines,
  garbage collection, and network traffic.
- The time window is 1, 5, or 15 minutes, or longer with a `Refresh` above 3
  seconds. The browser remembers the choice.
- Point at a chart to see the values at that moment in all charts. Click, tap,
  drag, or use the slider above the charts to hold the moment and show its full
  snapshot in the details. `Esc` or **Back to now** returns to the newest
  reading.
- Missing data leaves a gap. A band on the time axis shows what interrupted the
  readings, such as a pause, a hidden tab, or a server that did not answer, and
  the first reading after it names the interruption too. A dashed line marks a
  restart or a reading from another process.
- Latency percentiles are upper bounds because durations are counted in buckets.
  `≤25 ms` means 25 ms or less.
- **Save history**, next to the time windows, downloads the readings that the
  page keeps. **Copy JSON**, above the details, copies the snapshot of the
  moment in view.

The page starts collecting readings when it opens, keeps them in its browser
tab, and loses them on a reload. It keeps as much as the longest time window
shows, which is 15 minutes unless `Refresh` is above 3 seconds, so save the
history of an incident before it leaves that window.

When several processes share one address, as with Fiber's prefork mode or a load
balancer, each poll can reach a different one, and every process keeps its own
counters. The header says so when that happens, and the charts show the readings
as points instead of joining them into one line. The 5xx check compares each
reading with an earlier one from the same process and adds up the results.

If your session ends and the monitor redirects to a sign-in page or answers 401
or 403, the header says so and offers to open the address in a new tab. Once you
have signed in there, the page continues and still has its readings.

## JSON

Request the monitor endpoint with an explicit JSON accept header:

```sh
curl -H "Accept: application/json" http://localhost:3000/metrics
```

The snapshot contains these groups:

```json
{
  "collected_at": "2026-08-20T00:00:00Z",
  "collection": { "partial": false, "errors": [] },
  "process": { "cpu_percent": 1.25, "rss_bytes": 67108864, "tcp_connections": 12, "uptime_seconds": 3600 },
  "runtime": { "goroutines": 8 },
  "system": { "cpu_percent": 25.5, "memory_used_bytes": 8589934592, "memory_total_bytes": 17179869184, "load1": 0.75, "tcp_connections": 42 },
  "http": { "requests": 128 },
  "pid": { "cpu": 1.25, "ram": 67108864, "conns": 12, "goroutines": 8, "requests": "128", "uptime": 3600 },
  "os": { "cpu": 25.5, "ram": 8589934592, "total_ram": 17179869184, "load_avg": 0.75, "conns": 42 }
}
```

Unsupported, failed, and not-yet-available window metrics are encoded as
`null`, not as a synthetic zero. Collection failures expose stable identifiers
such as `system.disk`; raw operating-system errors and paths are not returned.

### Migration notes

Existing `monitor.New(config...)` usage remains source compatible.

The `process` / `runtime` / `system` / `http` structure remains the primary
JSON representation. The response also includes legacy `pid` / `os`
compatibility views derived from those primary values:

| Legacy field | Primary field |
| ------------ | ------------- |
| `pid.cpu` | `process.cpu_percent` |
| `pid.ram` | `process.rss_bytes` |
| `pid.conns` | `process.tcp_connections` |
| `pid.goroutines` | `runtime.goroutines` |
| `pid.requests` (string) | `http.requests` |
| `pid.uptime` | `process.uptime_seconds` |
| `os.cpu` | `system.cpu_percent` |
| `os.ram` | `system.memory_used_bytes` |
| `os.total_ram` | `system.memory_total_bytes` |
| `os.load_avg` | `system.load1` |
| `os.conns` | `system.tcp_connections` |

Legacy numeric fields keep their original non-null JSON types and use zero
when a nullable primary value is unavailable; the primary field remains `null`
and `collection.errors` reports collection failures.

Route-mounted monitor instances still serve the dashboard and JSON snapshot,
but application HTTP metrics require the app-wide `Next` setup shown above.
Monitor endpoint requests are no longer counted as application traffic.

## Metrics

| Group      | Metrics |
| ---------- | ------- |
| Process    | CPU, RSS, threads, file descriptors/handles, TCP connections, runtime since monitor initialization |
| Go runtime | Goroutines, heap allocation/system/in-use/idle/released memory, heap objects, Next GC, mallocs/frees, GOMAXPROCS, GC count, optional last/window/total GC pause, GC CPU fraction |
| System     | CPU, used/available/total memory, application-filesystem usage/type/free space, 1/5/15-minute load averages, aggregate network rates, TCP connections |
| HTTP       | Requests, in-flight requests, 1xx–5xx status classes, RPS, 4xx/5xx rates, P50/P95/P99 latency |

CPU, network, request-rate, status-rate, and latency values need two collection
windows. Their first snapshot is `null`.

Exact GC pause metrics are `null` unless `EnableGCPauseMetrics` is true; when
enabled, the first window pause is also `null` while its baseline is
established.

Snapshots are collected only when JSON is requested and are shared within the
configured refresh TTL, which starts when a collection finishes.

The dashboard stops polling while it is paused or its browser tab is hidden, and
resumes right afterwards, so a forgotten tab does not keep triggering
collections. A snapshot request times out after one refresh interval, but not
before 10 seconds and no later than 30 seconds.

While the server does not answer, the header gives the reason, the last readings
are dimmed, and **Retry now** asks again at once. The header never shows a lower
level than at the last reading. It also reports a cache that keeps returning the
same snapshot, and names the metric groups that are missing from a partial
snapshot. Disk details never expose the filesystem path, mountpoint, or device
name.

## Performance

Run all benchmarks with:

```sh
go test -run='^$' -bench=. -benchmem
```

The cold-collection benchmarks include platform-specific gopsutil calls and are
expected to vary between operating systems and machines. Results are intended
for regression tracking, not as production throughput guarantees.

## Security

> This middleware exposes operational information and should be treated as a
> protected administrative endpoint.

Monitor does not implement authentication. Protect it with Fiber middleware, a
reverse proxy, a private network, VPN, or firewall.

Monitor records aggregate counters only. It does not collect request or
response bodies, headers, cookies, authorization values, query strings, route
parameters, client IPs, user identifiers, environment variables, command lines,
filesystem paths, or device names.

## Notes

- Each `New` call owns independent counters, histogram, cache, and sampling
  baselines.
- Middleware instances are safe for concurrent use after construction.
- The business-request hot path uses time reads and atomic operations; system
  and runtime collection is not performed there.
- The embedded dashboard has no external JavaScript, CSS, font, or chart
  dependency. Its script and styles are inline, so an app that sends a
  `Content-Security-Policy` header must allow `'unsafe-inline'` for `script-src`
  and `style-src` on this route. Otherwise the page stays at "Connecting".
- The dashboard has a light and a dark theme and follows the browser's color
  scheme until you pick the other one. The choice is remembered and applies to
  all open tabs of the monitor. Switching back follows the browser again. Prints
  are always light.
- The dashboard supports keyboards and assistive technologies. Arrow keys move
  the slider one reading at a time, each chart has a text description with its
  latest, lowest, highest, and selected values, and changes in the checks are
  announced. The layout follows the browser's text size.
- Linux, macOS, and Windows are supported with graceful degradation when a
  metric is unavailable. Load averages are intentionally unsupported on Windows
  because gopsutil's Windows implementation starts a background sampler.
