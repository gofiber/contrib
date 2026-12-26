package monitor

import (
	"html"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// renderFullDashboard renders the page for an app-wide mount with every optional
// metric enabled.
func renderFullDashboard(t *testing.T) string {
	t.Helper()
	config := ConfigDefault
	config.Next = func(fiber.Ctx) bool { return true }
	config.EnableGCPauseMetrics = true
	page, err := renderDashboard(config)
	require.NoError(t, err)
	return page
}

// assertInOrder checks that the needles appear in page in the given order.
func assertInOrder(t *testing.T, page string, needles ...string) {
	t.Helper()
	offset := 0
	for _, needle := range needles {
		index := strings.Index(page[offset:], needle)
		if !assert.GreaterOrEqual(t, index, 0, "%s is missing or out of order", needle) {
			return
		}
		offset += index + len(needle)
	}
}

func TestRenderDashboard(t *testing.T) {
	pageHTML, err := renderDashboard(Config{
		Title:       `Monitor <script>alert("x")</script>`,
		Description: `Description <img src=x>`,
		Footer:      `Footer & details`,
		FaviconURL:  "/assets/favicon.svg",
		Refresh:     3 * time.Second,
	})
	require.NoError(t, err)
	assert.Contains(t, pageHTML, `Monitor &lt;script&gt;alert(&#34;x&#34;)&lt;/script&gt;`)
	assert.NotContains(t, pageHTML, `<script>alert("x")</script>`)
	assert.Contains(t, pageHTML, `<meta name="description" content="Description &lt;img src=x&gt;">`)
	assert.Contains(t, pageHTML, `<p>Description &lt;img src=x&gt;</p>`)
	assert.Contains(t, pageHTML, `Footer &amp; details`)
	assert.Contains(t, pageHTML, `href="/assets/favicon.svg"`)
	assert.Regexp(t, `const REFRESH_MS =\s+3000\s*;`, pageHTML)
	descriptorLabel := "FDs"
	if runtime.GOOS == "windows" {
		descriptorLabel = "Handles"
	}
	assert.Contains(t, pageHTML, "<dt>"+descriptorLabel+"</dt>")
}

func TestRenderDashboardSanitizesUnvalidatedFavicon(t *testing.T) {
	pageHTML, err := renderDashboard(Config{FaviconURL: "javascript:alert(1)", Refresh: time.Second})
	require.NoError(t, err)
	assert.Contains(t, pageHTML, `<link rel="icon" href="#ZgotmplZ">`)
}

func TestDashboardCapsBrowserRefreshWithoutChangingSnapshotTTL(t *testing.T) {
	largeRefresh := time.Duration(1<<63 - 1)
	m, err := newMiddleware(Config{Refresh: largeRefresh})
	require.NoError(t, err)
	assert.Equal(t, largeRefresh, m.refresh)
	assert.Regexp(t, `const REFRESH_MS =\s+2147483647\s*;`, m.index)
}

// The page is embedded in the binary and often opened without internet access.
func TestDashboardIsSelfContained(t *testing.T) {
	pageHTML := html.UnescapeString(renderFullDashboard(t))
	assert.Contains(t, pageHTML, "data:image/svg+xml;base64,")
	for _, external := range []string{`<link rel="stylesheet"`, "<script src", "<img", "<iframe", "@import", "url(", "import("} {
		assert.NotContains(t, pageHTML, external)
	}
	// Base64 data can contain any short word.
	text := strings.ToLower(regexp.MustCompile(`data:image/[^"]+`).ReplaceAllString(pageHTML, ""))
	assert.NotContains(t, text, "chart.js")
	assert.NotContains(t, text, "cdn")
	// Snapshot values are written as text and never parsed as HTML.
	assert.NotContains(t, pageHTML, "innerHTML")
	assert.NotContains(t, pageHTML, "insertAdjacentHTML")
}

// The page is a template, so a syntax error in its script does not break the
// build. Node.js catches it where it is installed.
func TestDashboardScriptsParse(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	routeOnly, err := renderDashboard(ConfigDefault)
	require.NoError(t, err)

	for name, pageHTML := range map[string]string{"app": renderFullDashboard(t), "route only": routeOnly} {
		t.Run(name, func(t *testing.T) {
			scripts := regexp.MustCompile(`(?s)<script>(.*?)</script>`).FindAllStringSubmatch(pageHTML, -1)
			require.Len(t, scripts, 2)
			for _, script := range scripts {
				file := filepath.Join(t.TempDir(), "script.js")
				require.NoError(t, os.WriteFile(file, []byte(script[1]), 0o600))
				output, err := exec.CommandContext(t.Context(), node, "--check", file).CombinedOutput()
				assert.NoError(t, err, string(output))
			}
		})
	}
}

// Every id is unique, and the ids that the script and the ARIA attributes use
// exist in the markup.
func TestDashboardScriptAndMarkupAgree(t *testing.T) {
	pageHTML := renderFullDashboard(t)

	ids := map[string]int{}
	for _, match := range regexp.MustCompile(`\sid="([^"]+)"`).FindAllStringSubmatch(pageHTML, -1) {
		ids[match[1]]++
	}
	for id, count := range ids {
		assert.Equal(t, 1, count, "id %q is not unique", id)
	}

	references := regexp.MustCompile(`byId\("([^"]+)"\)`).FindAllStringSubmatch(pageHTML, -1)
	assert.NotEmpty(t, references)
	for _, reference := range references {
		assert.Contains(t, ids, reference[1], "the script uses a missing id")
	}
	for _, attribute := range []string{"aria-labelledby", "aria-describedby", "for"} {
		for _, match := range regexp.MustCompile(`\s`+attribute+`="([^"]+)"`).FindAllStringSubmatch(pageHTML, -1) {
			for id := range strings.FieldsSeq(match[1]) {
				assert.Contains(t, ids, id, "%s names a missing id", attribute)
			}
		}
	}
}

// The eight charts come in a fixed order below the time axis that they share.
func TestDashboardLanes(t *testing.T) {
	pageHTML := renderFullDashboard(t)

	assertInOrder(t, pageHTML,
		`id="ruler"`, `name="window"`, `id="download"`, `id="playhead"`,
		`id="lane-requests"`, `>Requests</h2>`, `id="now-rps"`, `id="now-in-flight"`,
		`id="lane-errors"`, `>Errors</h2>`, `id="now-5xx"`, `id="now-4xx"`,
		`id="lane-latency"`, `>Latency</h2>`, `id="now-p50"`, `id="now-p95"`, `id="now-p99"`,
		`id="lane-cpu"`, `>CPU</h2>`, `id="now-process-cpu"`, `id="now-host-cpu"`,
		`id="lane-memory"`, `>Memory</h2>`, `id="now-rss"`, `id="now-heap"`,
		`id="lane-goroutines"`, `>Goroutines</h2>`, `id="now-goroutines"`,
		`id="lane-gc"`, `>GC</h2>`, `id="now-gc-pause"`, `id="now-gc-cycles"`,
		`id="lane-network"`, `>Network</h2>`, `id="now-received"`, `id="now-sent"`,
		`id="details"`,
	)
	assert.Equal(t, 8, strings.Count(pageHTML, `class="lane__plot" role="img"`))
	// The number of rows is set up front, which avoids layout shifts on slow links.
	assert.Contains(t, pageHTML, `id="lanes" style="--lanes: 8"`)
}

// The details list every value of the snapshot without a dialog.
func TestDashboardDetails(t *testing.T) {
	pageHTML := renderFullDashboard(t)

	_, details, found := strings.Cut(pageHTML, `id="details"`)
	require.True(t, found)
	details, _, found = strings.Cut(details, "</aside>")
	require.True(t, found)

	assertInOrder(t, details, `id="details-title"`, `id="copy"`, `>Checks</h3>`, `>Responses since start</h3>`, `>Process</h3>`, `>Heap</h3>`, `>Garbage collector</h3>`, `>Host</h3>`, `>This page</h3>`)
	for _, id := range []string{
		"status-1xx", "status-2xx", "status-3xx", "status-4xx", "status-5xx", "requests",
		"uptime", "pid", "threads", "descriptors", "process-connections", "gomaxprocs",
		"heap-alloc", "heap-inuse", "heap-idle", "heap-released", "heap-sys", "heap-objects", "next-gc", "mallocs", "frees",
		"gc-count", "gc-last", "gc-window", "gc-total", "gc-cpu",
		"load", "memory-used", "memory-available", "disk-used", "disk-free", "disk-type", "host-connections",
		"response-time", "history-kept",
	} {
		assert.Contains(t, details, `id="detail-`+id+`"`)
	}
	assert.NotContains(t, pageHTML, "<dialog")
}

// A route-only mount never sees application traffic, so the page leaves out the
// HTTP charts and shows the app-wide setup.
func TestDashboardExplainsRouteOnlyMount(t *testing.T) {
	routeOnly, err := newMiddleware()
	require.NoError(t, err)
	assert.Regexp(t, `const RECORDS_HTTP =\s+false\s*;`, routeOnly.index)
	assert.NotContains(t, routeOnly.index, `id="lane-requests"`)
	assert.Contains(t, routeOnly.index, `id="lanes" style="--lanes: 5"`)
	assert.Equal(t, 5, strings.Count(routeOnly.index, `class="lane__plot" role="img"`))
	assert.NotContains(t, routeOnly.index, `id="detail-status-2xx"`)
	assertInOrder(t, routeOnly.index,
		`id="lane-cpu"`, `id="lane-network"`, `id="http-setup"`, `HTTP traffic is not recorded`, `monitor.Config{`, `Next: func(c fiber.Ctx) bool`)

	appWide, err := newMiddleware(Config{Next: func(fiber.Ctx) bool { return true }})
	require.NoError(t, err)
	assert.Regexp(t, `const RECORDS_HTTP =\s+true\s*;`, appWide.index)
	assert.Contains(t, appWide.index, `id="lane-requests"`)
	assert.NotContains(t, appWide.index, `id="http-setup"`)
}

// Exact GC pauses are opt-in. Without them the page charts collections and names
// the option that records pauses.
func TestDashboardExplainsDisabledGCPauses(t *testing.T) {
	disabled, err := newMiddleware()
	require.NoError(t, err)
	assert.Regexp(t, `const GC_PAUSES =\s+false\s*;`, disabled.index)
	assert.Contains(t, disabled.index, `<code>EnableGCPauseMetrics</code>`)
	assert.NotContains(t, disabled.index, `id="now-gc-pause"`)
	assert.Contains(t, disabled.index, `id="now-gc-cycles"`)

	enabled, err := newMiddleware(Config{EnableGCPauseMetrics: true})
	require.NoError(t, err)
	assert.Regexp(t, `const GC_PAUSES =\s+true\s*;`, enabled.index)
	assert.NotContains(t, enabled.index, `<code>EnableGCPauseMetrics</code>`)
	assert.Contains(t, enabled.index, `id="now-gc-pause"`)
}

func TestDashboardPollingLifecycle(t *testing.T) {
	pageHTML := renderFullDashboard(t)

	for _, contract := range []string{
		`const REQUEST_TIMEOUT_MS = Math.min(Math.max(REFRESH_MS, 10000), 30000);`,
		`const controller = pending = new AbortController();`,
		`window.clearTimeout(timeout);`,
		`if (pending) return;`,
		// A retry aborts a hanging request and ignores its result.
		`if (pending) pending.abort();`,
		`if (pending !== controller) return;`,
		// Hidden and paused pages must not keep triggering collections.
		`pollTimer = document.hidden || paused ? 0 : window.setTimeout(poll, Math.max(0, delay));`,
		`document.addEventListener("visibilitychange", stopOrGoOn);`,
		`const due = lastPollStarted + REFRESH_MS - performance.now();`,
		`schedulePoll(0);`,
		`Accept: "application/json"`,
		// Browsers refuse to fetch URLs with a user name and a password, so the
		// page builds the URL from the origin.
		`fetch(window.location.origin + window.location.pathname + window.location.search, {`,
		// A redirect to the sign-in page of another origin is not an outage.
		`request("follow", controller.signal)`,
		`request("manual", controller.signal)`,
		`"Redirected to another address"`,
		// The sign-in opens in a new tab, because a reload would lose the history.
		`window.open(window.location.href, "_blank", "noopener")`,
	} {
		assert.Contains(t, pageHTML, contract)
	}
	assert.NotContains(t, pageHTML, `window.setTimeout(poll, REFRESH_MS)`)
	assert.NotContains(t, pageHTML, `window.location.hash`)
	assert.NotContains(t, pageHTML, `window.location.reload`)
	// The page starts in the connecting state.
	assert.Contains(t, pageHTML, `data-level="idle"`)
	assert.Contains(t, pageHTML, `<span id="verdict">Connecting</span>`)
}

// All values come from collected snapshots. Missing samples, pauses in polling and
// changes of process show up as gaps.
func TestDashboardNeverInventsData(t *testing.T) {
	pageHTML := renderFullDashboard(t)

	for _, contract := range []string{
		`function runsOf(`,
		`function nearestSample(`,
		`"pause"`,
		`"hidden tab"`,
		`cause: "no answer"`,
		`"No data"`,
		`"Clock change"`,
		`"Restarted"`,
		`"Another process"`,
	} {
		assert.Contains(t, pageHTML, contract)
	}
	// Percentiles are upper bounds of histogram buckets, and the last bucket is open.
	assert.Contains(t, pageHTML, `"\u2264"`)
	assert.Contains(t, pageHTML, `">30 s"`)
}

// The header reports only what the readings support.
func TestDashboardVerdictStaysWithinTheData(t *testing.T) {
	pageHTML := renderFullDashboard(t)

	for _, contract := range []string{
		// Critical needs at least five failed responses.
		`failed < 5 ? 1 : 2`,
		// A route-only mount has no HTTP data.
		`RECORDS_HTTP ? "All checks pass" : "Host checks pass"`,
		`"no responses in the "`,
		// Crash loops warn. Rolling deployments do not.
		`name: "Restarts", limits: RESTART_LIMITS`,
		`severalProcesses() ? 0 : levelOf(found.length, RESTART_LIMITS)`,
		// A dead process is reported even while the others still answer.
		`name: "Failed readings", limits: OUTAGE_LIMITS`,
		`" of the last " + total + " readings failed"`,
		// The first rates can cover any length of time, and the counters of two
		// processes cannot be compared.
		`"5xx needs another reading"`,
		`"several processes answer in turn, so readings switch between them"`,
		// A cache that repeats one snapshot is reported.
		`"No new readings"`,
		`"stale data"`,
		// A held moment can be older than the time window.
		`"before this window"`,
		// A value that hovers around a limit does not flip the header.
		`Math.min(last.level, Math.max(own, ...recent))`,
		// A missing value does not clear a warning, not even after an interruption.
		`last.known && (kept || (last.missed + 1 < check.streak && !sample.gap))`,
		// An older burst of errors does not hide a new one.
		`errorLevel(other.covers.share, other.covers.failed) === 2 ? [sumOf(counted.slice(index + 1))] : []`,
		// A failed poll does not lower the level of an incident.
		`Math.max(own, ...problems.map((problem) => problem.level))`,
		// The page says how much history it keeps.
		`"Save the readings of the last "`,
		// Old readings are not labeled as current.
		`"Checks at the last reading"`,
		`"First reading at "`,
	} {
		assert.Contains(t, pageHTML, contract)
	}
}

func TestDashboardAccessibilityContract(t *testing.T) {
	pageHTML := renderFullDashboard(t)

	// Only state changes are announced; readings change on every poll.
	assert.Equal(t, 1, strings.Count(pageHTML, `role="status"`))
	assert.NotContains(t, pageHTML, `aria-live`)
	assert.NotContains(t, pageHTML, `<output`)
	assert.Contains(t, pageHTML, `if (state.spoken !== lastState) {`)

	// The time cursor is a native slider, so it works with a keyboard, a screen
	// reader, and touch.
	assert.Contains(t, pageHTML, `<input type="range" id="playhead"`)
	assert.Contains(t, pageHTML, `playhead.setAttribute("aria-valuetext"`)
	assert.Contains(t, pageHTML, `touch-action: pan-y pinch-zoom`)
	assert.Contains(t, pageHTML, `"pointercancel"`)
	assert.Contains(t, pageHTML, `event.key === "Escape"`)
	// A scroll or a pinch that starts on a chart or on the slider must not leave a
	// moment selected.
	assert.Contains(t, pageHTML, `restore(press.before)`)
	assert.Contains(t, pageHTML, `restore(scrub.before)`)
	// The text alternative of a chart includes the values of the held moment.
	assert.Contains(t, pageHTML, `(held ? " at " + formatTime(held.time)`)
	// It also gives the reason why a chart is empty.
	assert.Contains(t, pageHTML, `lowerFirst(lane.empty)`)
	// The details name interruptions too, for keyboard and touch.
	assert.Contains(t, pageHTML, `id="details-event"`)
	// The labels on the time axis follow the browser's text size.
	assert.Contains(t, pageHTML, `pixels / textScale()`)
	assert.Equal(t, 3, strings.Count(pageHTML, `type="radio" name="window"`))

	assert.Contains(t, pageHTML, `:focus-visible`)
	assert.Contains(t, pageHTML, `(prefers-reduced-motion: reduce)`)
	assert.Contains(t, pageHTML, `@media (forced-colors: active)`)
	assert.NotContains(t, pageHTML, `scrollbar-width: none`)
	assert.Contains(t, pageHTML, `<noscript>`)
}

func TestDashboardPreferences(t *testing.T) {
	pageHTML := renderFullDashboard(t)

	assert.Contains(t, pageHTML, `storageSet("monitor.theme"`)
	assert.Contains(t, pageHTML, `storageSet("monitor.window"`)
	assert.Contains(t, pageHTML, `(prefers-color-scheme: dark)`)
	// The saved theme applies before the first paint.
	head, _, found := strings.Cut(pageHTML, "</head>")
	require.True(t, found)
	assert.Contains(t, head, `localStorage.getItem("monitor.theme")`)
	// Other tabs pick up the choice, and a theme change skips all transitions.
	assert.Contains(t, pageHTML, `window.addEventListener("storage"`)
	assert.Contains(t, pageHTML, `[data-switching] * { transition: none !important; }`)

	_, dark, found := strings.Cut(head, `:root[data-theme="dark"] {`)
	require.True(t, found)
	dark, _, _ = strings.Cut(dark, "}")
	// theme-color starts with the color of the idle header in both themes.
	assert.Contains(t, head, `media="(prefers-color-scheme: light)" content="#475860"`)
	assert.Contains(t, head, `--roof-idle: #475860;`)
	assert.Contains(t, head, `media="(prefers-color-scheme: dark)" content="#303d42"`)
	assert.Contains(t, dark, `--roof-idle: #303d42;`)
	// Without JavaScript the page follows the system and reuses the dark theme's colors.
	_, fallback, found := strings.Cut(head, `<noscript>`)
	require.True(t, found)
	tokens := regexp.MustCompile(`--[a-z0-9-]+: #[0-9a-f]{6};`).FindAllString(fallback, -1)
	assert.NotEmpty(t, tokens)
	for _, token := range tokens {
		assert.Contains(t, dark, token)
	}
}

// Both themes keep WCAG AA contrast: 4.5:1 for text, 3:1 for chart marks.
func TestDashboardContrast(t *testing.T) {
	pageHTML := renderFullDashboard(t)

	for _, theme := range []struct{ name, selector string }{
		{name: "light", selector: ":root {"},
		{name: "dark", selector: `:root[data-theme="dark"] {`},
	} {
		t.Run(theme.name, func(t *testing.T) {
			_, block, found := strings.Cut(pageHTML, theme.selector)
			require.True(t, found)
			block, _, found = strings.Cut(block, "}")
			require.True(t, found)
			colors := map[string]string{}
			for _, match := range regexp.MustCompile(`--([a-z0-9-]+):\s*(#[0-9a-f]{6});`).FindAllStringSubmatch(block, -1) {
				colors[match[1]] = match[2]
			}

			check := func(minimum float64, background string, foregrounds ...string) {
				require.Contains(t, colors, background)
				for _, foreground := range foregrounds {
					require.Contains(t, colors, foreground)
					ratio := contrastRatio(t, colors[foreground], colors[background])
					assert.GreaterOrEqual(t, ratio, minimum, "--%s on --%s is %.2f:1", foreground, background, ratio)
				}
			}
			for _, background := range []string{"surface", "ground"} {
				check(4.5, background, "ink", "ink-2", "ink-3", "critical", "warning")
			}
			check(3, "surface", "primary", "middle", "deep", "context", "amber")
			for _, background := range []string{"roof-ok", "roof-idle", "roof-critical"} {
				check(4.5, background, "on-roof")
			}
			check(4.5, "roof-warning", "on-roof-warning")
		})
	}
}

// contrastRatio implements the WCAG 2 definition for two #rrggbb colors.
func contrastRatio(t *testing.T, first, second string) float64 {
	t.Helper()
	luminance := func(color string) float64 {
		var total float64
		for index, weight := range []float64{0.2126, 0.7152, 0.0722} {
			channel, err := strconv.ParseUint(color[1+index*2:3+index*2], 16, 8)
			require.NoError(t, err)
			value := float64(channel) / 255
			if value <= 0.04045 {
				value /= 12.92
			} else {
				value = math.Pow((value+0.055)/1.055, 2.4)
			}
			total += weight * value
		}
		return total
	}
	lighter, darker := luminance(first), luminance(second)
	if lighter < darker {
		lighter, darker = darker, lighter
	}
	return (lighter + 0.05) / (darker + 0.05)
}
