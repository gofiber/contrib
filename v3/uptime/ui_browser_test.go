package uptime

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The tests in ui_test.go only look for strings, and a broken page can still contain
// those. The tests here open the dashboard in a headless Chrome or Chromium. They are
// skipped if none is installed. CHROME_BIN can name one that is not in the PATH.

func TestDashboardDrawsEveryLayout(t *testing.T) {
	t.Parallel()

	var visit struct {
		Title, Tooltip, Aloud, Rates string
		Layouts                      map[Layout]string
	}
	visitDashboard(t, answerEveryPoll, `
const layouts = {};
for (const button of document.querySelectorAll("[data-layout-choice]")) {
  button.click();
  layouts[button.dataset.layoutChoice] = Array.from(document.querySelectorAll(".svc"), (row) =>
    row.querySelector(".svc-name").textContent + ": " + row.querySelector(".now .state").textContent +
    (row.querySelector(".hist path, .hist .day") ? "" : ", without its days")).join("; ");
}
// Read today with the keyboard while the next results come in.
document.querySelector(".svc .hist-input").focus();
await wait(15000);
return { title: text("#answer-title"), layouts, tooltip: document.querySelector("#tip").hidden ? "" : text("#tip"),
  aloud: document.querySelector(".svc .hist-input").getAttribute("aria-valuetext"),
  rates: [1, 0.99999, 0.5, 0.0123].map(percent).join(" ") };`, &visit)

	requireEqual(t, "Checkout is down", visit.Title)
	for _, layout := range []Layout{LayoutLines, LayoutBars, LayoutTable, LayoutClassic} {
		requireEqual(t, "Checkout: Down for 5 min; Public API: Up; Search: Up", visit.Layouts[layout])
	}
	requireEqual(t, "Checkout: Down; Public API: Up; Search: Up", visit.Layouts[LayoutCalendar])
	requireContains(t, visit.Tooltip, "Checks passed")
	requireContains(t, visit.Aloud, ": Up so far, 100% uptime, no downtime")
	requireEqual(t, "100% 99.99% 50.00% 1.23%", visit.Rates)
}

func TestDashboardPollsOnceAfterRefreshes(t *testing.T) {
	t.Parallel()

	var polls int
	visitDashboard(t, answerEveryPoll, `
await wait(1000);
for (let click = 0; click < 4; click++) {
  document.querySelector("#refresh").click();
  await wait(1500);
}
await wait(30000);
return performance.getEntriesByType("resource").filter((entry) => entry.name.endsWith("/api/status")).length;`, &polls)

	// One poll for each click, and three in the 30 seconds after them. Opening the page
	// needs none, because it comes with its first results. If the clicks did not replace
	// the pending poll, there would be 19.
	requireEqual(t, 7, polls)
}

func TestDashboardDescribesOldResultsAsPast(t *testing.T) {
	t.Parallel()

	var visit struct{ Before, After, Tones, Connection, State string }
	visitDashboard(t, func(w http.ResponseWriter, _ StatusResponse) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}, `
await wait(1000);
const before = text("#answer-title");
const tone = document.querySelector("#answer").dataset.tone;
await wait(10000);
return { before, after: text("#answer-title"), tones: tone + ", " + document.querySelector("#answer").dataset.tone, connection: text("#live-text"), state: text(".svc .now .state") };`, &visit)

	requireEqual(t, "Checkout is down", visit.Before)
	requireContains(t, visit.After, "Checkout was down ")
	requireEqual(t, "major, old", visit.Tones)
	requireEqual(t, "Not updating", visit.Connection)
	requireEqual(t, "Was down", visit.State)
}

func TestDashboardSaysWhenServicesWereSeen(t *testing.T) {
	t.Parallel()

	var seen []string
	visitDashboard(t, answerEveryPoll, `
const show = (seconds, index) => {
  const results = structuredClone(lastStatus);
  results.services[index].last_seen_at = new Date(Date.parse(results.generated_at) - seconds * 1000).toISOString();
  renderStatus(results);
  return document.querySelectorAll(".svc .fact-seen dd")[index].textContent;
};
const lines = [[30, 0], [30, 1], [1260, 1], [299 * 86400, 0], [301 * 86400, 0]].map(([seconds, index]) => show(seconds, index));
document.querySelector("[data-layout-choice=calendar]").click();
lines.push(show(30, 0), show(1260, 0));
show(299 * 86400, 1);
lines.push(document.querySelectorAll(".svc .seen")[1].textContent, interval(90), interval(86400));
return lines.map((line) => line.replace(/[A-Z][a-z]{2} \d+/, "day").replace(/\d\d:\d\d/, "time").replace(/\d{4}/, "year"));`, &seen)

	// A row that says "Down for 5 min" beside the name has the time in its last column.
	// The calendar says how long ago that was. Dates more than 300 days away also have
	// a year.
	requireEqual(t, "time; Just now; 21 min ago; day; day, year; Just now; 21 min ago; Seen day; 90 seconds; 24 hours", strings.Join(seen, "; "))
}

func TestDashboardWaitsForLateResults(t *testing.T) {
	t.Parallel()

	var visit []string
	visitDashboard(t, answerEveryPoll, `
const fetchNow = window.fetch;
window.fetch = async (...request) => { await wait(2500); return fetchNow(...request); };
const setHidden = (value) => {
  Object.defineProperty(document, "hidden", { configurable: true, value });
  document.dispatchEvent(new Event("visibilitychange"));
};
const look = () => text("#live-text") + ", " + text("#answer-title").replace(/ at [0-9:]+/, "") + ", " + document.querySelectorAll(".notice").length + " notices";
setHidden(true);
await wait(40000);
setHidden(false);
const looks = [];
for (const ms of [500, 1700, 1000]) {
  await wait(ms);
  looks.push(look());
}
return looks;`, &visit)

	// When the tab is visible again and the connection is slow, the old results must not
	// look current, and no error may be reported.
	requireEqual(t, "Live, Checkout is down, 0 notices; Updating, Checkout was down, 0 notices; Live, Checkout is down, 0 notices", strings.Join(visit, "; "))
}

func TestDashboardRefreshKeepsFocusAndReports(t *testing.T) {
	t.Parallel()

	var visit struct{ Title, Focused, Failed, Trying, Worked, After string }
	visitDashboard(t, func(w http.ResponseWriter, status StatusResponse) {
		status.Services = slices.Clone(status.Services)
		status.Services[2].Name, status.Services[2].CurrentStatus = "Checkout", statusDown
		answerEveryPoll(w, status)
	}, `
// A second service with the same name goes down, and the headline is redrawn.
document.querySelector("#answer-title a").focus();
await refresh();
const title = text("#answer-title");
const focused = document.activeElement.hash;

const fetchNow = window.fetch;
window.fetch = () => Promise.reject(new Error("offline"));
document.querySelector("#refresh").click();
await wait(2000);
const failed = text("#announcer");
window.fetch = fetchNow;
document.querySelector(".notice button").focus();
document.activeElement.click();
const trying = text("#live-text") + ", " + document.activeElement.textContent;
await wait(2000);
const after = document.activeElement.id;
document.querySelector("#refresh").click();
await wait(2000);
return { title, focused, failed, trying, after, worked: text("#announcer").replace(/ at [0-9:]+/, "") };`, &visit)

	requireEqual(t, "Checkout and Checkout are down", visit.Title)
	requireEqual(t, "#service=Checkout", visit.Focused)
	requireContains(t, visit.Failed, "Not updating. Checkout and Checkout were down ")
	requireEqual(t, "Updating, Trying now", visit.Trying)
	// The notice is gone. The Refresh button, which does the same, has the focus now.
	requireEqual(t, "refresh", visit.After)
	requireEqual(t, "Updated. Checkout and Checkout are down.", visit.Worked)
}

func TestDashboardTellsStatesApartWithoutColor(t *testing.T) {
	t.Parallel()

	// One full day with almost enough downtime to be major, and one day that has only
	// started, where a single missed check already counts as major.
	var problems []string
	visitDashboard(t, answerEveryPoll, `
const results = structuredClone(lastStatus);
const [service] = results.services;
Object.assign(service.daily[10], { status: "yellow", estimated_downtime_seconds: 860 });
Object.assign(service.daily[29], { status: "red", estimated_downtime_seconds: 10 });
renderStatus(results);
const problems = [];
for (const button of document.querySelectorAll("[data-layout-choice]:not([data-layout-choice=calendar])")) {
  button.click();
  for (const strip of document.querySelectorAll("#overview:not([hidden]) svg, .svc:first-child .svc-main .hist svg")) {
    const [up, some, major] = ["up", "some", "major"].map((state) => {
      const box = strip.querySelector(".mark-" + state).getBBox();
      return box.y + box.height;
    });
    if (some - up < 3 || major - some < 2) problems.push(button.dataset.layoutChoice + " ends at " + [up, some, major].join(", "));
  }
}
return problems;`, &problems)
	requireEqual(t, "", strings.Join(problems, "; "))
}

func TestDashboardShowsEveryDayOfAYear(t *testing.T) {
	t.Parallel()

	// If a year does not fit, one mark stands for several days. The marks of the first day
	// and of today must not be too thin to see.
	var problems []string
	visitDashboard(t, answerEveryPoll, `
const year = structuredClone(lastStatus);
for (const service of year.services) {
  const today = service.daily.at(-1);
  const date = (ago) => new Date(Date.parse(today.day) - ago * 86400000).toISOString().slice(0, 10);
  service.daily = Array.from({ length: 365 }, (_, index) => ({ ...today, day: date(364 - index), has_data: true, status: "green", estimated_downtime_seconds: 0 }));
}
const problems = [];
for (const width of [320, 390, 820, 1280]) {
  const frame = await openFrame(width);
  for (const [day, at] of [["the first day", 0], ["today", -1]]) {
    const results = structuredClone(year);
    for (const service of results.services) Object.assign(service.daily.at(at), { status: "red", estimated_downtime_seconds: 1380 });
    frame.contentWindow.renderStatus(results);
    for (const button of frame.contentDocument.querySelectorAll("[data-layout-choice]:not([data-layout-choice=calendar])")) {
      button.click();
      for (const strip of frame.contentDocument.querySelectorAll("#overview:not([hidden]) svg, .svc:first-child .svc-main .hist svg")) {
        const mark = strip.querySelector(".mark-major").getBBox().width;
        if (mark < 1.9) problems.push("at " + width + " " + button.dataset.layoutChoice + " draws " + day + " " + mark.toFixed(2) + " pixels wide");
      }
    }
  }
  frame.remove();
}
renderStatus(year);
if (!document.querySelector(".svc .hist-input").getAttribute("aria-valuetext").includes("Worst day from ")) problems.push("a mark for several days is read aloud like a single day");
document.querySelector("[data-layout-choice=calendar]").click();
const cell = document.querySelector(".hist .day");
setStatus("stale");
if (!cell.isConnected) problems.push("a lost connection draws every day of the calendar again");
return problems;`, &problems)
	requireEqual(t, "", strings.Join(problems, "; "))
}

func TestDashboardClassicDaysStandOut(t *testing.T) {
	t.Parallel()

	// Days without downtime are so pale in this layout that they need an edge. If they are
	// too thin for one, they are filled with its color. An edge only has its full color if
	// it lies on whole pixels of the screen.
	var problems []string
	visitDashboard(t, answerEveryPoll, `
const problems = [];
for (const width of [320, 1280]) {
  const frame = await openFrame(width);
  const page = frame.contentDocument;
  page.querySelector("[data-layout-choice=classic]").click();
  const strong = getComputedStyle(page.querySelector(".icon.is-up")).color;
  const [day, key] = [".svc .hist .mark-up", "#key .mark-up"].map((selector) => getComputedStyle(page.querySelector(selector)));
  const outline = day.stroke === "none" ? day.fill : day.stroke;
  if (outline !== strong) problems.push("at " + width + " a day ends in " + outline + ", not in " + strong);
  if (key.fill !== day.fill || key.stroke !== day.stroke) problems.push("at " + width + " the key shows another mark than the days");
  if (day.stroke === "none") continue;
  const line = parseFloat(day.strokeWidth);
  for (const density of [1, 2]) {
    Object.defineProperty(frame.contentWindow, "devicePixelRatio", { value: density, configurable: true });
    frame.contentWindow.render();
    const boxes = Array.from(page.querySelector(".svc .hist .mark-up").getAttribute("d").matchAll(/M([\d.]+) ([\d.]+)h([\d.]+)a([\d.]+)/g), (match) => match.slice(1).map(Number));
    const edges = boxes.map(([x, y, across, corner]) => [x - corner - line / 2, x + across + corner + line / 2, y - line / 2]);
    const between = edges.flat().filter((edge) => Math.abs(edge * density - Math.round(edge * density)) > 0.06);
    const widths = edges.map(([left, right]) => right - left);
    if (between.length) problems.push(between.length + " edges lie between pixels of 1/" + density);
    if (Math.max(...widths) - Math.min(...widths) > 1 / density + 0.06) problems.push("days differ by more than a pixel of 1/" + density);
  }
}
return problems;`, &problems)
	requireEqual(t, "", strings.Join(problems, "; "))
}

func TestDashboardFitsNarrowScreens(t *testing.T) {
	t.Parallel()

	var problems []string
	visitDashboard(t, answerEveryPoll, `
const frame = await openFrame(320);
const narrow = frame.contentDocument;
narrow.documentElement.style.cssText = "overflow: hidden; scrollbar-gutter: auto";
const results = structuredClone(lastStatus);
results.services[0].last_seen_at = new Date(Date.parse(results.generated_at) - 705 * 60000).toISOString();
Object.assign(results.services[0].daily[5], { status: "red", up_slots: 8537, estimated_downtime_seconds: 1030 });
frame.contentWindow.renderStatus(results);
const style = narrow.createElement("style"); // Draws the longest time beside a month as wide as DejaVu Sans does.
style.textContent = "[data-layout=calendar] .fact-seen dd { letter-spacing: 0.09em; }";
narrow.head.append(style);
const boxes = (selector) => Array.from(narrow.querySelector(".svc").querySelectorAll(selector), (node) => node.getBoundingClientRect());
const problems = [];
narrow.querySelector(".svc-toggle").click();
for (const [width, scrollbar] of [[320, 0], [360, 0], [360, 15]]) {
  frame.width = width;
  narrow.body.style.marginInlineEnd = scrollbar + "px";
  for (const button of narrow.querySelectorAll("[data-layout-choice]")) {
    button.click();
    const layout = "at " + width + (scrollbar ? " beside a scrollbar " : " ") + button.dataset.layoutChoice;
    if (narrow.documentElement.scrollWidth > width) problems.push(layout + " is wider than the screen");
    if (boxes(".svc-toggle")[0].height > 30) problems.push(layout + " breaks the name of a service that is down for long");
    if (!scrollbar && boxes(".svc-main .day").some((day) => day.width < 24)) problems.push(layout + " has days that are too small to touch");
    const rows = new Set(boxes(".facts dl > div").map((figure) => figure.top));
    if (button.dataset.layoutChoice !== "calendar" && rows.size > 1) problems.push(layout + " needs " + rows.size + " rows for its figures");
    const figures = boxes(".now .state, .facts dd");
    const covers = (day) => figures.some((figure) => day.left < figure.right && day.right > figure.left && day.top < figure.bottom && day.bottom > figure.top);
    if (boxes(".svc-main .hist-plot svg, .svc-main .day").some(covers)) problems.push(layout + " draws its days over the figures");
  }
}
frame.width = 260; // A phone at 150% zoom.
for (const button of narrow.querySelectorAll("[data-layout-choice]")) {
  button.click();
  const days = narrow.querySelector(".days-scroll");
  if (days.scrollWidth > days.clientWidth) problems.push("at 260 " + button.dataset.layoutChoice + " cuts off its list of days");
}
return problems;`, &problems)
	requireEqual(t, "", strings.Join(problems, "; "))
}

func TestDashboardReadsDaysByTouch(t *testing.T) {
	t.Parallel()

	var read []bool
	visitDashboard(t, answerEveryPoll, `
const plot = document.querySelector(".svc .hist-plot");
const { left, top } = plot.getBoundingClientRect();
const touch = (type, x) => {
  plot.dispatchEvent(new PointerEvent(type, { pointerType: "touch", bubbles: true, clientX: left + x, clientY: top + 4 }));
  return !document.querySelector("#tip").hidden;
};
return [touch("pointerdown", 40), touch("pointercancel", 40), touch("pointerdown", 40), touch("pointerup", 40),
  touch("pointerdown", 200), stopReading(), touch("pointermove", 220)].map(Boolean);`, &read)

	// A touch that turns into a scroll shows nothing. A tap shows its day once the finger
	// is lifted, and a sideways drag right away.
	requireEqual(t, "[false false false true true false true]", fmt.Sprint(read))
}

func TestDashboardStaysInsideItsCards(t *testing.T) {
	t.Parallel()

	// Each arrangement has the least room at the width where it starts to apply. Beside a
	// scrollbar it has even less, because media queries count the scrollbar as room.
	var problems []string
	visitDashboard(t, answerEveryPoll, `
const starts = new Set();
for (const rule of document.styleSheets[0].cssRules) {
  for (const [, side, ems] of (rule.media ? rule.media.mediaText : "").matchAll(/(min|max)-width: ([\d.]+)em/g)) {
    starts.add(ems * 16 + (side === "max" ? 1 : 0));
  }
}
const problems = starts.size > 5 ? [] : ["the style sheet has too few widths to check: " + Array.from(starts)];
const frame = await openFrame(320);
const page = frame.contentDocument;
page.documentElement.style.cssText = "overflow: hidden; scrollbar-gutter: auto";
page.body.style.marginInlineEnd = "15px";
for (const width of starts) {
  frame.width = width;
  for (const button of page.querySelectorAll("[data-layout-choice]")) {
    button.click();
    const card = page.querySelector(".svc-main");
    const inside = card.getBoundingClientRect().right - parseFloat(getComputedStyle(card).paddingRight);
    const over = Math.max(...Array.from(card.children, (part) => part.getBoundingClientRect().right)) - inside;
    if (over > 0.5) problems.push("at " + width + " " + button.dataset.layoutChoice + " runs " + Math.round(over) + "px into the margin of its card");
  }
}
return problems;`, &problems)
	requireEqual(t, "", strings.Join(problems, "; "))
}

func TestDashboardHoldsStillOnRefresh(t *testing.T) {
	t.Parallel()

	var problems []string
	visitDashboard(t, answerEveryPoll, `
const problems = [];
for (const width of [300, 360, 390, 432, 490, 768, 900, 1040, 1280]) {
  const frame = await openFrame(width);
  const place = () => frame.contentDocument.querySelector("#services").getBoundingClientRect().top;
  const beside = () => frame.contentDocument.querySelector("#live-text").getBoundingClientRect().left;
  const time = frame.contentDocument.querySelector("#response-time");
  if (!time.textContent) problems.push("at " + width + " the first results have no response time");
  const before = place(), left = beside();
  for (const ms of [0.4, 1.14, 345, 999, 2345]) {
    frame.contentWindow.showResponseTime(ms);
    if (place() !== before) problems.push("at " + width + " the list moves when the response time is \"" + time.textContent + "\"");
    if (beside() !== left) problems.push("at " + width + " the texts beside the response time move when it is \"" + time.textContent + "\"");
  }
  frame.contentDocument.querySelector("#refresh").click();
  if (place() !== before) problems.push("at " + width + " the list moves while the page updates");
  await wait(1000);
  const old = structuredClone(lastStatus);
  old.generated_at = "2020-01-02T03:04:05Z";
  for (const status of ["live", "stale", "error"]) {
    frame.contentWindow.renderStatus(old);
    frame.contentWindow.setStatus(status);
    const top = frame.contentDocument.querySelector(".top");
    const height = top.offsetHeight;
    frame.contentDocument.querySelector("#refresh").click();
    if (top.offsetHeight !== height) problems.push("at " + width + " the header changes its height while old results update, status " + status);
    await wait(1000);
  }
}
document.querySelector("[data-layout-choice=table]").click();
document.querySelectorAll("iframe").forEach((frame) => frame.remove());
if (document.documentElement.scrollHeight > innerHeight) problems.push("a page that fits the window can be scrolled");
return problems;`, &problems)
	requireEqual(t, "", strings.Join(problems, "; "))
}

func TestDashboardHasRoomForWideText(t *testing.T) {
	t.Parallel()

	// The text spacing that visitors can set for themselves according to WCAG 1.4.12.
	var problems []string
	visitDashboard(t, answerEveryPoll, `
const style = document.createElement("style");
style.textContent = "* { line-height: 1.5 !important; letter-spacing: 0.12em !important; word-spacing: 0.16em !important; }";
document.head.append(style);
const results = structuredClone(lastStatus);
results.services[0].last_seen_at = new Date(Date.parse(results.generated_at) - 705 * 60000).toISOString();
renderStatus(results);
const problems = [];
for (const button of document.querySelectorAll("[data-layout-choice]")) {
  button.click();
  const row = document.querySelector(".svc");
  const words = document.createRange();
  words.selectNodeContents(row.querySelector(".now .state"));
  const state = words.getBoundingClientRect();
  const covers = (node) => { const box = node.getBoundingClientRect(); return box.width > 0 && box.left < state.right && box.right > state.left && box.top < state.bottom && box.bottom > state.top; };
  if (Array.from(row.querySelectorAll(".svc-main .hist, .week, .facts, .svc-name")).some(covers)) problems.push(button.dataset.layoutChoice + ": \"" + row.querySelector(".now .state").textContent + "\" runs into the next column");
}
return problems;`, &problems)
	requireEqual(t, "", strings.Join(problems, "; "))
}

func TestDashboardHoldsStillDuringOutage(t *testing.T) {
	t.Parallel()

	// During an outage, the texts for how long the service has been down and for its
	// downtime change their length all day. The longest one is drawn as wide here as in
	// Inter, a wide common font. Over a year, dates are longer too and leave less room.
	var problems []string
	visitDashboard(t, answerEveryPoll, `
const problems = [];
for (const [width, days] of [[300, 30], [320, 30], [390, 30], [700, 30], [834, 30], [1090, 30], [1280, 30], [360, 90], [360, 365], [645, 365], [834, 365], [940, 365]]) {
  const frame = await openFrame(width);
  const page = frame.contentDocument;
  page.documentElement.style.cssText = "overflow: hidden; scrollbar-gutter: auto";
  const style = page.createElement("style");
  page.head.append(style);
  const results = structuredClone(lastStatus);
  results.services[0].description = "Payment capture and order confirmation";
  results.services[0].summary.availability_rate = 0.9976;
  for (const service of results.services) {
    const today = service.daily.at(-1);
    service.daily = Array.from({ length: days }, (_, index) => ({ ...today, day: new Date(Date.parse(today.day) - (days - 1 - index) * 86400000).toISOString().slice(0, 10) }));
  }
  const show = (minutes) => {
    results.services[0].last_seen_at = new Date(Date.parse(results.generated_at) - minutes * 60000).toISOString();
    results.services[0].summary.estimated_downtime_seconds = minutes * 60;
    frame.contentWindow.renderStatus(structuredClone(results));
    return page.querySelector(".svc");
  };
  const wordWidth = (node) => {
    const words = page.createRange();
    words.selectNodeContents(node.lastChild); // After the icon.
    return words.getBoundingClientRect().width;
  };
  for (const button of page.querySelectorAll("[data-layout-choice]")) {
    button.click();
    const isCalendar = button.dataset.layoutChoice === "calendar";
    const [selector, ems] = isCalendar ? [".fact-seen dd", 7.85] : [".now .state", 10.5];
    style.textContent = selector + " { white-space: nowrap !important; }";
    const longest = show(23 * 60 + 59).querySelector(selector);
    const spacing = (ems * parseFloat(getComputedStyle(longest).fontSize) - wordWidth(longest)) / longest.lastChild.length;
    style.textContent = selector + " { letter-spacing: " + spacing + "px; }";
    const [first, short, long] = [1, 5, 23 * 60 + 59].map((minutes) => {
      const row = show(minutes).querySelector(".svc-main");
      const stack = isCalendar ? Array.from(row.querySelectorAll(".facts dl > div"), (node) => Math.round(node.getBoundingClientRect().top - row.getBoundingClientRect().top)) : [];
      return "row " + row.offsetHeight + ", name " + row.querySelector(".id").clientWidth + ", figures " + row.querySelector(".facts dl").offsetWidth + (stack.length ? " at " + stack : "");
    });
    const at = "at " + width + " with " + days + " days " + button.dataset.layoutChoice;
    if (first !== short || long !== short) problems.push(at + " changes from " + first + " to " + short + " to " + long);
    const card = page.querySelector(".svc .svc-main");
    const inside = card.getBoundingClientRect().right - parseFloat(getComputedStyle(card).paddingRight);
    const over = Math.max(...Array.from(card.querySelectorAll(".facts dl > div"), (node) => node.getBoundingClientRect().right)) - inside;
    if (over > 0.5) problems.push(at + " has figures that run " + Math.round(over) + "px into the margin of their card");
  }
  const answer = page.querySelector("#answer-detail");
  answer.textContent = "10:41";
  const narrow = wordWidth(answer);
  answer.textContent = "20:48";
  if (Math.abs(wordWidth(answer) - narrow) > 0.1) problems.push("the width of the headline's text depends on its digits");
  frame.remove();
}
return problems;`, &problems)
	requireEqual(t, "", strings.Join(problems, "; "))
}

func TestDashboardHasRoomForLargeText(t *testing.T) {
	t.Parallel()

	// A larger font size, as visitors can set it in the browser.
	var problems []string
	visitDashboard(t, answerEveryPoll, `
const problems = [];
const wide = (await openFrame(1536)).contentDocument;
wide.documentElement.style.fontSize = "24px";
for (const layout of ["lines", "calendar"]) {
  wide.querySelector("[data-layout-choice=" + layout + "]").click();
  const room = wide.querySelector(".brand").clientWidth;
  if (room < 400) problems.push(layout + " leaves " + room + " pixels for the title");
}
const narrow = (await openFrame(390)).contentDocument;
narrow.documentElement.style.fontSize = "32px";
narrow.querySelector(".svc .hist-input").focus();
await wait(100);
if (narrow.querySelector("#tip").hidden) problems.push("there is no tooltip");
for (const label of narrow.querySelectorAll("#tip dt")) {
  const words = document.createTreeWalker(label, NodeFilter.SHOW_TEXT).nextNode();
  for (const { index, 0: text } of words.data.matchAll(/\S+/g)) {
    const word = narrow.createRange();
    word.setStart(words, index);
    word.setEnd(words, index + text.length);
    if (word.getClientRects().length > 1) problems.push("the tooltip breaks the word \"" + text + "\"");
  }
}
return problems;`, &problems)
	requireEqual(t, "", strings.Join(problems, "; "))
}

func TestDashboardReadsNamesInTheirOwnDirection(t *testing.T) {
	t.Parallel()

	var problems []string
	visitDashboard(t, answerEveryPoll, `
const results = structuredClone(lastStatus);
results.services[0].name = results.services[0].description = "\u05e9\u05dc\u05d5\u05dd!";
renderStatus(results);
document.querySelector("[data-layout-choice=calendar]").click();
document.querySelector(".svc-toggle").click();
return [".answer a", ".svc-name", ".svc-about", ".detail-title"].filter((selector) => {
  const words = document.createTreeWalker(document.querySelector(selector), NodeFilter.SHOW_TEXT).nextNode();
  const place = (at) => {
    const range = document.createRange();
    range.setStart(words, at);
    range.setEnd(words, at + 1);
    return range.getBoundingClientRect().left;
  };
  return place(words.length - 1) >= place(0);
});`, &problems)

	// The last character has to be on the left, because Hebrew runs from right to left.
	requireEqual(t, "", strings.Join(problems, ", "))
}

func TestDashboardSaysWhenToSignIn(t *testing.T) {
	t.Parallel()

	const refused, failed = "The server refused the last refresh. You may need to sign in again.", "The last refresh did not get through."
	elsewhere := func(w http.ResponseWriter) {
		w.Header().Set("Location", "http://sign-in.invalid/")
		w.WriteHeader(http.StatusFound)
	}
	answers := []func(http.ResponseWriter){
		func(w http.ResponseWriter) { http.Error(w, "signed out", http.StatusUnauthorized) },
		func(w http.ResponseWriter) { http.Error(w, "busy", http.StatusServiceUnavailable) },
		func(w http.ResponseWriter) { _, _ = fmt.Fprint(w, "<!doctype html><title>Sign in</title>") },
		func(w http.ResponseWriter) { _, _ = fmt.Fprint(w, `{"services": [`) },
		func(w http.ResponseWriter) { _, _ = fmt.Fprint(w, `{"error": "busy"}`) },
		func(w http.ResponseWriter) {
			_, _ = fmt.Fprint(w, `{"generated_at": "2026-12-26T03:00:00Z", "storage": {"status": "ok"}, "services": [{}]}`)
		},
		// After the redirect fails, the page sends a second request to find out why.
		elsewhere, elsewhere,
	}
	var next atomic.Int32
	var notices []string
	visitDashboard(t, func(w http.ResponseWriter, _ StatusResponse) {
		answers[min(int(next.Add(1)), len(answers))-1](w)
	}, `
const notices = [];
for (let visit = 0; visit < 7; visit++) {
  await refresh();
  notices.push(text(".notice p").replace(/ These results .*[.]/, "").replace(/ +/g, " "));
}
return notices;`, &notices)

	requireEqual(t, strings.Join([]string{
		refused + " Reload the page", failed + " Try now", refused + " Reload the page", failed + " Try now", failed + " Try now", failed + " Try now", refused + " Reload the page",
	}, "\n"), strings.Join(notices, "\n"))
}

func TestDashboardSearchesPastItsFilter(t *testing.T) {
	t.Parallel()

	var visit struct {
		Filtered, Nowhere string
		Found             int
	}
	visitDashboard(t, answerEveryPoll, `
const more = structuredClone(lastStatus);
for (let copy = 1; copy < 4; copy++) {
  more.services.push(...lastStatus.services.slice(1).map((service) => ({ ...service, id: service.id + copy, name: service.name + " " + copy })));
}
renderStatus(more);
document.querySelector("[data-filter=down]").click();
const search = (query) => { document.querySelector("#search").value = query; document.querySelector("#search").dispatchEvent(new Event("input")); };
search("public");
const filtered = text("#empty");
document.querySelector("#empty button").click();
const found = document.querySelectorAll(".svc").length;
document.querySelector("[data-filter=down]").click();
search("nothing");
return { filtered, found, nowhere: text("#empty") };`, &visit)

	// The text must not say that a service does not exist when the filter hides it.
	requireEqual(t, "No service that is down matches \u201cpublic\u201d.Search all services", visit.Filtered)
	requireEqual(t, 4, visit.Found)
	requireEqual(t, "No service matches \u201cnothing\u201d.Show all services", visit.Nowhere)
}

func TestDashboardIsDrawnForPaper(t *testing.T) {
	t.Parallel()

	var visit struct {
		Screen, Paper, After []string
		Focus                string
	}
	visitDashboard(t, answerEveryPoll, `
const visit = { screen: [], paper: [], after: [] };
const look = () => document.querySelector(".svc .hist svg").getAttribute("viewBox") + (document.documentElement.hasAttribute("data-side") ? " and a side panel" : "");
const button = document.querySelector("#refresh");
const { matchMedia } = window;
for (const layout of ["table", "bars"]) {
  document.querySelector("[data-layout-choice=" + layout + "]").click();
  button.focus();
  visit.screen.push(look());
  window.matchMedia = (query) => query === "print" ? { matches: true } : matchMedia(query);
  button.style.display = "none";
  dispatchEvent(new Event("beforeprint"));
  visit.paper.push(look());
  button.style.display = "";
  window.matchMedia = matchMedia;
  dispatchEvent(new Event("afterprint"));
  await new Promise(requestAnimationFrame);
  visit.after.push(look());
}
visit.focus = document.activeElement.id;
return visit;`, &visit)

	// The size is the same for every window. Days and dates then line up on paper.
	requireEqual(t, "0 0 700 30, 0 0 700 46", strings.Join(visit.Paper, ", "))
	requireContains(t, visit.Screen[0], " and a side panel")
	requireEqual(t, strings.Join(visit.Screen, ", "), strings.Join(visit.After, ", "))
	// Buttons are hidden in print, but the same one has to have the focus afterwards.
	requireEqual(t, "refresh", visit.Focus)
}

func TestDashboardFollowsPaperAndContrast(t *testing.T) {
	t.Parallel()

	// The steps switch on the styles for print and for more contrast themselves.
	var problems []string
	visitDashboard(t, answerEveryPoll, `
const problems = [];
const styles = Array.from(document.styleSheets[0].cssRules).filter((rule) => rule.media);
const asked = styles.map((rule) => rule.media.mediaText);
const imitate = (on, off) => styles.forEach((rule, index) => {
  rule.media.mediaText = asked[index] === on ? "all" : asked[index] === off ? "not all" : asked[index];
});
const marked = () => Array.from(document.querySelectorAll(".hist-band, .is-read"))
  .filter((node) => node.getClientRects().length && (node.matches(".hist-band") || getComputedStyle(node).outlineStyle !== "none")).length;
document.querySelector("[data-theme-choice=dark]").click();
for (const button of document.querySelectorAll("[data-layout-choice]")) {
  const layout = button.dataset.layoutChoice;
  button.click();
  const plot = document.querySelector(".svc .hist-plot");
  const { left, top } = plot.getBoundingClientRect();
  (plot.querySelector("[data-day]") || plot).dispatchEvent(new PointerEvent("pointermove", { bubbles: true, pointerType: "mouse", clientX: left + 20, clientY: top + 5 }));
  if (!marked()) problems.push(layout + " does not mark the day that is being read");
  imitate("print", "screen");
  if (marked()) problems.push(layout + " prints the mark of the day that was being read");
  for (const node of [document.body, document.querySelector(".svc")]) {
    const color = getComputedStyle(node).backgroundColor;
    if (color !== "rgb(255, 255, 255)" && color !== "rgba(0, 0, 0, 0)") problems.push(layout + " prints " + color + " all over the sheet");
  }
  imitate();
}
document.querySelector("[data-layout-choice=classic]").click();
imitate("(prefers-contrast: more)");
const day = getComputedStyle(document.querySelector(".svc .hist .mark-up"));
if (day.fill !== day.stroke) problems.push("days stay pale for visitors who ask for more contrast");
return problems;`, &problems)
	requireEqual(t, "", strings.Join(problems, "; "))
}

func answerEveryPoll(w http.ResponseWriter, status StatusResponse) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(status)
}

// visitDashboard opens a dashboard with three services, one of them down, and runs the
// steps in it. The steps are the body of an async function, and result receives what
// they return. Time in the page is sped up, so waiting there does not slow down the
// test. For another screen size, the steps can open the page in a frame with openFrame.
func visitDashboard(t *testing.T, answer func(http.ResponseWriter, StatusResponse), steps string, result any) {
	t.Helper()

	browser := ""
	for _, name := range []string{os.Getenv("CHROME_BIN"), "google-chrome", "chromium", "chromium-browser", "chrome"} {
		if path, err := exec.LookPath(name); err == nil {
			browser = path
			break
		}
	}
	if browser == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("no Chrome or Chromium in the CI image, so the dashboard would go untested")
		}
		t.Skip("no Chrome or Chromium to open the dashboard with")
	}

	// Noon on the clocks of the server and the browser, so that the results of the last
	// hours are always from today.
	year, month, day := time.Now().Date()
	now := time.Date(year, month, day, 12, 0, 0, 0, time.Local)
	status := StatusResponse{GeneratedAt: now, SampleIntervalSeconds: 10, Days: 30, Storage: StorageResponse{Driver: "test", Status: "ok"}}
	for _, name := range []string{"Checkout", "Public API", "Search"} {
		service := ServiceStatus{
			ID: name, Name: name, CurrentStatus: statusUp, LastSeenAt: now, SampleIntervalSeconds: 10,
			Summary: ServiceSummary{HasData: true, AvailabilityRate: 1, StableStreakDays: 30},
		}
		if name == "Checkout" {
			service.CurrentStatus, service.LastSeenAt = statusDown, now.Add(-5*time.Minute)
		}
		for ago := 29; ago >= 0; ago-- {
			service.Daily = append(service.Daily, DayStatus{
				Day: now.AddDate(0, 0, -ago).Format(time.DateOnly), UptimeRate: 1, UpSlots: 8640, ExpectedSlots: 8640,
				Finalized: ago > 0, HasData: true, Status: "green",
			})
		}
		status.Services = append(status.Services, service)
	}
	page, err := renderDashboardHTML(ConfigDefault, status, "/api/status")
	requireNoError(t, err)
	page = strings.Replace(page, "<head>", `<head><script>
{
  const RealDate = Date, ahead = `+fmt.Sprint(now.UnixMilli())+` - Date.now();
  window.Date = class extends RealDate {
    constructor(...value) { super(...(value.length ? value : [RealDate.now() + ahead])); }
    static now() { return RealDate.now() + ahead; }
  };
}
const pageErrors = [];
addEventListener("error", (event) => pageErrors.push(event.message));
addEventListener("unhandledrejection", (event) => pageErrors.push(String(event.reason)));
</script>`, 1)
	page = strings.Replace(page, "</body>", `<script>
(async function() {
  if (window.parent !== window) return; // In a frame that the steps have opened.
  const wait = (ms) => new Promise((done) => setTimeout(done, ms));
  const text = (selector) => document.querySelector(selector).textContent;
  const openFrame = async (width) => {
    const frame = document.createElement("iframe");
    frame.src = "/";
    frame.width = width;
    frame.height = 900;
    frame.style.border = 0;
    document.body.append(frame);
    await new Promise((done) => frame.addEventListener("load", done));
    return frame;
  };
  const visit = async () => { `+steps+` };
  const result = await visit().catch((err) => { pageErrors.push(String(err)); });
  const report = document.createElement("pre");
  report.id = "visit";
  report.textContent = JSON.stringify({ errors: pageErrors, result });
  document.body.append(report);
})();
</script></body>`, 1)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprint(w, page)
	})
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, _ *http.Request) { answer(w, status) })
	server := httptest.NewServer(mux)
	defer server.Close()

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	var logs strings.Builder
	command := exec.CommandContext(ctx, browser, "--headless", "--disable-gpu", "--no-sandbox", "--window-size=1280,900",
		"--user-data-dir="+t.TempDir(), "--virtual-time-budget=60000", "--dump-dom", server.URL)
	command.Stderr = &logs
	command.WaitDelay = 5 * time.Second // a helper of a killed browser may hold on to stderr
	dom, err := command.Output()
	if err != nil {
		t.Fatalf("%s: %v\n%s", browser, err, logs.String())
	}

	_, report, ok := strings.Cut(string(dom), `<pre id="visit">`)
	if !ok {
		t.Fatalf("the page did not finish; browser output:\n%s", logs.String())
	}
	report, _, _ = strings.Cut(report, "</pre>")
	outcome := struct {
		Errors []string
		Result any
	}{Result: result}
	requireNoError(t, json.Unmarshal([]byte(html.UnescapeString(report)), &outcome))
	requireLen(t, outcome.Errors, 0)
}
