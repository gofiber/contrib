package uptime

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestDashboardEmbedsDataSafely(t *testing.T) {
	t.Parallel()

	const unsafeText = `</script><img src=x onerror="alert(1)">`
	status := StatusResponse{Services: []ServiceStatus{{
		ID: unsafeText, Name: unsafeText, Description: unsafeText,
		Daily:   []DayStatus{{Day: "2026-09-09", HasData: true, UpSlots: 1, ExpectedSlots: 1, UptimeRate: 1}},
		Summary: ServiceSummary{HasData: true, AvailabilityRate: 1, StableStreakDays: 1, StableStreakCapped: true},
	}}}
	body, err := renderDashboardHTML(ConfigDefault, status, "/uptime/api/status")
	requireNoError(t, err)
	requireNotContains(t, body, unsafeText)
	// One script sets the theme and layout before the first paint, the other runs the page.
	requireEqual(t, 2, strings.Count(body, "<script>"))
	requireEqual(t, 2, strings.Count(body, "</script>"))

	// Verify that safe embedding preserves the full API data, including summary.
	_, initial, ok := strings.Cut(body, "const initialStatus = ")
	if !ok {
		t.Fatal("missing initial status JSON")
	}
	var decoded StatusResponse
	requireNoError(t, json.NewDecoder(strings.NewReader(initial)).Decode(&decoded))
	requireLen(t, decoded.Services, 1)
	requireEqual(t, unsafeText, decoded.Services[0].Name)
	requireEqual(t, status.Services[0].Summary, decoded.Services[0].Summary)
	requireLen(t, decoded.Services[0].Daily, 1)
	requireEqual(t, status.Services[0].Daily[0], decoded.Services[0].Daily[0])

	requireContains(t, body, `document.createElementNS("http://www.w3.org/2000/svg"`)
	for _, unsafe := range []string{
		"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "eval(", "new Function",
		"foreignObject", "<script src=", "@import", "url(", "sessionStorage", "document.cookie",
	} {
		requireNotContains(t, body, unsafe)
	}
}

func TestDashboardStoresOnlyThemeAndLayout(t *testing.T) {
	t.Parallel()

	body, err := renderDashboardHTML(ConfigDefault, StatusResponse{}, "/uptime/api/status")
	requireNoError(t, err)

	// Two reads before the first paint, and one write and one removal in remember(). The
	// write is limited to the two kinds below.
	requireEqual(t, 4, strings.Count(body, "localStorage"))
	for _, contract := range []string{
		`window.localStorage.getItem("uptime:theme")`,
		`window.localStorage.getItem("uptime:layout")`,
		`window.localStorage.removeItem("uptime:" + kind)`,
		`window.localStorage.setItem("uptime:" + kind, value)`,
		`remember("theme", `,
		`remember("layout", `,
	} {
		requireContains(t, body, contract)
	}
	requireEqual(t, 3, strings.Count(body, "remember("))
}

func TestDashboardLayouts(t *testing.T) {
	t.Parallel()

	layouts := []Layout{LayoutLines, LayoutBars, LayoutCalendar, LayoutTable, LayoutClassic}
	names := make([]string, 0, len(layouts))
	for _, layout := range layouts {
		names = append(names, strconv.Quote(string(layout)))
		config := ConfigDefault
		config.UI.Layout = layout
		body, err := renderDashboardHTML(config, StatusResponse{}, "/uptime/api/status")
		requireNoError(t, err)
		requireContains(t, body, `<html lang="en" data-layout="`+string(layout)+`">`)
		// Visitors can switch layouts unless the site owner turns that off.
		requireContains(t, body, `role="group" aria-label="Layout"`)
		requireContains(t, body, `data-layout-choice="`+string(layout)+`"`)

		config.UI.DisableLayoutSwitch = true
		body, err = renderDashboardHTML(config, StatusResponse{}, "/uptime/api/status")
		requireNoError(t, err)
		requireContains(t, body, `<html lang="en" data-layout="`+string(layout)+`" data-layout-fixed>`)
		requireNotContains(t, body, `aria-label="Layout"`)
		requireNotContains(t, body, `data-layout-choice="`)
	}

	// A layout the visitor saved is only used if this version of the page has it.
	body, err := renderDashboardHTML(ConfigDefault, StatusResponse{}, "/uptime/api/status")
	requireNoError(t, err)
	requireContains(t, body, `[`+strings.Join(names, ", ")+`].includes(saved.layout)`)
	// The styles and both scripts have to agree on when the table has a side panel.
	requireEqual(t, 3, strings.Count(body, `(min-width: 68.75em)`))
}

func TestDashboardBeforeItsResults(t *testing.T) {
	t.Parallel()

	body, err := renderDashboardHTML(ConfigDefault, StatusResponse{}, "/uptime/api/status")
	requireNoError(t, err)

	// On a slow connection the page is visible before the script at its end has run. It
	// must not say that everything is fine at that point.
	requireContains(t, body, `<p class="loading" id="loading">Loading results.</p>`)
	requireContains(t, body, "[data-script=\"loading\"] .needs-js,\n[data-script=\"loading\"] .foot { visibility: hidden; }")
	requireContains(t, body, "renderStatus(initialStatus);\npage.dataset.script = \"ready\";")
	for _, placeholder := range []string{`>Live<`, `>0<`, `<use id="live-icon" href=`, `<use id="answer-icon" href=`} {
		requireNotContains(t, body, placeholder)
	}
}

func TestDashboardWithoutJavaScript(t *testing.T) {
	t.Parallel()

	seen := time.Date(2026, time.December, 23, 5, 34, 6, 0, time.UTC)
	service := func(name, description, status string, lastSeen time.Time, summary ServiceSummary) ServiceStatus {
		return ServiceStatus{ID: name, Name: name, Description: description, CurrentStatus: status, LastSeenAt: lastSeen, Summary: summary}
	}
	config := ConfigDefault
	config.Timezone = time.FixedZone("EST", -5*3600)
	body, err := renderDashboardHTML(config, StatusResponse{
		GeneratedAt: seen.Add(23 * time.Minute),
		Storage:     StorageResponse{Status: "ok"},
		Services: []ServiceStatus{
			service("Edge probe", "", statusDown, time.Time{}, ServiceSummary{}),
			service("Public API", "", statusUp, seen, ServiceSummary{HasData: true, AvailabilityRate: 1}),
			service("Checkout <EU>", "Payments & orders", statusDown, seen,
				ServiceSummary{HasData: true, AvailabilityRate: 0.99764, EstimatedDowntimeSeconds: 5940}),
			// An almost perfect record must not be rounded up to 100%.
			service("Search", "", statusUp, seen, ServiceSummary{HasData: true, AvailabilityRate: 0.999999, EstimatedDowntimeSeconds: 3}),
		},
	}, "/uptime/api/status")
	requireNoError(t, err)

	requireContains(t, body, `<h2 class="plain-answer">2 of 4 services are down: <bdi>Checkout &lt;EU&gt;</bdi>, <bdi>Edge probe</bdi></h2>`)
	_, table, ok := strings.Cut(body, `<table class="plain">`)
	if !ok {
		t.Fatal("missing table for browsers without JavaScript")
	}
	table, _, _ = strings.Cut(table, "</table>")
	table = strings.Join(strings.Fields(table), " ")
	requireContains(t, table, `<caption>Results from 2026-12-23 00:57:06 EST</caption>`)
	// Each figure also has its own label, for phones, where the column titles are
	// hidden.
	for _, label := range []string{"Status", "Uptime", "Estimated downtime", "Last seen"} {
		requireContains(t, table, `<th scope="col">`+label+`</th>`)
		requireContains(t, table, `<td data-label="`+label+`">`)
		table = strings.ReplaceAll(table, ` data-label="`+label+`"`, "")
	}
	// Services that are down come first, starting with the one that was seen last.
	for _, row := range []string{
		`<th scope="row">Checkout &lt;EU&gt;<small>Payments &amp; orders</small></th> <td><strong>Down</strong></td> <td>99.76%</td> <td>1 h 39 min</td> <td>2026-12-23 00:34:06 EST</td>`,
		`<th scope="row">Edge probe</th> <td><strong>Down</strong></td> <td>No data</td> <td>No data</td> <td>Never</td>`,
		`<th scope="row">Public API</th> <td>Up</td> <td>100%</td> <td>None</td>`,
		`<th scope="row">Search</th> <td>Up</td> <td>99.99%</td> <td>3 s</td>`,
	} {
		requireContains(t, table, row)
		_, table, _ = strings.Cut(table, row)
	}

	// The scripts report their progress in data-script, because <noscript> does not cover
	// scripts that are blocked or have failed. Without scripts no theme is set either.
	requireNotContains(t, body, `<noscript`)
	requireContains(t, body, ":root:not([data-script]) .needs-js,\n:root:not([data-script]) .loading,\n[data-script] .plain-page { display: none; }")
	requireContains(t, body, "if (page.dataset.script === \"ready\") return;\n    page.removeAttribute(\"data-script\");")
	requireContains(t, body, `document.addEventListener("DOMContentLoaded", showTable);`)
	requireContains(t, body, `window.setTimeout(showTable, 10000);`)
	requireContains(t, body, ":root:not([data-theme]) {\n      color-scheme: dark;")
}

func TestPlainPageAnswer(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		answer                string
		up, down, named, more int
	}{
		{"", 0, 0, 0, 0},
		{"All services are up", 1, 0, 0, 0},
		{"1 service is down", 0, 1, 1, 0},
		{"1 of 6 services is down", 5, 1, 1, 0},
		{"6 of 6 services are down", 0, 6, 4, 2},
		{"5 of 42 services are down", 37, 5, 5, 0},
	} {
		services := make([]ServiceStatus, 0, test.up+test.down)
		for range test.up {
			services = append(services, ServiceStatus{Name: "Up", CurrentStatus: statusUp})
		}
		for range test.down {
			services = append(services, ServiceStatus{Name: "Down", CurrentStatus: statusDown})
		}
		page := newPlainPage(StatusResponse{Services: services, Storage: StorageResponse{Status: "ok"}}, nil)
		requireEqual(t, test.answer, page.Answer)
		// While the store has a problem, the results may be old.
		old := newPlainPage(StatusResponse{Services: services, Storage: StorageResponse{Status: "degraded"}}, nil)
		requireEqual(t, strings.NewReplacer(" is ", " was ", " are ", " were ").Replace(test.answer), old.Answer)
		requireLen(t, page.Down, test.named)
		requireEqual(t, test.more, page.MoreDown)
		requireNotContains(t, strings.Join(page.Down, ", "), "Up")
		// Sorting for the table must not change the order in the API response.
		if test.up > 0 {
			requireEqual(t, "Up", services[0].Name)
		}
	}
}

func TestDashboardStorageNoteWithoutJavaScript(t *testing.T) {
	t.Parallel()

	failedAt := time.Date(2026, time.December, 23, 5, 57, 6, 0, time.UTC)
	config := ConfigDefault
	config.Timezone = time.FixedZone("EST", -5*3600)
	for _, test := range []struct {
		want  string
		store StorageResponse
	}{
		{"", StorageResponse{Driver: "redis", Status: "ok"}},
		{
			"The store behind this page reported a problem at 2026-12-23 00:57:06 EST (redis: storage operation failed). Results may be out of date or wrong until it recovers.",
			StorageResponse{Driver: "redis", Status: "degraded", LastError: storageErrorPublicLabel, LastErrorAt: &failedAt},
		},
		{
			"The store behind this page reported a problem (custom: degraded). Results may be out of date or wrong until it recovers.",
			StorageResponse{Driver: "custom", Status: "degraded"},
		},
	} {
		requireEqual(t, test.want, plainStorageNote(test.store, config.Timezone))

		body, err := renderDashboardHTML(config, StatusResponse{Storage: test.store}, "/uptime/api/status")
		requireNoError(t, err)
		_, plain, ok := strings.Cut(body, `<div class="plain-page" id="plain">`)
		if !ok {
			t.Fatal("missing content for browsers without JavaScript")
		}
		plain, _, _ = strings.Cut(plain, "</main>")
		if test.want == "" {
			requireNotContains(t, plain, `class="notice"`)
		} else {
			requireContains(t, plain, `<p>`+test.want+`</p>`)
		}
	}
}

func TestPlainDuration(t *testing.T) {
	t.Parallel()

	for seconds, want := range map[int64]string{
		-5: "None", 0: "None", 59: "59 s", 60: "1 min", 3599: "59 min", 3600: "1 h", 5940: "1 h 39 min",
		86399: "23 h 59 min", 86400: "1 d", 190800: "2 d 5 h",
	} {
		requireEqual(t, want, plainDuration(seconds))
	}
}

func TestDashboardDayReadingContract(t *testing.T) {
	t.Parallel()

	body, err := renderDashboardHTML(ConfigDefault, StatusResponse{}, "/uptime/api/status")
	requireNoError(t, err)

	for _, contract := range []string{
		// A pointer shows the day under it. The tooltip stays open while the pointer
		// moves onto it, and Escape closes it.
		`document.addEventListener("pointermove"`,
		`page.addEventListener("pointerleave"`,
		`else if (reading && reading.by === "mouse" && !isNearTip(event)) stopReading();`,
		`if (event.key === "Escape") stopReading();`,
		`window.innerHeight - tip.offsetHeight - margin`,
		`page.clientWidth - tip.offsetWidth - margin`,
		// Arrow keys do the same with a slider, and screen readers read out each day.
		`input.type = "range";`,
		`history.input.setAttribute("aria-valuetext"`,
		// Touch cannot hover, so a sideways drag shows the days, while the page still
		// scrolls and zooms.
		`touch-action: pan-y pinch-zoom`,
		`document.elementFromPoint(event.clientX, event.clientY)`,
		// A refresh redraws the page. The day being read stays open with its new figures,
		// even if the browser scrolls to make up for a change in height.
		"  refreshReading();\n  announceState();",
		`if (reading.by === "keys" || window.scrollY === placedAt) placeTip();`,
	} {
		requireContains(t, body, contract)
	}
}

func TestDashboardPollingLifecycle(t *testing.T) {
	t.Parallel()

	body, err := renderDashboardHTML(ConfigDefault, StatusResponse{}, "/uptime/api/status")
	requireNoError(t, err)

	for _, contract := range []string{
		`const pollMS = Math.max(Number(refreshMS) || 10000, 10000);`,
		`const controller = new AbortController();`,
		`window.setTimeout(() => controller.abort(), Math.min(pollMS, 30000))`,
		`signal: controller.signal`,
		// Also ends an answer of which the body was not read.
		"window.clearTimeout(timeoutID);\n    controller.abort();",
		// The page can arrive long after its first results were generated.
		`let lastSuccessAt = initialStatus ? Math.min(Date.now(), Date.parse(initialStatus.generated_at)) : 0;`,
		// A refresh started by the visitor replaces the pending poll. Otherwise every
		// click would add another series of polls, which would go on in a hidden page.
		"  window.clearTimeout(refreshTimer);\n  refreshTimer = 0;\n  if (refreshInFlight) return;",
		`refreshTimer = document.hidden ? 0 : window.setTimeout(refresh, Math.max(0, delay));`,
		`document.addEventListener("visibilitychange", handleVisibilityChange);`,
		`if (!refreshInFlight) scheduleRefresh(lastRefreshStarted + pollMS - performance.now());`,
		`scheduleRefresh(pollMS);`,
		// The page comes with its first results. They count as a refresh and are not
		// fetched again right away.
		`let lastRefreshStarted = initialStatus ? performance.now() - Math.max(0, Date.now() - Date.parse(initialStatus.generated_at)) : -Infinity;`,
		"\nscheduleRefresh(lastRefreshStarted + pollMS - performance.now());",
		// Only visible pages are checked. A refresh that just started gets a second to
		// finish, after which old data is marked even while it is still running.
		`if (document.hidden || !lastSuccessAt || currentStatus === "stale") return;`,
		`if (refreshInFlight && performance.now() - lastRefreshStarted < 1000) return;`,
		`if (Date.now() - lastSuccessAt <= pollMS * 3) return;`,
		// A failed or aborted refresh keeps the last snapshot, including any storage
		// error banner, on screen and marks it stale from any state. ERROR is
		// reserved for a storage problem the API reports.
		`setStatus("stale", t("failedDetail"));`,
		`setStatus(storageOK ? "live" : "error", storageOK ? "" : t("storageDetail"));`,
	} {
		requireContains(t, body, contract)
	}
	// Hidden pages must not keep polling, so no fixed-rate timer may drive refresh.
	requireNotContains(t, body, `setInterval(refresh`)
	// A failed refresh no longer reads as a red ERROR next to an old snapshot, and
	// an ERROR page can still show that it has lost contact.
	requireNotContains(t, body, `errorDetail`)
	requireNotContains(t, body, `setStatus("error", t(`)
	requireNotContains(t, body, `if (currentStatus !== "error") setStatus("stale"`)
	requireNotContains(t, body, `currentStatus !== "live") return;`)
	// The stale check only spares a refresh that just started, not every one in
	// flight, and does not re-derive the interval.
	requireNotContains(t, body, `refreshInFlight || !lastSuccessAt`)
	requireNotContains(t, body, `Number(refreshMS || 10000) * 3`)
}

func TestDashboardAccessibilityContract(t *testing.T) {
	t.Parallel()

	body, err := renderDashboardHTML(ConfigDefault, StatusResponse{}, "/uptime/api/status")
	requireNoError(t, err)

	requireContains(t, body, `<html lang="en"`)
	requireContains(t, body, `<a class="skip needs-js" href="#services">Skip to the services</a>`)
	requireEqual(t, 1, strings.Count(body, "<h1>"))

	// There is one live region. It announces when a service goes down or comes back, when
	// the connection changes, and when a refresh started by the visitor is done.
	requireEqual(t, 1, strings.Count(body, `role="status"`))
	requireContains(t, body, `id="announcer" role="status"`)
	requireNotContains(t, body, `aria-live`)
	requireContains(t, body, `if (announcedState !== null && announcedState !== key) {`)
	requireContains(t, body, `if (announcedState !== before) return;`)
	requireContains(t, body, `if (node.textContent !== value) node.textContent = value;`)

	// Names, states, and groups reach assistive technology.
	for _, contract := range []string{
		`role="group" aria-label="Color theme"`,
		`role="group" aria-label="Show"`,
		`aria-label="Light theme"`,
		`aria-label="Dark theme"`,
		`row.toggle.setAttribute("aria-expanded", String(open));`,
		`row.toggle.setAttribute("aria-controls"`,
		`row.toggle.setAttribute("aria-describedby"`,
		`"aria-hidden": "true", focusable: "false"`,
		// States are written out beside their color, and their marks differ in length.
		`const STATES = { up: "Up", some: "Some downtime", major: "Major downtime", none: "No data" };`,
		`const [least, most] = shape[stateOf(day)];`,
		// The keyboard focus survives a refresh that moves or removes the focused element.
		`rescueFocus(focused, place);`,
	} {
		requireContains(t, body, contract)
	}

	// The label of the uptime chart has its latest and lowest values.
	requireContains(t, body, `row.trend.plot.setAttribute("role", "img");`)
	requireContains(t, body, `plot.setAttribute("aria-label", trendSummary(days));`)

	// Visitor settings are respected.
	for _, contract := range []string{
		`@media (prefers-reduced-motion: no-preference)`,
		`window.matchMedia("(prefers-reduced-motion: reduce)").matches`,
		`window.matchMedia("(prefers-color-scheme: dark)").matches`,
		`@media (prefers-contrast: more)`,
		`@media (forced-colors: active)`,
		`@media print`,
		`.detail-body, .detail-main { display: block; }`,
		`scrollbar-gutter: stable;`,
	} {
		requireContains(t, body, contract)
	}
}

func TestDashboardColorContrast(t *testing.T) {
	t.Parallel()

	css, err := dashboardFiles.ReadFile("dashboard.css")
	requireNoError(t, err)

	const base, calendar, table, classic = `:root`, `:root[data-layout="calendar"]`, `:root[data-layout="table"]`, `:root[data-layout="classic"]`
	const dark, darkCalendar, darkTable, darkClassic = `:root[data-theme="dark"]`, `:root[data-theme="dark"][data-layout="calendar"]`, `:root[data-theme="dark"][data-layout="table"]`, `:root[data-theme="dark"][data-layout="classic"]`
	// The rules that set the colors of each page, in the order in which they apply.
	for name, rules := range map[string][]string{
		"lines and bars":             {base},
		"calendar":                   {base, calendar},
		"table":                      {base, table},
		"classic":                    {base, classic},
		"dark lines and bars":        {base, dark},
		"dark calendar":              {base, calendar, dark, darkCalendar},
		"dark table":                 {base, table, dark, darkTable},
		"dark classic":               {base, classic, dark, darkClassic},
		"dark, without a script":     {base, `:root:not([data-theme])`},
		"dark table without scripts": {base, table, `:root:not([data-theme])`},
	} {
		colors := map[string]string{}
		for _, rule := range rules {
			_, block, ok := strings.Cut(string(css), rule+" {")
			if !ok {
				t.Fatalf("no colors for %s", rule)
			}
			block, _, _ = strings.Cut(block, "}")
			for line := range strings.SplitSeq(block, ";") {
				if property, value, ok := strings.Cut(strings.TrimSpace(line), ": "); ok {
					colors[property] = value
				}
			}
		}
		check := func(want float64, background string, foregrounds ...string) {
			for _, foreground := range foregrounds {
				if got := contrast(t, colors[foreground], colors[background]); got < want {
					t.Errorf("%s: %s on %s has a contrast of %.2f, want at least %.1f", name, foreground, background, got, want)
				}
			}
		}

		// WCAG AA: 4.5 for text, 3 for marks and icons.
		check(4.5, "--bg", "--ink", "--mute", "--bad")
		check(4.5, "--sel", "--onsel")
		if strings.Contains(name, "without") {
			continue // A plain table without surfaces or marks.
		}
		for _, surface := range []string{"--bg", "--panel", "--card", "--tint"} {
			check(4.5, surface, "--ink", "--mute", "--bad")
			check(3, surface, "--up", "--some", "--major", "--none")
		}
		check(4.5, "--well", "--mute")
		check(3, "--some", "--on-some")
		check(3, "--major", "--on-major")
		if strings.HasSuffix(name, "calendar") {
			// The date is written on each day.
			check(4.5, "--cell", "--cell-ink")
			check(4.5, "--some", "--cell-some-ink")
			check(4.5, "--major", "--on-major")
		}
		if strings.HasSuffix(name, "classic") {
			// The accent color is used for the titles of tooltips and the lines of charts.
			check(4.5, "--card", "--accent")
		}
		if colors["--rail"] != "" {
			check(4.5, "--rail", "--ink", "--mute")
			check(3, "--rail", "--up", "--major")
		}
		if strings.HasPrefix(name, "dark") {
			// Dark cards have the tint of their layout, like its panels.
			requireEqual(t, colors["--panel"], colors["--card"])
		}
	}
}

// contrast returns the WCAG contrast ratio of two colors in the form #rrggbb.
func contrast(t *testing.T, one, other string) float64 {
	t.Helper()

	luminance := func(color string) float64 {
		value, err := strconv.ParseUint(strings.TrimPrefix(color, "#"), 16, 24)
		requireNoError(t, err)
		sum := 0.0
		for shift, weight := range map[int]float64{16: 0.2126, 8: 0.7152, 0: 0.0722} {
			channel := float64(value>>shift&0xff) / 255
			if channel <= 0.04045 {
				channel /= 12.92
			} else {
				channel = math.Pow((channel+0.055)/1.055, 2.4)
			}
			sum += weight * channel
		}
		return sum
	}
	a, b := luminance(one), luminance(other)
	return (max(a, b) + 0.05) / (min(a, b) + 0.05)
}

func TestDashboardTrendAxisContract(t *testing.T) {
	t.Parallel()

	body, err := renderDashboardHTML(ConfigDefault, StatusResponse{}, "/uptime/api/status")
	requireNoError(t, err)

	// Every domain splits into four steps that read as round percentages.
	requireContains(t, body, `const TREND_FLOORS = [0.99, 0.98, 0.96, 0.92, 0.9, 0.8, 0.6, 0.4, 0.2, 0];`)
	requireContains(t, body, `return minimum - floor >= (1 - floor) * 0.04;`)
	// The old one-point-below-the-minimum domain produced ticks such as 87.25%.
	requireNotContains(t, body, `Math.floor(minimum * 100) - 1`)
}
