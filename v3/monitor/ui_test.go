package monitor

import (
	"html"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
	assert.Contains(t, pageHTML, `Description &lt;img src=x&gt;`)
	assert.Contains(t, pageHTML, `Footer &amp; details`)
	assert.Contains(t, pageHTML, `href="/assets/favicon.svg"`)
	assert.Regexp(t, `const REFRESH_MS =\s+3000\s*;`, pageHTML)
	descriptorLabel := "FDs"
	if runtime.GOOS == "windows" {
		descriptorLabel = "Handles"
	}
	assert.Contains(t, pageHTML, "<dt>"+descriptorLabel+"</dt>")
}

func TestDashboardCapsBrowserRefreshWithoutChangingSnapshotTTL(t *testing.T) {
	largeRefresh := time.Duration(1<<63 - 1)
	m, err := newMiddleware(Config{Refresh: largeRefresh})
	require.NoError(t, err)
	assert.Equal(t, largeRefresh, m.refresh)
	assert.Regexp(t, `const REFRESH_MS =\s+2147483647\s*;`, m.index)
}

func TestDashboardContract(t *testing.T) {
	pageHTML, err := renderDashboard(ConfigDefault)
	require.NoError(t, err)
	assert.Contains(t, html.UnescapeString(pageHTML), "data:image/svg+xml;base64,")
	assert.Equal(t, 4, strings.Count(pageHTML, `class="metric-card"`))
	assert.Equal(t, 8, strings.Count(pageHTML, "<canvas "))
	assert.Contains(t, pageHTML, `const MAX_SAMPLES = 90;`)
	assert.Contains(t, pageHTML, `let currentSampleWindow = 60;`)
	assert.Contains(t, pageHTML, `Accept: "application/json"`)
	assert.Contains(t, pageHTML, `@media (prefers-color-scheme: dark)`)
	assert.Contains(t, pageHTML, `@media (max-width: 980px)`)
	assert.Contains(t, pageHTML, `@media (max-width: 560px)`)
	assert.Contains(t, pageHTML, `grid-template-columns: repeat(4, minmax(0, 1fr))`)
	assert.Contains(t, pageHTML, `grid-template-columns: repeat(2, minmax(0, 1fr))`)
	assert.Contains(t, pageHTML, `class="metric-pager"`)
	assert.Contains(t, pageHTML, `const metricsPerPage = 5;`)
	assert.Equal(t, 2, strings.Count(pageHTML, `<dt>TCP Connections</dt>`))
	assert.Contains(t, pageHTML, `id="pid-tcp-connections"`)
	assert.Contains(t, pageHTML, `id="os-tcp-connections"`)
	assert.Contains(t, pageHTML, `width: min(1360px, calc(100% - 32px))`)
	assert.Contains(t, pageHTML, `border: 3px solid var(--border)`)
	assert.Contains(t, pageHTML, `class="page-scroll-dock"`)
	assert.NotContains(t, pageHTML, "lang-toggle")
	assert.NotContains(t, pageHTML, `data-active="en"`)
	assert.NotContains(t, pageHTML, "container-card")
	assert.NotContains(t, strings.ToLower(pageHTML), "chart.js")
	assert.NotContains(t, strings.ToLower(pageHTML), "cdn")

	// Decoration stays static, the description reads as plain text under the
	// title, and the native page scrollbar stays visible.
	assert.NotContains(t, pageHTML, "moveGlow")
	assert.NotContains(t, pageHTML, "description-card")
	assert.NotContains(t, pageHTML, "scrollbar-width: none")
	assert.Contains(t, pageHTML, `<p class="description">`)
	// The status box grows with long timestamps instead of overlapping them.
	assert.NotRegexp(t, `(?m)^\s*width: 250px;`, pageHTML)

	// Five-row pages keep related metrics together.
	assertInOrder(t, pageHTML,
		`id="pid-cpu"`, `id="pid-rss"`, `id="pid-threads"`, `id="pid-fds"`, `id="pid-tcp-connections"`, `<dt>PID</dt>`)
	assertInOrder(t, pageHTML,
		`id="os-cpu"`, `id="os-memory"`, `id="os-available"`, `id="disk-details-button"`, `id="os-load"`,
		`id="os-load-5"`, `id="os-load-15"`, `id="os-network-rx-rate"`, `id="os-network-tx-rate"`, `id="os-tcp-connections"`,
		`id="os-total"`)
	assertInOrder(t, pageHTML,
		`id="http-rps"`, `id="http-error-rate"`, `id="http-latency-p50"`, `id="http-latency-p95"`, `id="http-latency-p99"`,
		`id="http-requests"`, `id="http-in-flight"`, `id="http-status-button"`)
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

func TestDashboardInteractions(t *testing.T) {
	pageHTML, err := renderDashboard(ConfigDefault)
	require.NoError(t, err)

	for _, sample := range []string{`data-samples="30"`, `data-samples="60"`, `data-samples="90"`} {
		assert.Contains(t, pageHTML, sample)
	}
	assert.Equal(t, 3, strings.Count(pageHTML, `class="sample-option"`))
	assert.Contains(t, pageHTML, `storageSet("monitor.samples"`)
	assert.Contains(t, pageHTML, `visibleSamples(values)`)

	assert.Contains(t, pageHTML, `id="theme-toggle"`)
	assert.Contains(t, pageHTML, `prefers-color-scheme: dark`)
	assert.Contains(t, pageHTML, `storageSet("monitor.theme"`)
	assert.Contains(t, pageHTML, `currentTheme === "dark" ? "light" : "dark"`)
	assert.Regexp(t, `(?s)\.control-dot::before\s*\{[^}]*inset:\s*-10px`, pageHTML)
	assert.NotContains(t, pageHTML, `.control-dot:hover`)
	assert.Contains(t, pageHTML, `transition: none`)
	assert.Contains(t, pageHTML, `data-series="bad"></span>P99`)
	for _, series := range []string{"p50", "p95", "p99", "error4xx", "error5xx"} {
		assert.Contains(t, pageHTML, `data: visibleSamples(history.`+series+`)`)
	}
	assert.NotContains(t, pageHTML, `fillForward`)
	assert.NotContains(t, pageHTML, `fillZero`)
	assert.NotContains(t, pageHTML, `rawData`)
	assert.NotContains(t, pageHTML, `dash: [6, 4]`)
	assert.Contains(t, pageHTML, `function niceScale(`)
	assert.Contains(t, pageHTML, `minimumStep: 1`)
	assert.Contains(t, pageHTML, `if (!candidates.length) candidates.push(`)
	assert.Contains(t, pageHTML, `function drawTimeLabels(`)
	assert.Contains(t, pageHTML, `const x = sampleX(labelMeta, entry.index)`)
	assert.Contains(t, pageHTML, `function drawHoverGuides(`)
	assert.Contains(t, pageHTML, `canvas.addEventListener("pointermove"`)
	assert.Contains(t, pageHTML, `canvas.addEventListener("pointerleave"`)
	assert.Contains(t, pageHTML, `window.requestAnimationFrame(paintHover)`)
	assert.Contains(t, pageHTML, `window.cancelAnimationFrame(hoverFrame)`)
	assert.NotContains(t, pageHTML, `canvas.addEventListener("mousemove"`)
	assert.NotContains(t, pageHTML, `canvas.addEventListener("mouseleave"`)
	assert.Contains(t, pageHTML, `marker.style.backgroundColor = point.color`)
	assert.Contains(t, pageHTML, `name.textContent = point.name`)
	assert.Contains(t, pageHTML, `value.textContent = point.value`)
	assert.Contains(t, pageHTML, `No data in this window`)
	assert.NotContains(t, pageHTML, `No requests in this window`)
	assert.Contains(t, pageHTML, `Unsupported on this platform`)
	assert.Contains(t, pageHTML, `collectionErrors.includes("system.load")`)
	assert.Contains(t, pageHTML, `runtime.gc_pause_metrics_enabled === true`)
	assert.Contains(t, pageHTML, `: "Disabled"`)
	assert.Contains(t, pageHTML, `"GC " + optional(currentRuntime.gc_count`)

	for _, id := range []string{
		`id="heap-details-button"`,
		`id="gc-details-button"`,
		`id="disk-details-button"`,
		`id="http-status-button"`,
		`id="heap-modal"`,
		`id="gc-modal"`,
		`id="disk-modal"`,
		`id="http-status-modal"`,
	} {
		assert.Contains(t, pageHTML, id)
	}
	for _, label := range []string{
		"Heap In-use",
		"Heap Released",
		"GOMAXPROCS",
		"Window GC Pause",
		"GC CPU Fraction",
		"Application filesystem",
		"Usage ",
		"4xx Rate",
		"5xx Rate",
	} {
		assert.Contains(t, pageHTML, label)
	}
	// Native modal dialogs contain focus, make the page inert, and close on Escape.
	assert.Equal(t, 4, strings.Count(pageHTML, `<dialog id=`))
	assert.Contains(t, pageHTML, `modal.showModal()`)
	assert.Contains(t, pageHTML, `modal.addEventListener("close"`)
	assert.Contains(t, pageHTML, `html:has(.modal[open])`)
	assert.NotContains(t, pageHTML, `aria-modal`)
	assert.Contains(t, pageHTML, `event.target === modal`)
	assert.Contains(t, pageHTML, `byId(binding.trigger).focus()`)
	assert.Contains(t, pageHTML, `id="http-error-chart"`)
	assert.Contains(t, pageHTML, `id="gc-pause-chart"`)
}

func TestDashboardPollingLifecycle(t *testing.T) {
	pageHTML, err := renderDashboard(ConfigDefault)
	require.NoError(t, err)

	for _, contract := range []string{
		`const REQUEST_TIMEOUT_MS = Math.max(REFRESH_MS, 10000);`,
		`const controller = new AbortController();`,
		`signal: controller.signal`,
		`window.clearTimeout(timeout);`,
		`if (pollInFlight) return;`,
		`pollTimer = document.hidden ? 0 : window.setTimeout(poll, Math.max(0, delay));`,
		`document.addEventListener("visibilitychange", handleVisibilityChange);`,
		`schedulePoll(lastPollStarted + REFRESH_MS - performance.now());`,
		`schedulePoll(0);`,
		`<span id="live-dot" data-status="connecting"></span><span id="live-text">CONNECTING</span>`,
		`errors.join(", ")`,
		`setText("response-time", finite(responseMS) ? formatResponseTime(responseMS) : dash);`,
	} {
		assert.Contains(t, pageHTML, contract)
	}
	assert.NotContains(t, pageHTML, `window.setTimeout(poll, REFRESH_MS)`)
	assert.NotContains(t, pageHTML, `data-status="error"></span>`)
}

func TestDashboardAccessibilityContract(t *testing.T) {
	pageHTML, err := renderDashboard(ConfigDefault)
	require.NoError(t, err)

	// Only connection state changes are announced; timestamps change on every poll.
	assert.Equal(t, 1, strings.Count(pageHTML, `role="status"`))
	assert.Contains(t, pageHTML, `class="status-line" role="status"`)
	assert.NotContains(t, pageHTML, `aria-live`)
	assert.Contains(t, pageHTML, `if (text && text.textContent !== label) text.textContent = label;`)

	assert.Equal(t, 8, strings.Count(pageHTML, `role="img" aria-label="`))
	assert.Contains(t, pageHTML, `canvas.setAttribute("aria-label", summary)`)
	assert.NotContains(t, pageHTML, `aria-value`)
	assert.NotContains(t, pageHTML, `aria-label="Display preferences"`)
	assert.Contains(t, pageHTML, `aria-label="Scroll up; scroll progress 0%"`)
	assert.Contains(t, pageHTML, `reducedMotion.matches ? "auto" : "smooth"`)
	assert.Regexp(t, `(?s)button:focus-visible\s*\{[^}]*outline:\s*2px solid var\(--accent\)`, pageHTML)
	// The light accent keeps small uppercase headings above WCAG AA contrast.
	assert.Contains(t, pageHTML, `--accent: #0e7490;`)

	// The theme toggle is drawn in the text color and names the theme it switches to.
	assert.Contains(t, pageHTML, `background: linear-gradient(90deg, var(--text) 50%, transparent 50%);`)
	// Its ring is a shadow, not a border, so the shared button hover cannot recolor it.
	assert.Regexp(t, `(?s)\.control-dot\s*\{[^}]*border:\s*0;[^}]*box-shadow:\s*inset 0 0 0 2px var\(--text\)`, pageHTML)
	assert.Contains(t, pageHTML, `setText("theme-toggle-label", action)`)
	// Detail buttons and pagers name what they belong to, not only a changing value.
	for _, labelledBy := range []string{
		`aria-labelledby="heap-label heap-details-button"`,
		`aria-labelledby="gc-label gc-details-button"`,
		`aria-labelledby="disk-label disk-details-button"`,
		`aria-labelledby="http-status-label http-status-button"`,
	} {
		assert.Contains(t, pageHTML, labelledBy)
	}
	assert.Contains(t, pageHTML, `previous.setAttribute("aria-label", "Previous " + title + " page")`)
	// Chart titles are headings under Trends.
	assert.Equal(t, 8, strings.Count(pageHTML, `<h3 class="chart-title">`))
	// Partial, stale, and error states explain themselves in visible text; the
	// note is not a second live region (see the role="status" count above).
	assert.Contains(t, pageHTML, `<p id="state-note" class="state-note" hidden></p>`)
	assert.Contains(t, pageHTML, `note.hidden = !shown;`)

	// Touch pointers cannot hover, so a tap or horizontal drag shows chart values.
	assert.Contains(t, pageHTML, `touch-action: pan-y pinch-zoom`)
	assert.Contains(t, pageHTML, `canvas.addEventListener("pointerdown"`)
	assert.Contains(t, pageHTML, `if (event.pointerType !== "touch") clearHover();`)
	assert.Contains(t, pageHTML, `positionChartTooltip(tooltip, pointerClientX, pointerClientY, tooltipWidth, tooltipHeight, pointerTouch)`)
}

func TestDashboardChartAxisContract(t *testing.T) {
	pageHTML, err := renderDashboard(ConfigDefault)
	require.NoError(t, err)

	for _, contract := range []string{
		`function axisUnit(`,
		`function decimalsForStep(`,
		`function axisTicks(`,
		`const BYTE_UNITS = ["B", "KiB", "MiB", "GiB", "TiB"];`,
		`label: "Memory", minValue: 0, axis: "bytes", format: formatBytes`,
		`axis: "bytes", suffix: "/s"`,
		`label: "HTTP latency", minValue: 0, axis: "duration", format: formatDurationNS`,
		`context.measureText(tick).width`,
		`Waiting for data\u2026`,
		`"GC pause metrics are disabled", "Enable Config.EnableGCPauseMetrics"`,
		`currentRuntime.gc_pause_metrics_enabled === false`,
	} {
		assert.Contains(t, pageHTML, contract)
	}
	for _, removed := range []string{
		`function formatShort(`,
		`function durationAxisNS(`,
		`unit: "g"`,
		`leftPadding`,
		`value / 1024 / 1024`,
	} {
		assert.NotContains(t, pageHTML, removed)
	}
}

func TestDashboardChartHoverContract(t *testing.T) {
	pageHTML, err := renderDashboard(ConfigDefault)
	require.NoError(t, err)

	for _, contract := range []string{
		`const CHART_POINT_PROXIMITY = 16;`,
		`const CHART_TOOLTIP_OFFSET = 12;`,
		`const CHART_TOOLTIP_MARGIN = 12;`,
		`function pointerInPlot(`,
		`function nearestSampleIndex(`,
		`function chartPointsAtSample(`,
		`function focusedHoverPoint(`,
		`function positionChartTooltip(`,
		`dx > CHART_POINT_PROXIMITY || dy > CHART_POINT_PROXIMITY`,
		`dx * dx + dy * dy`,
		`drawHoverGuides(canvas, meta, canvasX, focusedPoint)`,
		`context.moveTo(cursorX, meta.padding.top)`,
		`if (focusedPoint)`,
		`context.arc(focusedPoint.x, focusedPoint.y`,
		`tooltipMeta !== meta || tooltipIndex !== index`,
		`positionChartTooltip(tooltip, pointerClientX, pointerClientY,`,
		`window.innerWidth - width - margin`,
		`window.innerHeight - height - margin`,
		`canvas.addEventListener("pointercancel"`,
		`if (canvas._refreshHover) canvas._refreshHover()`,
		`pointerActive && hoverFrame === null`,
		`tooltip.replaceChildren()`,
		`document.createElement("strong")`,
		`max-width: min(250px, calc(100vw - 24px))`,
	} {
		assert.Contains(t, pageHTML, contract)
	}
	assert.Regexp(t, `(?s)\.chart-tooltip\s*\{[^}]*position:\s*fixed`, pageHTML)
	assert.NotContains(t, pageHTML, `canvas.offsetLeft`)
	assert.NotContains(t, pageHTML, `canvas.offsetTop`)
	assert.NotContains(t, pageHTML, `innerHTML`)

	// Drawing consumes selected geometry; sample selection and DOM updates stay outside it.
	_, renderer, found := strings.Cut(pageHTML, "function drawHoverGuides(")
	require.True(t, found)
	renderer, _, found = strings.Cut(renderer, "function renderChartTooltip(")
	require.True(t, found)
	for _, forbidden := range []string{"sampleX(", "nearestSampleIndex(", "forEach(", "replaceChildren("} {
		assert.NotContains(t, renderer, forbidden)
	}
}

func TestDashboardPollingPreservesQueryString(t *testing.T) {
	pageHTML, err := renderDashboard(ConfigDefault)
	require.NoError(t, err)
	assert.Contains(t, pageHTML, `fetch(window.location.pathname + window.location.search, {`)
	assert.NotContains(t, pageHTML, `fetch(window.location.pathname, {`)
	assert.NotContains(t, pageHTML, `window.location.hash`)
}

func TestRenderDashboardSanitizesUnvalidatedFavicon(t *testing.T) {
	pageHTML, err := renderDashboard(Config{FaviconURL: "javascript:alert(1)", Refresh: time.Second})
	require.NoError(t, err)
	assert.Contains(t, pageHTML, `<link rel="icon" href="#ZgotmplZ">`)
}
