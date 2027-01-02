// Package prometheus provides a Fiber middleware that exposes Prometheus
// metrics while instrumenting incoming HTTP traffic.
package prometheus

import (
	"cmp"
	"context"
	"errors"
	"hash/maphash"
	"maps"
	"math"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
	"github.com/gofiber/utils/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/common/model"
	"github.com/valyala/fasthttp"

	"go.opentelemetry.io/otel/trace"
)

// middleware holds the state needed to serve metrics and instrument requests. A
// vector is nil when its family is disabled, and only per-request config is kept:
// retaining Config would pin configDefault's copies for the process life.
type middleware struct {
	requestsTotal     *prometheus.CounterVec
	requestsByClass   *prometheus.CounterVec
	requestDuration   *prometheus.HistogramVec
	requestSize       *prometheus.HistogramVec
	responseSize      *prometheus.HistogramVec
	requestInFlight   *prometheus.GaugeVec
	metricsHandler    fiber.Handler
	next              func(fiber.Ctx) bool
	metricsPath       string
	unmatchedLabel    string
	skipURIs          map[string]struct{}
	skipPrefixes      []string
	skipStatusCodes   map[int]struct{}
	skipStatusClasses map[string]struct{}
	dynamicLabels     []dynamicLabel
	errorLog          promhttp.Logger
	series            *cache[seriesKey, *series]
	inFlightGauges    *cache[inFlightKey, prometheus.Gauge]
	seed              maphash.Seed
	reportNextPanic   sync.Once
	reportLabelPanic  sync.Once
	exemplars         bool
	recordUnmatched   bool
	records           bool
	observes          bool
}

// seriesKey identifies one label set across every family. Dynamic label values
// are hashed so the key stays fixed-size; resolveSeries compares them on a hit.
type seriesKey struct {
	path    string
	method  string
	status  int
	dynamic uint64
}

// hashDynamic folds the dynamic label values into one order-sensitive hash.
func hashDynamic(seed maphash.Seed, values []string) uint64 {
	var h uint64
	for _, value := range values {
		h = h*0x100000001b3 ^ maphash.String(seed, value)
	}
	return h
}

// series holds the child metrics of one label set, resolved once instead of on
// every request; a field is nil when its family is disabled. The size histogram
// children are resolved on first observation, since a payload of unknown size is
// not observed and an eager child would appear as an empty series.
type series struct {
	total        prometheus.Counter
	byClass      prometheus.Counter
	duration     prometheus.Observer
	requestSize  atomic.Pointer[prometheus.Observer]
	responseSize atomic.Pointer[prometheus.Observer]
	labels       []string // status-code variant, for the lazy children
}

// sizeObserver returns a size histogram child, resolving it on first use. Racing
// goroutines store the same child, so either store is fine.
func sizeObserver(slot *atomic.Pointer[prometheus.Observer], vec *prometheus.HistogramVec, labels []string) prometheus.Observer {
	if resolved := slot.Load(); resolved != nil {
		return *resolved
	}
	child := vec.WithLabelValues(labels...)
	slot.Store(&child)
	return child
}

// inFlightKey identifies an in-flight gauge child. The routable methods are per
// app, and one handler may be mounted on several.
type inFlightKey struct {
	app    *fiber.App
	method string
}

// foldAfterPendingHits bounds how often pending entries are served under the
// lock before a reader folds them into the snapshot.
const foldAfterPendingHits = 64

// cache is a lock-free read path over an immutable snapshot map. Inserts go to a
// pending map behind a mutex and are folded into a new snapshot in batches that
// grow with it, so an insert costs an amortised constant.
type cache[K comparable, V any] struct {
	snapshot    atomic.Pointer[map[K]V]
	pendingHits atomic.Int32
	mu          sync.RWMutex
	pending     map[K]V
}

func newCache[K comparable, V any]() *cache[K, V] {
	c := &cache[K, V]{pending: make(map[K]V)}
	snapshot := make(map[K]V)
	c.snapshot.Store(&snapshot)
	return c
}

func (c *cache[K, V]) lookup(key K) (V, bool) {
	if value, ok := (*c.snapshot.Load())[key]; ok {
		return value, true
	}

	c.mu.RLock()
	value, ok := c.pending[key]
	c.mu.RUnlock()

	if ok && c.pendingHits.Add(1) >= foldAfterPendingHits {
		c.fold()
	}
	return value, ok
}

// insert stores value unless the key is already present, and returns the kept
// value.
func (c *cache[K, V]) insert(key K, value V) V {
	c.mu.Lock()
	defer c.mu.Unlock()

	snapshot := *c.snapshot.Load()
	if existing, ok := snapshot[key]; ok {
		return existing
	}
	if existing, ok := c.pending[key]; ok {
		return existing
	}

	c.pending[key] = value

	// An eighth of the snapshot bounds the copying per insert; a small snapshot
	// is rebuilt on every insert.
	if len(c.pending) >= max(1, len(snapshot)/8) {
		c.foldLocked()
	}
	return value
}

// fold moves the pending entries into a new snapshot.
func (c *cache[K, V]) fold() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.pending) > 0 {
		c.foldLocked()
	}
}

// foldLocked is fold with c.mu held.
func (c *cache[K, V]) foldLocked() {
	next := maps.Clone(*c.snapshot.Load())
	maps.Copy(next, c.pending)
	c.snapshot.Store(&next)
	clear(c.pending)
	c.pendingHits.Store(0)
}

// dynamicLabel binds a configured label name to the function producing its
// value. The slice held by middleware is sorted by name so that the label order
// of a metric never depends on map iteration order.
type dynamicLabel struct {
	name string
	fn   func(fiber.Ctx) string
}

// otherMethodLabel is the single method series every request the app is not
// configured to route collapses onto - see inFlightMethod.
const otherMethodLabel = "OTHER"

// reservedLabels are the names Labels and DynamicLabels may not use: the four set
// here, plus "le", which Prometheus keeps for histogram bucket bounds.
var reservedLabels = map[string]struct{}{
	"status_code":             {},
	"status_class":            {},
	"method":                  {},
	"path":                    {},
	string(model.BucketLabel): {},
}

// validStatusClasses are the classes Config.SkipStatusClasses accepts - exactly
// what statusClass can return, "unknown" included.
var validStatusClasses = map[string]bool{
	"1xx":     true,
	"2xx":     true,
	"3xx":     true,
	"4xx":     true,
	"5xx":     true,
	"unknown": true,
}

// allMetrics lists every family Config.DisabledMetrics may name, in a fixed order
// so validation reports the same problem the same way on every run.
var allMetrics = []Metric{
	MetricRequestsTotal,
	MetricRequestsStatusClassTotal,
	MetricRequestDuration,
	MetricRequestSize,
	MetricResponseSize,
	MetricRequestsInProgress,
}

// New creates a new Prometheus middleware handler. Mount it globally with app.Use
// so it observes every request; requests to Config.MetricsPath are answered with
// the exposition format. Mount recover.New() after it, never before.
func New(config ...Config) fiber.Handler {
	return newMiddleware(config...).handle
}

// newMiddleware is New without the method value, for tests.
func newMiddleware(config ...Config) *middleware {
	cfg := configDefault(config...)

	// Every panic below fires before the first Register call: a config rejected part
	// way through registration leaves a caller's Registerer holding what got in, so
	// the corrected retry would die on a duplicate instead. ServiceName wins here.
	if cfg.ServiceName != "" {
		// Checked before it becomes a label, so the panic names the field the
		// caller set rather than a "service" key they never wrote.
		if !utf8.ValidString(cfg.ServiceName) {
			panic("prometheus middleware: ServiceName is not valid UTF-8")
		}
		cfg.Labels["service"] = cfg.ServiceName
	}
	labels := cfg.Labels

	// A const label clashing with a variable one, or holding invalid UTF-8, reaches
	// client_golang as a bad Desc - whose panic names neither field and fires mid
	// registration. Sorted so a config with two bad entries always names the same one.
	for _, name := range slices.Sorted(maps.Keys(labels)) {
		value := labels[name]
		if _, reserved := reservedLabels[name]; reserved {
			panic("prometheus middleware: constant label " + strconv.Quote(name) + " collides with a reserved label")
		}
		validateLabelName("constant label", name)
		if !utf8.ValidString(value) {
			panic("prometheus middleware: constant label " + strconv.Quote(name) + " has a value that is not valid UTF-8")
		}
	}

	dynamic := resolveDynamicLabels(cfg)

	// promhttp tests its logger against nil, which a typed nil passes, and then
	// dereferences it the first time a gather fails - long after startup.
	if typedNil(cfg.MetricsErrorLog) {
		panic("prometheus middleware: MetricsErrorLog is a typed nil; leave it unset to discard errors")
	}

	// promhttp reads either as "unlimited", so an operator whose env parse
	// produced a negative believes scrapes are bounded when they are not.
	if cfg.MetricsTimeout < 0 {
		panic("prometheus middleware: MetricsTimeout is negative; leave it zero to disable the bound")
	}
	if cfg.MetricsMaxRequestsInFlight < 0 {
		panic("prometheus middleware: MetricsMaxRequestsInFlight is negative; leave it zero for no limit")
	}

	// promhttp switches on this with no default case, so a value outside the
	// three it knows silently serves a partial exposition as if healthy -
	// neither reporting the failure to the scraper nor logging it.
	switch cfg.MetricsErrorHandling {
	case promhttp.HTTPErrorOnError, promhttp.ContinueOnError, promhttp.PanicOnError:
	default:
		panic("prometheus middleware: MetricsErrorHandling " + strconv.Itoa(int(cfg.MetricsErrorHandling)) +
			" is not one of promhttp's HTTPErrorOnError, ContinueOnError or PanicOnError")
	}

	// The unmatched label is the only one client_golang does not see until a request
	// arrives: it reaches WithLabelValues, which panics on invalid UTF-8 from the
	// connection goroutine.
	if !utf8.ValidString(cfg.UnmatchedRouteLabel) {
		panic("prometheus middleware: UnmatchedRouteLabel is not valid UTF-8")
	}

	disabled := make(map[Metric]struct{}, len(cfg.DisabledMetrics))
	for _, entry := range cfg.DisabledMetrics {
		// Trimmed and blank-skipped as the skip lists are, so that splitting an
		// environment variable on "," works whether it is unset or padded.
		metric := utils.TrimSpace(entry)
		if metric == "" {
			continue
		}
		// An unrecognised name would disable nothing and say nothing, leaving
		// the family it was meant to drop registered and recording.
		if !slices.Contains(allMetrics, metric) {
			panic("prometheus middleware: unknown metric " + strconv.Quote(string(entry)) + " in DisabledMetrics")
		}
		disabled[metric] = struct{}{}
	}
	m := &middleware{
		next:              cfg.Next,
		metricsPath:       cfg.MetricsPath,
		unmatchedLabel:    normalizePath(cfg.UnmatchedRouteLabel),
		skipURIs:          make(map[string]struct{}, len(cfg.SkipURIs)),
		skipStatusCodes:   make(map[int]struct{}, len(cfg.SkipStatusCodes)),
		skipStatusClasses: make(map[string]struct{}, len(cfg.SkipStatusClasses)),
		dynamicLabels:     dynamic,
		errorLog:          cfg.MetricsErrorLog,
		series:            newCache[seriesKey, *series](),
		inFlightGauges:    newCache[inFlightKey, prometheus.Gauge](),
		seed:              maphash.MakeSeed(),
		exemplars:         !cfg.DisableExemplars,
		recordUnmatched:   cfg.TrackUnmatchedRequests,
	}

	skipAll := m.resolveFilters(cfg)

	// A "/*" entry excludes every route, so registering families would claim six
	// names nothing will write to and collide with a second middleware like it.
	enabled := func(metric Metric) bool {
		if skipAll {
			return false
		}
		_, off := disabled[metric]
		return !off
	}

	// Namespace and Subsystem reach the descriptor only through the assembled names.
	// Checked for every family whatever is disabled, since the prefixes are shared -
	// gating it would hide a bad Namespace until someone enables a family.
	for _, metric := range allMetrics {
		validateMetricName(cfg.Namespace, cfg.Subsystem, metric)
	}

	// Checked whatever is disabled, as above. A factor of 0 disables native
	// histograms and anything above 1 sets their resolution; in between client_golang
	// enables nothing, then substitutes its latency defaults for empty buckets.
	if factor := cfg.NativeHistogramBucketFactor; math.IsNaN(factor) || math.IsInf(factor, 0) ||
		(factor != 0 && factor <= 1) {
		panic("prometheus middleware: NativeHistogramBucketFactor must be 0 to disable native histograms, or greater than 1")
	}

	validateBuckets("RequestDurationBuckets", cfg.RequestDurationBuckets)
	validateBuckets("RequestSizeBuckets", cfg.RequestSizeBuckets)
	validateBuckets("ResponseSizeBuckets", cfg.ResponseSizeBuckets)

	// Both label sets carry the dynamic names last so that the value buffer
	// built per request can be shared between them.
	byStatusCode := variableLabels("status_code", dynamic)
	byStatusClass := variableLabels("status_class", dynamic)

	registry, gatherer := resolveRegistry(cfg)

	m.metricsHandler = adaptor.HTTPHandler(newScrapeHandler(cfg, gatherer))

	// Past this point the config is known good and registration can begin.
	if !cfg.DisableGoCollector {
		registerCollector(registry, collectors.NewGoCollector(), cfg.MetricsErrorLog)
	}

	if !cfg.DisableProcessCollector {
		registerCollector(registry, collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}), cfg.MetricsErrorLog)
	}

	// One shape each, so the metric, its help and its buckets stay on one line and
	// cannot be transposed between families.
	newCounter := func(metric Metric, help string, labelNames []string) *prometheus.CounterVec {
		if !enabled(metric) {
			return nil
		}
		return promauto.With(registry).NewCounterVec(prometheus.CounterOpts{
			Name:        prometheus.BuildFQName(cfg.Namespace, cfg.Subsystem, string(metric)),
			Help:        help,
			ConstLabels: labels,
		}, labelNames)
	}

	newHistogram := func(metric Metric, help string, buckets []float64) *prometheus.HistogramVec {
		if !enabled(metric) {
			return nil
		}
		return promauto.With(registry).NewHistogramVec(
			histogramOpts(cfg, metric, help, labels, buckets), byStatusCode)
	}

	m.requestsTotal = newCounter(MetricRequestsTotal,
		"Count all http requests by status code, method and path.", byStatusCode)
	m.requestsByClass = newCounter(MetricRequestsStatusClassTotal,
		"Count all http requests grouped by status class, method and path.", byStatusClass)
	m.requestDuration = newHistogram(MetricRequestDuration,
		"Duration of all HTTP requests by status code, method and path.", cfg.RequestDurationBuckets)
	m.requestSize = newHistogram(MetricRequestSize,
		"Size of all HTTP requests by status code, method and path.", cfg.RequestSizeBuckets)
	m.responseSize = newHistogram(MetricResponseSize,
		"Size of all HTTP responses by status code, method and path.", cfg.ResponseSizeBuckets)

	if enabled(MetricRequestsInProgress) {
		// Incremented before the router picks a handler, when the route pattern is still
		// unknown, so it is labelled by method only - which also bounds its cardinality
		// and is why dynamic labels are not applied to it.
		m.requestInFlight = promauto.With(registry).NewGaugeVec(
			prometheus.GaugeOpts{
				Name:        prometheus.BuildFQName(cfg.Namespace, cfg.Subsystem, string(MetricRequestsInProgress)),
				Help:        "All the requests in progress by method.",
				ConstLabels: labels,
			},
			[]string{"method"},
		)
	}

	m.observes = m.requestDuration != nil || m.requestSize != nil || m.responseSize != nil
	// A "/*" entry excludes every route, so nothing can be recorded; saying so here
	// lets instrument return as soon as the chain unwinds. enabled already reports
	// false for every family when skipAll is set, so the vectors are nil anyway.
	m.records = m.requestsTotal != nil || m.requestsByClass != nil || m.observes

	return m
}

// resolveFilters parses the three skip lists, rejecting entries that could never
// match. Blank entries are allowed: splitting an unset env var yields one. It
// reports whether an entry excludes every route, which only New needs.
func (m *middleware) resolveFilters(cfg Config) bool {
	skipAll := false

	for _, path := range cfg.SkipURIs {
		path = utils.TrimSpace(path)
		if path == "" {
			continue
		}

		// The unmatched label is a value, not a route, so it is recognised before any path
		// fixup and kept as its own flag rather than a skipURIs key - the two namespaces
		// must not collide. Deliberately not a "continue": an entry may mean both.
		normalizedEntry := normalizePath(path)
		if normalizedEntry == m.unmatchedLabel ||
			utils.TrimRight(normalizedEntry, '*') == m.unmatchedLabel {
			m.recordUnmatched = false
		}

		// Fiber's register prepends "/" to every pattern, so an entry without
		// one could never match. Add it, as MetricsPath does.
		if !strings.HasPrefix(path, "/") {
			path = "/" + path
		}

		// Normalize before finding the star so "/admin/*/" still registers the prefix.
		// validLabel matches what routeLabel does to the pattern. Cloned because these
		// become map keys for the process life and normalizePath returns a subslice.
		normalized := strings.Clone(validLabel(normalizePath(path)))

		// Kept as an exact match too, including a trailing "*": Fiber patterns may end in
		// one, so the stripped prefix alone would leave route "/static*" unskippable.
		m.skipURIs[normalized] = struct{}{}

		// Trailing stars are stripped as a group, so that the "/**" an operator
		// reaches for out of glob habit means what "/*" means rather than
		// quietly excluding almost nothing.
		prefix := utils.TrimRight(normalized, '*')
		if prefix == normalized {
			continue
		}

		// "/*" normalizes to "/" and excludes everything.
		if prefix = normalizePath(prefix); prefix == "/" {
			skipAll = true
			continue
		}

		// The prefix stands for the route named exactly that and everything below it, so
		// the per-request scan is one HasPrefix against a separator appended here.
		m.skipURIs[prefix] = struct{}{}
		// Several spellings normalize to one prefix - "/admin/*", "/admin/**"
		// and "/admin/*/" all do - and each duplicate would repeat an identical
		// HasPrefix on every instrumented request for the process lifetime.
		if withSeparator := prefix + "/"; !slices.Contains(m.skipPrefixes, withSeparator) {
			m.skipPrefixes = append(m.skipPrefixes, withSeparator)
		}
	}

	for _, code := range cfg.SkipStatusCodes {
		// RFC 9110 makes a status code three digits, so anything else - a 4040
		// for 404, or a stray 0 - is a typo that would silently filter nothing.
		if code < 100 || code > 999 {
			panic("prometheus middleware: status code " + strconv.Itoa(code) + " is not a three-digit HTTP status")
		}
		m.skipStatusCodes[code] = struct{}{}
	}

	for _, class := range cfg.SkipStatusClasses {
		normalized := strings.ToLower(utils.TrimSpace(class))
		if normalized == "" {
			continue
		}
		// Anything statusClass never returns would sit in the map unmatched, so
		// the operator would believe a class was filtered while every response
		// in it kept being recorded.
		if !validStatusClasses[normalized] {
			panic("prometheus middleware: status class " + strconv.Quote(class) + ` is not one of "1xx" through "5xx" or "unknown"`)
		}
		// Cloned for the same reason as the SkipURIs keys: ToLower and TrimSpace
		// both hand back a view of the caller's string when there is nothing to
		// change, and these are map keys for the process lifetime.
		m.skipStatusClasses[strings.Clone(normalized)] = struct{}{}
	}

	return skipAll
}

// newScrapeHandler builds the net/http handler answering a scrape, detaching
// the request when the timeout that makes detaching necessary is in play.
func newScrapeHandler(cfg Config, gatherer prometheus.Gatherer) http.Handler {
	handler := promhttp.HandlerFor(gatherer, promhttp.HandlerOpts{
		EnableOpenMetrics:                   cfg.EnableOpenMetrics,
		EnableOpenMetricsTextCreatedSamples: cfg.EnableOpenMetricsTextCreatedSamples,
		DisableCompression:                  cfg.DisableCompression,
		MaxRequestsInFlight:                 cfg.MetricsMaxRequestsInFlight,
		Timeout:                             cfg.MetricsTimeout,
		ErrorLog:                            cfg.MetricsErrorLog,
		ErrorHandling:                       cfg.MetricsErrorHandling,
	})

	if cfg.MetricsTimeout > 0 {
		handler = detachRequest(handler)
	}

	return handler
}

// typedNil reports whether an interface holds a nil pointer or other nilable
// zero value, which `== nil` does not catch.
func typedNil(value any) bool {
	if value == nil {
		return false
	}

	// reflect.ValueOf unwraps the interface, so the kind here is always the
	// dynamic type's.
	rv := reflect.ValueOf(value)
	// Only nilable kinds can hold a typed nil.
	switch rv.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan, reflect.UnsafePointer:
		return rv.IsNil()
	default:
		return false
	}
}

// detachRequest hands the wrapped handler a request whose header and URL no longer
// alias the connection buffers. Under MetricsTimeout promhttp answers 503 and returns
// while the gather goroutine still reads req.Header and req.URL from recycled memory.
func detachRequest(h http.Handler) http.Handler {
	return http.HandlerFunc(func(rsp http.ResponseWriter, req *http.Request) {
		// Both names and values alias: the adaptor clones only Cookie, and a
		// header name already in canonical form is passed through untouched.
		header := make(http.Header, len(req.Header))
		for name, values := range req.Header {
			detached := make([]string, len(values))
			for i, value := range values {
				detached[i] = strings.Clone(value)
			}
			header[strings.Clone(name)] = detached
		}
		req.Header = header
		req.URL = detachURL(req.URL)

		// Detached from the request context too: the timeout's timer outlives the request.
		h.ServeHTTP(rsp, req.WithContext(context.Background()))
	})
}

// detachURL returns a copy of u whose strings no longer point into the request
// line the adaptor parsed it from.
func detachURL(u *url.URL) *url.URL {
	if u == nil {
		return nil
	}
	detached := *u
	detached.Scheme = strings.Clone(u.Scheme)
	detached.Opaque = strings.Clone(u.Opaque)
	detached.Host = strings.Clone(u.Host)
	detached.Path = strings.Clone(u.Path)
	detached.RawPath = strings.Clone(u.RawPath)
	detached.RawQuery = strings.Clone(u.RawQuery)
	detached.Fragment = strings.Clone(u.Fragment)
	detached.RawFragment = strings.Clone(u.RawFragment)
	if u.User != nil {
		if password, ok := u.User.Password(); ok {
			detached.User = url.UserPassword(strings.Clone(u.User.Username()), strings.Clone(password))
		} else {
			detached.User = url.User(strings.Clone(u.User.Username()))
		}
	}

	return &detached
}

// variableLabels builds a metric's variable label names: the status label the
// family is keyed by, the request labels, then the dynamic names in sorted
// order.
func variableLabels(statusLabelName string, dynamic []dynamicLabel) []string {
	names := make([]string, 0, 3+len(dynamic))
	names = append(names, statusLabelName, "method", "path")
	for _, label := range dynamic {
		names = append(names, label.name)
	}
	return names
}

// histogramOpts assembles the options shared by the three histogram families,
// including the native histogram settings.
func histogramOpts(cfg Config, name Metric, help string, labels prometheus.Labels, buckets []float64) prometheus.HistogramOpts {
	return prometheus.HistogramOpts{
		Name:                            prometheus.BuildFQName(cfg.Namespace, cfg.Subsystem, string(name)),
		Help:                            help,
		ConstLabels:                     labels,
		Buckets:                         buckets,
		NativeHistogramBucketFactor:     cfg.NativeHistogramBucketFactor,
		NativeHistogramMaxBucketNumber:  cfg.NativeHistogramMaxBucketNumber,
		NativeHistogramMinResetDuration: cfg.NativeHistogramMinResetDuration,
	}
}

// resolveDynamicLabels sorts the configured dynamic labels by name and rejects the
// ones clashing with a label the middleware sets. Sorting keeps the order stable
// across restarts, which map iteration would not.
func resolveDynamicLabels(cfg Config) []dynamicLabel {
	if len(cfg.DynamicLabels) == 0 {
		return nil
	}

	names := slices.Sorted(maps.Keys(cfg.DynamicLabels))

	dynamic := make([]dynamicLabel, 0, len(names))
	for _, name := range names {
		if _, reserved := reservedLabels[name]; reserved {
			panic("prometheus middleware: dynamic label " + strconv.Quote(name) + " collides with a reserved label")
		}
		validateLabelName("dynamic label", name)
		if _, ok := cfg.Labels[name]; ok {
			panic("prometheus middleware: dynamic label " + strconv.Quote(name) + " collides with a constant label")
		}
		fn := cfg.DynamicLabels[name]
		if fn == nil {
			panic("prometheus middleware: dynamic label " + strconv.Quote(name) + " has no function")
		}
		dynamic = append(dynamic, dynamicLabel{name: name, fn: fn})
	}

	return dynamic
}

// resolveRegistry selects the registerer/gatherer pair used for collector
// registration and metrics exposure, enforcing that both interfaces point to the
// same metrics source.
func resolveRegistry(cfg Config) (prometheus.Registerer, prometheus.Gatherer) {
	registerer := cfg.Registerer
	gatherer := cfg.Gatherer

	// A typed nil - `var reg *prometheus.Registry` handed straight over - is a
	// non-nil interface, so it would sail past every check below and die on a
	// nil dereference inside client_golang instead.
	if typedNil(registerer) {
		panic("prometheus middleware: Registerer is a typed nil; leave it unset to use a private registry")
	}
	if typedNil(gatherer) {
		panic("prometheus middleware: Gatherer is a typed nil; leave it unset to use a private registry")
	}

	if registerer == nil && gatherer == nil {
		reg := prometheus.NewRegistry()
		return reg, reg
	}

	if registerer == nil {
		if reg, ok := gatherer.(prometheus.Registerer); ok {
			return reg, gatherer
		}
		panic("prometheus middleware: provided Gatherer does not implement prometheus.Registerer; supply a matching Registerer")
	}

	if gatherer == nil {
		if g, ok := registerer.(prometheus.Gatherer); ok {
			return registerer, g
		}
		panic("prometheus middleware: provided Registerer does not implement prometheus.Gatherer; supply a matching Gatherer or use prometheus.Registry")
	}

	// Both were supplied. Wrapping Registerers - WrapRegistererWith and friends - are
	// not Gatherers, so requiring one would reject the very pairing the panic above
	// recommends. Such a wrapper is unwrapped to the Registerer it hands
	// registrations to, and that is what gets compared. Only provably distinct
	// pairs are rejected.
	source := reflect.ValueOf(registerer)
	if _, ok := registerer.(prometheus.Gatherer); !ok {
		unwrapped, ok := unwrapRegisterer(source)
		if !ok {
			return registerer, gatherer
		}
		source = unwrapped
	}

	if differentSource(source, reflect.ValueOf(gatherer)) {
		panic("prometheus middleware: Registerer and Gatherer must reference the same metrics source")
	}

	return registerer, gatherer
}

// clientGolangPackage scopes wrapper unwrapping to client_golang's own types. A
// user-defined Registerer that happens to hold another one is not necessarily
// delegating to it, so reading it as a chain could reject a valid pair.
const clientGolangPackage = "github.com/prometheus/client_golang/prometheus"

// maxRegistererUnwraps bounds the walk below. Wrappers are immutable once
// constructed, so a cycle cannot occur; the bound only keeps a hostile or
// future implementation from spinning forever.
const maxRegistererUnwraps = 32

// unwrapRegisterer follows a chain of client_golang Registerer wrappers down to
// the Registerer they ultimately register with. ok is false whenever that
// destination cannot be established - the value is not one of those wrappers,
// it wraps nil, or the chain runs past maxRegistererUnwraps - and every such
// pair has to be accepted.
//
// The walk reads unexported fields, so the result stays a reflect.Value:
// calling Interface on it would panic. Everything differentSource needs - the
// dynamic type and the pointer - is readable without it.
func unwrapRegisterer(v reflect.Value) (reflect.Value, bool) {
	unwrapped := false

	for range maxRegistererUnwraps {
		field, ok := wrappedRegisterer(v)
		if !ok {
			return v, unwrapped
		}

		// Wrapping nil is client_golang's documented no-op Registerer. Nothing
		// is registered anywhere, so there is no source to compare.
		if field.IsNil() {
			return reflect.Value{}, false
		}

		v = field.Elem()
		unwrapped = true
	}

	return reflect.Value{}, false
}

// wrappedRegisterer returns the Registerer field a client_golang wrapper
// delegates to, and whether v is such a wrapper at all.
func wrappedRegisterer(v reflect.Value) (reflect.Value, bool) {
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return reflect.Value{}, false
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct || v.Type().PkgPath() != clientGolangPackage {
		return reflect.Value{}, false
	}

	registererType := reflect.TypeFor[prometheus.Registerer]()
	for i := range v.NumField() {
		if v.Type().Field(i).Type == registererType {
			return v.Field(i), true
		}
	}

	return reflect.Value{}, false
}

// differentSource reports whether two values provably reference distinct
// metrics sources. Identity goes through reflection because comparing interface
// values panics on an uncomparable dynamic type, and because an unwrapped
// Registerer comes from an unexported field; undecidable cases are accepted.
func differentSource(a, b reflect.Value) bool {
	// Both interfaces were non-nil, and unwrapping only ever returns the
	// dynamic value of a non-nil field, so neither Value can be invalid.

	// Mismatched dynamic types say nothing: a wrapper delegating to the registry it
	// was handed is a different type, same source. Pointer identity is then the only
	// safe comparison - equality on a struct holding an interface can panic.
	if a.Type() != b.Type() || a.Kind() != reflect.Pointer {
		return false
	}

	return a.Pointer() != b.Pointer()
}

// handle serves the metrics endpoint or instruments the request, depending on
// the requested path.
func (m *middleware) handle(ctx fiber.Ctx) error {
	if m.next != nil && m.skipRequested(ctx) {
		// Marked as well, so that a restart of routing does not bring the request back.
		ctx.RequestCtx().SetUserValue(handlingErrorKey{m}, handlingErrorFor{ctx.App()})
		return ctx.Next()
	}

	// No route guarding the page ran for a refused request, and the headers set for the page
	// would be sent with Fiber's answer to the refusal.
	if ctx.Path() == m.metricsPath && refusalStatus(ctx) == 0 {
		return m.serveMetrics(ctx)
	}

	return m.instrument(ctx)
}

// skipRequested asks Config.Next whether to stand aside, reading a panic there as
// "yes". It runs before the handler chain, so an escaping panic would reach the
// connection goroutine that neither fasthttp nor Fiber guards. Standing aside also
// prevents a panic from accidentally exposing the metrics endpoint.
func (m *middleware) skipRequested(ctx fiber.Ctx) (skip bool) {
	defer func() {
		if r := recover(); r != nil {
			skip = true
			m.reportNextPanic.Do(func() {
				if m.errorLog != nil {
					m.errorLog.Println("prometheus middleware: Config.Next panicked; "+
						"skipping the middleware, reported only once:", r)
				}
			})
		}
	}()

	return m.next(ctx)
}

// serveMetrics answers a scrape request, rejecting methods the Prometheus
// exposition endpoint does not support.
func (m *middleware) serveMetrics(ctx fiber.Ctx) error {
	// Live, and maybe admitted by Next for this client only: no cache may replay it.
	ctx.Set(fiber.HeaderCacheControl, "no-store")

	if method := ctx.Method(); method != fiber.MethodGet && method != fiber.MethodHead {
		ctx.Set(fiber.HeaderAllow, fiber.MethodGet+", "+fiber.MethodHead)
		return fiber.ErrMethodNotAllowed
	}

	return m.metricsHandler(ctx)
}

// handlingErrorKey is the key of the user value that marks a request while m records it and is
// the one to handle its error.
type handlingErrorKey struct{ m *middleware }

// handlingErrorFor is the value of that mark, the app m does this for: an app that a handler runs
// on ctx.RequestCtx() may share m, and matches a route of its own. It wraps the app because
// fasthttp closes a user value that has a Close method.
type handlingErrorFor struct{ app *fiber.App }

// instrument wraps the downstream handler, recording duration, request/response
// sizes, in-flight counts, and status code metrics for the matched route.
func (m *middleware) instrument(ctx fiber.Ctx) error {
	// Routing was restarted. The pass under way records the request, and the error of this
	// chain goes to whoever restarted it.
	request, mark := ctx.RequestCtx(), handlingErrorFor{ctx.App()}
	outer := request.UserValue(handlingErrorKey{m})
	if outer == mark {
		return ctx.Next()
	}
	request.SetUserValue(handlingErrorKey{m}, mark)
	refusal, excluded := refusalStatus(ctx), false
	defer func() { // the chain may panic
		// The mark stays on a request SkipURIs excludes, or a restart would bring it back, on a
		// refused one, as Fiber runs the error handler next and that may restart routing, and on
		// one that timed out, whose handler may still be using the user values.
		if !excluded && refusal == 0 && timedOutResponse(ctx) == nil {
			request.SetUserValue(handlingErrorKey{m}, outer)
		}
	}()

	method := ctx.Method()

	if m.requestInFlight != nil {
		inFlight := m.inFlightGauge(ctx.App(), method)
		inFlight.Inc()
		defer inFlight.Dec()
	}

	// The gauge never reads the status, so nothing below serves it. Taking over the
	// error handler anyway would move where the application's errors surface, and run
	// them at a different depth in the stack, for no benefit.
	if !m.records {
		return ctx.Next()
	}

	// Only the duration histogram needs the clock.
	var start time.Time
	var upstream time.Duration
	if m.requestDuration != nil {
		start = requestStart(ctx)
		// Requests fasthttp rejects before routing carry a stale stamp, so unmatched ones start here.
		if m.recordUnmatched {
			upstream = time.Since(start)
		}
	}

	// Before the chain: a handler may close the stream or drop the parsed form, and one
	// that timed out goes on using the request after the chain has returned. A refused
	// request was not read to its end.
	var received float64
	var receivedKnown bool
	if m.requestSize != nil && refusal == 0 {
		received, receivedKnown = receivedBodySize(ctx)
	}

	err := ctx.Next()

	// Read here, not at the observation below: everything between is this middleware's
	// own bookkeeping, and charging it to the request would put instrumentation
	// overhead into the metric people set latency alerts on.
	var chainTime time.Duration
	if m.requestDuration != nil {
		chainTime = time.Since(start)
	}

	routePath, matched, ok := m.pathLabel(ctx)
	if !ok || refusal >= fiber.StatusInternalServerError {
		// Nothing will be recorded, so there is no status code to buy by taking over the
		// error handler - and the two paths above that also stand aside return it too.
		// A refusal with a 5xx (the peer reset the connection, an unsupported transfer
		// coding) tells nothing about the service. A request without a route is not
		// excluded: a restart may find it one.
		excluded = matched
		return err
	}
	if !matched {
		chainTime -= upstream
	}

	// Fiber runs the application error handler only after the chain unwinds, so the
	// response is still empty here. Running it now - as Fiber's logger does - makes
	// the status and size below the ones the client sees; its cost is the client's.
	// For a refusal Fiber runs it, and the headers a run here set would go out with that answer.
	if err != nil && refusal == 0 && timedOutResponse(ctx) == nil {
		var errorHandlerStart time.Duration
		if m.requestDuration != nil {
			errorHandlerStart = time.Since(start)
		}
		err = ctx.App().ErrorHandler(ctx, err)
		if timedOut := timedOutResponse(ctx); timedOut != nil {
			// The chain it restarted has timed out, so the response is in use there. Middleware before us gets
			// that error, not another one the error handler may return.
			if fiberErr, ok := errors.AsType[*fiber.Error](err); !ok || fiberErr == nil || fiberErr.Code != timedOut.StatusCode() {
				err = nil
			}
		} else if err != nil {
			_ = ctx.SendStatus(fiber.StatusInternalServerError) //nolint:errcheck // mirrors Fiber's own fallback
		}
		if m.requestDuration != nil {
			chainTime += time.Since(start) - errorHandlerStart
		}
	}

	elapsed := chainTime.Seconds()

	// Fiber's timeout middleware answers through TimeoutErrorWithCode, which parks the
	// timeout response (503 by default) and copies it over the live response only
	// after the chain unwinds - so ctx.Response() still holds the default 200 the
	// timed-out handler left.
	resp := ctx.Response()
	var result error
	timedOut := timedOutResponse(ctx)
	if timedOut != nil {
		resp = timedOut
		// As in Fiber's logger: the timeout error keeps middleware before us off the handler's response.
		// An app run on ctx.RequestCtx() answers its own errors, and the error handler may keep that of a restart.
		result = cmp.Or[error](err, fiber.NewError(resp.StatusCode()))
	}

	status := resp.StatusCode()
	if refusal != 0 && timedOut == nil {
		status = refusal
	}
	if _, ignore := m.skipStatusCodes[status]; ignore {
		return result
	}

	class := statusClass(status)
	if _, ignore := m.skipStatusClasses[class]; ignore {
		return result
	}

	s := m.resolveSeries(ctx, routePath, method, status, class, timedOut != nil)
	if s == nil {
		return result
	}

	if s.total != nil {
		s.total.Inc()
	}

	// Histograms only, and the request-context read is not free: DefaultCtx.Context
	// installs a background context when none was set, costing an extra user value to
	// clear on release. Skip it when every histogram family is disabled.
	if m.observes {
		// The handler timeout.New gave up on may still be changing its context.
		var exemplar prometheus.Labels
		if !ctx.IsAbandoned() {
			exemplar = m.exemplarFor(ctx)
		}

		if s.duration != nil {
			observe(s.duration, elapsed, exemplar)
		}

		if receivedKnown {
			observe(sizeObserver(&s.requestSize, m.requestSize, s.labels), received, exemplar)
		}

		// Fiber drops what the chain of a refused request wrote, and answers later.
		if m.responseSize != nil && refusal == 0 {
			// A handler may set SkipBody itself, and fasthttp then drops the buffer
			// however much was written. bodyless covers what fasthttp decides
			// for itself, which it does after this runs.
			if bodyless(method, status) || resp.SkipBody {
				observe(sizeObserver(&s.responseSize, m.responseSize, s.labels), 0, exemplar)
			} else if size, known := responseBodySize(resp.Header.ContentLength(), resp); known {
				observe(sizeObserver(&s.responseSize, m.responseSize, s.labels), size, exemplar)
			}
		}
	}

	if s.byClass != nil {
		s.byClass.Inc()
	}

	return result
}

// inFlightGauge returns the in-flight gauge child for a method on an app,
// resolving it once per pair: App.Config is returned by value and is not cheap
// to read per request.
func (m *middleware) inFlightGauge(app *fiber.App, method string) prometheus.Gauge {
	key := inFlightKey{app: app, method: method}
	if gauge, ok := m.inFlightGauges.lookup(key); ok {
		return gauge
	}

	label := inFlightMethod(app.Config().RequestMethods, method)
	gauge := m.requestInFlight.WithLabelValues(label)
	if label != method {
		// Not cached: an entry per arbitrary method would reintroduce the
		// unbounded growth the OTHER series exists to prevent.
		return gauge
	}

	return m.inFlightGauges.insert(key, gauge)
}

// replayPackage is the package of the key Fiber marks a refused request with. Being internal, it
// cannot be imported, so the key is recognised by the package its type belongs to.
var replayPackage = reflect.TypeFor[fiber.App]().PkgPath() + "/internal/errorreplay"

// refusalStatus returns 0, or the status Fiber gave a request the server refused while reading it.
// Fiber runs the Use chain for such a request all the same, with the routes skipped, discards the
// error and the body the chain produced, and sends its own answer with the headers the chain left.
// Call it before the chain runs: the chain may overwrite the status. Middleware in front may have
// done so already, which cannot be told, as Fiber keeps the status nowhere else.
func refusalStatus(ctx fiber.Ctx) (status int) {
	ctx.RequestCtx().VisitUserValuesAll(func(key, _ any) {
		if key != nil && reflect.TypeOf(key).PkgPath() == replayPackage {
			status = ctx.Response().StatusCode()
		}
	})
	return status
}

// timedOutResponse returns what fasthttp sends for a request a timeout gave up on, or nil.
// The request and the response on ctx then stay with the handler, which may still be using them.
func timedOutResponse(ctx fiber.Ctx) *fasthttp.Response {
	// An atomic load: a timeout.New in front may be storing the response right now.
	response := ctx.RequestCtx().LastTimeoutErrorResponse()
	if response != nil {
		// A timeout.New in an app run on ctx.RequestCtx() abandons that app's Ctx only. Fiber would
		// release this one, and with it clear the context the handler still uses.
		ctx.Abandon()
	}

	return response
}

// resolveSeries returns the series for this request's label set, or nil when a
// label function panicked. The dynamic values of a timed-out request stay empty.
func (m *middleware) resolveSeries(ctx fiber.Ctx, routePath, method string, status int, class string, timedOut bool) *series {
	// The dynamic values may alias the request buffer; they are only detached
	// when the set is new.
	var stack [8]string
	var dynamic []string
	if n := len(m.dynamicLabels); n <= len(stack) {
		dynamic = stack[:n]
	} else {
		dynamic = make([]string, n)
	}
	// A timed-out handler may still be using the request, and even c.Get writes to it.
	if !timedOut && !m.resolveDynamicValues(ctx, dynamic) {
		return nil
	}

	key := seriesKey{path: routePath, method: method, status: status}
	if len(dynamic) > 0 {
		key.dynamic = hashDynamic(m.seed, dynamic)
	}

	if cached, ok := m.series.lookup(key); ok {
		if sameValues(cached.labels[3:], dynamic) {
			return cached
		}
		// A hash collision: recorded without the cache.
		return m.newSeries(dynamic, routePath, method, status, class)
	}

	created := m.newSeries(dynamic, routePath, method, status, class)
	if !sameValues(created.labels[3:], dynamic) {
		// A value was replaced, so its raw bytes would never match the entry
		// again; caching it would grow the cache per distinct invalid input.
		return created
	}
	return m.series.insert(key, created)
}

// sameValues reports whether a cached series' dynamic values equal values.
func sameValues(stored, values []string) bool {
	if len(stored) != len(values) {
		return false
	}
	for i, value := range values {
		if stored[i] != value {
			return false
		}
	}
	return true
}

// newSeries resolves the children for one label set, detaching the dynamic
// values first.
func (m *middleware) newSeries(dynamic []string, routePath, method string, status int, class string) *series {
	labels := make([]string, 3+len(dynamic))
	labels[0] = statusLabel(status)
	labels[1] = method
	labels[2] = routePath
	for i, value := range dynamic {
		labels[3+i] = detachedLabel(value)
	}

	s := &series{}
	m.fillSeries(s, labels, class)
	return s
}

// fillSeries resolves the eagerly observed children. labels[0] is the status
// code, swapped for the class to resolve the last counter.
func (m *middleware) fillSeries(s *series, labels []string, class string) {
	s.labels = labels

	if m.requestsTotal != nil {
		s.total = m.requestsTotal.WithLabelValues(labels...)
	}
	if m.requestDuration != nil {
		s.duration = m.requestDuration.WithLabelValues(labels...)
	}
	if m.requestsByClass != nil {
		statusCode := labels[0]
		labels[0] = class
		s.byClass = m.requestsByClass.WithLabelValues(labels...)
		labels[0] = statusCode
	}
}

// requestStart is the timestamp fasthttp took before calling the handler, which
// saves a clock read and puts routing and earlier middleware into the duration.
// A context nothing stamped carries none.
func requestStart(ctx fiber.Ctx) time.Time {
	if start := ctx.RequestCtx().Time(); !start.IsZero() {
		return start
	}
	return time.Now()
}

// inFlightMethod bounds the gauge's method label to the finite set of methods the
// app is configured to route - Config.RequestMethods, which Fiber fills with its
// built-ins when the caller leaves it unset, and which an app serving WebDAV or
// another extension has already extended. Unlike the route metrics, this gauge is
// created before routing, so retaining an arbitrary request method here would let
// remote clients create an unbounded number of zero-valued time series; anything
// the app cannot route - Fiber answers those with 501 - shares one series instead.
func inFlightMethod(configured []string, method string) string {
	if slices.Contains(configured, method) {
		return method
	}
	return otherMethodLabel
}

// exemplarFor returns the trace exemplar for this request, or nil when exemplars
// are off or the span is unsampled - one exemplar per bucket is overwritten on
// each observation, so unsampled traces would evict the links that lead somewhere.
func (m *middleware) exemplarFor(ctx fiber.Ctx) prometheus.Labels {
	if !m.exemplars {
		return nil
	}

	spanCtx := trace.SpanContextFromContext(ctx.Context())
	if traceID := spanCtx.TraceID(); traceID.IsValid() && spanCtx.IsSampled() {
		return prometheus.Labels{"traceID": traceID.String()}
	}

	return nil
}

// observe records value, attaching the exemplar when there is one and the
// observer accepts them.
func observe(observer prometheus.Observer, value float64, exemplar prometheus.Labels) {
	if exemplar != nil {
		if exemplarObserver, ok := observer.(prometheus.ExemplarObserver); ok {
			exemplarObserver.ObserveWithExemplar(value, exemplar)
			return
		}
	}

	observer.Observe(value)
}

// resolveDynamicValues fills dst with the raw dynamic label values, reporting
// whether the request can be recorded. These run after the chain unwinds, past
// any recover, so a panicking one drops the sample rather than killing the
// connection.
func (m *middleware) resolveDynamicValues(ctx fiber.Ctx, dst []string) (ok bool) {
	if len(m.dynamicLabels) == 0 {
		return true
	}

	defer func() {
		if r := recover(); r != nil {
			ok = false
			// Reported once, not per request: a bad type assertion panics on every
			// one, and logging each would serialise every connection goroutine
			// through the sink after the response is already generated.
			m.reportLabelPanic.Do(func() {
				if m.errorLog != nil {
					m.errorLog.Println("prometheus middleware: a DynamicLabels function panicked; "+
						"samples are being dropped and this is reported only once:", r)
				}
			})
		}
	}()

	for i, label := range m.dynamicLabels {
		dst[i] = label.fn(ctx)
	}

	return true
}

// replacementRune stands in for bytes Prometheus will not accept.
const replacementRune = "�"

// validLabel replaces invalid UTF-8, which Prometheus panics on; the common case is
// a scan and no allocation. Use it for values the middleware owns, such as a route
// pattern; a value read off the request needs detachedLabel instead.
func validLabel(value string) string {
	// ASCII, the common case for a route pattern, is settled by the SIMD scan.
	if utils.IsASCII(value) || utf8.ValidString(value) {
		return value
	}
	return strings.ToValidUTF8(value, replacementRune)
}

// detachedLabel is validLabel for a value that may alias fasthttp's read buffer.
// Without fiber.Config.Immutable those strings point into memory the next request
// reuses, and Prometheus keeps label values for the life of the series.
func detachedLabel(value string) string {
	if utf8.ValidString(value) {
		return strings.Clone(value)
	}
	// ToValidUTF8 allocates whenever it substitutes, so its result is already
	// detached.
	return strings.ToValidUTF8(value, replacementRune)
}

// statusStrings holds the decimal form of every status code, because strconv.Itoa
// allocates above 99 and this is the hottest path in the middleware.
var statusStrings = func() [1000]string {
	var table [1000]string
	for code := 100; code < 1000; code++ {
		table[code] = strconv.Itoa(code)
	}
	return table
}()

// statusLabel renders the status code without allocating for the codes a
// response can actually carry.
func statusLabel(status int) string {
	if status >= 100 && status < 1000 {
		return statusStrings[status]
	}
	return strconv.Itoa(status)
}

// payload is the part of *fasthttp.Request and *fasthttp.Response that bodySize
// needs.
type payload interface {
	IsBodyStream() bool
	Body() []byte
}

// receivedBodySize is requestBodySize for the request on ctx.
func receivedBodySize(ctx fiber.Ctx) (float64, bool) {
	req := ctx.Request()

	bodyLimit, parsedForm := 0, false
	if !req.IsBodyStream() && formOnly(req) {
		// Read per request rather than cached: one handler may be mounted on two
		// apps with different limits. Only a parsed form reaches it, so an
		// ordinary request never pays for App.Config()'s by-value copy.
		bodyLimit, parsedForm = ctx.App().Config().BodyLimit, true
	}

	return requestBodySize(req.Header.ContentLength(), bodyLimit, parsedForm, req)
}

// formOnly reports whether a parsed form is all that is left of the body, which must not be a
// stream. Body() would write it back into memory, files included.
func formOnly(req *fasthttp.Request) bool {
	// A limit of one byte parses nothing and leaves a form that is still in the body to the
	// handler and its own limit. ErrBodyTooLarge is for that one, and for one that fasthttp
	// parsed along with the request.
	_, err := req.MultipartFormWithLimit(1)

	return (err == nil || errors.Is(err, fasthttp.ErrBodyTooLarge)) && !bodyHeld(req)
}

// bodyHeld reports whether the request holds bytes of its body, which must not be a stream, and not only a form that
// was parsed from them. BodyWriteTo passes on the bytes it finds, and for a form some that it has just put together.
func bodyHeld(req *fasthttp.Request) (held bool) {
	defer func() { _ = recover() }()
	_ = req.BodyWriteTo(firstWrite(func(p []byte) {
		held = req.HoldsBytes(p)
		panic("seen enough") // fasthttp would quote the value of the form's first field in an error
	}))

	return held
}

// firstWrite is a writer whose first Write does not return.
type firstWrite func(p []byte)

func (f firstWrite) Write(p []byte) (int, error) {
	f(p)

	return len(p), nil
}

// requestBodySize reports the payload received and whether it could be determined.
// The buffer is measured wherever possible; a parsed multipart form falls back
// to the announced length, and a body stream is left unknown. See the README.
func requestBodySize(contentLength, bodyLimit int, parsedForm bool, p payload) (float64, bool) {
	if p.IsBodyStream() {
		return 0, false
	}

	// The announced length is all a parsed form has: Body() would re-marshal
	// every spilled part just to take its length. Without one - a chunked upload -
	// the size stays unknown rather than paying that, and so does one past the limit.
	if parsedForm {
		if contentLength <= 0 || (bodyLimit > 0 && contentLength > bodyLimit) {
			return 0, false
		}
		return float64(contentLength), true
	}

	// Buffered, so measurable - but an announced length larger than what is there
	// means it never arrived in full, and recording the zero would drag the
	// percentiles down from a few hundred bytes of traffic.
	buffered := len(p.Body())
	if contentLength > buffered {
		return 0, false
	}

	return float64(buffered), true
}

// responseBodySize reports the payload about to be sent and whether it could be
// determined. The buffer is ground truth, since fasthttp recomputes Content-Length
// from it; a body stream can only use the announced length.
func responseBodySize(contentLength int, p payload) (float64, bool) {
	if p.IsBodyStream() {
		// Zero is announced, not absent: fasthttp uses a negative length for a
		// stream whose size is unknown.
		if contentLength >= 0 {
			return float64(contentLength), true
		}
		return 0, false
	}

	return float64(len(p.Body())), true
}

// bodyless reports whether fasthttp or Fiber will drop the body the handler generated. It
// answers from the method and status because Response.SkipBody is set only after
// the handler chain returns.
func bodyless(method string, status int) bool {
	if method == fiber.MethodHead {
		return true
	}

	// The set RFC 9110 forbids a body on, which fasthttp enforces in
	// ResponseHeader.mustSkipContentLength, and Fiber for a 205 once the chain returns.
	return (status >= 100 && status < 200) ||
		status == fiber.StatusNoContent ||
		status == fiber.StatusResetContent ||
		status == fiber.StatusNotModified
}

// skipped reports whether the route pattern is excluded by Config.SkipURIs,
// either as an exact match or through a "*" prefix entry.
func (m *middleware) skipped(routePath string) bool {
	if _, ok := m.skipURIs[routePath]; ok {
		return true
	}

	// Each prefix already carries its trailing separator, so a route equal to
	// the bare prefix is caught by the exact map above rather than here.
	for _, prefix := range m.skipPrefixes {
		if strings.HasPrefix(routePath, prefix) {
			return true
		}
	}

	return false
}

// pathLabel returns the path label, whether a route matched, and whether to record the request.
// Owning both filters is what keeps the two namespaces apart: SkipURIs holds route
// patterns and never reaches the unmatched label, which is a value.
func (m *middleware) pathLabel(ctx fiber.Ctx) (label string, matched, record bool) {
	// A handler that timed out may still be routing: at worst, this is the route it moved on to.
	if ctx.Matched() {
		// A registered route always carries a handler. DefaultCtx substitutes a synthetic
		// Route holding the raw path, and a custom Ctx may return nil - taking either at
		// face value would put one series per distinct URL in the registry.
		if route := ctx.Route(); route != nil && len(route.Handlers) > 0 {
			// Registration-time data, so no copy is needed - but a pattern built from
			// external config can still hold raw bytes, and the resulting panic would
			// land on the connection goroutine and take the process with it.
			label = validLabel(normalizePath(route.Path))
			return label, true, !m.skipped(label)
		}
	}

	return m.unmatchedLabel, false, m.recordUnmatched
}

// statusClass maps a status code onto its "Nxx" class label.
func statusClass(status int) string {
	switch status / 100 {
	case 1:
		return "1xx"
	case 2:
		return "2xx"
	case 3:
		return "3xx"
	case 4:
		return "4xx"
	case 5:
		return "5xx"
	default:
		return "unknown"
	}
}

// normalizePath trims trailing slashes and converts empty paths to "/" so
// routes can be matched consistently.
func normalizePath(routePath string) string {
	normalized := utils.TrimRight(routePath, '/')
	if normalized == "" {
		return "/"
	}
	return normalized
}

// validateLabelName applies client_golang's own rule so the two cannot disagree
// under a stricter validation scheme. client_golang checks names while building a
// descriptor, by which point the collectors are already registered.
func validateLabelName(kind, name string) {
	//nolint:staticcheck // matching client_golang's own deprecated usage
	if !model.NameValidationScheme.IsValidLabelName(name) {
		panic("prometheus middleware: " + kind + " " + strconv.Quote(name) + " is not a valid label name")
	}
	// model.ReservedLabelPrefix is Prometheus's own namespace.
	if strings.HasPrefix(name, model.ReservedLabelPrefix) {
		panic("prometheus middleware: " + kind + " " + strconv.Quote(name) + " uses the reserved " +
			strconv.Quote(model.ReservedLabelPrefix) + " prefix")
	}
}

// validateMetricName rejects a fully qualified name client_golang would refuse,
// for the same reason and under the same scheme. Namespace and Subsystem reach
// the descriptor only through this, so checking the assembled name covers both.
func validateMetricName(namespace, subsystem string, metric Metric) {
	name := prometheus.BuildFQName(namespace, subsystem, string(metric))
	//nolint:staticcheck // matching client_golang's own deprecated usage
	if !model.NameValidationScheme.IsValidMetricName(name) {
		panic("prometheus middleware: " + strconv.Quote(name) +
			" is not a valid metric name; check Namespace and Subsystem")
	}
}

// validateBuckets rejects bounds client_golang only rejects inside newHistogram,
// which HistogramVec calls lazily on the first observation - too late, from the
// connection goroutine where a recover mounted as prescribed cannot catch it.
func validateBuckets(field string, buckets []float64) {
	// A slice whose only bound is +Inf leaves the histogram with no buckets at
	// all: client_golang substitutes its defaults before dropping a trailing
	// +Inf, not after, so the substitution never runs.
	if len(buckets) == 1 && math.IsInf(buckets[0], 1) {
		panic("prometheus middleware: " + field + " is only +Inf, which leaves no buckets")
	}

	for i, upper := range buckets {
		if math.IsNaN(upper) {
			panic("prometheus middleware: " + field + " contains NaN")
		}
		// -Inf can never be exceeded downwards, so its bucket is permanently
		// zero and only costs a series on every scrape.
		if math.IsInf(upper, -1) {
			panic("prometheus middleware: " + field + " contains -Inf")
		}
		// A +Inf bound is allowed, but only last: client_golang drops it there
		// and rejects it anywhere else through the ordering check below.
		if i > 0 && buckets[i-1] >= upper {
			panic("prometheus middleware: " + field + " must be strictly increasing, got " +
				strconv.FormatFloat(buckets[i-1], 'g', -1, 64) + " before " +
				strconv.FormatFloat(upper, 'g', -1, 64))
		}
	}
}

// registerCollector attempts to register the provided collector, suppressing
// the AlreadyRegistered error so callers can opt-in without coordination.
func registerCollector(registry prometheus.Registerer, collector prometheus.Collector, errorLog promhttp.Logger) {
	if err := registry.Register(collector); err != nil {
		if _, ok := errors.AsType[prometheus.AlreadyRegisteredError](err); ok {
			return
		}

		// Reported rather than fatal: these are conveniences the caller can turn off,
		// and telling a deliberate opt-in from a misconfiguration would mean matching
		// client_golang's unversioned error text, which breaks on any rewording.
		if errorLog != nil {
			errorLog.Println("prometheus middleware: the runtime collector was not registered "+
				"(disable it with DisableGoCollector or DisableProcessCollector):", err)
		}
	}
}
