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
request metrics remain empty. The dashboard then leaves the HTTP charts out and
shows the setup that records them.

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
stop-the-world snapshot performed by `runtime.ReadMemStats`. The dashboard then
charts the number of garbage collections. Applications that need exact GC pause
times and their chart can opt in:

```go
app.Use(monitor.New(monitor.Config{
    Next:                 func(c fiber.Ctx) bool { return c.Path() != "/metrics" },
    EnableGCPauseMetrics: true,
}))
```

## Dashboard

The dashboard reads from top to bottom. The header says whether the service is
fine, the charts below it share one time axis, and the details column lists
every other value of the snapshot.

### Checks

The header follows these checks, and the history strip above the charts marks
the readings that caused a problem:

| Check                 | Warning                       | Critical |
| --------------------- | ----------------------------- | -------- |
| 5xx, last minute      | 1% of responses               | 5% of responses and at least 5 failures |
| Restarts, last minute | 3 restarts                    | |
| Failed readings       | 2 interruptions in a minute   | |
| Host CPU              | 90% for 5 readings in a row   | |
| Host memory           | 90%                           | 95% |
| Disk                  | 90%                           | 95% |

A reading that is critical for 5xx by itself changes the header at once. The
check then covers the time since that reading instead of the whole minute, so an
incident stays in the header while it lasts and fades after it ends. The page
names the time that a check covers, such as `5xx, last 24 s`. With a `Refresh`
above 30 seconds, the first three checks cover two refresh intervals instead of a
minute.

The checks on restarts and failed readings are listed only while they warn:

- One or two restarts are just a note in the header. The check is off while
  several processes answer in turn, because a rolling deployment brings one new
  process after the other.
- A reading fails when the monitor does not answer the page with a snapshot. One
  such interruption changes the header only while it lasts. When it happens again
  within a minute, for example because one of several processes is dead, the
  header keeps saying how many of the last readings failed. Repeated restarts
  explain such failures, so only the restarts are named then.

The first reading after the page opens can cover any length of time since the last
visit, so the 5xx check usually waits for the second one. Counts that say `about`
are estimates: another open page has read a snapshot in between, and this page
cannot be certain what it held. A route-only mount has no 5xx check.

The limits are fixed. They guide a person who looks at the page and do not
replace alerting.

### Charts

- Up to eight charts cover requests, errors, latency, CPU, memory, goroutines,
  garbage collection, and network traffic.
- The time window is 1, 5, or 15 minutes, and longer when `Refresh` is above 3
  seconds. The browser remembers the choice.
- Pointing at one chart shows the values of that moment in all of them. A click,
  a tap, a drag, or the slider above the charts holds the moment, and the
  details column then shows its complete snapshot. `Esc` or **Back to now**
  returns to the newest reading.
- Lines are never drawn across missing data. A band on the time axis names what
  interrupted the readings: the page was paused, its tab was hidden, or the
  server did not answer. The first reading after it names the interruption too. A
  dashed line marks a restart, or a reading from another process.
- Latency percentiles are upper bounds, because durations are counted in
  buckets. `≤25 ms` means that the percentile is 25 ms or less.
- **Save history**, beside the time windows, downloads the readings that the page
  keeps. **Copy JSON**, above the details, copies the snapshot of the moment in
  view.

Readings start when the page opens, stay in its browser tab, and are gone after a
reload. The page keeps what its longest time window shows, which is 15 minutes
unless `Refresh` is above 3 seconds. Save the history of an incident before it
leaves that window.

With several processes behind one address, such as Fiber's prefork mode or a
load balancer, each poll can reach another process, and every process counts on
its own. The dashboard notices this, says so in its header, and shows the
readings as points instead of joining them into one line. The 5xx check compares
each reading with an earlier one of the same process, and adds up the results.

When a session ends and the monitor redirects to a sign-in page or answers 401 or
403, the header says so and offers to open the address in a new tab. After signing
in there, the page goes on by itself and still has its readings.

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
polls again as soon as it is used again, so a forgotten tab does not keep
triggering collections. A snapshot request that takes longer than the refresh
interval is aborted, but never before 10 seconds and always after 30. While the
server does not answer, the header says why, the last readings are dimmed, and
**Retry now** asks again at once. The header then stays at least as serious as it
was at the last reading. It also says when a cache keeps answering with the same
snapshot. When a snapshot is partial, the header names the metric groups that
could not be collected. Disk details never expose the filesystem path,
mountpoint, or device name.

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
  dependency. Its script and its styles are inline, so an app that sends a
  `Content-Security-Policy` header has to allow `'unsafe-inline'` for `script-src`
  and `style-src` on this route. Otherwise the page stays at "Connecting".
- It has a light and a dark theme. It follows the color scheme of the browser
  until the other theme is chosen on the page. That choice is remembered and
  applies to all open tabs of the monitor, and switching back follows the browser
  again. Prints are always light.
- It works with a keyboard and with assistive technologies: arrow keys move the
  slider from reading to reading, every chart describes its latest, lowest, and
  highest values and those of the selected moment, and changes of the checks are
  announced. The layout follows the text size of the browser.
- Linux, macOS, and Windows are supported with graceful degradation when a
  metric is unavailable. Load averages are intentionally unsupported on Windows
  because gopsutil's Windows implementation starts a background sampler.
