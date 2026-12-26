const messages = {
  live: "Live",
  waiting: "Updating",
  stale: "Not updating",
  error: "Storage problem",
  failedDetail: "The last refresh did not get through.",
  refusedDetail: "The server refused the last refresh. You may need to sign in again.",
  storageDetail: "The store behind this page reported a problem"
};
window.uptimeConfig = { apiPath, refreshMS };
window.uptimeInitialStatus = initialStatus;

const page = document.documentElement;
const $ = (id) => document.getElementById(id);
const pollMS = Math.max(Number(refreshMS) || 10000, 10000);
let currentStatus = "live";
let currentDetail = "";
let lastStatus = initialStatus;
// The page can arrive long after its first results were generated.
let lastSuccessAt = initialStatus ? Math.min(Date.now(), Date.parse(initialStatus.generated_at)) : 0;
let refreshInFlight = false;
let refreshTimer = 0;
let updating = false; // A refresh started by the visitor is running.
// The page comes with its first results, and the first poll is due one interval after
// those were generated. A visitor's clock that runs behind does not delay it further.
let lastRefreshStarted = initialStatus ? performance.now() - Math.max(0, Date.now() - Date.parse(initialStatus.generated_at)) : -Infinity;

const SEARCH_FROM = 8; // Services. A shorter list is quicker to scan than to search.
const DAY_SECONDS = 86400;
const LONG_WINDOW = 42; // Days. Past this the calendar is split into months.
const YEAR_WINDOW = 120; // Days. Past this its days are too small for numbers.
const MONTHS = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];
const WEEKDAYS = ["Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"];
const STATES = { up: "Up", some: "Some downtime", major: "Major downtime", none: "No data" };
// Lower bounds of the uptime chart, tightest first. Each splits into four equal
// steps that read as round percentages, such as 99.75, 99.5, 99.25 or 85, 70, 55.
const TREND_FLOORS = [0.99, 0.98, 0.96, 0.92, 0.9, 0.8, 0.6, 0.4, 0.2, 0];
const TREND_HEIGHT = 120;
const PAPER_WIDTH = 700; // Pixels. About the printable width of A4 or Letter paper.
const numbers = new Intl.NumberFormat("en-US");

const view = { filter: "all", query: "", sort: "status" };
const rows = new Map();
const openServices = new Set();
const recoveries = new Map();
const drawn = new WeakMap();
const histories = new WeakMap();
let rowCount = 0;
let overview = null;
let thinBars = false; // Bars are too thin for an outline, so a day without data is a dash.
let movingFocus = false;
let printing = false;

function t(key) {
  return messages[key] || key;
}

/* ---------- DOM helpers. They insert strings as text, never as HTML. ---------- */

function el(tag, className, ...children) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  node.append(...children.filter((child) => child !== null && child !== ""));
  return node;
}

function svgEl(tag, attributes, ...children) {
  const node = document.createElementNS("http://www.w3.org/2000/svg", tag);
  Object.entries(attributes).forEach(([key, value]) => node.setAttribute(key, String(value)));
  node.append(...children);
  return node;
}

function icon(name) {
  return svgEl("svg", { class: "icon is-" + name, "aria-hidden": "true", focusable: "false" }, svgEl("use", { href: "#i-" + name }));
}

function setText(node, value) {
  if (node.textContent !== value) node.textContent = value;
}

// Rebuilds a part of the page only if its content has changed. If the keyboard focus was
// inside, it is restored. Links are told apart by their target, because services can
// share a name.
function redraw(node, signature, build) {
  if (drawn.get(node) === signature) return;
  drawn.set(node, signature);
  const focused = Array.from(node.querySelectorAll("a, button")).find((item) => item === document.activeElement);
  node.replaceChildren(...build().filter((child) => child !== null && child !== ""));
  if (!focused) return;
  const isSame = (item) => focused.href ? item.href === focused.href : item.textContent === focused.textContent;
  const again = Array.from(node.querySelectorAll("a, button")).find(isSame);
  (again || $("refresh")).focus({ preventScroll: true });
}

// Restores the keyboard focus, which an element loses when it is moved.
function keepFocus(change) {
  const focused = document.activeElement;
  movingFocus = true;
  change();
  if (focused && focused !== document.body && focused.isConnected && document.activeElement !== focused) {
    focused.focus({ preventScroll: true });
  }
  movingFocus = false;
}

// If the focused element has left the page, the focus goes to the service that took its
// place, or to the closest element that is still there.
function rescueFocus(focused, place) {
  if (window.matchMedia("print").matches) return; // Elements hidden in print come back.
  const isShown = (node) => Boolean(node) && node.getClientRects().length > 0;
  const now = document.activeElement;
  if (!focused || focused === document.body || (now !== document.body && isShown(now))) return;
  const list = $("services");
  const next = place < 0 ? null : list.children[Math.min(place, list.children.length - 1)];
  [next && next.querySelector("button"), $("empty").querySelector("button"), list, $("refresh")].find(isShown).focus({ preventScroll: true });
}

// A page cannot measure the paper. Everything drawn for print gets the same width, and
// the styles scale it to the sheet.
function widthOf(node) {
  return printing ? PAPER_WIDTH : Math.round(node.clientWidth);
}

/* ---------- Words and numbers ---------- */

function plural(count, word) {
  return numbers.format(count) + " " + word + (count === 1 ? "" : "s");
}

function pad(value) {
  return String(value).padStart(2, "0");
}

function isZeroTime(value) {
  return typeof value === "string" && value.indexOf("0001-01-01") === 0;
}

function formatTime(value) {
  if (!value) return "-";
  if (isZeroTime(value)) return "Never";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return "-";
  return date.getFullYear() + "-" + pad(date.getMonth() + 1) + "-" + pad(date.getDate()) + " " +
    pad(date.getHours()) + ":" + pad(date.getMinutes()) + ":" + pad(date.getSeconds());
}

function isToday(date) {
  return date.toDateString() === new Date().toDateString();
}

function clock(date) {
  return pad(date.getHours()) + ":" + pad(date.getMinutes());
}

// Dates more than 300 days away get a year. On January 1, Dec 31 does not need one.
function dateLabel(date) {
  const isFar = Math.abs(Date.now() - date) > 300 * DAY_SECONDS * 1000;
  return MONTHS[date.getMonth()] + " " + date.getDate() + (isFar ? ", " + date.getFullYear() : "");
}

// "at 02:01" for today, "on Dec 22 at 14:10" for any other day.
function moment(value) {
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return "";
  return (isToday(date) ? "" : "on " + dateLabel(date) + " ") + "at " + clock(date);
}

// Rounded down, so only a perfect record reads as 100%.
function percent(rate) {
  const value = Number(rate);
  if (!Number.isFinite(value)) return "0.00%";
  return value >= 1 ? "100%" : (Math.floor(value * 10000 + 1e-6) / 100).toFixed(2) + "%";
}

function duration(seconds) {
  const value = Math.round(Math.max(0, Number(seconds) || 0));
  if (value < 60) return value + " s";
  const minutes = Math.floor(value / 60);
  if (minutes < 60) return minutes + " min";
  const hours = Math.floor(minutes / 60);
  if (hours < 24) return hours + " h" + (minutes % 60 ? " " + minutes % 60 + " min" : "");
  return Math.floor(hours / 24) + " d" + (hours % 24 ? " " + hours % 24 + " h" : "");
}

function downtime(seconds) {
  return seconds > 0 ? duration(seconds) : "None";
}

function interval(seconds) {
  if (seconds >= 3600 && seconds % 3600 === 0) return plural(seconds / 3600, "hour");
  return seconds >= 60 && seconds % 60 === 0 ? plural(seconds / 60, "minute") : plural(seconds, "second");
}

function ago(seconds) {
  if (seconds < 60) return "less than a minute ago";
  if (seconds < 3600) return plural(Math.floor(seconds / 60), "minute") + " ago";
  if (seconds < 2 * DAY_SECONDS) return plural(Math.floor(seconds / 3600), "hour") + " ago";
  return plural(Math.floor(seconds / DAY_SECONDS), "day") + " ago";
}

// Days are calendar days on the server. Their parts are read from the text, because
// converting them to a local date could shift them to the day before.
function dayParts(day) {
  const [year, month, date] = String(day).split("-").map(Number);
  return { year, month, date, weekday: (new Date(Date.UTC(year, month - 1, date)).getUTCDay() + 6) % 7 };
}

function dayLabel(day) {
  const { year, month, date } = dayParts(day);
  return MONTHS[month - 1] + " " + date + (dayCount() > 300 ? ", " + year : "");
}

function dayTitle(day) {
  return WEEKDAYS[dayParts(day).weekday] + ", " + dayLabel(day);
}

function endLabel() {
  return isOld() ? dayLabel(allDays()[dayCount() - 1].day) : "Today";
}

/* ---------- Reading the data ---------- */

function services() {
  return (lastStatus && lastStatus.services) || [];
}

// Every service covers the same days in the same order. An index stands for the same day
// in all of them.
function allDays() {
  return services().length ? services()[0].daily || [] : [];
}

function dayCount() {
  return allDays().length;
}

// Results count as old after a failed refresh, while a late one is still running, and
// while storage has a problem.
function isOld() {
  return currentStatus !== "live";
}

function isDown(service) {
  return service.current_status !== "up";
}

function secondsSinceSeen(service) {
  return Math.max(0, (Date.parse(lastStatus.generated_at) - Date.parse(service.last_seen_at)) / 1000);
}

function downSeconds(day) {
  return day.has_data ? Number(day.estimated_downtime_seconds) || 0 : 0;
}

function totalDowntime(service) {
  return (service.summary && Number(service.summary.estimated_downtime_seconds)) || 0;
}

function stateOf(day) {
  if (!day.has_data) return "none";
  return { green: "up", yellow: "some", red: "major" }[day.status] || "none";
}

function isWorse(day, other) {
  const rank = ["none", "up", "some", "major"];
  const difference = rank.indexOf(stateOf(day)) - rank.indexOf(stateOf(other));
  return difference > 0 || (difference === 0 && downSeconds(day) > downSeconds(other));
}

// Everything that the mark of a day shows. The counts behind it change with every
// heartbeat, but the mark does not have to be redrawn for that.
function markKey(day) {
  return [day.day, stateOf(day), downSeconds(day)];
}

function downOn(index) {
  return services().filter((service) => downSeconds(service.daily[index]) > 0)
    .sort((a, b) => downSeconds(b.daily[index]) - downSeconds(a.daily[index]));
}

/* ---------- The headline ---------- */

function serviceHref(id) {
  return "#service=" + encodeURIComponent(id);
}

// Short words with a hyphen, such as "eu-north", do not break across lines.
function serviceLink(service) {
  const words = service.name.split(" ").flatMap((word, index) => [index ? " " : "", word.length < 14 ? el("span", "word", word) : word]);
  const link = el("a", "", ...words);
  link.href = serviceHref(service.id);
  return link;
}

// "Checkout, Search, and 9 more", as text and links.
function nameList(items, most) {
  const shown = items.length > most ? items.slice(0, most - 1) : items;
  const parts = shown.map(serviceLink);
  if (items.length > shown.length) parts.push(items.length - shown.length + " more");
  return parts.flatMap(function(part, index) {
    if (!index) return [part];
    const last = index === parts.length - 1;
    return [(parts.length > 2 ? ", " : " ") + (last ? "and " : ""), part];
  });
}

// "last 30 days", or "30 days to Dec 22" when the results are old.
function windowTitle() {
  return isOld() ? dayCount() + " days to " + endLabel() : "last " + dayCount() + " days";
}

function windowLabel() {
  if (dayCount() > 1) return "in the " + windowTitle();
  return isOld() ? "on " + endLabel() : "today";
}

function has() {
  return isOld() ? "had" : "has";
}

function noChecks() {
  return isOld() ? "No checks had been recorded." : "No checks have been recorded yet.";
}

function describeQuietPeriod() {
  const back = services().filter((service) => recoveries.has(service.id));
  if (back.length) {
    const from = moment(Math.min(...back.map((service) => recoveries.get(service.id).from)));
    const to = moment(Math.max(...back.map((service) => recoveries.get(service.id).to)));
    // Without "at " or "on ", both moments fit into "between ... and ...".
    return [...nameList(back, 3), " came back " + (from === to ? to : "between " + from.slice(3) + " and " + to.slice(3)) + "."];
  }
  for (let index = dayCount() - 1; index >= 0; index--) {
    const worst = downOn(index)[0];
    if (!worst) continue;
    const today = index === dayCount() - 1 && !isOld();
    return ["Most recent downtime: ", serviceLink(worst), ", " + duration(downSeconds(worst.daily[index])) +
      (today ? " today." : " on " + dayLabel(allDays()[index].day) + ".")];
  }
  const first = allDays().findIndex((day, index) => services().some((service) => service.daily[index].has_data));
  if (first < 0) return [noChecks()];
  return ["No downtime recorded " + (first ? "since " + dayLabel(allDays()[first].day) : windowLabel()) + "."];
}

function describeSeen(service, named) {
  const never = isZeroTime(service.last_seen_at);
  const when = moment(service.last_seen_at);
  if (named) return [el("bdi", "", service.name), never ? " " + has() + " not been seen yet." : " was last seen " + when + "."];
  return [never ? "It " + has() + " not been seen yet." : "Last seen " + (isOld() ? "" : ago(secondsSinceSeen(service)) + ", ") + when + "."];
}

// Writes the headline and the text below it. Old results are described in the past
// tense, with the time they are from.
function describe() {
  const all = services();
  const down = sortByStatus(all).filter(isDown);
  const old = isOld();
  const be = (count) => old ? (count === 1 ? "was" : "were") : (count === 1 ? "is" : "are");
  const when = old ? " " + moment(lastStatus.generated_at) : "";
  if (!all.length) {
    return { tone: "none", title: [old ? "No services were listed" + when : "No services yet"], detail: ["A service is listed here after its first heartbeat. This page checks for new ones by itself."] };
  }
  if (!down.length) {
    const title = all.length === 1 ? [serviceLink(all[0]), " " + be(1) + " up" + when]
      : [(all.length === 2 ? "Both" : "All " + all.length) + " services " + be(2) + " up" + when];
    return { tone: old ? "old" : "up", title, detail: describeQuietPeriod() };
  }

  const others = all.length - down.length;
  const rest = !others ? "" : others === 1 ? " The other service " + be(1) + " up." : " The other " + others + " services " + be(2) + " up.";
  const tone = old ? "old" : "major";
  const verb = " " + be(down.length) + " down" + when;
  if (down.length === 1) return { tone, title: [serviceLink(down[0]), verb], detail: [...describeSeen(down[0], false), rest] };
  if (down.length === 2) {
    return { tone, title: [...nameList(down, 2), verb], detail: [...describeSeen(down[0], true), " ", ...describeSeen(down[1], true), rest] };
  }
  if (others) return { tone, title: [down.length + " of " + all.length + " services" + verb], detail: ["Down: ", ...nameList(down, 5), "." + rest] };
  const latest = isZeroTime(down[0].last_seen_at) ? ["None of them " + has() + " been seen yet."]
    : ["The last one seen was ", serviceLink(down[0]), ", " + moment(down[0].last_seen_at) + "."];
  return { tone, title: ["All " + all.length + " services" + verb], detail: latest };
}

// A signature made of the text of a sentence and the targets of its links.
function partsKey(parts) {
  return JSON.stringify(parts.map((part) => typeof part === "string" ? part : [part.textContent, part.hash]));
}

function renderAnswer() {
  const { tone, title, detail } = describe();
  $("answer").dataset.tone = tone;
  $("answer-icon").setAttribute("href", "#i-" + tone);
  $("answer-icon").parentNode.setAttribute("class", "icon answer-icon is-" + tone);
  redraw($("answer-title"), partsKey(title), () => title);
  redraw($("answer-detail"), partsKey(detail), () => detail);
}

/* ---------- Connection, notices ---------- */

function setStatus(status, detail) {
  currentStatus = status;
  currentDetail = detail || "";
  render();
}

function renderConnection() {
  const shown = updating ? "waiting" : currentStatus;
  // "Updating" gets the width of the words that it replaces, to keep the text beside it
  // from wrapping differently.
  $("live").style.minWidth = updating ? $("live").offsetWidth + "px" : "";
  $("live").dataset.status = shown;
  $("live-icon").setAttribute("href", { live: "#i-up", waiting: "#i-old" }[shown] || "#i-warn");
  setText($("live-text"), t(shown));
  setText($("updated-at"), exactClock(lastStatus.generated_at));
  $("refresh").toggleAttribute("data-busy", updating);
}

function exactClock(value) {
  const full = formatTime(value);
  const date = new Date(value);
  return !Number.isNaN(date.getTime()) && isToday(date) ? full.slice(-8) : full;
}

// A time can be 0, because some browsers round their clocks to a millisecond or more.
function showResponseTime(ms) {
  setText($("response-time"), "in " + (ms >= 999.5 ? (ms / 1000).toFixed(1) + " s"
    : (ms < 1 ? "<1" : ms < 10 ? ms.toFixed(1) : Math.round(ms)) + " ms"));
}

function renderNotices() {
  const storage = lastStatus.storage || {};
  const failing = storage.status !== "ok";
  const stale = currentStatus === "stale";
  const refused = currentDetail === t("refusedDetail");
  const retryLabel = refused ? "Reload the page" : updating ? "Trying now" : "Try now";
  const text = [];
  if (stale) {
    text.push(currentDetail + " These results are from " + exactClock(lastStatus.generated_at) + ". " +
      (refused ? "" : "The page tries again every " + interval(pollMS / 1000) + ". "));
  }
  if (failing) {
    const source = [storage.driver, storage.last_error || storage.status].filter(Boolean).join(": ");
    const at = storage.last_error_at && !isZeroTime(storage.last_error_at) ? " " + moment(storage.last_error_at) : "";
    text.push(t("storageDetail") + at + (source ? " (" + source + ")" : "") + ". Results may be out of date or wrong until it recovers.");
  }
  redraw($("notices"), text.join("|"), () => text.map(function(message, index) {
    const line = el("p", "", message);
    if (stale && index === 0) {
      const retry = el("button", "", retryLabel);
      retry.type = "button";
      retry.addEventListener("click", () => refused ? window.location.reload() : refreshNow());
      line.append(retry);
    }
    return el("div", "notice", icon("warn"), line);
  }));
  $("notices").querySelectorAll("button").forEach((retry) => setText(retry, retryLabel));
}

// There is one polite live region. It announces when a service goes down or comes back,
// when the connection changes, and what the visitor's own actions did. An automatic
// refresh without such a change is not announced.
let announcedState = null;
let announcement = 0;
function announceState() {
  if (currentStatus === "waiting") return;
  const down = services().filter(isDown).map((service) => service.id);
  const key = JSON.stringify([currentStatus, services().length > 0, down]);
  if (announcedState !== null && announcedState !== key) {
    announce((isOld() ? t(currentStatus) + ". " : "") + $("answer-title").textContent + ".");
  }
  announcedState = key;
}

// The region is emptied first, because the same text twice in a row would only be
// announced once. The delay also prevents an announcement for every letter of a search.
function announce(text) {
  $("announcer").textContent = "";
  window.clearTimeout(announcement);
  announcement = window.setTimeout(() => { $("announcer").textContent = text; }, 400);
}

/* ---------- Histories: one mark per day, drawn as a line, bars, or cells ---------- */

// base is the height of a strip in pixels. The pairs say how far a day in each state
// reaches below it, from the shortest outage to the longest. The ranges do not overlap:
// states can be told apart by length as well as by color. line is the width of a bar's
// outline.
const SHAPES = {
  overview: { base: 12, up: [4, 4], some: [8, 16], major: [18, 42] },
  lines: { base: 8, up: [2, 2], some: [4, 8], major: [10, 22] },
  bars: { base: 32, up: [2, 2], some: [4, 6], major: [9, 14], line: 0 },
  table: { base: 20, up: [1.5, 1.5], some: [3, 4.5], major: [6.5, 10], line: 0 },
  classic: { base: 34, up: [2, 2], some: [4, 6], major: [8, 12], line: 1.5 }
};

// Each day has its own mark as long as there are at least 3px for it. In longer periods
// a mark stands for a group of days and shows the worst one, which keeps every outage
// visible. Groups are counted back from today, and the oldest one also takes the days
// that are left over. A mark for only those days could be too thin to see.
function groupDays(days, width) {
  const size = Math.max(1, Math.ceil(days.length * 3 / Math.max(1, width)));
  const marks = [];
  let to = days.length;
  while (to > 0) {
    const from = to < 2 * size ? 0 : to - size;
    let index = from;
    for (let next = from + 1; next < to; next++) if (isWorse(days[next], days[index])) index = next;
    marks.unshift({ from, to, index });
    to = from;
  }
  return marks;
}

function box(x, y, width, height, top, bottom) {
  const limit = Math.min(width, height) / 2;
  const a = Math.min(top, limit);
  const b = Math.min(bottom, limit);
  const n = (value) => Math.round(value * 100) / 100;
  return "M" + n(x + a) + " " + n(y) + "h" + n(width - 2 * a) + "a" + n(a) + " " + n(a) + " 0 0 1 " + n(a) + " " + n(a) +
    "v" + n(height - a - b) + "a" + n(b) + " " + n(b) + " 0 0 1 " + n(-b) + " " + n(b) + "h" + n(2 * b - width) +
    "a" + n(b) + " " + n(b) + " 0 0 1 " + n(-b) + " " + n(-b) + "v" + n(a + b - height) + "a" + n(a) + " " + n(a) + " 0 0 1 " + n(a) + " " + n(-a) + "z";
}

// How far a day reaches below the strip. On a logarithmic scale, a two-minute outage and
// a five-hour one are both readable.
function reach(day, shape) {
  const minutes = downSeconds(day) / 60;
  if (!minutes) return 0;
  const [least, most] = shape[stateOf(day)];
  return least + (most - least) * Math.min(1, Math.log1p(minutes) / Math.log1p(DAY_SECONDS / 60));
}

// Draws consecutive days in the same state as one line, with downtime below it.
function linePaths(days, marks, unit, shape) {
  const paths = { up: "", some: "", major: "", gap: "" };
  const state = (mark) => stateOf(days[mark.index]);
  // Neighboring marks are 2px apart, or less if a day is only a few pixels wide.
  const trim = Math.min(1, unit * (marks.length ? days.length - marks.at(-1).from : 1) / 8);
  const left = (mark) => mark.from * unit + (mark.from ? trim : 0);
  const right = (mark) => mark.to * unit - (mark.to < days.length ? trim : 0);
  for (let first = 0; first < marks.length;) {
    let next = first + 1;
    while (next < marks.length && state(marks[next]) === state(marks[first])) next++;
    const start = left(marks[first]);
    const end = right(marks[next - 1]);
    if (state(marks[first]) === "none") paths.gap += "M" + (start + 1) + " " + shape.base / 2 + "H" + (end - 1);
    else paths[state(marks[first])] += box(start, 0, end - start, shape.base, 3, 3);
    first = next;
  }
  marks.forEach(function(mark) {
    const drop = reach(days[mark.index], shape);
    if (!drop) return;
    const full = right(mark) - left(mark);
    const width = Math.min(44, full);
    paths[state(mark)] += box(left(mark) + (full - width) / 2, shape.base - 3, width, 3 + drop, 0, 2.5);
  });
  return paths;
}

// A box whose outline stays inside its edges.
function outlined(x, y, width, height, line, round) {
  return box(x + line / 2, y + line / 2, width - line, height - line, round, round);
}

// Rounds a length to whole pixels of the screen. An outline between two pixels would be
// drawn at half its strength.
function toPixels(value) {
  const density = window.devicePixelRatio || 1;
  return Math.round(value * density) / density;
}

// Thin days keep their exact width, because rounding would make them look uneven.
function barPaths(days, marks, unit, shape, gap) {
  const paths = { up: "", some: "", major: "", none: "", dash: "" };
  const place = thinBars ? (value) => value : toPixels;
  marks.forEach(function(mark) {
    const day = days[mark.index];
    const state = stateOf(day);
    const x = place(mark.from * unit);
    const width = place(mark.to * unit - gap) - x;
    const height = shape.base + reach(day, shape);
    const line = thinBars ? 0 : state === "none" ? 1 : shape.line;
    if (state === "none" && thinBars) paths.dash += box(x, shape.base / 2 - 1.5, width, 3, 1, 1);
    else paths[state] += outlined(x, 0, width, line ? toPixels(height) : height, line, Math.min(3, width / 3));
  });
  return paths;
}

function barGap(pitch) {
  return pitch > 20 ? 5 : pitch > 9 ? 3 : pitch > 4 ? 1.6 : 1;
}

function pathNodes(paths) {
  return Object.entries(paths).filter((entry) => entry[1]).map(([name, d]) => svgEl("path", { class: "mark-" + name, d }));
}

// A strip of days that can be read with a mouse, a finger, or the arrow keys. A hidden
// slider gives it a single tab stop and handles the keys.
function createHistory(row) {
  const history = { row, marks: [], unit: 1, inset: 0, dates: "", plot: el("div", "hist-plot"), input: el("input", "hist-input") };
  const input = history.input;
  input.type = "range";
  input.min = "0";
  input.addEventListener("focus", () => { if (!movingFocus) readMark(history, Number(input.value), "keys"); });
  input.addEventListener("input", () => readMark(history, Number(input.value), "keys"));
  input.addEventListener("blur", () => { if (!movingFocus) stopReading(); });
  input.addEventListener("keydown", function(event) {
    const weeks = { ArrowUp: -7, ArrowDown: 7 }[event.key];
    if (!weeks || !row || page.dataset.layout !== "calendar") return;
    event.preventDefault();
    input.value = String(Number(input.value) + weeks);
    readMark(history, Number(input.value), "keys");
  });
  history.root = el("div", "hist", el("div", "hist-band"), history.plot, input);
  histories.set(history.plot, history);
  return history;
}

function setMarks(history, marks, unit, inset) {
  const input = history.input;
  const old = history.marks[Math.min(Number(input.value), history.marks.length - 1)];
  Object.assign(history, { marks, unit, inset });
  history.root.style.setProperty("--unit", unit + "px");
  history.root.style.setProperty("--inset", inset + "px");
  input.max = String(Math.max(0, marks.length - 1));
  // If a day is being read with the keys, the slider stays on it when a new day starts.
  // Otherwise the slider keeps its position.
  const kept = !old ? -1 : reading && reading.history === history && reading.by === "keys" ? markWith(marks, reading.day)
    : marks.findIndex((mark) => old.index >= mark.from && old.index < mark.to);
  input.value = String(kept < 0 ? marks.length - 1 : kept);
  describeValue(history);
}

// The index of the mark that covers a calendar day, or -1.
function markWith(marks, day) {
  const index = allDays().findIndex((item) => item.day === day);
  return marks.findIndex((mark) => index >= mark.from && index < mark.to);
}

function oneMarkPerDay(days) {
  return days.map((day, index) => ({ from: index, to: index + 1, index }));
}

function describeValue(history) {
  const mark = history.marks[Number(history.input.value)];
  history.input.setAttribute("aria-valuetext", mark ? readAloud(history, mark) : t("No data"));
}

function drawStrip(history, days, kind, width, extra) {
  const shape = SHAPES[kind];
  const bars = kind !== "lines" && kind !== "overview";
  const marks = groupDays(days, width);
  const pitch = width / Math.max(1, marks.length);
  const gap = bars ? barGap(pitch) : 0;
  const unit = (width + gap) / Math.max(1, days.length);
  if (bars) thinBars = unit - gap < 7;
  const paths = bars ? barPaths(days, marks, unit, shape, gap) : linePaths(days, marks, unit, shape);
  const height = toPixels(shape.base + shape.major[1]);
  const svg = svgEl("svg", { class: bars && thinBars ? "thin" : "", viewBox: "0 0 " + width + " " + height, height, "aria-hidden": "true", focusable: "false" }, ...pathNodes(paths));
  history.plot.replaceChildren(svg);
  history.dates = "";
  setMarks(history, marks, unit, gap / 2);
  if (extra) extra(svg, unit, height);
}

function drawCalendar(history, days) {
  const last = days.length - 1;
  const look = (day, index) => "day day-" + stateOf(day) + (index === last ? " day-now" : "");
  const marks = oneMarkPerDay(days);
  const split = days.length > LONG_WINDOW;
  // If the dates are still the same, only the days that changed are updated. A calendar
  // that is not split into months also says whether its last day is today.
  const dates = [days[0].day, days.length, !split && isOld()].join();
  if (history.dates === dates) {
    history.plot.querySelectorAll(".day").forEach(function(cell, index) {
      const wanted = look(days[index], index);
      if (cell.className !== wanted) cell.className = wanted;
    });
    setMarks(history, marks, 0, 0);
    return;
  }
  history.dates = dates;
  const small = days.length > YEAR_WINDOW;
  const months = [];
  days.forEach(function(day, index) {
    const { month, date, weekday } = dayParts(day.day);
    if (!index || (split && date === 1)) {
      const grid = el("div", "month");
      if (split) grid.append(el("span", "month-name", MONTHS[month - 1]));
      if (!small) grid.append(...WEEKDAYS.map((name) => el("span", "weekday", name[0])));
      months.push(grid);
    }
    const cell = el("span", look(day, index), String(date));
    cell.dataset.day = String(index);
    if (!index || (split && date === 1)) cell.style.gridColumnStart = String(weekday + 1);
    months[months.length - 1].append(cell);
  });
  const range = days.length > 1 && !split ? el("p", "range", dayLabel(days[0].day) + " to " + (isOld() ? endLabel() : "today")) : null;
  const grid = el("div", "months" + (small ? " days-small" : ""), ...months);
  grid.setAttribute("aria-hidden", "true");
  history.plot.replaceChildren(...[grid, range].filter(Boolean));
  setMarks(history, marks, 0, 0);
}

// Dates under a strip: both ends, and as many weeks or months between them as fit. If
// the text is so large that the ends would touch, only the last one is shown.
function axisTicks(days, width) {
  const last = days.length - 1;
  const unit = width / days.length;
  const byMonth = days.length > YEAR_WINDOW;
  const rem = parseFloat(getComputedStyle(page).fontSize);
  const room = rem * (byMonth ? 7.75 : 4.875);
  const every = byMonth ? Math.ceil(rem * 3.5 / (unit * 30)) : [1, 2, 7, 14, 28].find((count) => unit * count >= rem * 6) || days.length;
  const starts = days.map((day, index) => index).filter((index) => byMonth ? dayParts(days[index].day).date === 1 : index % every === 0);
  const between = starts.filter((index, order) => (!byMonth || order % every === 0) && index * unit >= room && (last - index) * unit >= room);
  return [...new Set([...(width > room * 1.2 ? [0] : []), ...between, last])].map(function(index) {
    const label = index === last ? endLabel() : byMonth && index ? MONTHS[dayParts(days[index].day).month - 1] : dayLabel(days[index].day);
    return { label, left: index === last ? "100%" : index ? (index + 0.5) / days.length * 100 + "%" : "0" };
  });
}

function axis(days, width) {
  const node = el("div", "axis");
  node.setAttribute("aria-hidden", "true");
  axisTicks(days, width).forEach(function(tick) {
    const label = el("span", "", tick.label);
    label.style.left = tick.left;
    node.append(label);
  });
  return node;
}

/* ---------- Reading one day ---------- */

const tip = $("tip");
let reading = null;
let lastPointer = "mouse";
let touching = false;
let dragging = false;
let touchedAt = 0; // Where the finger went down, from the left.
let placedAt = 0; // Scroll position of the page when the tooltip was placed.

function markIsToday(mark) {
  return mark.index === dayCount() - 1 && !isOld();
}

function markTitle(mark) {
  const { day } = allDays()[mark.index];
  return markIsToday(mark) ? "Today, " + dayLabel(day) : dayTitle(day);
}

function markState(mark, state) {
  return STATES[state] + (markIsToday(mark) && state !== "none" ? " so far" : "");
}

// Says which days a mark stands for if there are several.
function markSpan(mark) {
  return mark.to - mark.from > 1 ? "Worst day from " + dayLabel(allDays()[mark.from].day) + " to " + dayLabel(allDays()[mark.to - 1].day) : "";
}

function readAloud(history, mark) {
  const title = markTitle(mark) + ": ";
  const span = markSpan(mark) && ". " + markSpan(mark);
  if (!history.row) {
    const down = downOn(mark.index);
    return title + (down.length ? down.map((service) => service.name + " " + duration(downSeconds(service.daily[mark.index]))).join(", ") + " of downtime" : overviewState(mark.index)) + span;
  }
  const day = history.row.service.daily[mark.index];
  const state = stateOf(day);
  const figures = state === "none" ? "" : ", " + percent(day.uptime_rate) + " uptime, " + (downSeconds(day) ? duration(downSeconds(day)) : "no") + " downtime";
  return title + markState(mark, state) + figures + span;
}

function overviewState(index) {
  return services().some((service) => service.daily[index].has_data) ? "No downtime" : STATES.none;
}

function facts(entries) {
  return el("dl", "", ...entries.map(([label, value]) => el("div", "", el("dt", "", label), el("dd", "", value))));
}

function checks(day) {
  return numbers.format(day.up_slots) + " of " + numbers.format(day.expected_slots);
}

function tipContent(history, mark) {
  const title = el("strong", "", markTitle(mark));
  const group = markSpan(mark) ? el("p", "also", markSpan(mark)) : null;
  const down = downOn(mark.index);
  const list = (items, most) => {
    const shown = items.slice(0, most).map((service) => [service.name, duration(downSeconds(service.daily[mark.index]))]);
    if (items.length > most) shown.push([items.length - most + " more", ""]);
    return facts(shown);
  };
  if (!history.row) {
    return [title, down.length ? list(down, 6) : el("p", "", overviewState(mark.index)), group];
  }

  const day = history.row.service.daily[mark.index];
  const state = stateOf(day);
  const others = down.filter((service) => service.id !== history.row.id);
  const also = others.length ? el("div", "also", el("p", "", "Also down that day"), list(others, 3)) : null;
  const figures = state === "none" ? null : facts([
    ["Uptime", percent(day.uptime_rate)],
    ["Downtime", downtime(downSeconds(day))],
    ["Checks passed", checks(day)]
  ]);
  return [title, el("p", "state", icon(state), markState(mark, state)), figures, also, group];
}

function readMark(history, index, by) {
  const mark = history.marks[index];
  if (!mark) {
    stopReading();
    return;
  }
  reading = { history, index, by, day: allDays()[mark.index].day };
  if (by === "keys") describeValue(history);
  const board = $("board");
  // Set on each band, because a change on a shared parent would restyle every day.
  board.querySelectorAll(".hist-band").forEach(function(band) {
    band.style.setProperty("--read-from", mark.from);
    band.style.setProperty("--read-days", mark.to - mark.from);
  });
  board.dataset.reading = "";
  markCells(mark.index);
  tip.replaceChildren(...tipContent(history, mark).filter(Boolean));
  tip.hidden = false;
  placeTip();
}

function markCells(index) {
  const board = $("board");
  board.querySelectorAll(".is-read").forEach((cell) => cell.classList.remove("is-read"));
  if (index >= 0) board.querySelectorAll('[data-day="' + index + '"]').forEach((cell) => cell.classList.add("is-read"));
}

function stopReading() {
  if (!reading) return;
  reading = null;
  tip.hidden = true;
  delete $("board").dataset.reading;
  markCells(-1);
}

// After a refresh the same day stays open with its new figures.
function refreshReading() {
  if (!reading) return;
  const { history, by, day } = reading;
  const index = markWith(history.marks, day);
  if (index < 0 || !history.plot.isConnected || !history.plot.getClientRects().length) stopReading();
  else readMark(history, index, by);
}

// The left and right of the day being read, and the top and bottom of the area that the
// tooltip should not cover. In a calendar that area is all of its days, or one month if
// it is split into months.
function markBounds({ history, index }) {
  const mark = history.marks[index];
  const cell = history.plot.querySelector('[data-day="' + mark.index + '"]');
  if (cell) {
    const { left, right } = cell.getBoundingClientRect();
    const month = cell.closest(".month");
    const { top, bottom } = (history.plot.querySelector(".range") ? history.plot : month || cell).getBoundingClientRect();
    return { left, right, top, bottom, month };
  }
  const plot = history.plot.getBoundingClientRect();
  const left = plot.left + mark.from * history.unit;
  return { left, right: left + (mark.to - mark.from) * history.unit - 2 * history.inset, top: plot.top, bottom: plot.bottom };
}

// The tooltip always stays inside the window. It goes above the day if there is room,
// because a hand or pointer could cover it below. In a calendar it goes below the days,
// unless a finger is there, and covers neither them nor the name of the service.
function placeTip() {
  const margin = 12;
  const gap = 10;
  const at = markBounds(reading);
  const left = (at.left + at.right) / 2 - tip.offsetWidth / 2;
  const lowest = window.innerHeight - tip.offsetHeight - margin;
  const above = at.top - tip.offsetHeight - gap;
  const below = at.bottom + gap;
  const top = above < margin || (at.month && reading.by !== "touch" && below <= lowest) ? Math.min(below, lowest) : above;
  tip.style.left = Math.max(margin, Math.min(left, page.clientWidth - tip.offsetWidth - margin)) + "px";
  tip.style.top = Math.max(margin, top) + "px";
  placedAt = window.scrollY;
}

function historyAt(target) {
  const plot = target instanceof Element ? target.closest(".hist-plot") : null;
  return plot ? histories.get(plot) : null;
}

function readAt(history, event, by) {
  // Looks up what is under the finger now, because touch events keep reporting the
  // element that was touched first.
  const under = by === "touch" ? document.elementFromPoint(event.clientX, event.clientY) : event.target;
  const cell = under && under.closest("[data-day]");
  let index = -1;
  if (cell && history.plot.contains(cell)) {
    index = history.marks.findIndex((mark) => mark.index === Number(cell.dataset.day));
  } else if (history.unit > 0) {
    const x = event.clientX - history.plot.getBoundingClientRect().left + history.inset;
    const day = Math.max(0, Math.min(dayCount() - 1, Math.floor(x / history.unit)));
    index = history.marks.findIndex((mark) => day >= mark.from && day < mark.to);
  }
  if (index < 0 || (reading && reading.history === history && reading.index === index)) return;
  readMark(history, index, by);
}

// The tooltip lets pointer events through to the histories under it. It stays open while
// the pointer is over it or on the way to it.
function isNearTip(event) {
  const area = tip.getBoundingClientRect();
  const at = markBounds(reading);
  return event.clientX >= area.left && event.clientX <= area.right &&
    event.clientY >= Math.min(area.top, at.top) && event.clientY <= Math.max(area.bottom, at.bottom);
}

document.addEventListener("pointermove", function(event) {
  if (event.pointerType === "touch" && !touching) return;
  if (touching && Math.abs(event.clientX - touchedAt) > 8) dragging = true;
  if (touching && !dragging) return;
  const history = historyAt(event.target);
  if (history) readAt(history, event, touching ? "touch" : "mouse");
  else if (reading && reading.by === "mouse" && !isNearTip(event)) stopReading();
}, { passive: true });
page.addEventListener("pointerleave", function() {
  if (reading && reading.by === "mouse") stopReading();
});
// Touch cannot hover: a tap or a sideways drag shows a day, and it stays until
// something else is tapped or the page scrolls. A touch can also be the start of a
// scroll, so a tap only counts once the finger is lifted.
document.addEventListener("pointerdown", function(event) {
  lastPointer = event.pointerType;
  if (event.pointerType === "mouse") return;
  touching = Boolean(historyAt(event.target));
  dragging = false;
  touchedAt = event.clientX;
  if (!touching && reading && reading.by === "touch") stopReading();
}, { passive: true });
document.addEventListener("pointerup", function(event) {
  if (touching && !dragging) readAt(historyAt(event.target), event, "touch");
  touching = false;
}, { passive: true });
document.addEventListener("pointercancel", () => { touching = false; }, { passive: true });
// Scrolling closes the tooltip, unless the page is still where it was when the tooltip
// was placed. The event can arrive late, or come from the browser adjusting the scroll
// position after a refresh changed the height of something above.
document.addEventListener("scroll", function() {
  if (!reading) return;
  if (reading.by === "keys" || window.scrollY === placedAt) placeTip();
  else stopReading();
}, { capture: true, passive: true });
document.addEventListener("keydown", function(event) {
  if (event.key === "Escape") stopReading();
});

/* ---------- The list ---------- */

function sortByStatus(items) {
  const seen = (service) => isZeroTime(service.last_seen_at) ? 0 : Date.parse(service.last_seen_at) || 0;
  return items.slice().sort((a, b) => isDown(b) - isDown(a) || (isDown(a) ? seen(b) - seen(a) : 0));
}

const SORTS = {
  status: sortByStatus,
  name: (items) => items.slice().sort((a, b) => a.name.localeCompare(b.name, "en", { numeric: true })),
  uptime: (items) => items.slice().sort((a, b) => sortRate(a) - sortRate(b)),
  downtime: (items) => items.slice().sort((a, b) => totalDowntime(b) - totalDowntime(a))
};

function sortRate(service) {
  return service.summary && service.summary.has_data ? service.summary.availability_rate : 2;
}

const FILTERS = {
  all: () => true,
  down: isDown,
  troubled: (service) => totalDowntime(service) > 0
};

function visibleServices(filter = view.filter) {
  const query = view.query.trim().toLowerCase();
  return SORTS[view.sort](services()).filter((service) => FILTERS[filter](service) &&
    (!query || [service.name, service.description, service.id].some((text) => (text || "").toLowerCase().includes(query))));
}

function stateLabel(service) {
  if (isOld()) return isDown(service) ? "Was down" : "Was up";
  if (!isDown(service)) return "Up";
  const brief = page.dataset.layout === "calendar" || isZeroTime(service.last_seen_at);
  return brief ? "Down" : "Down for " + duration(secondsSinceSeen(service));
}

function seenLabel(service) {
  if (isZeroTime(service.last_seen_at)) return "Never";
  const seconds = secondsSinceSeen(service);
  const date = new Date(service.last_seen_at);
  // For a service that is down, only the calendar says here how long ago it was last
  // seen. The other layouts already do that beside its name.
  if (!isOld() && (page.dataset.layout === "calendar" || !isDown(service)) && seconds < DAY_SECONDS) {
    return seconds < 90 ? "Just now" : duration(seconds) + " ago";
  }
  return isToday(date) ? clock(date) : dateLabel(date);
}

function createRow(id) {
  const number = ++rowCount;
  const row = { id, showAll: false, trend: null };
  row.toggle = el("button", "svc-toggle");
  row.toggle.type = "button";
  row.toggle.setAttribute("aria-expanded", "false");
  row.toggle.setAttribute("aria-controls", "detail-" + number);
  row.toggle.setAttribute("aria-describedby", "state-" + number);
  row.toggle.addEventListener("click", () => toggleService(id));
  row.about = el("p", "svc-about");
  row.state = el("span", "state");
  row.state.id = "state-" + number;
  row.seen = el("span", "seen");
  row.week = el("div", "week");
  row.week.setAttribute("aria-hidden", "true");
  row.history = createHistory(row);
  row.from = el("span", "from");
  row.to = el("span", "to");
  row.from.setAttribute("aria-hidden", "true");
  row.to.setAttribute("aria-hidden", "true");
  row.values = ["uptime", "downtime", "seen"].map((name) => el("dd", "fact-" + name));
  const list = el("dl", "", ...["Uptime", "Downtime", "Last seen"].map((label, index) =>
    el("div", row.values[index].className, el("dt", "", label), row.values[index])));
  const chevron = icon("chevron");
  chevron.classList.add("chevron");
  row.main = el("div", "svc-main",
    el("div", "id", el("h3", "svc-name", row.toggle), row.about),
    el("div", "now", row.state, row.seen),
    row.week, row.history.root,
    el("div", "facts", row.from, list, row.to), chevron);
  row.detail = el("div", "detail");
  row.detail.id = "detail-" + number;
  row.detail.hidden = true;
  row.root = el("li", "svc", row.main, row.detail);
  return row;
}

function updateRow(row, service) {
  row.service = service;
  const summary = service.summary || {};
  const down = isDown(service);
  const seen = seenLabel(service);
  row.root.dataset.state = down ? "down" : "up";
  setText(row.toggle, service.name);
  setText(row.about, service.description || "");
  row.about.hidden = !service.description;
  redraw(row.state, stateLabel(service), () => [icon(down ? "major" : "up"), stateLabel(service)]);
  setText(row.seen, seen === "Never" ? "Never seen" : down || isOld() ? "Last seen " + seen : "Seen " + seen.replace("Just", "just"));
  [
    summary.has_data ? percent(summary.availability_rate) : STATES.none,
    summary.has_data ? downtime(totalDowntime(service)) : STATES.none,
    seen
  ].forEach(function(value, index) {
    setText(row.values[index], value);
    row.values[index].classList.toggle("is-quiet", value === "None" || value === STATES.none);
  });
  setText(row.from, dayCount() > 1 ? dayLabel(allDays()[0].day) : "");
  setText(row.to, dayCount() ? endLabel() : "");
  row.history.input.setAttribute("aria-label", service.name + ", daily history");

  const open = openServices.has(row.id);
  row.root.classList.toggle("is-open", open);
  row.toggle.setAttribute("aria-expanded", String(open));
  row.detail.hidden = !open;
}

function drawRow(row, layout, width) {
  const daily = row.service.daily || [];
  const signature = JSON.stringify([layout, layout === "calendar" ? 0 : [width, window.devicePixelRatio], isOld(), daily.map(markKey)]);
  if (drawn.get(row.history.plot) === signature) describeValue(row.history);
  else {
    drawn.set(row.history.plot, signature);
    if (layout === "calendar") drawCalendar(row.history, daily);
    else drawStrip(row.history, daily, layout, width);
    row.week.replaceChildren(...(layout === "table" ? [weekMarks(row, daily)] : []));
  }
  if (openServices.has(row.id)) renderDetail(row);
}

function weekMarks(row, daily) {
  if (!row.recent) {
    row.recent = { row, marks: [], unit: 0, inset: 0, plot: el("div", "week-days hist-plot") };
    histories.set(row.recent.plot, row.recent);
  }
  const start = Math.max(0, daily.length - 7);
  row.recent.marks = oneMarkPerDay(daily);
  row.recent.plot.replaceChildren(...daily.slice(start).map(function(day, index) {
    const cell = el("span", index + start === daily.length - 1 ? "day-now" : "", icon(stateOf(day)));
    cell.dataset.day = String(index + start);
    return cell;
  }));
  return row.recent.plot;
}

function renderRows() {
  const list = $("services");
  const layout = page.dataset.layout;
  const shown = visibleServices();
  const known = new Set(services().map((service) => service.id));
  rows.forEach(function(row, id) {
    if (known.has(id)) return;
    row.root.remove();
    rows.delete(id);
    openServices.delete(id);
  });
  list.dataset.window = dayCount() > YEAR_WINDOW ? "year" : dayCount() > LONG_WINDOW ? "long" : "short";
  list.hidden = !shown.length;

  keepFocus(function() {
    const wanted = shown.map(function(service) {
      if (!rows.has(service.id)) rows.set(service.id, createRow(service.id));
      const row = rows.get(service.id);
      updateRow(row, service);
      return row.root;
    });
    rows.forEach((row) => { if (!wanted.includes(row.root)) row.root.remove(); });
    if (wanted.every((node, index) => list.children[index] === node)) return;
    // Moving a row scrolls its list of days back to the top. The position is restored
    // below.
    const scrolled = [...rows.values()].filter((row) => row.days).map((row) => [row.days, row.days.scrollTop]);
    wanted.forEach(function(node, index) {
      const here = list.children[index];
      if (here === node) return;
      // If the row at this position belongs further down, move only that one and leave
      // the rows after it in place.
      if (here && here.nextElementSibling === node) list.append(here);
      else list.insertBefore(node, here || null);
    });
    scrolled.forEach(([days, top]) => { if (days.scrollTop !== top) days.scrollTop = top; });
  });
  // Every row has the same width, so it is measured once.
  const width = shown.length ? widthOf(rows.get(shown[0].id).history.plot) : 0;
  shown.forEach((service) => drawRow(rows.get(service.id), layout, width));
  renderEmpty(shown.length);
}

// Shown when a search or filter has no match. If there are no services at all, the
// headline says so.
function renderEmpty(count) {
  const empty = $("empty");
  empty.hidden = count > 0 || !services().length;
  if (empty.hidden) return;
  const query = view.query.trim();
  const down = view.filter === "down";
  // The search can still match services that the filter leaves out.
  const elsewhere = query !== "" && visibleServices("all").length > 0;
  const none = "No service" + (!elsewhere ? "" : !down ? " with downtime" : isOld() ? " that was down" : " that is down");
  const text = query ? [none + " matches \u201c", el("bdi", "", query), "\u201d."]
    : [!down ? "No downtime recorded " + windowLabel() + "." : isOld() ? "Nothing was down " + moment(lastStatus.generated_at) + "." : "Nothing is down."];
  const label = elsewhere ? "Search all services" : "Show all services";
  redraw(empty, partsKey([...text, label]), function() {
    const reset = el("button", "button", label);
    reset.type = "button";
    reset.addEventListener("click", function() {
      changeView(elsewhere ? { filter: "all" } : { filter: "all", query: "" });
      (query ? $("search") : $("filters").firstElementChild).focus();
    });
    return [el("p", "", ...text), reset];
  });
}

/* ---------- Filters, search, key, column titles ---------- */

function changeView(change) {
  Object.assign(view, change);
  stopReading();
  render();
  announce(change.sort ? "Sort order: " + $("sort").selectedOptions[0].textContent.toLowerCase()
    : visibleServices().length + " of " + plural(services().length, "service") + " shown");
}

function renderTools() {
  const all = services();
  setText($("summary-services"), String(all.length));
  setText($("summary-down"), String(all.filter(FILTERS.down).length));
  setText($("summary-troubled"), String(all.filter(FILTERS.troubled).length));
  $("filters").hidden = all.length < 2;
  $("filters").querySelectorAll("button").forEach((button) => button.setAttribute("aria-pressed", String(button.dataset.filter === view.filter)));
  const searchable = all.length >= SEARCH_FROM;
  if (!searchable) Object.assign(view, { query: "", sort: "status" });
  if ($("search").value !== view.query) $("search").value = view.query;
  $("sort").value = view.sort;
  $("find").hidden = !searchable;
  $("tools").hidden = !all.length;

  const subject = {
    all: all.length === 1 ? "Service" : "All services",
    down: isOld() ? "Services that were down at " + clock(new Date(lastStatus.generated_at)) : "Services that are down",
    troubled: "Services with downtime"
  }[view.filter];
  setText($("board-title"), subject + (dayCount() > 1 ? ", " + windowTitle() : ""));
  renderColumns();
}

// The key shows the same marks as the page. The key of the table has both bars and icons.
// The styles show the icons if the column for the last week fits, and otherwise the bars.
function keyMarks(state) {
  const layout = page.dataset.layout;
  if (layout === "calendar") return [el("span", "swatch day day-" + state)];
  const drop = { up: 0, some: 4, major: 8, none: 0 }[state];
  const top = drop ? 2 : 5.5;
  const line = state === "none" ? { gap: "M1 8H14" }
    : { [state]: box(0, top, 14, 5, 2, 2) + (drop ? box(4, top + 2, 6, 3 + drop, 0, 2) : "") };
  const bar = state !== "none" ? { [state]: outlined(2, 2, 10, 10 + drop / 2, layout === "lines" || thinBars ? 0 : SHAPES[layout].line, 2) }
    : thinBars ? { dash: [1, 5.5, 10].map((x) => box(x, 6.5, 3, 3, 1, 1)).join("") }
    : { none: outlined(2, 2, 10, 10, 1, 2) };
  const swatch = svgEl("svg", { class: "swatch" + (thinBars ? " thin" : ""), viewBox: "0 0 14 16", "aria-hidden": "true", focusable: "false" }, ...pathNodes(layout === "lines" ? line : bar));
  return layout === "table" ? [icon(state), swatch] : [swatch];
}

function renderKey() {
  const gaps = services().some((service) => (service.daily || []).some((day) => !day.has_data));
  const states = ["up", "some", "major"].concat(gaps ? "none" : []);
  $("key").classList.toggle("days-small", dayCount() > YEAR_WINDOW);
  redraw($("key"), [page.dataset.layout, states.length, thinBars].join(), () => states.map((state) => el("li", "", ...keyMarks(state), STATES[state])));
}

function renderColumns() {
  const days = allDays();
  const layout = page.dataset.layout;
  const now = isOld() ? "At " + clock(new Date(lastStatus.generated_at)) : "Now";
  const ends = days.length ? [days.length > 1 ? dayLabel(days[0].day) : "", endLabel()] : [];
  const week = layout === "table" ? days.slice(-7).map((day) => WEEKDAYS[dayParts(day.day).weekday][0]) : [];
  $("columns").hidden = !visibleServices().length;
  redraw($("columns"), JSON.stringify([layout, now, ends, week]), () => [
    el("span", "id", "Service"),
    el("span", "now", now),
    el("span", "week week-days", ...week.map((letter) => el("span", "", letter))),
    el("span", "columns-hist", ...ends.map((label) => el("span", "", label))),
    el("span", "columns-facts", ...["Uptime", "Downtime", "Last seen"].map((label) => el("span", "", label)))
  ]);
}

/* ---------- All services together, in the lines layout ---------- */

function renderOverview() {
  const figure = $("overview");
  const wanted = page.dataset.layout === "lines" && services().length > 1 && dayCount() > 1;
  figure.hidden = !wanted;
  if (!wanted) return;
  if (!overview) {
    overview = createHistory(null);
    overview.input.setAttribute("aria-label", "All services, worst downtime each day");
    overview.title = el("strong");
    overview.axis = el("div");
    figure.append(el("figcaption", "", overview.title, el("span", "", "A longer drop means a worse day")), overview.root, overview.axis);
  }
  setText(overview.title, "All services, " + windowTitle());
  // Each day has the worst state and the longest downtime of any service.
  const worst = allDays().map(function(info, index) {
    const days = services().map((service) => service.daily[index]);
    const longest = downOn(index)[0];
    return { ...days.reduce((low, day) => isWorse(day, low) ? day : low), estimated_downtime_seconds: Math.max(...days.map(downSeconds)), name: longest ? longest.name : "" };
  });
  const width = widthOf(overview.plot);
  const signature = JSON.stringify([width, isOld(), worst.map((day) => [...markKey(day), day.name])]);
  if (drawn.get(overview.plot) === signature) {
    describeValue(overview);
    return;
  }
  drawn.set(overview.plot, signature);
  drawStrip(overview, worst, "overview", width, (svg, unit, height) => labelWorst(svg, worst, unit, width, height));
  overview.axis.replaceChildren(axis(worst, width));
}

// Names the longest outage beside its drop, unless another drop is in the way.
function labelWorst(svg, days, unit, width, height) {
  let top = 0;
  days.forEach((day, index) => { if (downSeconds(day) > downSeconds(days[top])) top = index; });
  const seconds = downSeconds(days[top]);
  if (!seconds) return;
  const text = svgEl("text", { class: "worst", y: height - 9 });
  // The two control characters keep a right-to-left name apart from the number.
  text.textContent = "\u2068" + days[top].name + "\u2069 " + duration(seconds);
  svg.append(text);
  const length = text.getComputedTextLength() + 8;
  const bottom = (day) => SHAPES.overview.base + reach(day, SHAPES.overview);
  const clear = (from, to) => from >= 0 && to <= width && days.every((day, index) =>
    index === top || (index + 1) * unit < from || index * unit > to || bottom(day) < height - 24);
  const right = (top + 1) * unit + 7;
  const left = top * unit - 7;
  if (bottom(days[top]) < height - 20) text.remove();
  else if (clear(right, right + length)) text.setAttribute("x", right);
  else if (clear(left - length, left)) text.setAttribute("x", left - length + 8);
  else text.remove();
}

/* ---------- One service in detail ---------- */

function buildDetail(row) {
  const figures = el("dl", "figures");
  row.figures = ["Uptime", "Checks passed", "Estimated downtime", "Days with downtime", "Days in a row without downtime", "Last seen", "Checked every"].map(function(label) {
    const value = el("dd");
    figures.append(el("div", "", el("dt", "", label), value));
    return value;
  });
  const link = el("a", "detail-link", "Link to this service");
  link.href = serviceHref(row.id);

  row.trend = { row, marks: [], unit: 0, inset: 0, plot: el("div", "hist-plot") };
  row.trend.plot.setAttribute("role", "img");
  histories.set(row.trend.plot, row.trend);
  row.trendScale = el("div", "trend-scale");
  row.trendScale.setAttribute("aria-hidden", "true");
  row.trendAxis = el("div");
  row.trend.root = el("div", "trend", el("div", "hist", el("div", "hist-band"), row.trend.plot, row.trendScale), row.trendAxis);
  row.trendBlock = el("section", "", el("h4", "", "Uptime by day"), row.trend.root);

  row.daysTitle = el("h4");
  row.daysButton = el("button", "text-button");
  row.daysButton.type = "button";
  row.daysButton.addEventListener("click", function() {
    row.showAll = !row.showAll;
    renderDays(row);
  });
  row.days = el("div", "days-scroll");
  row.detailTitle = el("h4", "detail-title");
  row.detail.append(el("div", "detail-body", row.detailTitle,
    el("section", "", figures, link),
    el("div", "detail-main", row.trendBlock,
      el("section", "", el("div", "days-head", row.daysTitle, row.daysButton), row.days),
      el("p", "detail-note", "Days start at midnight in the server\u2019s time zone. Times are shown in yours."))));
}

function renderDetail(row) {
  if (!row.trend) buildDetail(row);
  const service = row.service;
  setText(row.detailTitle, service.name);
  const summary = service.summary || {};
  const valid = (service.daily || []).filter(validTrendDay);
  const total = (key) => valid.reduce((sum, day) => sum + day[key], 0);
  const figures = summary.has_data ? [
    percent(summary.availability_rate),
    checks({ up_slots: total("up_slots"), expected_slots: total("expected_slots") }),
    downtime(totalDowntime(service)),
    String(summary.affected_days),
    summary.stable_streak_days + (summary.stable_streak_capped ? "+" : "")
  ] : Array(5).fill(STATES.none);
  figures.concat(formatTime(service.last_seen_at), interval(service.sample_interval_seconds))
    .forEach((value, index) => setText(row.figures[index], value));

  row.trendBlock.hidden = valid.length < 2;
  if (!row.trendBlock.hidden) renderTrend(row);
  renderDays(row);
}

function renderDays(row) {
  const daily = row.service.daily || [];
  const short = daily.length <= 7;
  const all = short || row.showAll;
  const last = daily.length - 1;
  const listed = daily.map((day, index) => ({ day, index })).filter((item) => all || downSeconds(item.day) > 0).reverse();
  setText(row.daysTitle, all ? "Day by day" : "Days with downtime");
  setText(row.daysButton, row.showAll ? "Show only days with downtime" : "Show all " + daily.length + " days");
  row.daysButton.hidden = short;
  const none = row.service.summary && row.service.summary.has_data ? "None " + windowLabel() + "." : noChecks();
  redraw(row.days, JSON.stringify([isOld(), listed.length ? listed : none]), function() {
    if (!listed.length) return [el("p", "is-quiet", none)];
    // On phones the rows are laid out as blocks. With these roles, assistive technology
    // still sees a table.
    const part = (tag, role, ...children) => {
      const node = el(tag, "", ...children);
      node.setAttribute("role", role);
      return node;
    };
    const head = part("tr", "row", ...["Day", "Status", "Uptime", "Downtime", "Checks passed"].map((label) => part("th", "columnheader", label)));
    const body = listed.map(function({ day, index }) {
      const state = stateOf(day);
      const values = state === "none" ? ["-", "-", "-"] : [percent(day.uptime_rate), downtime(downSeconds(day)), checks(day)];
      return part("tr", "row", part("th", "rowheader", index === last && !isOld() ? "Today" : dayTitle(day.day)),
        part("td", "cell", el("span", "state", icon(state), STATES[state])), ...values.map((value) => part("td", "cell", value)));
    });
    const table = part("table", "table", part("thead", "rowgroup", head), part("tbody", "rowgroup", ...body));
    table.className = "days";
    return [table];
  });
  // A list that scrolls has to be reachable with the keyboard.
  const scrolls = row.days.scrollHeight > row.days.clientHeight || row.days.scrollWidth > row.days.clientWidth;
  Object.entries({ tabindex: "0", role: "region", "aria-label": row.service.name + ", " + row.daysTitle.textContent.toLowerCase() })
    .forEach(([name, value]) => scrolls ? row.days.setAttribute(name, value) : row.days.removeAttribute(name));
}

function validTrendDay(day) {
  return day.has_data && day.expected_slots > 0;
}

function trendDomain(days) {
  let minimum = 1;
  days.forEach(function(day) {
    if (validTrendDay(day) && Number.isFinite(day.uptime_rate)) minimum = Math.min(minimum, day.uptime_rate);
  });
  // The lowest day stays a few percent of the plot above its bottom edge.
  const lower = TREND_FLOORS.find(function(floor) {
    return minimum - floor >= (1 - floor) * 0.04;
  });
  return lower === undefined ? 0 : lower;
}

function trendSummary(days) {
  const valid = days.filter(validTrendDay);
  const latest = valid[valid.length - 1];
  const lowest = valid.reduce((low, day) => day.uptime_rate < low.uptime_rate ? day : low);
  return "Uptime by day over " + plural(days.length, "day") + ": latest " + percent(latest.uptime_rate) + " on " + dayLabel(latest.day) +
    ", lowest " + percent(lowest.uptime_rate) + " on " + dayLabel(lowest.day);
}

function renderTrend(row) {
  const days = row.service.daily;
  const plot = row.trend.plot;
  const width = widthOf(plot);
  const signature = JSON.stringify([width, isOld(), days.map((day) => [...markKey(day), validTrendDay(day), day.uptime_rate])]);
  if (!width || drawn.get(plot) === signature) return;
  drawn.set(plot, signature);

  const lower = trendDomain(days);
  const unit = width / days.length;
  const x = (index) => Math.round((index + 0.5) * unit * 100) / 100;
  const y = (rate) => Math.round((1 - Math.max(lower, Math.min(1, Number(rate) || 0))) / (1 - lower) * TREND_HEIGHT * 100) / 100;
  const rates = [0, 1, 2, 3, 4].map((step) => 1 - step * (1 - lower) / 4);
  let connected = false;
  const line = days.map(function(day, index) {
    const start = !connected;
    connected = validTrendDay(day);
    // A round cap on an empty segment also shows a day with gaps on both sides.
    return connected ? (start ? "M" : "L") + x(index) + " " + y(day.uptime_rate) + (start ? "l0 0" : "") : "";
  }).join("");
  const dots = days.map((day, index) => ({ day, index })).filter((item) => downSeconds(item.day) > 0);
  plot.replaceChildren(svgEl("svg", { viewBox: "0 0 " + width + " " + TREND_HEIGHT, height: TREND_HEIGHT, "aria-hidden": "true", focusable: "false" },
    ...rates.map((rate) => svgEl("path", { class: "trend-grid", d: "M0 " + y(rate) + "H" + width })),
    svgEl("path", { class: "trend-line", d: line }),
    ...dots.map(({ day, index }) => svgEl("circle", { class: "trend-dot mark-" + stateOf(day), cx: x(index), cy: y(day.uptime_rate), r: unit < 6 ? 3.5 : 5 }))));
  plot.setAttribute("aria-label", trendSummary(days));
  row.trendScale.replaceChildren(...rates.map(function(rate) {
    const label = el("span", "", Number((rate * 100).toFixed(2)) + "%");
    label.style.top = y(rate) / TREND_HEIGHT * 100 + "%";
    return label;
  }));
  row.trendAxis.replaceChildren(axis(days, width));
  Object.assign(row.trend, { unit, marks: groupDays(days, width) });
  row.trend.root.style.setProperty("--unit", unit + "px");
}

/* ---------- Opening services, links to one service ---------- */

function toggleService(id) {
  const open = !openServices.has(id);
  if (open) openServices.add(id);
  else openServices.delete(id);
  stopReading();
  render();
  // The page address becomes a link to this service that can be copied and shared.
  const address = window.location.pathname + window.location.search;
  if (open) window.history.replaceState(null, "", address + serviceHref(id));
  else if (linkedService() === id) window.history.replaceState(null, "", address);
}

function linkedService() {
  const hash = window.location.hash;
  if (hash.indexOf("#service=") !== 0) return null;
  try {
    return decodeURIComponent(hash.slice("#service=".length));
  } catch (err) {
    return null;
  }
}

function showLinkedService() {
  const id = linkedService();
  if (id === null || !services().some((service) => service.id === id)) return;
  openServices.add(id);
  if (!visibleServices().some((service) => service.id === id)) Object.assign(view, { filter: "all", query: "" });
  render();
  const row = rows.get(id);
  const calm = window.matchMedia("(prefers-reduced-motion: reduce)").matches;
  row.main.scrollIntoView({ block: "center", behavior: calm ? "auto" : "smooth" });
  row.toggle.focus({ preventScroll: true });
}

document.addEventListener("click", function(event) {
  const link = event.target.closest('a[href^="#service="]');
  if (link) {
    // With these keys the browser opens a new tab or window, or downloads the link.
    if (event.ctrlKey || event.metaKey || event.shiftKey || event.altKey) return;
    event.preventDefault();
    if (link.hash !== window.location.hash) window.history.pushState(null, "", link.hash);
    showLinkedService();
    return;
  }
  // A mouse click on a history also opens the row, because the history covers part of the
  // row's button. A tap only shows the day.
  const history = historyAt(event.target);
  if (history && history.row && lastPointer === "mouse" && !history.row.detail.contains(history.plot)) toggleService(history.row.id);
});
window.addEventListener("hashchange", showLinkedService);

/* ---------- Theme and layout ---------- */

const darkQuery = window.matchMedia("(prefers-color-scheme: dark)");
const sideQuery = window.matchMedia("(min-width: 68.75em)");
const DEFAULTS = {
  theme: () => darkQuery.matches ? "dark" : "light",
  layout: () => page.dataset.defaultLayout
};
let themeChosen = page.hasAttribute("data-theme-saved");

// Stores the choice in this browser, as long as it differs from the default.
function remember(kind, value) {
  try {
    if (value === DEFAULTS[kind]()) window.localStorage.removeItem("uptime:" + kind);
    else window.localStorage.setItem("uptime:" + kind, value);
  } catch (err) {
    // Storage is blocked. The choice still holds until the page closes.
  }
}

function applyTheme(theme) {
  page.dataset.theme = theme;
  document.querySelectorAll("[data-theme-choice]").forEach((button) => button.setAttribute("aria-pressed", String(button.dataset.themeChoice === theme)));
  tintBrowser();
}

function applyLayout(layout) {
  stopReading();
  page.dataset.layout = layout;
  document.querySelectorAll("[data-layout-choice]").forEach((button) => button.setAttribute("aria-pressed", String(button.dataset.layoutChoice === layout)));
  tintBrowser();
}

function tintBrowser() {
  const color = window.getComputedStyle(page).getPropertyValue("--bg").trim();
  document.querySelectorAll('meta[name="theme-color"]').forEach((meta) => { meta.content = color; });
}

// The table layout has a side panel if there are services to list beside it. The headline
// and filters move into it in the document too, to keep the reading and tab order the
// same as on screen. There is no room for it in print.
function arrange() {
  const side = page.dataset.layout === "table" && sideQuery.matches && !printing && services().length > 0;
  page.toggleAttribute("data-side", side);
  if ($("top").contains($("answer")) === side) return;
  keepFocus(function() {
    if (side) $("conn").before($("answer"), $("filters"));
    else {
      $("main").prepend($("answer"));
      $("board-title").after($("filters"));
    }
  });
}

document.querySelectorAll("[data-theme-choice]").forEach((button) => button.addEventListener("click", function() {
  const theme = button.dataset.themeChoice;
  themeChosen = theme !== DEFAULTS.theme();
  remember("theme", theme);
  applyTheme(theme);
}));
document.querySelectorAll("[data-layout-choice]").forEach((button) => button.addEventListener("click", function() {
  remember("layout", button.dataset.layoutChoice);
  applyLayout(button.dataset.layoutChoice);
  render();
}));
darkQuery.addEventListener("change", function() {
  if (!themeChosen) applyTheme(DEFAULTS.theme());
});
sideQuery.addEventListener("change", render);
$("filters").querySelectorAll("button").forEach((button) => button.addEventListener("click", () => changeView({ filter: button.dataset.filter })));
$("search").addEventListener("input", () => changeView({ query: $("search").value }));
$("sort").addEventListener("change", () => changeView({ sort: $("sort").value }));

/* ---------- Drawing the page and keeping it current ---------- */

function render() {
  if (!lastStatus) return;
  const focused = document.activeElement;
  const place = Array.from($("services").children).findIndex((row) => row.contains(focused));
  page.toggleAttribute("data-old", isOld());
  arrange();
  renderConnection();
  renderAnswer();
  renderNotices();
  renderTools();
  renderOverview();
  renderRows();
  renderKey();
  rescueFocus(focused, place);
  refreshReading();
  announceState();
  $("to-top").hidden = page.scrollHeight < window.innerHeight * 2;
}

// A service that comes back while the page is open is mentioned for an hour. While
// results arrive regularly, its newest heartbeat is close to the moment it came back.
// After a gap, for example while the tab was hidden, the page only knows that the
// service was down before the gap.
function noteRecoveries(before, after) {
  const now = Date.parse(after.generated_at);
  recoveries.forEach((time, id) => { if (now - time.to > 3600000) recoveries.delete(id); });
  if (before === after || currentStatus === "error") return;
  const last = Date.parse(before.generated_at);
  const wasDown = new Set((before.services || []).filter(isDown).map((service) => service.id));
  (after.services || []).forEach(function(service) {
    if (isDown(service)) recoveries.delete(service.id);
    else if (wasDown.has(service.id)) {
      const seen = Date.parse(service.last_seen_at);
      recoveries.set(service.id, { from: now - last > 60000 ? last : seen, to: seen });
    }
  });
}

function renderStatus(status) {
  if (!status) return;
  noteRecoveries(lastStatus || status, status);
  lastStatus = status;
  const storageOK = status.storage && status.storage.status === "ok";
  setStatus(storageOK ? "live" : "error", storageOK ? "" : t("storageDetail"));
}

// Every poll makes the server send the whole history. Hidden pages stop polling and
// resume as soon as they become visible again.
function scheduleRefresh(delay) {
  window.clearTimeout(refreshTimer);
  refreshTimer = document.hidden ? 0 : window.setTimeout(refresh, Math.max(0, delay));
}

async function refresh() {
  // A refresh started by the visitor replaces the pending poll.
  window.clearTimeout(refreshTimer);
  refreshTimer = 0;
  if (refreshInFlight) return;
  refreshInFlight = true;
  const started = performance.now();
  lastRefreshStarted = started;
  // A hung request must not freeze the dashboard in its last state.
  const controller = new AbortController();
  const timeoutID = window.setTimeout(() => controller.abort(), Math.min(pollMS, 30000));
  const ask = (redirect) => fetch(apiPath, {
    headers: { Accept: "application/json" },
    cache: "no-store",
    redirect,
    signal: controller.signal
  });
  let res = null;
  let refused = false;
  try {
    res = await ask("follow");
    refused = [401, 403].includes(res.status);
    if (!res.ok) throw new Error("bad status: " + res.status);
    const body = await res.text();
    refused = body.trimStart().startsWith("<"); // HTML instead of JSON is most likely a sign-in page.
    const data = JSON.parse(body);
    const isNamed = (service) => typeof service.name === "string";
    if (!data || !data.storage || !data.generated_at || !(data.services || []).every(isNamed)) throw new Error("not a status");
    showResponseTime(performance.now() - started);
    renderStatus(data);
    lastSuccessAt = Date.now();
  } catch (err) {
    // A redirect to a sign-in page on another site fails like a lost connection. A second
    // request that does not follow redirects tells the two apart.
    if (!res) refused = await ask("manual").then((answer) => answer.type === "opaqueredirect", () => false);
    // The last successful snapshot stays on screen, including any storage problem
    // it reported, so the page is stale whatever state it was in.
    if (refused) setStatus("stale", t("refusedDetail"));
    else setStatus("stale", t("failedDetail"));
  } finally {
    window.clearTimeout(timeoutID);
    controller.abort(); // Ends an answer of which the body was not read.
    refreshInFlight = false;
    scheduleRefresh(pollMS);
  }
}

async function refreshNow() {
  if (updating) return;
  const before = announcedState;
  updating = true;
  render();
  refresh();
  // The icon turns at least once. Without that, a fast refresh would not be visible.
  do await new Promise((done) => window.setTimeout(done, 700)); while (refreshInFlight);
  updating = false;
  render();
  // A change has been announced already. If there was none, say that the refresh is done.
  if (announcedState !== before) return;
  announce((isOld() ? t(currentStatus) + ". " : "") + (currentStatus === "stale" ? currentDetail
    : "Updated at " + exactClock(lastStatus.generated_at) + ". " + $("answer-title").textContent + "."));
}

// Hiding the page cancels the pending poll; showing it polls as soon as the
// interval has elapsed. A refresh in flight schedules the next one itself.
function handleVisibilityChange() {
  if (!refreshInFlight) scheduleRefresh(lastRefreshStarted + pollMS - performance.now());
}

$("refresh").addEventListener("click", refreshNow);
document.addEventListener("visibilitychange", handleVisibilityChange);
setInterval(function() {
  // Polling pauses while hidden, so only a visible page is checked. A refresh
  // that just started, such as the one when the page becomes visible again,
  // gets a second to finish; after that, old data is marked even while it runs.
  if (document.hidden || !lastSuccessAt || currentStatus === "stale") return;
  if (refreshInFlight && performance.now() - lastRefreshStarted < 1000) return;
  if (Date.now() - lastSuccessAt <= pollMS * 3) return;
  if (!refreshInFlight) refresh(); // For example after the computer was asleep.
  else if (currentStatus !== "waiting") setStatus("waiting");
}, 1000);

applyTheme(page.dataset.theme);
applyLayout(page.dataset.layout);
if (initialStatus && services().length === 1) openServices.add(services()[0].id);
// Scheduled first, so that polling starts even if something below fails.
scheduleRefresh(lastRefreshStarted + pollMS - performance.now());
renderStatus(initialStatus);
page.dataset.script = "ready";
// The first results came with the page, so this shows how long the page took.
window.addEventListener("load", function() {
  const visit = performance.getEntriesByType("navigation")[0];
  if (visit && !$("response-time").textContent) showResponseTime(visit.responseEnd - visit.requestStart);
});
window.addEventListener("beforeprint", function() {
  printing = true;
  render();
  printing = false; // Reset right away, in case the afterprint event never arrives.
});
// Firefox sends this event while the page still has the width of the paper.
window.addEventListener("afterprint", () => window.requestAnimationFrame(render));
$("loading").remove();
$("plain").remove();
showLinkedService();
let measured = 0;
new ResizeObserver(function(entries) {
  const width = Math.round(entries[0].contentRect.width);
  if (width === measured) return;
  measured = width;
  window.requestAnimationFrame(render);
}).observe($("main"));
