package prometheus

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/gofiber/fiber/v3"
	fibercache "github.com/gofiber/fiber/v3/middleware/cache"
	recoverer "github.com/gofiber/fiber/v3/middleware/recover"
	"github.com/gofiber/fiber/v3/middleware/sse"
	"github.com/gofiber/fiber/v3/middleware/timeout"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/model"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttputil"
	"go.opentelemetry.io/otel"
	tracesdk "go.opentelemetry.io/otel/sdk/trace"
)

var noTimeoutConfig = fiber.TestConfig{Timeout: 0}

// get drives one GET through the app and discards the response.
func get(t *testing.T, app *fiber.App, path string) {
	t.Helper()

	if _, err := app.Test(httptest.NewRequest(fiber.MethodGet, path, nil), noTimeoutConfig); err != nil {
		t.Fatalf("requesting %s: %v", path, err)
	}
}

// expectNewPanic asserts that New rejects the config with a message naming want.
func expectNewPanic(t *testing.T, cfg Config, want string) {
	t.Helper()

	defer func() {
		r := recover()
		if r == nil {
			t.Fatalf("expected New to panic with a message containing %q", want)
		}
		if msg := fmt.Sprint(r); !strings.Contains(msg, want) {
			t.Fatalf("expected a panic containing %q, got %v", want, r)
		}
	}()

	_ = New(cfg)
}

// requireEmptyRegistry asserts that nothing was registered.
func requireEmptyRegistry(t *testing.T, registry *prometheus.Registry) {
	t.Helper()

	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("gathering from the registry: %v", err)
	}
	if len(families) != 0 {
		t.Fatalf("expected an untouched registry, got %d families", len(families))
	}
}

// getOpenMetrics scrapes with the OpenMetrics encoding negotiated.
func getOpenMetrics(t *testing.T, app *fiber.App) string {
	t.Helper()

	req := httptest.NewRequest(fiber.MethodGet, "/metrics", nil)
	req.Header.Set(fiber.HeaderAccept, openMetricsAccept)

	resp, err := app.Test(req, noTimeoutConfig)
	if err != nil {
		t.Fatalf("fetching OpenMetrics: %v", err)
	}
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("expected status 200, got %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading the OpenMetrics body: %v", err)
	}

	return string(body)
}

const openMetricsAccept = "application/openmetrics-text; version=1.0.0; charset=utf-8"

func getMetrics(t *testing.T, app *fiber.App, path string) string {
	t.Helper()

	if path == "" {
		path = "/metrics"
	}

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, path, nil), noTimeoutConfig)
	if err != nil {
		t.Fatalf("fetching metrics: %v", err)
	}
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("expected status 200, got %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading metrics body: %v", err)
	}

	return string(body)
}

func newAppWithMiddleware(cfg Config, metricsPath string) *fiber.App {
	if metricsPath != "" {
		cfg.MetricsPath = metricsPath
	}

	app := fiber.New()
	app.Use(New(cfg))

	return app
}

func TestMiddlewareRecordsMetrics(t *testing.T) {
	app := newAppWithMiddleware(Config{ServiceName: "test-service"}, "")
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})
	app.Post("/payload", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	get(t, app, "/hello")

	payloadReq := httptest.NewRequest(fiber.MethodPost, "/payload", strings.NewReader("hello world"))
	payloadReq.Header.Set("Content-Type", "text/plain")
	if _, err := app.Test(payloadReq, noTimeoutConfig); err != nil {
		t.Fatalf("unexpected payload request error: %v", err)
	}

	metricsResp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/metrics", nil), noTimeoutConfig)
	if err != nil {
		t.Fatalf("fetching metrics: %v", err)
	}
	if metricsResp.StatusCode != fiber.StatusOK {
		t.Fatalf("expected status 200, got %d", metricsResp.StatusCode)
	}

	body, err := io.ReadAll(metricsResp.Body)
	if err != nil {
		t.Fatalf("reading metrics body: %v", err)
	}
	metrics := string(body)
	if !strings.Contains(metrics, "http_requests_total") {
		t.Fatalf("expected metrics to contain request counter, got %q", metrics)
	}
	if !strings.Contains(metrics, "path=\"/hello\"") {
		t.Fatalf("expected metrics to contain path label, got %q", metrics)
	}
	if !strings.Contains(metrics, "service=\"test-service\"") {
		t.Fatalf("expected metrics to include service label, got %q", metrics)
	}
	if !strings.Contains(metrics, "http_request_size_bytes_sum") {
		t.Fatalf("expected metrics to contain request size histogram, got %q", metrics)
	}
	if !strings.Contains(metrics, "http_response_size_bytes_sum") {
		t.Fatalf("expected metrics to contain response size histogram, got %q", metrics)
	}
	if !strings.Contains(metrics, "http_requests_status_class_total") {
		t.Fatalf("expected metrics to contain status class counter")
	}
	if !strings.Contains(metrics, "http_requests_in_progress{method=\"GET\",service=\"test-service\"}") {
		t.Fatalf("expected in-flight gauge to include the method label, got %q", metrics)
	}
}

func TestDefaultRuntimeCollectorsEnabled(t *testing.T) {
	app := newAppWithMiddleware(Config{}, "")

	metrics := getMetrics(t, app, "/metrics")

	if !strings.Contains(metrics, "go_goroutines") {
		t.Fatalf("expected Go collector metrics, got %q", metrics)
	}

	if !strings.Contains(metrics, "process_cpu_seconds_total") {
		t.Fatalf("expected process collector metrics, got %q", metrics)
	}
}

func TestSkipURIs(t *testing.T) {
	app := newAppWithMiddleware(Config{SkipURIs: []string{"/skip"}}, "")
	app.Get("/skip", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})
	app.Get("/kept", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	for _, path := range []string{"/skip", "/kept"} {
		get(t, app, path)
	}

	// getMetrics fails on a non-200, which matters here: every assertion below is a
	// negative, so an errored scrape would satisfy them all. /kept is the positive
	// control - a middleware recording nothing at all would pass otherwise.
	metrics := getMetrics(t, app, "")

	if !strings.Contains(metrics, "path=\"/kept\"") {
		t.Fatalf("expected the unfiltered route to be recorded, got %q", metrics)
	}
	if strings.Contains(metrics, "path=\"/skip\"") {
		t.Fatalf("expected skip path to be excluded, got %q", metrics)
	}
	if strings.Contains(metrics, "http_request_size_bytes_sum{method=\"GET\",path=\"/skip\",status_code=\"200\"}") {
		t.Fatalf("expected skip path request size metric to be excluded, got %q", metrics)
	}
	if strings.Contains(metrics, "http_response_size_bytes_sum{method=\"GET\",path=\"/skip\",status_code=\"200\"}") {
		t.Fatalf("expected skip path response size metric to be excluded, got %q", metrics)
	}
	if strings.Contains(metrics, "http_requests_status_class_total{method=\"GET\",path=\"/skip\",status_class=\"2xx\"}") {
		t.Fatalf("expected skip path status class metric to be excluded")
	}
}

func TestSkipStatusCodes(t *testing.T) {
	app := newAppWithMiddleware(Config{SkipStatusCodes: []int{fiber.StatusUnauthorized}}, "")
	app.Get("/deny", func(c fiber.Ctx) error {
		return fiber.ErrUnauthorized
	})
	app.Get("/allow", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/deny", nil), noTimeoutConfig)
	if err != nil {
		t.Fatalf("unexpected request error: %v", err)
	}
	if resp.StatusCode != fiber.StatusUnauthorized {
		t.Fatalf("expected status 401, got %d", resp.StatusCode)
	}

	get(t, app, "/allow")

	// Scrape through getMetrics and assert a positive, as in TestSkipURIs.
	metrics := getMetrics(t, app, "")

	if !strings.Contains(metrics, "status_code=\"200\"") {
		t.Fatalf("expected the unfiltered status to be recorded, got %q", metrics)
	}
	if strings.Contains(metrics, "status_code=\"401\"") {
		t.Fatalf("expected status code 401 to be ignored, got %q", metrics)
	}
	if strings.Contains(metrics, "http_request_size_bytes_sum{method=\"GET\",path=\"/deny\",status_code=\"401\"}") {
		t.Fatalf("expected ignored status code request size metric to be excluded, got %q", metrics)
	}
	if strings.Contains(metrics, "http_response_size_bytes_sum{method=\"GET\",path=\"/deny\",status_code=\"401\"}") {
		t.Fatalf("expected ignored status code response size metric to be excluded, got %q", metrics)
	}
	if strings.Contains(metrics, "http_requests_status_class_total{method=\"GET\",path=\"/deny\",status_class=\"4xx\"}") {
		t.Fatalf("expected ignored status code status class metric to be excluded")
	}
}

// gaugeValue returns the sample value of the given fully-qualified series,
// failing the test when the series is missing.
func gaugeValue(t *testing.T, metrics, series string) float64 {
	t.Helper()

	for _, line := range strings.Split(metrics, "\n") {
		name, value, found := strings.Cut(line, " ")
		if !found || name != series {
			continue
		}
		parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil {
			t.Fatalf("parsing value of %s: %v", series, err)
		}
		return parsed
	}

	t.Fatalf("expected series %s to be present, got %q", series, metrics)
	return 0
}

// TestInFlightGaugeIsBalanced covers requests that are dropped from
// instrumentation for every reason the middleware supports. Each of them still
// has to leave the in-flight gauge where it found it.
func TestInFlightGaugeIsBalanced(t *testing.T) {
	app := newAppWithMiddleware(Config{
		SkipStatusCodes: []int{fiber.StatusUnauthorized},
		SkipURIs:        []string{"/skip"},
	}, "")
	app.Get("/deny", func(c fiber.Ctx) error {
		return fiber.ErrUnauthorized
	})
	app.Get("/skip", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})
	app.Get("/ok", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	for _, path := range []string{"/deny", "/skip", "/ok", "/unmatched", "/deny", "/skip"} {
		get(t, app, path)
	}

	metrics := getMetrics(t, app, "")
	if value := gaugeValue(t, metrics, "http_requests_in_progress{method=\"GET\"}"); value != 0 {
		t.Fatalf("expected in-flight gauge to settle back to 0, got %v", value)
	}
}

func TestInFlightMethodCardinalityIsBounded(t *testing.T) {
	for i := range 1000 {
		method := "ATTACK" + strconv.Itoa(i)
		if got := inFlightMethod(fiber.DefaultMethods, method); got != "OTHER" {
			t.Fatalf("expected arbitrary method %q to use OTHER, got %q", method, got)
		}
	}

	for _, method := range fiber.DefaultMethods {
		if got := inFlightMethod(fiber.DefaultMethods, method); got != method {
			t.Fatalf("expected built-in method %q to be preserved, got %q", method, got)
		}
	}
}

// TestInFlightMethodKeepsConfiguredMethods covers an app that extends Fiber's
// method set: a method it routes has to keep its own series, so the gauge stays
// joinable with the metric families that label the raw method.
func TestInFlightMethodKeepsConfiguredMethods(t *testing.T) {
	methods := append(slices.Clone(fiber.DefaultMethods), "PROPFIND")

	if got := inFlightMethod(methods, "PROPFIND"); got != "PROPFIND" {
		t.Fatalf("expected configured method PROPFIND to be preserved, got %q", got)
	}
	if got := inFlightMethod(methods, "PROPPATCH"); got != "OTHER" {
		t.Fatalf("expected unconfigured method PROPPATCH to use OTHER, got %q", got)
	}

	app := fiber.New(fiber.Config{RequestMethods: methods})
	app.Use(New(Config{}))
	app.Add([]string{"PROPFIND"}, "/dav", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	if _, err := app.Test(httptest.NewRequest("PROPFIND", "/dav", nil), noTimeoutConfig); err != nil {
		t.Fatalf("requesting /dav: %v", err)
	}

	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, "http_requests_in_progress{method=\"PROPFIND\"}") {
		t.Fatalf("expected an in-flight series for PROPFIND, got %q", metrics)
	}
}

func TestCustomHistogramBuckets(t *testing.T) {
	cfg := Config{
		RequestDurationBuckets: []float64{0.1, 0.2},
		RequestSizeBuckets:     []float64{111, 222},
		ResponseSizeBuckets:    []float64{333, 444},
	}
	app := newAppWithMiddleware(cfg, "")
	app.Post("/bucket", func(c fiber.Ctx) error {
		return c.SendString("ok")
	})

	req := httptest.NewRequest(fiber.MethodPost, "/bucket", strings.NewReader(strings.Repeat("a", 150)))
	req.Header.Set("Content-Type", "text/plain")
	if _, err := app.Test(req, noTimeoutConfig); err != nil {
		t.Fatalf("unexpected request error: %v", err)
	}

	metrics := getMetrics(t, app, "")

	if strings.Contains(metrics, "le=\"0.005\"") {
		t.Fatalf("expected default duration buckets to be replaced, got %q", metrics)
	}
	if !strings.Contains(metrics, "http_request_duration_seconds_bucket{method=\"POST\",path=\"/bucket\",status_code=\"200\",le=\"0.2\"}") {
		t.Fatalf("expected custom duration buckets in metrics, got %q", metrics)
	}

	if strings.Contains(metrics, "le=\"5242880\"") {
		t.Fatalf("expected default size buckets to be replaced, got %q", metrics)
	}
	if !strings.Contains(metrics, "http_request_size_bytes_bucket{method=\"POST\",path=\"/bucket\",status_code=\"200\",le=\"111\"}") {
		t.Fatalf("expected custom request size buckets in metrics, got %q", metrics)
	}
	if !strings.Contains(metrics, "http_response_size_bytes_bucket{method=\"POST\",path=\"/bucket\",status_code=\"200\",le=\"333\"}") {
		t.Fatalf("expected custom response size buckets in metrics, got %q", metrics)
	}
}

func TestTrackUnmatchedRequestsDisabled(t *testing.T) {
	app := newAppWithMiddleware(Config{}, "")

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/unmatched", nil), noTimeoutConfig)
	if err != nil {
		t.Fatalf("unexpected request error: %v", err)
	}
	if resp.StatusCode != fiber.StatusNotFound {
		t.Fatalf("expected status 404, got %d", resp.StatusCode)
	}

	metrics := getMetrics(t, app, "/metrics")
	if strings.Contains(metrics, "path=\"/__unmatched__\"") {
		t.Fatalf("expected unmatched routes to be excluded when tracking disabled, got %q", metrics)
	}
}

func TestTrackUnmatchedRequestsEnabled(t *testing.T) {
	app := newAppWithMiddleware(Config{TrackUnmatchedRequests: true}, "")

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/unmatched", nil), noTimeoutConfig)
	if err != nil {
		t.Fatalf("unexpected request error: %v", err)
	}
	if resp.StatusCode != fiber.StatusNotFound {
		t.Fatalf("expected status 404, got %d", resp.StatusCode)
	}

	metrics := getMetrics(t, app, "/metrics")
	if !strings.Contains(metrics, "http_requests_total{method=\"GET\",path=\"/__unmatched__\",status_code=\"404\"") {
		t.Fatalf("expected unmatched route request counter to include fallback label, got %q", metrics)
	}
	if !strings.Contains(metrics, "http_requests_status_class_total{method=\"GET\",path=\"/__unmatched__\",status_class=\"4xx\"}") {
		t.Fatalf("expected unmatched route status class counter to include fallback label, got %q", metrics)
	}
	if !strings.Contains(metrics, "http_request_duration_seconds_sum{method=\"GET\",path=\"/__unmatched__\",status_code=\"404\"") {
		t.Fatalf("expected unmatched route duration histogram to include fallback label, got %q", metrics)
	}
}

func TestRoutesRefreshAfterInitialRequest(t *testing.T) {
	app := newAppWithMiddleware(Config{}, "")

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/late", nil), noTimeoutConfig)
	if err != nil {
		t.Fatalf("unexpected request error: %v", err)
	}
	if resp.StatusCode != fiber.StatusNotFound {
		t.Fatalf("expected status 404 for late route before registration, got %d", resp.StatusCode)
	}

	metrics := getMetrics(t, app, "")
	if strings.Contains(metrics, "path=\"/late\"") {
		t.Fatalf("expected metrics to exclude late route before registration, got %q", metrics)
	}

	app.Get("/late", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	get(t, app, "/late")

	metrics = getMetrics(t, app, "")
	if !strings.Contains(metrics, "http_requests_total{method=\"GET\",path=\"/late\",status_code=\"200\"}") {
		t.Fatalf("expected metrics to include late-registered route, got %q", metrics)
	}
}

func TestNextSkipsInstrumentation(t *testing.T) {
	app := newAppWithMiddleware(Config{
		Next: func(c fiber.Ctx) bool {
			return c.Path() == "/healthz"
		},
	}, "")
	app.Get("/healthz", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})
	app.Get("/kept", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	for _, path := range []string{"/healthz", "/kept"} {
		get(t, app, path)
	}

	// Scrape through getMetrics and assert a positive, as in TestSkipURIs.
	metrics := getMetrics(t, app, "")

	if !strings.Contains(metrics, "path=\"/kept\"") {
		t.Fatalf("expected the unfiltered route to be recorded, got %q", metrics)
	}
	if strings.Contains(metrics, "path=\"/healthz\"") {
		t.Fatalf("expected next-skipped path to be excluded, got %q", metrics)
	}
}

func TestCustomMetricsPath(t *testing.T) {
	app := newAppWithMiddleware(Config{}, "/internal/metrics")
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	get(t, app, "/hello")

	req := httptest.NewRequest(fiber.MethodGet, "/internal/metrics", nil)
	resp, err := app.Test(req, noTimeoutConfig)
	if err != nil {
		t.Fatalf("fetching metrics: %v", err)
	}
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("expected status 200, got %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading metrics body: %v", err)
	}
	metrics := string(body)
	if !strings.Contains(metrics, "path=\"/hello\"") {
		t.Fatalf("expected request metrics to be recorded, got %q", metrics)
	}
}

func TestMetricsEndpointAllowsHead(t *testing.T) {
	app := newAppWithMiddleware(Config{}, "")

	resp, err := app.Test(httptest.NewRequest(fiber.MethodHead, "/metrics", nil), noTimeoutConfig)
	if err != nil {
		t.Fatalf("fetching metrics with HEAD: %v", err)
	}
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("expected status 200, got %d", resp.StatusCode)
	}
}

func TestMetricsEndpointRejectsOtherMethods(t *testing.T) {
	app := newAppWithMiddleware(Config{}, "")

	resp, err := app.Test(httptest.NewRequest(fiber.MethodPost, "/metrics", nil), noTimeoutConfig)
	if err != nil {
		t.Fatalf("posting metrics: %v", err)
	}
	if resp.StatusCode != fiber.StatusMethodNotAllowed {
		t.Fatalf("expected status 405, got %d", resp.StatusCode)
	}
	// RFC 9110 requires Allow on a 405, and setting it is the only reason
	// serveMetrics does not simply return the error.
	if allow := resp.Header.Get(fiber.HeaderAllow); allow != "GET, HEAD" {
		t.Fatalf("expected Allow header %q, got %q", "GET, HEAD", allow)
	}
}

func TestCacheInFrontDoesNotReplayScrape(t *testing.T) {
	app := fiber.New()
	app.Use(fibercache.New())
	app.Use(New(Config{
		Next: func(c fiber.Ctx) bool {
			return c.Path() == "/metrics" && c.Get("X-Scrape-Token") != "monitoring"
		},
	}))

	allowed := httptest.NewRequest(fiber.MethodGet, "/metrics", nil)
	allowed.Header.Set("X-Scrape-Token", "monitoring")
	resp, err := app.Test(allowed, noTimeoutConfig)
	if err != nil {
		t.Fatalf("scraping metrics: %v", err)
	}
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("expected the monitoring system to scrape with 200, got %d", resp.StatusCode)
	}

	resp, err = app.Test(httptest.NewRequest(fiber.MethodGet, "/metrics", nil), noTimeoutConfig)
	if err != nil {
		t.Fatalf("scraping metrics without the token: %v", err)
	}
	if resp.StatusCode != fiber.StatusNotFound {
		t.Fatalf("expected Next to refuse the client with 404, got %d (X-Cache: %q)",
			resp.StatusCode, resp.Header.Get("X-Cache"))
	}
}

func TestHeadRequestsMatchGetRoutes(t *testing.T) {
	app := newAppWithMiddleware(Config{}, "")

	app.Get("/head-get", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	resp, err := app.Test(httptest.NewRequest(fiber.MethodHead, "/head-get", nil), noTimeoutConfig)
	if err != nil {
		t.Fatalf("unexpected HEAD request error: %v", err)
	}
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("expected status 200, got %d", resp.StatusCode)
	}

	metrics := getMetrics(t, app, "")

	if !strings.Contains(metrics, "http_requests_total{method=\"HEAD\",path=\"/head-get\",status_code=\"200\"}") {
		t.Fatalf("expected HEAD request counter to be emitted, got %q", metrics)
	}

	if !strings.Contains(metrics, "http_request_duration_seconds_count{method=\"HEAD\",path=\"/head-get\",status_code=\"200\"}") {
		t.Fatalf("expected HEAD request duration histogram to be emitted, got %q", metrics)
	}

	if !strings.Contains(metrics, "http_requests_in_progress{method=\"HEAD\"}") {
		t.Fatalf("expected HEAD request in-flight gauge to be emitted, got %q", metrics)
	}
}

func TestCustomRegistry(t *testing.T) {
	registry := prometheus.NewRegistry()
	app := newAppWithMiddleware(Config{Registerer: registry}, "")
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	get(t, app, "/hello")

	metricsResp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/metrics", nil), noTimeoutConfig)
	if err != nil {
		t.Fatalf("fetching metrics: %v", err)
	}

	body, err := io.ReadAll(metricsResp.Body)
	if err != nil {
		t.Fatalf("reading metrics body: %v", err)
	}
	metrics := string(body)
	if !strings.Contains(metrics, "http_requests_total") {
		t.Fatalf("expected metrics to be produced, got %q", metrics)
	}

	// Reading the endpoint alone would pass even if Registerer were ignored and
	// a private registry used instead, so assert against the supplied registry.
	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("gathering from the supplied registry: %v", err)
	}
	var found bool
	for _, family := range families {
		if family.GetName() == "http_requests_total" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("expected the supplied Registerer to hold the metrics")
	}
}

func TestRegistererWithoutGathererPanics(t *testing.T) {
	baseRegistry := prometheus.NewRegistry()
	registerer := prometheus.WrapRegistererWithPrefix("custom_", baseRegistry)

	defer func() {
		if r := recover(); r != nil {
			message := fmt.Sprint(r)
			if !strings.Contains(message, "Registerer does not implement prometheus.Gatherer") {
				t.Fatalf("expected panic about missing Gatherer, got %q", message)
			}
			return
		}
		t.Fatal("expected panic when Registerer does not implement Gatherer")
	}()

	_ = New(Config{Registerer: registerer})
}

func TestEnableOpenMetricsNegotiation(t *testing.T) {
	app := newAppWithMiddleware(Config{EnableOpenMetrics: true}, "")
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	get(t, app, "/hello")

	req := httptest.NewRequest(fiber.MethodGet, "/metrics", nil)
	req.Header.Set("Accept", openMetricsAccept)

	resp, err := app.Test(req, noTimeoutConfig)
	if err != nil {
		t.Fatalf("fetching metrics: %v", err)
	}
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("expected status 200, got %d", resp.StatusCode)
	}

	contentType := resp.Header.Get("Content-Type")
	if !strings.Contains(contentType, "application/openmetrics-text") {
		t.Fatalf("expected OpenMetrics content type, got %q", contentType)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading metrics body: %v", err)
	}
	metrics := string(body)
	if !strings.Contains(metrics, "# EOF") {
		t.Fatalf("expected OpenMetrics EOF marker, got %q", metrics)
	}
}

func TestEnableOpenMetricsTextCreatedSamples(t *testing.T) {
	app := newAppWithMiddleware(Config{
		EnableOpenMetrics:                   true,
		EnableOpenMetricsTextCreatedSamples: true,
	}, "")
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	get(t, app, "/hello")

	req := httptest.NewRequest(fiber.MethodGet, "/metrics", nil)
	req.Header.Set("Accept", openMetricsAccept)

	resp, err := app.Test(req, noTimeoutConfig)
	if err != nil {
		t.Fatalf("fetching metrics: %v", err)
	}
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("expected status 200, got %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading metrics body: %v", err)
	}
	metrics := string(body)
	if !strings.Contains(metrics, "_created") {
		t.Fatalf("expected created samples in OpenMetrics output, got %q", metrics)
	}
}

func TestDisableCompression(t *testing.T) {
	app := newAppWithMiddleware(Config{DisableCompression: true}, "")
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	get(t, app, "/hello")

	req := httptest.NewRequest(fiber.MethodGet, "/metrics", nil)
	req.Header.Set("Accept-Encoding", "gzip")

	resp, err := app.Test(req, noTimeoutConfig)
	if err != nil {
		t.Fatalf("fetching metrics: %v", err)
	}
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("expected status 200, got %d", resp.StatusCode)
	}

	if encoding := resp.Header.Get("Content-Encoding"); encoding != "" {
		t.Fatalf("expected compression to be disabled, got %q", encoding)
	}
}

func TestDisableGoCollector(t *testing.T) {
	app := newAppWithMiddleware(Config{DisableGoCollector: true}, "")

	metrics := getMetrics(t, app, "")

	if strings.Contains(metrics, "go_goroutines") {
		t.Fatalf("expected Go collector metrics to be disabled, got %q", metrics)
	}

	if !strings.Contains(metrics, "process_cpu_seconds_total") {
		t.Fatalf("expected process collector metrics to remain enabled, got %q", metrics)
	}
}

func TestDisableProcessCollector(t *testing.T) {
	app := newAppWithMiddleware(Config{DisableProcessCollector: true}, "")

	metrics := getMetrics(t, app, "")

	if strings.Contains(metrics, "process_cpu_seconds_total") {
		t.Fatalf("expected process collector metrics to be disabled, got %q", metrics)
	}

	if !strings.Contains(metrics, "go_goroutines") {
		t.Fatalf("expected Go collector metrics to remain enabled, got %q", metrics)
	}
}

func TestStatusClassMetrics(t *testing.T) {
	app := newAppWithMiddleware(Config{}, "")

	app.Get("/ok", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	app.Get("/bad", func(c fiber.Ctx) error {
		return fiber.ErrBadRequest
	})

	app.Get("/boom", func(c fiber.Ctx) error {
		return fiber.ErrInternalServerError
	})

	requests := []*http.Request{
		httptest.NewRequest(fiber.MethodGet, "/ok", nil),
		httptest.NewRequest(fiber.MethodGet, "/bad", nil),
		httptest.NewRequest(fiber.MethodGet, "/boom", nil),
	}

	for _, req := range requests {
		if _, err := app.Test(req, noTimeoutConfig); err != nil {
			t.Fatalf("unexpected request error: %v", err)
		}
	}

	metrics := getMetrics(t, app, "")
	found := map[string]bool{}
	for _, line := range strings.Split(metrics, "\n") {
		if !strings.Contains(line, "http_requests_status_class_total") {
			continue
		}

		switch {
		case strings.Contains(line, "status_class=\"2xx\"") && strings.Contains(line, "path=\"/ok\"") && strings.Contains(line, "method=\"GET\""):
			found["2xx"] = true
		case strings.Contains(line, "status_class=\"4xx\"") && strings.Contains(line, "path=\"/bad\"") && strings.Contains(line, "method=\"GET\""):
			found["4xx"] = true
		case strings.Contains(line, "status_class=\"5xx\"") && strings.Contains(line, "path=\"/boom\"") && strings.Contains(line, "method=\"GET\""):
			found["5xx"] = true
		}
	}

	for _, class := range []string{"2xx", "4xx", "5xx"} {
		if !found[class] {
			t.Fatalf("expected status class %s metric to be present", class)
		}
	}
}

func TestSizeHistogramsIncludeTraceExemplars(t *testing.T) {
	prev := otel.GetTracerProvider()
	tp := tracesdk.NewTracerProvider(tracesdk.WithSampler(tracesdk.AlwaysSample()))
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		otel.SetTracerProvider(prev)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := tp.Shutdown(ctx); err != nil {
			t.Fatalf("shutting down tracer provider: %v", err)
		}
	})

	tracer := otel.Tracer("test")

	app := fiber.New()
	handler := New(Config{EnableOpenMetrics: true})

	app.Use(func(c fiber.Ctx) error {
		ctxWithSpan, span := tracer.Start(c.Context(), "test-request")
		defer span.End()
		c.SetContext(ctxWithSpan)
		return handler(c)
	})

	app.Post("/upload", func(c fiber.Ctx) error {
		return c.SendString("ok")
	})

	payload := httptest.NewRequest(fiber.MethodPost, "/upload", strings.NewReader("payload"))
	payload.Header.Set("Content-Type", "text/plain")
	if _, err := app.Test(payload, noTimeoutConfig); err != nil {
		t.Fatalf("unexpected request error: %v", err)
	}

	metricsReq := httptest.NewRequest(fiber.MethodGet, "/metrics", nil)
	metricsReq.Header.Set("Accept", openMetricsAccept)
	metricsResp, err := app.Test(metricsReq, noTimeoutConfig)
	if err != nil {
		t.Fatalf("fetching metrics: %v", err)
	}
	if metricsResp.StatusCode != fiber.StatusOK {
		t.Fatalf("expected status 200, got %d", metricsResp.StatusCode)
	}

	body, err := io.ReadAll(metricsResp.Body)
	if err != nil {
		t.Fatalf("reading metrics body: %v", err)
	}

	metrics := string(body)

	requestLineWithExemplar := false
	responseLineWithExemplar := false
	for _, line := range strings.Split(metrics, "\n") {
		if strings.Contains(line, "http_request_size_bytes_bucket{") && strings.Contains(line, "status_code=\"200\"") && strings.Contains(line, "method=\"POST\"") && strings.Contains(line, "path=\"/upload\"") && strings.Contains(line, "le=\"256.0\"") && strings.Contains(line, "# {traceID=\"") {
			requestLineWithExemplar = true
		}
		if strings.Contains(line, "http_response_size_bytes_bucket{") && strings.Contains(line, "status_code=\"200\"") && strings.Contains(line, "method=\"POST\"") && strings.Contains(line, "path=\"/upload\"") && strings.Contains(line, "le=\"256.0\"") && strings.Contains(line, "# {traceID=\"") {
			responseLineWithExemplar = true
		}
	}

	if !requestLineWithExemplar {
		t.Fatalf("expected request size histogram to include a trace exemplar, got %q", metrics)
	}
	if !responseLineWithExemplar {
		t.Fatalf("expected response size histogram to include a trace exemplar, got %q", metrics)
	}
}

func TestMiddlewareDoesNotHijackRootRoute(t *testing.T) {
	app := newAppWithMiddleware(Config{}, "")
	app.Get("/", func(c fiber.Ctx) error {
		return c.SendString("Hello World")
	})

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/", nil), noTimeoutConfig)
	if err != nil {
		t.Fatalf("unexpected request error: %v", err)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading body: %v", err)
	}
	if string(body) != "Hello World" {
		t.Fatalf("expected the application handler to serve /, got %q", body)
	}

	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, "http_requests_total{method=\"GET\",path=\"/\",status_code=\"200\"}") {
		t.Fatalf("expected the root route to be instrumented, got %q", metrics)
	}
}

func TestParameterizedRoutesUseRoutePattern(t *testing.T) {
	app := newAppWithMiddleware(Config{}, "")
	app.Get("/user/:id", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})
	app.Get("/files/*", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	for _, path := range []string{"/user/42", "/user/1337", "/files/a/b.txt"} {
		get(t, app, path)
	}

	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, "http_requests_total{method=\"GET\",path=\"/user/:id\",status_code=\"200\"} 2") {
		t.Fatalf("expected parameterized requests to collapse onto the route pattern, got %q", metrics)
	}
	if !strings.Contains(metrics, "http_requests_total{method=\"GET\",path=\"/files/*\",status_code=\"200\"}") {
		t.Fatalf("expected wildcard requests to use the route pattern, got %q", metrics)
	}
	if strings.Contains(metrics, "path=\"/user/42\"") {
		t.Fatalf("expected the request path to stay out of the labels, got %q", metrics)
	}
}

func TestCustomErrorHandlerStatusAndResponseSize(t *testing.T) {
	app := fiber.New(fiber.Config{
		ErrorHandler: func(c fiber.Ctx, _ error) error {
			return c.Status(fiber.StatusTeapot).SendString("short and stout")
		},
	})
	app.Use(New(Config{}))
	app.Get("/boom", func(_ fiber.Ctx) error {
		return errors.New("boom")
	})

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/boom", nil), noTimeoutConfig)
	if err != nil {
		t.Fatalf("unexpected request error: %v", err)
	}
	if resp.StatusCode != fiber.StatusTeapot {
		t.Fatalf("expected status 418, got %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading body: %v", err)
	}
	if string(body) != "short and stout" {
		t.Fatalf("expected the custom error handler body, got %q", body)
	}

	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, "http_requests_total{method=\"GET\",path=\"/boom\",status_code=\"418\"}") {
		t.Fatalf("expected the status written by the error handler to be recorded, got %q", metrics)
	}
	if strings.Contains(metrics, "status_code=\"500\"") {
		t.Fatalf("expected no 500 to be recorded, got %q", metrics)
	}

	size := gaugeValue(t, metrics, "http_response_size_bytes_sum{method=\"GET\",path=\"/boom\",status_code=\"418\"}")
	if size != float64(len("short and stout")) {
		t.Fatalf("expected the error response body to be measured, got %v", size)
	}
}

func TestWrappedFiberErrorUsesWrappedStatus(t *testing.T) {
	app := newAppWithMiddleware(Config{}, "")
	app.Get("/missing", func(_ fiber.Ctx) error {
		return fmt.Errorf("looking up record: %w", fiber.ErrNotFound)
	})

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/missing", nil), noTimeoutConfig)
	if err != nil {
		t.Fatalf("unexpected request error: %v", err)
	}
	if resp.StatusCode != fiber.StatusNotFound {
		t.Fatalf("expected status 404, got %d", resp.StatusCode)
	}

	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, "http_requests_total{method=\"GET\",path=\"/missing\",status_code=\"404\"}") {
		t.Fatalf("expected the wrapped fiber.Error status to be recorded, got %q", metrics)
	}
	if strings.Contains(metrics, "status_code=\"500\"") {
		t.Fatalf("expected no 500 to be recorded for a wrapped fiber.Error, got %q", metrics)
	}
}

func TestWrappedFiberErrorRespectsSkipStatusCodes(t *testing.T) {
	app := newAppWithMiddleware(Config{SkipStatusCodes: []int{fiber.StatusNotFound}}, "")
	app.Get("/missing", func(_ fiber.Ctx) error {
		return fmt.Errorf("looking up record: %w", fiber.ErrNotFound)
	})

	get(t, app, "/missing")

	metrics := getMetrics(t, app, "")
	if strings.Contains(metrics, "path=\"/missing\"") {
		t.Fatalf("expected the ignored status code to be excluded, got %q", metrics)
	}
}

func TestNextSkipsMetricsEndpoint(t *testing.T) {
	app := newAppWithMiddleware(Config{
		Next: func(_ fiber.Ctx) bool {
			return true
		},
	}, "")

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/metrics", nil), noTimeoutConfig)
	if err != nil {
		t.Fatalf("unexpected request error: %v", err)
	}
	if resp.StatusCode != fiber.StatusNotFound {
		t.Fatalf("expected Next to gate the metrics endpoint, got status %d", resp.StatusCode)
	}
}

func TestPanickingNextSkipsMetricsEndpoint(t *testing.T) {
	app := newAppWithMiddleware(Config{
		Next: func(_ fiber.Ctx) bool {
			panic("bad request data")
		},
	}, "")
	app.Get("/metrics", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusUnauthorized)
	})

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/metrics", nil), noTimeoutConfig)
	if err != nil {
		t.Fatalf("unexpected request error: %v", err)
	}
	if resp.StatusCode != fiber.StatusUnauthorized {
		t.Fatalf("expected a Next panic to leave the metrics endpoint gated, got status %d", resp.StatusCode)
	}
}

func TestMetricsPathConfig(t *testing.T) {
	app := newAppWithMiddleware(Config{MetricsPath: "internal/metrics"}, "")
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	get(t, app, "/hello")

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/metrics", nil), noTimeoutConfig)
	if err != nil {
		t.Fatalf("unexpected request error: %v", err)
	}
	if resp.StatusCode != fiber.StatusNotFound {
		t.Fatalf("expected the default metrics path to be unused, got status %d", resp.StatusCode)
	}

	metrics := getMetrics(t, app, "/internal/metrics")
	if !strings.Contains(metrics, "path=\"/hello\"") {
		t.Fatalf("expected request metrics to be recorded, got %q", metrics)
	}
}

// uncomparableRegistry is a Registerer/Gatherer whose dynamic type is not
// comparable because of the map field. Comparing two of them through an
// interface panics at run time, so the middleware must not do that.
type uncomparableRegistry struct {
	*prometheus.Registry

	tags map[string]string
}

func TestUncomparableRegistryDoesNotPanic(t *testing.T) {
	registry := uncomparableRegistry{Registry: prometheus.NewRegistry(), tags: map[string]string{"a": "b"}}

	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("expected no panic for an uncomparable registry, got %v", r)
		}
	}()

	_ = New(Config{Registerer: registry, Gatherer: registry})
}

func TestMismatchedRegistryPanics(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			message := fmt.Sprint(r)
			if !strings.Contains(message, "must reference the same metrics source") {
				t.Fatalf("expected panic about mismatched sources, got %q", message)
			}
			return
		}
		t.Fatal("expected panic when Registerer and Gatherer differ")
	}()

	_ = New(Config{Registerer: prometheus.NewRegistry(), Gatherer: prometheus.NewRegistry()})
}

func TestMetricsEndpointIsNotInstrumented(t *testing.T) {
	app := newAppWithMiddleware(Config{TrackUnmatchedRequests: true}, "")

	getMetrics(t, app, "")
	metrics := getMetrics(t, app, "")

	if strings.Contains(metrics, "path=\"/metrics\"") {
		t.Fatalf("expected scrapes to stay out of the metrics, got %q", metrics)
	}
	if strings.Contains(metrics, "path=\"/__unmatched__\"") {
		t.Fatalf("expected scrapes not to be counted as unmatched, got %q", metrics)
	}
}

func TestPayloadSizesAreRecorded(t *testing.T) {
	app := newAppWithMiddleware(Config{}, "")
	app.Post("/echo", func(c fiber.Ctx) error {
		return c.SendString(strings.Repeat("b", 654))
	})

	req := httptest.NewRequest(fiber.MethodPost, "/echo", strings.NewReader(strings.Repeat("a", 321)))
	req.Header.Set("Content-Type", "text/plain")
	if _, err := app.Test(req, noTimeoutConfig); err != nil {
		t.Fatalf("unexpected request error: %v", err)
	}

	metrics := getMetrics(t, app, "")

	if size := gaugeValue(t, metrics, "http_request_size_bytes_sum{method=\"POST\",path=\"/echo\",status_code=\"200\"}"); size != 321 {
		t.Fatalf("expected request size 321, got %v", size)
	}
	if size := gaugeValue(t, metrics, "http_response_size_bytes_sum{method=\"POST\",path=\"/echo\",status_code=\"200\"}"); size != 654 {
		t.Fatalf("expected response size 654, got %v", size)
	}
}

// TestMiddlewareRoutesAreNotTreatedAsEndpoints guards against counting the
// middleware's own `use` route as a registered endpoint, which would make any
// method on "/" look matched.
func TestMiddlewareRoutesAreNotTreatedAsEndpoints(t *testing.T) {
	app := newAppWithMiddleware(Config{}, "")
	app.Get("/", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	resp, err := app.Test(httptest.NewRequest(fiber.MethodDelete, "/", nil), noTimeoutConfig)
	if err != nil {
		t.Fatalf("unexpected request error: %v", err)
	}
	if resp.StatusCode != fiber.StatusMethodNotAllowed {
		t.Fatalf("expected status 405, got %d", resp.StatusCode)
	}

	metrics := getMetrics(t, app, "")
	if strings.Contains(metrics, "http_requests_total") {
		t.Fatalf("expected the unregistered method to stay uninstrumented, got %q", metrics)
	}
}

func TestDisabledMetricsRemovesFamilies(t *testing.T) {
	app := newAppWithMiddleware(Config{
		DisabledMetrics: []Metric{MetricRequestSize, MetricResponseSize},
	}, "")
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendString("hi")
	})

	get(t, app, "/hello")

	metrics := getMetrics(t, app, "")
	for _, name := range []string{"http_request_size_bytes", "http_response_size_bytes"} {
		if strings.Contains(metrics, name) {
			t.Fatalf("expected %s to be absent, got %q", name, metrics)
		}
	}
	for _, name := range []string{"http_requests_total", "http_request_duration_seconds", "http_requests_in_progress"} {
		if !strings.Contains(metrics, name) {
			t.Fatalf("expected %s to still be exposed, got %q", name, metrics)
		}
	}
}

func TestDisabledInProgressGauge(t *testing.T) {
	app := newAppWithMiddleware(Config{
		DisabledMetrics: []Metric{MetricRequestsInProgress},
	}, "")
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendString("hi")
	})

	get(t, app, "/hello")

	metrics := getMetrics(t, app, "")
	if strings.Contains(metrics, "http_requests_in_progress") {
		t.Fatalf("expected in-progress gauge to be absent, got %q", metrics)
	}
	if !strings.Contains(metrics, `http_requests_total{method="GET",path="/hello",status_code="200"}`) {
		t.Fatalf("expected requests to still be counted, got %q", metrics)
	}
}

func TestAllRecordingMetricsDisabled(t *testing.T) {
	app := newAppWithMiddleware(Config{
		DisabledMetrics: []Metric{
			MetricRequestsTotal,
			MetricRequestsStatusClassTotal,
			MetricRequestDuration,
			MetricRequestSize,
			MetricResponseSize,
		},
	}, "")
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendString("hi")
	})

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/hello", nil), noTimeoutConfig)
	if err != nil {
		t.Fatalf("unexpected request error: %v", err)
	}
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("expected the handler to still run, got %d", resp.StatusCode)
	}

	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, "http_requests_in_progress") {
		t.Fatalf("expected the in-progress gauge to remain, got %q", metrics)
	}
	if strings.Contains(metrics, "http_requests_total") {
		t.Fatalf("expected no request counter, got %q", metrics)
	}
}

func TestSkipURIsPrefixWildcard(t *testing.T) {
	app := newAppWithMiddleware(Config{SkipURIs: []string{"/admin/*"}}, "")
	for _, path := range []string{"/admin", "/admin/users", "/administration"} {
		app.Get(path, func(c fiber.Ctx) error {
			return c.SendStatus(fiber.StatusOK)
		})
	}

	for _, path := range []string{"/admin", "/admin/users", "/administration"} {
		get(t, app, path)
	}

	metrics := getMetrics(t, app, "")
	for _, path := range []string{`path="/admin"`, `path="/admin/users"`} {
		if strings.Contains(metrics, path) {
			t.Fatalf("expected %s to be skipped, got %q", path, metrics)
		}
	}
	// The prefix must stop at a path segment boundary.
	if !strings.Contains(metrics, `path="/administration"`) {
		t.Fatalf("expected /administration to be recorded, got %q", metrics)
	}
}

func TestSkipURIsWildcardMatchesEverything(t *testing.T) {
	app := newAppWithMiddleware(Config{SkipURIs: []string{"/*"}}, "")
	app.Get("/", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})
	app.Get("/deep/route", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	for _, path := range []string{"/", "/deep/route"} {
		get(t, app, path)
	}

	metrics := getMetrics(t, app, "")
	if strings.Contains(metrics, "http_requests_total{") {
		t.Fatalf("expected every route to be skipped, got %q", metrics)
	}
}

func TestSkipStatusClasses(t *testing.T) {
	app := newAppWithMiddleware(Config{SkipStatusClasses: []string{"4xx"}}, "")
	app.Get("/ok", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})
	app.Get("/denied", func(c fiber.Ctx) error {
		return fiber.ErrUnauthorized
	})
	app.Get("/gone", func(c fiber.Ctx) error {
		return fiber.ErrNotFound
	})

	for _, path := range []string{"/ok", "/denied", "/gone"} {
		get(t, app, path)
	}

	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, `path="/ok"`) {
		t.Fatalf("expected the 2xx route to be recorded, got %q", metrics)
	}
	for _, path := range []string{`path="/denied"`, `path="/gone"`} {
		if strings.Contains(metrics, path) {
			t.Fatalf("expected %s to be ignored as 4xx, got %q", path, metrics)
		}
	}
}

func TestDynamicLabels(t *testing.T) {
	app := newAppWithMiddleware(Config{
		DynamicLabels: map[string]func(fiber.Ctx) string{
			"tenant": func(c fiber.Ctx) string { return c.Get("X-Tenant") },
		},
	}, "")
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendString("hi")
	})

	req := httptest.NewRequest(fiber.MethodGet, "/hello", nil)
	req.Header.Set("X-Tenant", "acme")
	if _, err := app.Test(req, noTimeoutConfig); err != nil {
		t.Fatalf("unexpected request error: %v", err)
	}

	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, `http_requests_total{method="GET",path="/hello",status_code="200",tenant="acme"}`) {
		t.Fatalf("expected the dynamic label on the counter, got %q", metrics)
	}
	if !strings.Contains(metrics, `http_requests_status_class_total{method="GET",path="/hello",status_class="2xx",tenant="acme"}`) {
		t.Fatalf("expected the dynamic label on the status class counter, got %q", metrics)
	}

	// The in-flight gauge is incremented before routing, so it cannot carry
	// labels derived from the request outcome.
	for _, line := range strings.Split(metrics, "\n") {
		if strings.HasPrefix(line, "http_requests_in_progress{") && strings.Contains(line, "tenant=") {
			t.Fatalf("expected no dynamic label on the in-progress gauge, got %q", line)
		}
	}
}

// Prometheus emits label pairs alphabetically, so this asserts the whole series
// to prove each dynamic name is paired with its own function's value rather than
// a neighbour's.
func TestDynamicLabelsPairNamesWithValues(t *testing.T) {
	app := newAppWithMiddleware(Config{
		DynamicLabels: map[string]func(fiber.Ctx) string{
			"zone":   func(fiber.Ctx) string { return "eu" },
			"tenant": func(fiber.Ctx) string { return "acme" },
			"apex":   func(fiber.Ctx) string { return "one" },
		},
	}, "")
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendString("hi")
	})

	get(t, app, "/hello")

	metrics := getMetrics(t, app, "")
	want := `http_requests_total{apex="one",method="GET",path="/hello",status_code="200",tenant="acme",zone="eu"}`
	if !strings.Contains(metrics, want) {
		t.Fatalf("expected %q, got %q", want, metrics)
	}
}

func TestDynamicLabelCollisionPanics(t *testing.T) {
	for name, cfg := range map[string]Config{
		"built-in": {
			DynamicLabels: map[string]func(fiber.Ctx) string{
				"path": func(fiber.Ctx) string { return "x" },
			},
		},
		"constant": {
			ServiceName: "svc",
			DynamicLabels: map[string]func(fiber.Ctx) string{
				"service": func(fiber.Ctx) string { return "x" },
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if r := recover(); r != nil {
					if !strings.Contains(fmt.Sprint(r), "collides with") {
						t.Fatalf("expected a collision panic, got %v", r)
					}
					return
				}
				t.Fatal("expected a panic for a colliding dynamic label")
			}()

			_ = New(cfg)
		})
	}
}

func TestDynamicLabelWithoutFunctionPanics(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			if !strings.Contains(fmt.Sprint(r), "has no function") {
				t.Fatalf("expected a panic about the missing function, got %v", r)
			}
			return
		}
		t.Fatal("expected a panic for a nil dynamic label function")
	}()

	_ = New(Config{DynamicLabels: map[string]func(fiber.Ctx) string{"tenant": nil}})
}

// durationHistogram gathers the request duration histogram straight from the
// registry, because native histograms are only carried by the protobuf
// exposition format and never appear in the text one.
func durationHistogram(t *testing.T, registry *prometheus.Registry) *dto.Histogram {
	t.Helper()

	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("gathering metrics: %v", err)
	}

	for _, family := range families {
		if family.GetName() != "http_request_duration_seconds" {
			continue
		}
		if len(family.Metric) == 0 {
			t.Fatal("expected at least one duration sample")
		}
		return family.Metric[0].Histogram
	}

	t.Fatal("expected the duration histogram to be registered")
	return nil
}

func newAppWithRegistry(t *testing.T, cfg Config) (*fiber.App, *prometheus.Registry) {
	t.Helper()

	registry := prometheus.NewRegistry()
	cfg.Registerer = registry
	cfg.Gatherer = registry

	app := newAppWithMiddleware(cfg, "")
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendString("hi")
	})

	get(t, app, "/hello")

	return app, registry
}

func TestNativeHistogramsDisabledByDefault(t *testing.T) {
	_, registry := newAppWithRegistry(t, Config{})

	histogram := durationHistogram(t, registry)
	if histogram.Schema != nil {
		t.Fatalf("expected no native histogram schema, got %d", histogram.GetSchema())
	}
	if len(histogram.Bucket) == 0 {
		t.Fatal("expected the default classic buckets")
	}
}

func TestNativeHistogramBucketFactor(t *testing.T) {
	_, registry := newAppWithRegistry(t, Config{NativeHistogramBucketFactor: 1.1})

	histogram := durationHistogram(t, registry)
	if histogram.Schema == nil {
		t.Fatal("expected native histograms to be enabled")
	}
	// Both representations are emitted unless the classic buckets are dropped.
	if len(histogram.Bucket) == 0 {
		t.Fatal("expected the classic buckets to remain alongside the native ones")
	}
}

func TestNativeHistogramsWithoutClassicBuckets(t *testing.T) {
	_, registry := newAppWithRegistry(t, Config{
		NativeHistogramBucketFactor: 1.1,
		// An empty non-nil slice drops the classic buckets, unlike nil which
		// selects the defaults.
		RequestDurationBuckets: []float64{},
	})

	histogram := durationHistogram(t, registry)
	if histogram.Schema == nil {
		t.Fatal("expected native histograms to be enabled")
	}
	if len(histogram.Bucket) != 0 {
		t.Fatalf("expected no classic buckets, got %d", len(histogram.Bucket))
	}
	if histogram.GetSampleCount() != 1 {
		t.Fatalf("expected the sample to still be counted, got %d", histogram.GetSampleCount())
	}
}

// TestShortCircuitRouteGuardKeepsRoutePattern pins the case a ctx.IsMiddleware()
// fallback got wrong: Fiber reports it for any chain that stopped early, which is
// what a per-route guard leaves behind. Those keep their own route pattern.
func TestShortCircuitRouteGuardKeepsRoutePattern(t *testing.T) {
	app := newAppWithMiddleware(Config{}, "")
	app.Get("/admin", func(c fiber.Ctx) error {
		return fiber.ErrUnauthorized
	}, func(c fiber.Ctx) error {
		return c.SendString("admin")
	})

	get(t, app, "/admin")

	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, `http_requests_total{method="GET",path="/admin",status_code="401"}`) {
		t.Fatalf("expected the guarded route to keep its pattern, got %q", metrics)
	}
}

// TestSkipURIsAppliesToShortCircuitRouteGuard is the second half of the same
// regression: skipped() is handed the route label, so a wrong label silently
// disables SkipURIs for guarded routes.
func TestSkipURIsAppliesToShortCircuitRouteGuard(t *testing.T) {
	app := newAppWithMiddleware(Config{SkipURIs: []string{"/admin"}}, "")
	app.Get("/admin", func(c fiber.Ctx) error {
		return fiber.ErrUnauthorized
	}, func(c fiber.Ctx) error {
		return c.SendString("admin")
	})

	get(t, app, "/admin")

	metrics := getMetrics(t, app, "")
	if strings.Contains(metrics, "http_requests_total{") {
		t.Fatalf("expected the guarded route to be skipped, got %q", metrics)
	}
}

// TestFallThroughToTrailingMiddlewareUsesMountPath documents a known limitation.
// Once a handler delegates with c.Next() and a trailing Use middleware runs last,
// Fiber has replaced the route with that mount path and cannot be told apart.
func TestFallThroughToTrailingMiddlewareUsesMountPath(t *testing.T) {
	app := newAppWithMiddleware(Config{}, "")
	app.Get("/user/:id", func(c fiber.Ctx) error {
		return c.Next()
	})
	app.Use(func(c fiber.Ctx) error {
		return c.SendString("trailing")
	})

	get(t, app, "/user/42")

	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, `path="/"`) {
		t.Fatalf("expected the documented mount-path attribution, got %q", metrics)
	}
}

// TestRouteLevelMiddlewareKeepsRoutePattern pins the common case the fallback
// must not disturb: extra handlers on the route itself still resolve to the
// route pattern.
func TestRouteLevelMiddlewareKeepsRoutePattern(t *testing.T) {
	app := newAppWithMiddleware(Config{}, "")
	app.Get("/user/:id", func(c fiber.Ctx) error {
		return c.Next()
	}, func(c fiber.Ctx) error {
		return c.SendString("handled")
	})

	get(t, app, "/user/42")

	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, `path="/user/:id"`) {
		t.Fatalf("expected the route pattern to be preserved, got %q", metrics)
	}
}

// TestWrappingRegistererWithMatchingGatherer covers pairing a Registerer that
// is not itself a Gatherer with the registry it wraps, which is the reason to
// supply both.
func TestWrappingRegistererWithMatchingGatherer(t *testing.T) {
	registry := prometheus.NewRegistry()

	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("expected a wrapping Registerer paired with its registry to be accepted, got %v", r)
		}
	}()

	app := newAppWithMiddleware(Config{
		Registerer: prometheus.WrapRegistererWithPrefix("app_", registry),
		Gatherer:   registry,
	}, "")
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendString("hi")
	})

	get(t, app, "/hello")

	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, "app_http_requests_total") {
		t.Fatalf("expected the prefixed metric to be gathered, got %q", metrics)
	}
}

func TestWrappingRegistererWithMismatchedGathererPanics(t *testing.T) {
	registered := prometheus.NewRegistry()
	gathered := prometheus.NewRegistry()

	defer func() {
		if r := recover(); r != nil {
			if message := fmt.Sprint(r); !strings.Contains(message, "must reference the same metrics source") {
				t.Fatalf("expected panic about mismatched sources, got %q", message)
			}
			return
		}
		t.Fatal("expected panic when a wrapping Registerer and Gatherer differ")
	}()

	_ = New(Config{
		Registerer: prometheus.WrapRegistererWithPrefix("app_", registered),
		Gatherer:   gathered,
	})
}

// TestNestedWrappingRegistererIsUnwrapped pins that the walk follows a chain of
// wrappers, not just the outermost one.
func TestNestedWrappingRegistererIsUnwrapped(t *testing.T) {
	registered := prometheus.NewRegistry()
	gathered := prometheus.NewRegistry()

	matching := prometheus.WrapRegistererWith(
		prometheus.Labels{"instance": "one"},
		prometheus.WrapRegistererWithPrefix("app_", registered),
	)
	mismatched := prometheus.WrapRegistererWith(
		prometheus.Labels{"instance": "one"},
		prometheus.WrapRegistererWithPrefix("app_", gathered),
	)

	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("expected nested wrappers around the paired registry to be accepted, got %v", r)
			}
		}()

		_ = New(Config{Registerer: matching, Gatherer: registered})
	}()

	defer func() {
		if r := recover(); r != nil {
			if message := fmt.Sprint(r); !strings.Contains(message, "must reference the same metrics source") {
				t.Fatalf("expected panic about mismatched sources, got %q", message)
			}
			return
		}
		t.Fatal("expected panic when nested wrappers end at a different registry")
	}()

	_ = New(Config{Registerer: mismatched, Gatherer: registered})
}

// TestOpaqueRegistererIsAccepted pins the limit of the check: a Registerer that
// is not one of client_golang's wrappers keeps its delegation target to itself,
// so the pair is accepted rather than guessed at. Reading such a type as a
// wrapper would reject valid pairings.
func TestOpaqueRegistererIsAccepted(t *testing.T) {
	registry := prometheus.NewRegistry()

	cases := map[string]prometheus.Registerer{
		"custom type":       delegatingRegisterer{Registerer: prometheus.NewRegistry()},
		"wrapping nil":      prometheus.WrapRegistererWithPrefix("app_", nil),
		"wrapping a custom": prometheus.WrapRegistererWithPrefix("app_", delegatingRegisterer{Registerer: prometheus.NewRegistry()}),
	}

	for name, registerer := range cases {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("expected an opaque Registerer to be accepted, got %v", r)
				}
			}()

			_ = New(Config{Registerer: registerer, Gatherer: registry})
		})
	}
}

// delegatingRegisterer stands in for a Registerer outside client_golang that
// holds another one without necessarily registering through it.
type delegatingRegisterer struct {
	prometheus.Registerer
}

// TestEmptyBucketsWithoutNativeHistogramsKeepsDefaults pins the documented
// caveat: client_golang substitutes its own defaults rather than leave a
// histogram with no buckets, so an empty slice alone does not drop them.
func TestEmptyBucketsWithoutNativeHistogramsKeepsDefaults(t *testing.T) {
	_, registry := newAppWithRegistry(t, Config{RequestDurationBuckets: []float64{}})

	histogram := durationHistogram(t, registry)
	if len(histogram.Bucket) == 0 {
		t.Fatal("expected client_golang to substitute its default buckets")
	}
	if histogram.Schema != nil {
		t.Fatal("expected native histograms to stay disabled")
	}
}

// TestDynamicLabelValuesAreCopied guards the corruption from storing Fiber's
// zero-copy strings: Prometheus keeps label values for the life of the series, so
// without a copy every series rewrites itself to whatever arrived last.
func TestDynamicLabelValuesAreCopied(t *testing.T) {
	app := newAppWithMiddleware(Config{
		DynamicLabels: map[string]func(fiber.Ctx) string{
			"tenant": func(c fiber.Ctx) string { return c.Get("X-Tenant", "unknown") },
		},
	}, "")
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendString("hi")
	})

	const tenants = 25
	for i := range tenants {
		req := httptest.NewRequest(fiber.MethodGet, "/hello", nil)
		req.Header.Set("X-Tenant", fmt.Sprintf("tenant-%d", i))
		if _, err := app.Test(req, noTimeoutConfig); err != nil {
			t.Fatalf("unexpected request error: %v", err)
		}
	}

	// A corrupted registry fails to gather, which getMetrics reports as a
	// non-200 scrape.
	metrics := getMetrics(t, app, "")

	seen := 0
	for i := range tenants {
		if strings.Contains(metrics, fmt.Sprintf(`tenant="tenant-%d"`, i)) {
			seen++
		}
	}
	if seen != tenants {
		t.Fatalf("expected all %d tenant label values to survive, found %d: %q", tenants, seen, metrics)
	}
}

// TestSkipURIsMatchesWildcardRoutePattern covers the overload in "*": both the
// prefix syntax and a legitimate character in a Fiber pattern. An entry ending in
// one has to match the route literally named that, not only the paths beneath it.
func TestSkipURIsMatchesWildcardRoutePattern(t *testing.T) {
	app := newAppWithMiddleware(Config{SkipURIs: []string{"/static*", "/files/*"}}, "")
	app.Get("/static*", func(c fiber.Ctx) error {
		return c.SendString("static")
	})
	app.Get("/files/*", func(c fiber.Ctx) error {
		return c.SendString("files")
	})
	app.Get("/keep", func(c fiber.Ctx) error {
		return c.SendString("keep")
	})

	for _, path := range []string{"/staticfoo", "/files/a.txt", "/keep"} {
		get(t, app, path)
	}

	metrics := getMetrics(t, app, "")
	for _, skipped := range []string{`path="/static*"`, `path="/files/*"`} {
		if strings.Contains(metrics, skipped) {
			t.Fatalf("expected %s to be skipped, got %q", skipped, metrics)
		}
	}
	if !strings.Contains(metrics, `path="/keep"`) {
		t.Fatalf("expected the unlisted route to still be recorded, got %q", metrics)
	}
}

// TestDynamicLabelValuesSurviveInvalidUTF8 guards a process-killer: Prometheus
// panics inside WithLabelValues on a value that is not valid UTF-8, and the
// documented way to write a label function is to return a request value.
func TestDynamicLabelValuesSurviveInvalidUTF8(t *testing.T) {
	app := newAppWithMiddleware(Config{
		DynamicLabels: map[string]func(fiber.Ctx) string{
			"tenant": func(c fiber.Ctx) string { return c.Get("X-Tenant") },
		},
	}, "")
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendString("hi")
	})

	req := httptest.NewRequest(fiber.MethodGet, "/hello", nil)
	req.Header.Set("X-Tenant", "\xff\xfe")
	resp, err := app.Test(req, noTimeoutConfig)
	if err != nil {
		t.Fatalf("unexpected request error: %v", err)
	}
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("expected the request to be served, got %d", resp.StatusCode)
	}

	// A corrupted or unreadable registry shows up as a non-200 scrape.
	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, "http_requests_total{") {
		t.Fatalf("expected the request to be recorded, got %q", metrics)
	}
	if !strings.Contains(metrics, "�") {
		t.Fatalf("expected invalid bytes to be replaced, got %q", metrics)
	}
}

// TestSkipURIsIgnoresTrailingSlashAfterWildcard pins that "/admin/*/" behaves
// as "/admin/*", since trailing slashes are documented as ignored.
func TestSkipURIsIgnoresTrailingSlashAfterWildcard(t *testing.T) {
	app := newAppWithMiddleware(Config{SkipURIs: []string{"/admin/*/"}}, "")
	app.Get("/admin/users", func(c fiber.Ctx) error {
		return c.SendString("users")
	})
	app.Get("/keep", func(c fiber.Ctx) error {
		return c.SendString("keep")
	})

	for _, path := range []string{"/admin/users", "/keep"} {
		get(t, app, path)
	}

	metrics := getMetrics(t, app, "")
	if strings.Contains(metrics, `path="/admin/users"`) {
		t.Fatalf("expected the wildcard prefix to still apply, got %q", metrics)
	}
	if !strings.Contains(metrics, `path="/keep"`) {
		t.Fatalf("expected the unlisted route to be recorded, got %q", metrics)
	}
}

func TestLabelsAreAttachedToEveryMetric(t *testing.T) {
	app := newAppWithMiddleware(Config{
		Labels: prometheus.Labels{"env": "staging", "region": "eu"},
	}, "")
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendString("hi")
	})

	get(t, app, "/hello")

	metrics := getMetrics(t, app, "")
	for _, family := range []string{
		"http_requests_total{",
		"http_requests_status_class_total{",
		"http_request_duration_seconds_sum{",
		"http_request_size_bytes_sum{",
		"http_response_size_bytes_sum{",
		"http_requests_in_progress{",
	} {
		found := false
		for _, line := range strings.Split(metrics, "\n") {
			if strings.HasPrefix(line, family) &&
				strings.Contains(line, `env="staging"`) && strings.Contains(line, `region="eu"`) {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("expected constant labels on %s, got %q", family, metrics)
		}
	}
}

// TestServiceOverridesLabelsCollision pins the precedence when Labels carries a
// "service" key and Service is also set: Service wins, because it is applied
// after the configured labels are copied.
func TestServiceOverridesLabelsCollision(t *testing.T) {
	app := newAppWithMiddleware(Config{
		ServiceName: "from-service",
		Labels:      prometheus.Labels{"service": "from-labels"},
	}, "")
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendString("hi")
	})

	get(t, app, "/hello")

	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, `service="from-service"`) {
		t.Fatalf("expected Service to win over a colliding Labels entry, got %q", metrics)
	}
	if strings.Contains(metrics, `service="from-labels"`) {
		t.Fatalf("expected the colliding Labels entry to be overridden, got %q", metrics)
	}
}

func TestNamespaceAndSubsystemPrefixMetricNames(t *testing.T) {
	app := newAppWithMiddleware(Config{Namespace: "svc", Subsystem: "api"}, "")
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendString("hi")
	})

	get(t, app, "/hello")

	metrics := getMetrics(t, app, "")
	for _, name := range []string{
		"svc_api_requests_total",
		"svc_api_requests_status_class_total",
		"svc_api_request_duration_seconds",
		"svc_api_request_size_bytes",
		"svc_api_response_size_bytes",
		"svc_api_requests_in_progress",
	} {
		if !strings.Contains(metrics, name) {
			t.Fatalf("expected %s to be exposed, got %q", name, metrics)
		}
	}
	if strings.Contains(metrics, "http_requests_total") {
		t.Fatalf("expected the default namespace to be replaced, got %q", metrics)
	}
}

// TestGathererOnlyResolvesRegisterer covers the branch where only a Gatherer is
// supplied and it also implements Registerer.
func TestGathererOnlyResolvesRegisterer(t *testing.T) {
	registry := prometheus.NewRegistry()

	app := newAppWithMiddleware(Config{Gatherer: registry}, "")
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendString("hi")
	})

	get(t, app, "/hello")

	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("gathering metrics: %v", err)
	}
	if len(families) == 0 {
		t.Fatal("expected the supplied Gatherer to have been registered into")
	}
}

func TestGathererWithoutRegistererPanics(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			if !strings.Contains(fmt.Sprint(r), "does not implement prometheus.Registerer") {
				t.Fatalf("expected a panic about the missing Registerer, got %v", r)
			}
			return
		}
		t.Fatal("expected a panic when the Gatherer cannot register")
	}()

	_ = New(Config{Gatherer: prometheus.GathererFunc(func() ([]*dto.MetricFamily, error) {
		return nil, nil
	})})
}

// TestCollectorsRegisteredIntoSuppliedRegistry pins that the runtime collectors
// land in the configured registry, and that registering them twice into the
// same one is tolerated rather than fatal.
func TestCollectorsRegisteredIntoSuppliedRegistry(t *testing.T) {
	registry := prometheus.NewRegistry()

	_ = New(Config{Registerer: registry, Gatherer: registry})
	// A second middleware on the same registry would hit AlreadyRegistered for
	// the collectors; only the metric families conflict, so vary the namespace.
	_ = New(Config{Registerer: registry, Gatherer: registry, Namespace: "other"})

	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("gathering metrics: %v", err)
	}

	var sawGo, sawProcess bool
	for _, family := range families {
		switch family.GetName() {
		case "go_goroutines":
			sawGo = true
		case "process_cpu_seconds_total":
			sawProcess = true
		}
	}
	if !sawGo || !sawProcess {
		t.Fatalf("expected both runtime collectors, go=%v process=%v", sawGo, sawProcess)
	}
}

func TestStatusClassMapping(t *testing.T) {
	for status, want := range map[int]string{
		100: "1xx",
		204: "2xx",
		301: "3xx",
		404: "4xx",
		503: "5xx",
		999: "unknown",
	} {
		if got := statusClass(status); got != want {
			t.Errorf("statusClass(%d) = %q, want %q", status, got, want)
		}
	}
}

// TestErrorHandlerFailureFallsBackTo500 covers the branch where the application
// error handler itself fails and the middleware has to produce a status.
func TestErrorHandlerFailureFallsBackTo500(t *testing.T) {
	app := fiber.New(fiber.Config{
		ErrorHandler: func(fiber.Ctx, error) error {
			return errors.New("error handler failed")
		},
	})
	app.Use(New(Config{}))
	app.Get("/boom", func(fiber.Ctx) error {
		return errors.New("boom")
	})

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/boom", nil), noTimeoutConfig)
	if err != nil {
		t.Fatalf("unexpected request error: %v", err)
	}
	if resp.StatusCode != fiber.StatusInternalServerError {
		t.Fatalf("expected status 500, got %d", resp.StatusCode)
	}

	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, `http_requests_total{method="GET",path="/boom",status_code="500"}`) {
		t.Fatalf("expected the fallback status to be recorded, got %q", metrics)
	}
}

// TestRestartedRouting covers c.RestartRouting. The pass under way records the request, and the
// restarted chain's error goes to the caller, or a cache in between would store the error page.
func TestRestartedRouting(t *testing.T) {
	const teapot, forbidden = `",status_code="418"} 1`, `path="/error",status_code="403"} 1`
	for target, tc := range map[string]struct {
		handled  int // calls of the error handler, which restarts routing to /error
		recorded []string
	}{
		"/teapot":   {1, []string{`path="/teapot` + teapot}},
		"/redirect": {1, []string{`path="/teapot` + teapot}},
		"/skipped":  {1, nil},
		"/next":     {1, nil},
		"/missing":  {2, []string{forbidden}}, // not recorded before the restart
		"/panics":   {2, []string{forbidden}}, // nor is this one
		"/in-front": {2, []string{`path="/in-front` + teapot, forbidden}},
		// No restart: an app run by hand, which shares the handler and has routes of its own.
		"/inner": {1, []string{`path="/inner` + teapot, `path="/:page` + teapot}},
	} {
		t.Run(target, func(t *testing.T) {
			handled := 0
			app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, err error) error {
				if handled++; handled < 10 { // without a limit, a failure would overflow the stack
					c.Path("/error")
					_ = c.RestartRouting()
				}
				return fiber.DefaultErrorHandler(c, err)
			}})
			handler := New(Config{
				SkipURIs: []string{"/skipped"},
				Next:     func(c fiber.Ctx) bool { return c.Path() == "/next" },
			})
			app.Use(recoverer.New(), func(c fiber.Ctx) error {
				restarts := c.Path() == "/in-front"
				if err := c.Next(); err != nil || !restarts {
					return err
				}
				c.Path("/error")
				return c.RestartRouting()
			}, handler)
			fails := func(fiber.Ctx) error { return fiber.ErrTeapot }
			for _, path := range []string{"/teapot", "/skipped", "/next", "/in-front"} {
				app.Get(path, fails)
			}
			app.Get("/error", func(fiber.Ctx) error { return fiber.ErrForbidden })
			app.Get("/panics", func(fiber.Ctx) error { panic("boom") })
			app.Get("/redirect", func(c fiber.Ctx) error {
				c.Path("/teapot")
				err := c.RestartRouting()
				if err == nil {
					t.Error("expected the restarted chain's error")
				}
				return err
			})
			inner := fiber.New(app.Config())
			inner.Use(handler)
			inner.Get("/:page", fails)
			app.Get("/inner", func(c fiber.Ctx) error {
				inner.Handler()(c.RequestCtx())
				return nil
			})

			get(t, app, target)
			if handled != tc.handled {
				t.Fatalf("expected %d calls of the error handler, got %d", tc.handled, handled)
			}
			metrics := getMetrics(t, app, "")
			recorded := strings.Count(metrics, "\nhttp_requests_total{") == len(tc.recorded)
			for _, want := range tc.recorded {
				recorded = recorded && strings.Contains(metrics, `http_requests_total{method="GET",`+want)
			}
			if !recorded {
				t.Fatalf("expected only %q, got %q", tc.recorded, metrics)
			}
		})
	}
}

// TestUnknownResponseSizeIsNotObserved covers a streamed response of unannounced
// length. Observing zero would leave a file-serving or SSE app reporting a median
// response size of nothing, so it is left out while the request still counts.
func TestUnknownResponseSizeIsNotObserved(t *testing.T) {
	app := newAppWithMiddleware(Config{}, "")
	app.Get("/stream", func(c fiber.Ctx) error {
		return c.SendStream(strings.NewReader(strings.Repeat("s", 5000)))
	})
	app.Get("/sized", func(c fiber.Ctx) error {
		return c.SendString(strings.Repeat("s", 5000))
	})

	for _, path := range []string{"/stream", "/sized"} {
		get(t, app, path)
	}

	metrics := getMetrics(t, app, "")

	if !strings.Contains(metrics, `http_requests_total{method="GET",path="/stream",status_code="200"}`) {
		t.Fatalf("expected the streamed request to be counted, got %q", metrics)
	}
	if strings.Contains(metrics, `http_response_size_bytes_sum{method="GET",path="/stream",status_code="200"}`) {
		t.Fatalf("expected no response size series for a stream of unknown length, got %q", metrics)
	}
	if size := gaugeValue(t, metrics, `http_response_size_bytes_sum{method="GET",path="/sized",status_code="200"}`); size != 5000 {
		t.Fatalf("expected response size 5000 for the buffered body, got %v", size)
	}
}

// fakePayload stands in for *fasthttp.Request and *fasthttp.Response so
// the size helpers can be exercised on both sides without a live connection.
type fakePayload struct {
	stream    bool
	body      []byte
	bodyCalls *int
}

func (p fakePayload) IsBodyStream() bool { return p.stream }

func (p fakePayload) Body() []byte {
	if p.bodyCalls != nil {
		*p.bodyCalls++
	}
	return p.body
}

// TestRequestBodySize covers the received side, where Content-Length is what
// fasthttp parsed off the wire and the buffer may not hold the body at all.
func TestRequestBodySize(t *testing.T) {
	tests := []struct {
		name          string
		contentLength int
		bodyLimit     int
		preParsedForm bool
		payload       fakePayload
		want          float64
		wantKnown     bool
	}{
		// The buffer holds what arrived, so an announced length a client made
		// up cannot reach the histogram - and since more was announced than
		// arrived, the request was refused unread and has no honest size at all.
		{name: "inflated content length is undetermined", contentLength: 500000000, payload: fakePayload{}, wantKnown: false},
		{name: "announced length matching the buffer is measured", contentLength: 5, payload: fakePayload{body: []byte("hello")}, want: 5, wantKnown: true},
		{name: "buffered body is measured", contentLength: 5, payload: fakePayload{body: []byte("hello")}, want: 5, wantKnown: true},
		{name: "chunked body is measured", contentLength: -1, payload: fakePayload{body: []byte("hello")}, want: 5, wantKnown: true},
		// A pre-parsed form is the one case where the buffer is not the body.
		{name: "form takes the announced length", contentLength: 2048, bodyLimit: 4096, preParsedForm: true, payload: fakePayload{}, want: 2048, wantKnown: true},
		// Beyond the limit the body was never received in full, so there is no
		// honest size to record - fabricating one would be worse than none.
		{name: "form beyond the limit is undetermined", contentLength: 500000000, bodyLimit: 4096, preParsedForm: true, payload: fakePayload{}, wantKnown: false},
		// A chunked upload announces nothing. Measuring the buffer would call
		// Request.Body(), which re-marshals every spilled part - the very cost the
		// announced-length branch exists to avoid.
		{name: "chunked form is undetermined", contentLength: -1, bodyLimit: 4096, preParsedForm: true, payload: fakePayload{}, wantKnown: false},
		{name: "form announcing zero is undetermined", contentLength: 0, preParsedForm: true, payload: fakePayload{}, wantKnown: false},
		{name: "form without a limit takes the announced length", contentLength: 2048, preParsedForm: true, payload: fakePayload{}, want: 2048, wantKnown: true},
		// A stream is never sized from the header, however modest the announcement:
		// under StreamRequestBody a handler that returns without reading leaves the
		// remainder undrained, so the figure is a claim rather than a measurement.
		{name: "stream announcing a plausible length is undetermined", contentLength: 42, bodyLimit: 4096, payload: fakePayload{stream: true}, wantKnown: false},
		{name: "stream beyond the limit is undetermined", contentLength: 500000000, bodyLimit: 1024, payload: fakePayload{stream: true}, wantKnown: false},
		{name: "stream announcing zero is undetermined", contentLength: 0, payload: fakePayload{stream: true}, wantKnown: false},
		{name: "stream of unknown length is undetermined", contentLength: -1, payload: fakePayload{stream: true}, wantKnown: false},
		{name: "identity encoding stream is undetermined", contentLength: -2, payload: fakePayload{stream: true}, wantKnown: false},
		// A stream whose buffer happens to hold the prefetched prefix is still
		// not measured: the prefix is not the body.
		{name: "stream with a prefetched prefix is undetermined", contentLength: 4096, payload: fakePayload{stream: true, body: []byte("prefix")}, wantKnown: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			size, known := requestBodySize(tt.contentLength, tt.bodyLimit, tt.preParsedForm, tt.payload)
			if known != tt.wantKnown {
				t.Fatalf("expected known=%v, got %v", tt.wantKnown, known)
			}
			if known && size != tt.want {
				t.Fatalf("expected size %v, got %v", tt.want, size)
			}
		})
	}
}

// TestResponseBodySize covers the sent side, where fasthttp recomputes
// Content-Length from the body it is about to write.
func TestResponseBodySize(t *testing.T) {
	tests := []struct {
		name          string
		contentLength int
		payload       fakePayload
		want          float64
		wantKnown     bool
	}{
		{name: "buffered body wins over content length", contentLength: 999999, payload: fakePayload{body: []byte("tiny")}, want: 4, wantKnown: true},
		{name: "content length is all a stream has", contentLength: 42, payload: fakePayload{stream: true}, want: 42, wantKnown: true},
		{name: "buffered body is measured", contentLength: -1, payload: fakePayload{body: []byte("hello")}, want: 5, wantKnown: true},
		{name: "empty body is a known zero", contentLength: 0, payload: fakePayload{}, want: 0, wantKnown: true},
		{name: "stream announcing zero is a known zero", contentLength: 0, payload: fakePayload{stream: true}, want: 0, wantKnown: true},
		{name: "stream of unknown length is undetermined", contentLength: -1, payload: fakePayload{stream: true}, wantKnown: false},
		{name: "identity encoding stream is undetermined", contentLength: -2, payload: fakePayload{stream: true}, wantKnown: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			size, known := responseBodySize(tt.contentLength, tt.payload)
			if known != tt.wantKnown {
				t.Fatalf("expected known=%v, got %v", tt.wantKnown, known)
			}
			if known && size != tt.want {
				t.Fatalf("expected size %v, got %v", tt.want, size)
			}
		})
	}
}

// TestSkipURIsWithoutLeadingSlash pins that an entry is matched against route
// patterns, which Fiber always registers with a leading slash. Requiring the
// caller to supply one would make "hello" a silent no-op.
func TestSkipURIsWithoutLeadingSlash(t *testing.T) {
	app := newAppWithMiddleware(Config{SkipURIs: []string{"hello", "admin/*"}}, "")
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})
	app.Get("/admin/users", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})
	app.Get("/kept", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	for _, path := range []string{"/hello", "/admin/users", "/kept"} {
		get(t, app, path)
	}

	metrics := getMetrics(t, app, "")

	for _, path := range []string{"/hello", "/admin/users"} {
		if strings.Contains(metrics, `path="`+path+`"`) {
			t.Fatalf("expected %s to be skipped, got %q", path, metrics)
		}
	}
	if !strings.Contains(metrics, `path="/kept"`) {
		t.Fatalf("expected /kept to be recorded, got %q", metrics)
	}
}

// TestNewWithoutConfigUsesDefaults exercises the argument-less call, which the
// rest of the suite never takes.
func TestNewWithoutConfigUsesDefaults(t *testing.T) {
	app := fiber.New()
	app.Use(New())
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendString("hi")
	})

	get(t, app, "/hello")

	metrics := getMetrics(t, app, "")

	if !strings.Contains(metrics, `http_requests_total{method="GET",path="/hello",status_code="200"}`) {
		t.Fatalf("expected the default namespace and path label, got %q", metrics)
	}
	if !strings.Contains(metrics, `http_request_duration_seconds_bucket{method="GET",path="/hello",status_code="200",le="0.005"}`) {
		t.Fatalf("expected the default duration buckets, got %q", metrics)
	}
	if !strings.Contains(metrics, "go_goroutines") {
		t.Fatalf("expected the Go collector to be registered by default, got %q", metrics)
	}
}

// TestNewWithoutConfigHonorsConfigDefault ensures package-level defaults such
// as an access-control gate are not discarded by the argument-less call.
func TestNewWithoutConfigHonorsConfigDefault(t *testing.T) {
	original := ConfigDefault
	ConfigDefault.Next = func(fiber.Ctx) bool { return true }
	t.Cleanup(func() { ConfigDefault = original })

	app := fiber.New()
	app.Use(New())
	app.Get("/metrics", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusForbidden)
	})

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/metrics", nil))
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != fiber.StatusForbidden {
		t.Fatalf("expected ConfigDefault.Next to pass the scrape downstream, got status %d", resp.StatusCode)
	}
}

// TestNextFromConfigDefault covers a Config that leaves Next unset: it takes the metrics
// path from ConfigDefault, and so has to take the Next set for it.
func TestNextFromConfigDefault(t *testing.T) {
	original := ConfigDefault
	t.Cleanup(func() { ConfigDefault = original })
	ConfigDefault.Next = func(fiber.Ctx) bool { return true }

	app := newAppWithMiddleware(Config{ServiceName: "billing"}, "")
	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/metrics", nil), noTimeoutConfig)
	if err != nil {
		t.Fatalf("unexpected request error: %v", err)
	}
	if resp.StatusCode != fiber.StatusNotFound {
		t.Fatalf("expected ConfigDefault.Next to skip the middleware, got status %d", resp.StatusCode)
	}
}

// nilRouteCtx reports a match without exposing a route, which DefaultCtx never
// does but a Ctx supplied through fiber.NewWithCustomCtx may.
type nilRouteCtx struct {
	*fiber.DefaultCtx
}

func (*nilRouteCtx) Route() *fiber.Route { return nil }

func newNilRouteApp() *fiber.App {
	return fiber.NewWithCustomCtx(func(app *fiber.App) fiber.CustomCtx {
		return &nilRouteCtx{DefaultCtx: fiber.NewDefaultCtx(app)}
	})
}

// TestMatchedRequestWithoutRouteObeysTrackUnmatched pins that the unmatched label
// is only emitted when asked for. A match the Ctx cannot name is indistinguishable
// from no match, so it follows the same opt-in rather than smuggling a series in.
func TestMatchedRequestWithoutRouteObeysTrackUnmatched(t *testing.T) {
	for _, tracked := range []bool{false, true} {
		t.Run(fmt.Sprintf("tracked=%v", tracked), func(t *testing.T) {
			app := newNilRouteApp()
			app.Use(New(Config{TrackUnmatchedRequests: tracked}))
			app.Get("/hello", func(c fiber.Ctx) error {
				return c.SendStatus(fiber.StatusOK)
			})

			get(t, app, "/hello")

			metrics := getMetrics(t, app, "")
			recorded := strings.Contains(metrics, `path="/__unmatched__"`)
			if recorded != tracked {
				t.Fatalf("expected recorded=%v with TrackUnmatchedRequests=%v, got %q", tracked, tracked, metrics)
			}
		})
	}
}

// TestConstantLabelCollisionPanics pins the middleware's own message for a
// Labels key that shadows a variable label. Left unchecked, client_golang
// rejects the descriptor with a panic naming neither Labels nor the key.
func TestConstantLabelCollisionPanics(t *testing.T) {
	for _, name := range []string{"path", "method", "status_code", "status_class"} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				r := recover()
				if r == nil {
					t.Fatalf("expected a panic for the constant label %q", name)
				}
				if msg := fmt.Sprint(r); !strings.Contains(msg, "constant label") || !strings.Contains(msg, name) {
					t.Fatalf("expected the panic to name the offending constant label, got %v", r)
				}
			}()

			_ = New(Config{Labels: prometheus.Labels{name: "x"}})
		})
	}
}

// TestInvalidStatusClassPanics covers a typo in SkipStatusClasses, which would
// otherwise sit in the filter matching nothing while the operator believes the
// class is excluded.
func TestInvalidStatusClassPanics(t *testing.T) {
	for _, class := range []string{"4x", "400", "6xx", "xx"} {
		t.Run(class, func(t *testing.T) {
			expectNewPanic(t, Config{SkipStatusClasses: []string{class}}, "status class")
		})
	}
}

// TestValidStatusClassesAreAccepted guards the validation against rejecting the
// documented spellings, including the padding and casing it normalizes away.
func TestValidStatusClassesAreAccepted(t *testing.T) {
	_ = New(Config{SkipStatusClasses: []string{"1xx", "2xx", "3xx", " 4XX ", "5Xx"}})
}

// TestBlankSkipURIIsIgnored covers the shape an unset environment variable
// takes after strings.Split: a single empty entry, which would normalize to "/"
// and silently drop the root route from every metric.
func TestBlankSkipURIIsIgnored(t *testing.T) {
	app := newAppWithMiddleware(Config{SkipURIs: []string{"", "   "}}, "")
	app.Get("/", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	get(t, app, "/")

	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, `http_requests_total{method="GET",path="/",status_code="200"}`) {
		t.Fatalf("expected the root route to stay instrumented, got %q", metrics)
	}
}

// TestExplicitRootSkipURI is the counterpart: asking for "/" still works.
func TestExplicitRootSkipURI(t *testing.T) {
	app := newAppWithMiddleware(Config{SkipURIs: []string{"/"}}, "")
	app.Get("/", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	get(t, app, "/")

	metrics := getMetrics(t, app, "")
	if strings.Contains(metrics, `path="/"`) {
		t.Fatalf("expected the root route to be skipped, got %q", metrics)
	}
}

// TestMetricsTimeoutServesScrape exercises the promhttp timeout path, which
// wraps the handler in http.TimeoutHandler and so runs it on its own goroutine.
func TestMetricsTimeoutServesScrape(t *testing.T) {
	app := newAppWithMiddleware(Config{MetricsTimeout: 5 * time.Second}, "")
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	get(t, app, "/hello")

	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, `http_requests_total{method="GET",path="/hello",status_code="200"}`) {
		t.Fatalf("expected the scrape to be served under a timeout, got %q", metrics)
	}
}

// blockingGatherer holds a scrape inside Gather until it is released, so a
// second scrape can be made to arrive while the first is still in flight.
type blockingGatherer struct {
	prometheus.Gatherer
	entered  chan struct{}
	release  chan struct{}
	finished chan struct{}
}

func (g *blockingGatherer) Gather() ([]*dto.MetricFamily, error) {
	g.entered <- struct{}{}
	<-g.release
	families, err := g.Gatherer.Gather()
	if g.finished != nil {
		g.finished <- struct{}{}
	}
	return families, err
}

// TestMetricsMaxRequestsInFlightRejectsExcess pins that the promhttp limiter is
// wired up: with one slot taken, the next scrape is turned away rather than
// queued behind it.
func TestMetricsMaxRequestsInFlightRejectsExcess(t *testing.T) {
	registry := prometheus.NewRegistry()
	// Buffered and released through Cleanup: should the limiter ever stop reaching
	// promhttp, the second scrape enters Gather too and must not block forever on a
	// send nobody reads - a hung test says nothing, a failing one says everything.
	gatherer := &blockingGatherer{
		Gatherer: registry,
		entered:  make(chan struct{}, 2),
		release:  make(chan struct{}),
	}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(gatherer.release) }) }
	t.Cleanup(release)

	app := newAppWithMiddleware(Config{
		Registerer:                 registry,
		Gatherer:                   gatherer,
		MetricsMaxRequestsInFlight: 1,
	}, "")

	firstDone := make(chan int, 1)
	go func() {
		resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/metrics", nil), noTimeoutConfig)
		if err != nil {
			firstDone <- 0
			return
		}
		firstDone <- resp.StatusCode
	}()

	<-gatherer.entered

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/metrics", nil), fiber.TestConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("the second scrape was not turned away: %v", err)
	}
	if resp.StatusCode != fiber.StatusServiceUnavailable {
		t.Fatalf("expected status 503 while the only slot is taken, got %d", resp.StatusCode)
	}

	release()
	if status := <-firstDone; status != fiber.StatusOK {
		t.Fatalf("expected the first scrape to succeed, got %d", status)
	}
}

func TestDetachRequestDropsContext(t *testing.T) {
	type key struct{}
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req = req.WithContext(context.WithValue(req.Context(), key{}, "recycled"))

	var seen context.Context
	handler := detachRequest(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seen = r.Context()
	}))
	handler.ServeHTTP(httptest.NewRecorder(), req)

	if seen == nil {
		t.Fatal("expected the wrapped handler to run")
	}
	if value := seen.Value(key{}); value != nil {
		t.Fatalf("expected a context detached from the request's, got one that reads %v from it", value)
	}
}

// TestDetachRequestCopiesHeader covers the wrapper that keeps a promhttp
// goroutine outliving the Fiber handler from reading recycled buffers.
func TestDetachRequestCopiesHeader(t *testing.T) {
	var seen *http.Request
	handler := detachRequest(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seen = r
	}))

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("Accept", "text/plain")
	req.Header.Add("Accept-Encoding", "gzip")
	req.Header.Add("Accept-Encoding", "zstd")
	original := req.Header

	handler.ServeHTTP(httptest.NewRecorder(), req)

	if seen == nil {
		t.Fatal("expected the wrapped handler to run")
	}
	if len(seen.Header) != len(original) {
		t.Fatalf("expected %d header names, got %d", len(original), len(seen.Header))
	}
	for name, values := range original {
		got := seen.Header[name]
		if len(got) != len(values) {
			t.Fatalf("expected %d values for %s, got %d", len(values), name, len(got))
		}
		for i, value := range values {
			if got[i] != value {
				t.Fatalf("expected %s[%d] to be %q, got %q", name, i, value, got[i])
			}
			// Equality alone would survive dropping the clones, since the values are copied
			// into a fresh slice either way. The point is that the bytes behind each string
			// are new too, so the backing arrays are what this compares.
			if unsafe.StringData(got[i]) == unsafe.StringData(value) {
				t.Fatalf("expected %s[%d] to be backed by a fresh allocation", name, i)
			}
		}
	}

	// Names alias too: the adaptor passes a name already in canonical form
	// straight through, so they are cloned on the same grounds as the values.
	for name := range original {
		var detached string
		for candidate := range seen.Header {
			if candidate == name {
				detached = candidate
			}
		}
		if detached == "" {
			t.Fatalf("expected the header name %q to survive", name)
		}
		if unsafe.StringData(detached) == unsafe.StringData(name) {
			t.Fatalf("expected the name %q to be backed by a fresh allocation", name)
		}
	}
}

// TestPanicWithDownstreamRecoverIsRecorded pins the mounting order the New doc
// prescribes: recovering downstream turns the panic into an error return the
// middleware can attribute, so the 500 the client received is not invisible.
func TestPanicWithDownstreamRecoverIsRecorded(t *testing.T) {
	app := newAppWithMiddleware(Config{}, "")
	app.Use(recoverer.New())
	app.Get("/boom", func(fiber.Ctx) error {
		panic("boom")
	})

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/boom", nil), noTimeoutConfig)
	if err != nil {
		t.Fatalf("unexpected request error: %v", err)
	}
	if resp.StatusCode != fiber.StatusInternalServerError {
		t.Fatalf("expected status 500, got %d", resp.StatusCode)
	}

	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, `http_requests_total{method="GET",path="/boom",status_code="500"}`) {
		t.Fatalf("expected the panic-induced 500 to be recorded, got %q", metrics)
	}
}

// TestBlankSkipStatusClassIsIgnored matches the tolerance SkipURIs has for the
// entry an unset environment variable produces: an empty setting must not stop
// the process from booting.
func TestBlankSkipStatusClassIsIgnored(t *testing.T) {
	app := newAppWithMiddleware(Config{SkipStatusClasses: []string{"", "  "}}, "")
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	get(t, app, "/hello")

	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, `path="/hello"`) {
		t.Fatalf("expected a blank class to filter nothing, got %q", metrics)
	}
}

// TestSkipURIsTrimsWhitespace covers the other half of splitting a setting on
// ",": the entries after the first carry a leading space, which would otherwise
// land behind the slash the middleware prepends and match no route.
func TestSkipURIsTrimsWhitespace(t *testing.T) {
	app := newAppWithMiddleware(Config{SkipURIs: strings.Split("/health, /ping", ",")}, "")
	for _, path := range []string{"/health", "/ping"} {
		app.Get(path, func(c fiber.Ctx) error {
			return c.SendStatus(fiber.StatusOK)
		})
	}

	for _, path := range []string{"/health", "/ping"} {
		get(t, app, path)
	}

	metrics := getMetrics(t, app, "")
	if strings.Contains(metrics, "http_requests_total") {
		t.Fatalf("expected both padded entries to be skipped, got %q", metrics)
	}
}

// TestUnknownStatusClassIsFilterable covers a response outside 1xx-5xx, whose
// class statusClass reports as "unknown" - the one class an operator is most
// likely to want gone.
func TestUnknownStatusClassIsFilterable(t *testing.T) {
	for _, filtered := range []bool{false, true} {
		t.Run(fmt.Sprintf("filtered=%v", filtered), func(t *testing.T) {
			cfg := Config{}
			if filtered {
				cfg.SkipStatusClasses = []string{"unknown"}
			}

			app := newAppWithMiddleware(cfg, "")
			app.Get("/odd", func(c fiber.Ctx) error {
				return c.Status(999).SendString("odd")
			})

			get(t, app, "/odd")

			metrics := getMetrics(t, app, "")
			recorded := strings.Contains(metrics, `status_class="unknown"`)
			if recorded == filtered {
				t.Fatalf("expected recorded=%v with the class filtered=%v, got %q", !filtered, filtered, metrics)
			}
		})
	}
}

// TestUnknownDisabledMetricPanics covers a mistyped family name, which would
// otherwise disable nothing while the operator waits for a cardinality drop.
func TestUnknownDisabledMetricPanics(t *testing.T) {
	expectNewPanic(t, Config{DisabledMetrics: []Metric{"request_duration"}}, "unknown metric")
}

// TestInvalidSkipStatusCodePanics covers a code that is not three digits, which
// no response could ever carry.
func TestInvalidSkipStatusCodePanics(t *testing.T) {
	for _, code := range []int{0, 99, 4040, -404} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			expectNewPanic(t, Config{SkipStatusCodes: []int{code}}, "status code")
		})
	}
}

// TestRejectedConfigLeavesRegistryClean pins that validation happens before the
// first Register call. Registering half the families and then rejecting the config
// would leave the corrected retry failing on a duplicate registration instead.
func TestRejectedConfigLeavesRegistryClean(t *testing.T) {
	registry := prometheus.NewRegistry()

	rejected := []Config{
		{SkipStatusClasses: []string{"4x"}},
		{SkipStatusCodes: []int{4040}},
		{DisabledMetrics: []Metric{"nope"}},
		{Labels: prometheus.Labels{"path": "x"}},
		{DynamicLabels: map[string]func(fiber.Ctx) string{"method": func(fiber.Ctx) string { return "x" }}},
	}

	for i, cfg := range rejected {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("expected the invalid config to be rejected")
				}
			}()

			cfg.Registerer = registry
			cfg.Gatherer = registry
			_ = New(cfg)
		})
	}

	// Untouched means empty, not merely free of the metric families: the runtime
	// collectors go through registerCollector, which swallows AlreadyRegistered, so a
	// retry would succeed even with them left behind by a config that never worked.
	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("gathering after the rejected configs: %v", err)
	}
	if len(families) != 0 {
		names := make([]string, 0, len(families))
		for _, family := range families {
			names = append(names, family.GetName())
		}
		t.Fatalf("expected the registry to be untouched, got %v", names)
	}

	// So the corrected config registers cleanly rather than dying on a duplicate.
	app := fiber.New()
	app.Use(New(Config{Registerer: registry, Gatherer: registry}))
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	get(t, app, "/hello")

	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, `http_requests_total{method="GET",path="/hello",status_code="200"}`) {
		t.Fatalf("expected the corrected config to register cleanly, got %q", metrics)
	}
}

// TestMetricsTimeoutBoundsScrape pins that the configured timeout reaches promhttp.
// Without it a gatherer stuck on a slow collector holds the handler - and its
// in-flight slot - indefinitely, which is the pile-up the option prevents.
func TestMetricsTimeoutBoundsScrape(t *testing.T) {
	registry := prometheus.NewRegistry()
	// MetricsTimeout runs the gather on its own goroutine and answers 503 without
	// it, so the test waits for that straggler: it calls registry.Gather, which
	// reads the process-global model.NameValidationScheme later tests write.
	gatherer := &blockingGatherer{
		Gatherer: registry,
		entered:  make(chan struct{}, 1),
		release:  make(chan struct{}),
		finished: make(chan struct{}, 1),
	}
	t.Cleanup(func() {
		close(gatherer.release)
		<-gatherer.finished
	})

	app := newAppWithMiddleware(Config{
		Registerer:     registry,
		Gatherer:       gatherer,
		MetricsTimeout: 50 * time.Millisecond,
	}, "")

	// A bounded wait, well clear of the 50ms deadline: should the timeout stop
	// reaching promhttp, the gather never returns and this has to fail rather
	// than hang the suite.
	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/metrics", nil), fiber.TestConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("the scrape was not bounded by MetricsTimeout: %v", err)
	}
	if resp.StatusCode != fiber.StatusServiceUnavailable {
		t.Fatalf("expected status 503 once the deadline fires, got %d", resp.StatusCode)
	}
}

// TestScrapeHandlerDetachesOnlyWithTimeout pins the wiring, not just the
// wrapper: detachRequest replaces the request's header in place, so whether the
// scrape handler was built with it is visible from the caller's own request.
func TestScrapeHandlerDetachesOnlyWithTimeout(t *testing.T) {
	for _, timeout := range []time.Duration{0, time.Minute} {
		t.Run(timeout.String(), func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
			req.Header.Set("Accept", "text/plain")
			before := req.Header["Accept"][0]

			newScrapeHandler(Config{MetricsTimeout: timeout}, prometheus.NewRegistry()).
				ServeHTTP(httptest.NewRecorder(), req)

			after := req.Header["Accept"][0]
			detached := unsafe.StringData(after) != unsafe.StringData(before)
			if detached != (timeout > 0) {
				t.Fatalf("expected detached=%v with MetricsTimeout=%s", timeout > 0, timeout)
			}
		})
	}
}

// dialRaw serves app on an in-memory listener and returns a function that sends
// a raw request over one keep-alive connection and returns the response status.
func dialRaw(t *testing.T, app *fiber.App) func(request string) int {
	t.Helper()

	ln := fasthttputil.NewInmemoryListener()
	served := make(chan error, 1)
	go func() {
		served <- app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true})
	}()
	t.Cleanup(func() {
		if err := app.Shutdown(); err != nil {
			t.Errorf("shutting down: %v", err)
		}
		<-served
	})

	conn, err := ln.Dial()
	if err != nil {
		t.Fatalf("dialing: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	reader := bufio.NewReader(conn)

	return func(request string) int {
		t.Helper()

		if _, err := io.WriteString(conn, request); err != nil {
			t.Fatalf("writing the request: %v", err)
		}
		resp, err := http.ReadResponse(reader, nil)
		if err != nil {
			t.Fatalf("reading the response: %v", err)
		}
		if _, err := io.Copy(io.Discard, resp.Body); err != nil {
			t.Fatalf("reading the response body: %v", err)
		}
		if err := resp.Body.Close(); err != nil {
			t.Fatalf("closing the response body: %v", err)
		}
		return resp.StatusCode
	}
}

// lineLogger hands each line promhttp logs to a test waiting for it.
type lineLogger chan string

func (l lineLogger) Println(v ...any) {
	l <- fmt.Sprint(v...)
}

// TestTimedOutScrapeKeepsItsOwnFilter covers the gather a MetricsTimeout 503 leaves
// running: it reads name[] only once Gather returns, by which time the connection
// has parsed the next request line into the buffer the adaptor built the URL from.
func TestTimedOutScrapeKeepsItsOwnFilter(t *testing.T) {
	registry := prometheus.NewRegistry()
	registry.MustRegister(prometheus.NewGauge(prometheus.GaugeOpts{Name: "scrape_filter_target"}))
	release := make(chan struct{})
	registry.MustRegister(prometheus.NewGauge(prometheus.GaugeOpts{Name: "scrape_filter_other"}))
	logged := make(lineLogger, 4)

	app := fiber.New()
	app.Use(New(Config{
		Registerer:      registry,
		Gatherer:        &blockingGatherer{Gatherer: registry, entered: make(chan struct{}, 1), release: release},
		MetricsTimeout:  50 * time.Millisecond,
		MetricsErrorLog: logged,
		// One encode error per family, so the log counts what the filter selected.
		MetricsErrorHandling: promhttp.ContinueOnError,
	}))
	app.Get("/healthz", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	send := dialRaw(t, app)
	if status := send("GET /metrics?name[]=scrape_filter_target HTTP/1.1\r\nHost: example.com\r\n\r\n"); status != fiber.StatusServiceUnavailable {
		t.Fatalf("expected the scrape to time out with 503, got %d", status)
	}
	// Same offsets and length, so a URL still aliasing the line reads exactly this filter.
	if status := send("GET /healthz?name[]=scrape_filter_absent HTTP/1.1\r\nHost: example.com\r\n\r\n"); status != fiber.StatusOK {
		t.Fatalf("expected 200, got %d", status)
	}

	close(release)
	// Encoding into the timed-out response fails, so the log shows what the filter selected.
	select {
	case line := <-logged:
		if !strings.Contains(line, http.ErrHandlerTimeout.Error()) {
			t.Fatalf("expected the encode error of the timed-out response, got %q", line)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("expected the scrape to encode the family its own name[] selected")
	}
	select {
	case line := <-logged:
		t.Fatalf("expected only the selected family to be encoded, got another encode error %q", line)
	case <-time.After(200 * time.Millisecond):
	}
}

// TestBucketsAreCopiedFromConfig pins the defensive copy: client_golang aliases
// the slice it is handed into the live histogram, so a caller reusing its own
// slice would otherwise reshape an already-registered metric.
func TestBucketsAreCopiedFromConfig(t *testing.T) {
	buckets := []float64{1, 2, 3}

	app := newAppWithMiddleware(Config{
		RequestDurationBuckets: buckets,
		DisabledMetrics:        []Metric{MetricRequestSize, MetricResponseSize},
	}, "")
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	// Mutating the caller's slice must not reach the registered histogram.
	buckets[0] = 1000

	get(t, app, "/hello")

	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, `http_request_duration_seconds_bucket{method="GET",path="/hello",status_code="200",le="1"}`) {
		t.Fatalf("expected the bucket bounds configured at startup, got %q", metrics)
	}
	if strings.Contains(metrics, `le="1000"`) {
		t.Fatalf("expected the caller's mutation not to reshape the histogram, got %q", metrics)
	}
}

// TestUnmatchedRouteLabelIsTakenAsGiven pins the documented contract that,
// unlike MetricsPath, the label is used verbatim - normalizing it would rename a
// live series and break every dashboard keyed on it.
func TestUnmatchedRouteLabelIsTakenAsGiven(t *testing.T) {
	app := newAppWithMiddleware(Config{
		TrackUnmatchedRequests: true,
		UnmatchedRouteLabel:    "unmatched",
	}, "")

	get(t, app, "/nothing/here")

	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, `path="unmatched"`) {
		t.Fatalf("expected the label to be used verbatim, got %q", metrics)
	}
}

// TestMetricsPathHasOneSpelling covers a Next that compares c.Path() with MetricsPath: the
// page must not be served under a path such a gate does not know.
func TestMetricsPathHasOneSpelling(t *testing.T) {
	for _, metricsPath := range []string{"/metrics", "/metrics/"} {
		app := fiber.New(fiber.Config{UnescapePath: true})
		app.Use(New(Config{MetricsPath: metricsPath, Next: func(c fiber.Ctx) bool {
			return c.Path() == metricsPath && c.Query("token") == ""
		}}))
		_ = getMetrics(t, app, metricsPath+"?token=monitoring")

		for _, target := range []string{"/metrics", "/metrics/", "/metrics/.", "/metrics/x/..", "/metrics%2F"} {
			resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, target, nil), noTimeoutConfig)
			if err != nil {
				t.Fatalf("unexpected request error: %v", err)
			}
			if resp.StatusCode != fiber.StatusNotFound {
				t.Errorf("MetricsPath %s: expected no page for %s without the token, got %d", metricsPath, target, resp.StatusCode)
			}
		}
	}
}

// TestDisableExemplarsSkipsContextRead covers the opt-out for applications with
// no tracing middleware, which otherwise pay a context install and clear per
// request for exemplars that can never be produced.
func TestDisableExemplarsSkipsContextRead(t *testing.T) {
	prev := otel.GetTracerProvider()
	tp := tracesdk.NewTracerProvider(tracesdk.WithSampler(tracesdk.AlwaysSample()))
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		otel.SetTracerProvider(prev)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := tp.Shutdown(ctx); err != nil {
			t.Fatalf("shutting down tracer provider: %v", err)
		}
	})

	tracer := otel.Tracer("test")

	app := fiber.New()
	handler := New(Config{DisableExemplars: true, EnableOpenMetrics: true})

	app.Use(func(c fiber.Ctx) error {
		ctxWithSpan, span := tracer.Start(c.Context(), "test-request")
		defer span.End()
		c.SetContext(ctxWithSpan)
		return handler(c)
	})

	app.Get("/traced", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	get(t, app, "/traced")

	metricsReq := httptest.NewRequest(fiber.MethodGet, "/metrics", nil)
	metricsReq.Header.Set("Accept", openMetricsAccept)
	metricsResp, err := app.Test(metricsReq, noTimeoutConfig)
	if err != nil {
		t.Fatalf("fetching metrics: %v", err)
	}
	body, err := io.ReadAll(metricsResp.Body)
	if err != nil {
		t.Fatalf("reading metrics body: %v", err)
	}
	metrics := string(body)
	if !strings.Contains(metrics, `path="/traced"`) {
		t.Fatalf("expected the request to still be recorded, got %q", metrics)
	}
	if strings.Contains(metrics, "traceID=") {
		t.Fatalf("expected no exemplar with DisableExemplars set, got %q", metrics)
	}
}

// TestTypedNilRegistryPanics covers a nil *prometheus.Registry handed over as a
// non-nil interface, which would otherwise die on a nil dereference inside
// client_golang rather than at the boundary that can name the field.
func TestTypedNilRegistryPanics(t *testing.T) {
	var registry *prometheus.Registry

	for name, cfg := range map[string]Config{
		"registerer": {Registerer: registry},
		"gatherer":   {Gatherer: registry},
	} {
		t.Run(name, func(t *testing.T) {
			expectNewPanic(t, cfg, "typed nil")
		})
	}
}

// TestInvalidBucketsPanicAtStartup covers bounds client_golang only checks inside
// newHistogram, called lazily on the first observation - so an unvalidated slice
// panics per request from the connection goroutine, past any prescribed recover.
func TestInvalidBucketsPanicAtStartup(t *testing.T) {
	nan := math.NaN()

	for name, cfg := range map[string]Config{
		"duplicate duration bound": {RequestDurationBuckets: []float64{1, 1}},
		"descending request size":  {RequestSizeBuckets: []float64{2, 1}},
		"descending response size": {ResponseSizeBuckets: []float64{100, 50, 200}},
		"nan":                      {RequestDurationBuckets: []float64{1, nan, 3}},
	} {
		t.Run(name, func(t *testing.T) {
			expectNewPanic(t, cfg, "prometheus middleware:")
		})
	}
}

// TestValidBucketShapesAreAccepted guards the validation against rejecting what
// client_golang allows, including a trailing +Inf and the empty slice that drops
// the classic buckets.
func TestValidBucketShapesAreAccepted(t *testing.T) {
	_ = New(Config{
		RequestDurationBuckets:      []float64{0.5, 1, math.Inf(1)},
		RequestSizeBuckets:          []float64{},
		ResponseSizeBuckets:         []float64{1},
		NativeHistogramBucketFactor: 1.1,
	})
}

// TestReservedHistogramLabelPanics covers "le", which Prometheus keeps for bucket
// bounds. Counters and gauges accept it, and NewHistogramVec only builds the Desc,
// so without the check the rejection surfaces on the first request.
func TestReservedHistogramLabelPanics(t *testing.T) {
	for name, cfg := range map[string]Config{
		"constant": {Labels: prometheus.Labels{"le": "x"}},
		"dynamic":  {DynamicLabels: map[string]func(fiber.Ctx) string{"le": func(fiber.Ctx) string { return "x" }}},
	} {
		t.Run(name, func(t *testing.T) {
			expectNewPanic(t, cfg, "reserved label")
		})
	}
}

// TestEmptyBucketsStayEmpty pins the nil-versus-empty distinction Config makes
// load-bearing: nil selects the defaults, an empty non-nil slice drops the classic
// buckets. A clone flattening one into the other would merge the two spellings.
func TestEmptyBucketsStayEmpty(t *testing.T) {
	cfg := configDefault(Config{RequestDurationBuckets: []float64{}})
	if cfg.RequestDurationBuckets == nil {
		t.Fatal("expected an empty non-nil slice to survive the copy")
	}
	if len(cfg.RequestDurationBuckets) != 0 {
		t.Fatalf("expected no bounds, got %v", cfg.RequestDurationBuckets)
	}

	if cfg := configDefault(Config{}); len(cfg.RequestDurationBuckets) != len(defaultRequestDurationBuckets) {
		t.Fatalf("expected nil to select the defaults, got %v", cfg.RequestDurationBuckets)
	}
}

// TestInvalidUnmatchedRouteLabelPanics covers the one label value the middleware
// supplies that client_golang never sees at startup: it only reaches
// WithLabelValues, on the first unmatched request.
func TestInvalidUnmatchedRouteLabelPanics(t *testing.T) {
	expectNewPanic(t, Config{TrackUnmatchedRequests: true, UnmatchedRouteLabel: "bad-\xff\xfe"}, "UnmatchedRouteLabel")
}

// TestPanickingDynamicLabelDropsSample pins that instrumentation cannot take the
// request down. These run after the chain has unwound, past any recover the
// application mounted, so an unguarded panic would reach the connection goroutine.
func TestPanickingDynamicLabelDropsSample(t *testing.T) {
	app := newAppWithMiddleware(Config{
		DynamicLabels: map[string]func(fiber.Ctx) string{
			"tenant": func(c fiber.Ctx) string {
				// The shape Config invites: a local the handler may not have set.
				return c.Locals("tenant").(string)
			},
		},
	}, "")
	app.Get("/tenanted", func(c fiber.Ctx) error {
		return c.SendString("ok")
	})
	app.Get("/set", func(c fiber.Ctx) error {
		c.Locals("tenant", "acme")
		return c.SendString("ok")
	})

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/tenanted", nil), noTimeoutConfig)
	if err != nil {
		t.Fatalf("the panicking label function reached the connection: %v", err)
	}
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("expected the response to be unaffected, got %d", resp.StatusCode)
	}

	get(t, app, "/set")

	metrics := getMetrics(t, app, "")
	if strings.Contains(metrics, `path="/tenanted"`) {
		t.Fatalf("expected the sample to be dropped, got %q", metrics)
	}
	if !strings.Contains(metrics, `tenant="acme"`) {
		t.Fatalf("expected the working route to still be recorded, got %q", metrics)
	}
}

// TestHeadResponseRecordsNoPayload covers the body Fiber generates for a HEAD by
// running the GET handler and fasthttp then discards: no payload bytes reach the
// client, so counting them would overstate egress for anything polled with HEAD.
func TestHeadResponseRecordsNoPayload(t *testing.T) {
	app := newAppWithMiddleware(Config{}, "")
	app.Get("/big", func(c fiber.Ctx) error {
		return c.SendString(strings.Repeat("b", 4096))
	})

	if _, err := app.Test(httptest.NewRequest(fiber.MethodHead, "/big", nil), noTimeoutConfig); err != nil {
		t.Fatalf("unexpected request error: %v", err)
	}

	metrics := getMetrics(t, app, "")
	if size := gaugeValue(t, metrics, `http_response_size_bytes_sum{method="HEAD",path="/big",status_code="200"}`); size != 0 {
		t.Fatalf("expected a HEAD response to record no payload, got %v", size)
	}
}

// TestSyntheticRouteIsNotARoutePattern covers the Route DefaultCtx substitutes
// when it has none to report: it carries the raw request path, so taking it at
// face value would put one series per distinct URL in the registry.
func TestSyntheticRouteIsNotARoutePattern(t *testing.T) {
	app := fiber.NewWithCustomCtx(func(app *fiber.App) fiber.CustomCtx {
		return &syntheticRouteCtx{DefaultCtx: fiber.NewDefaultCtx(app)}
	})
	app.Use(New(Config{TrackUnmatchedRequests: true}))
	app.Get("/user/:id", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	for _, id := range []string{"42", "1337"} {
		get(t, app, "/user/"+id)
	}

	metrics := getMetrics(t, app, "")
	for _, id := range []string{"42", "1337"} {
		if strings.Contains(metrics, `path="/user/`+id+`"`) {
			t.Fatalf("expected no series for the raw request path, got %q", metrics)
		}
	}
	if !strings.Contains(metrics, `path="/__unmatched__"`) {
		t.Fatalf("expected the requests to count as unmatched, got %q", metrics)
	}
}

// syntheticRouteCtx reports the Route that DefaultCtx builds when it has none:
// the raw request path, with no handlers.
type syntheticRouteCtx struct {
	*fiber.DefaultCtx
}

func (c *syntheticRouteCtx) Route() *fiber.Route {
	return &fiber.Route{Path: c.Path(), Method: c.Method()}
}

// TestDisabledFamilyBucketsAreStillValidated pins that bad bounds are rejected
// whatever is disabled. Skipping them would defer the failure to the day someone
// drops that family from DisabledMetrics, over a slice they never touched.
func TestDisabledFamilyBucketsAreStillValidated(t *testing.T) {
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("expected the bounds to be rejected even though the family is off")
		}
		if msg := fmt.Sprint(r); !strings.Contains(msg, "RequestSizeBuckets") {
			t.Fatalf("expected the panic to name the field, got %v", r)
		}
	}()

	_ = New(Config{
		DisabledMetrics:    []Metric{MetricRequestSize, MetricResponseSize},
		RequestSizeBuckets: []float64{2, 1},
	})
}

// failingGatherer stands in for a registry where one collector errors while the
// rest gather fine, which is what separates the two error-handling modes:
// promhttp answers 500 either way when nothing at all was gathered.
type failingGatherer struct {
	prometheus.Gatherer
}

func (g failingGatherer) Gather() ([]*dto.MetricFamily, error) {
	families, _ := g.Gatherer.Gather()
	return families, errors.New("gather exploded")
}

// recordingLogger captures what promhttp reports, which is otherwise silent.
type recordingLogger struct {
	mu    sync.Mutex
	lines []string
}

func (l *recordingLogger) Println(v ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprint(v...))
}

func (l *recordingLogger) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.lines)
}

// TestMetricsErrorLogReceivesGatherErrors pins that the logger reaches promhttp;
// without it a failing collector is silent forever.
func TestMetricsErrorLogReceivesGatherErrors(t *testing.T) {
	logger := &recordingLogger{}
	registry := prometheus.NewRegistry()

	app := newAppWithMiddleware(Config{
		Registerer:      registry,
		Gatherer:        failingGatherer{Gatherer: registry},
		MetricsErrorLog: logger,
	}, "")

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/metrics", nil), noTimeoutConfig)
	if err != nil {
		t.Fatalf("fetching metrics: %v", err)
	}
	if resp.StatusCode != fiber.StatusInternalServerError {
		t.Fatalf("expected the default HTTPErrorOnError to answer 500, got %d", resp.StatusCode)
	}
	if logger.count() == 0 {
		t.Fatal("expected the gather error to reach MetricsErrorLog")
	}
}

// TestMetricsErrorHandlingContinuesOnError pins the other half: the handling
// mode decides what the scraper sees.
func TestMetricsErrorHandlingContinuesOnError(t *testing.T) {
	registry := prometheus.NewRegistry()

	app := newAppWithMiddleware(Config{
		Registerer:           registry,
		Gatherer:             failingGatherer{Gatherer: registry},
		MetricsErrorHandling: promhttp.ContinueOnError,
	}, "")

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/metrics", nil), noTimeoutConfig)
	if err != nil {
		t.Fatalf("fetching metrics: %v", err)
	}
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("expected ContinueOnError to still answer 200, got %d", resp.StatusCode)
	}
}

// TestBodylessResponsesRecordNoPayload covers the statuses RFC 9110 forbids a body
// on. Handlers are free to write one and fasthttp drops it, so counting those
// bytes overstates egress for a cache-fronted app serving mostly 304s.
func TestBodylessResponsesRecordNoPayload(t *testing.T) {
	app := newAppWithMiddleware(Config{}, "")
	for _, status := range []int{fiber.StatusContinue, fiber.StatusNoContent, fiber.StatusResetContent, fiber.StatusNotModified} {
		app.Get("/"+strconv.Itoa(status), func(c fiber.Ctx) error {
			return c.Status(status).SendString(strings.Repeat("b", 4096))
		})
	}
	app.Get("/ok", func(c fiber.Ctx) error {
		return c.SendString(strings.Repeat("b", 4096))
	})

	for _, path := range []string{"/100", "/204", "/205", "/304", "/ok"} {
		get(t, app, path)
	}

	metrics := getMetrics(t, app, "")
	for _, c := range []struct {
		path   string
		status string
	}{{"/100", "100"}, {"/204", "204"}, {"/205", "205"}, {"/304", "304"}} {
		series := `http_response_size_bytes_sum{method="GET",path="` + c.path + `",status_code="` + c.status + `"}`
		if size := gaugeValue(t, metrics, series); size != 0 {
			t.Fatalf("expected %s to record no payload, got %v", c.path, size)
		}
	}

	// The positive control: an ordinary response still records its body.
	if size := gaugeValue(t, metrics, `http_response_size_bytes_sum{method="GET",path="/ok",status_code="200"}`); size != 4096 {
		t.Fatalf("expected the ordinary response to record 4096, got %v", size)
	}
}

// TestStaleContentLengthDoesNotInflateSize covers a header left behind by a
// body-rewriting handler. fasthttp recomputes Content-Length from the body it
// writes, so the buffer is what the client receives.
func TestStaleContentLengthDoesNotInflateSize(t *testing.T) {
	app := newAppWithMiddleware(Config{}, "")
	app.Get("/stale", func(c fiber.Ctx) error {
		c.Set(fiber.HeaderContentLength, "999999")
		return c.SendString("tiny")
	})

	get(t, app, "/stale")

	metrics := getMetrics(t, app, "")
	if size := gaugeValue(t, metrics, `http_response_size_bytes_sum{method="GET",path="/stale",status_code="200"}`); size != 4 {
		t.Fatalf("expected the buffered body to be measured, got %v", size)
	}
}

// TestInvalidConstantLabelValuePanicsBeforeRegistration pins that a bad label value
// is caught at the boundary rather than by client_golang, which would reject it
// only once the first family was built - after the collectors were registered.
func TestInvalidConstantLabelValuePanicsBeforeRegistration(t *testing.T) {
	for name, cfg := range map[string]Config{
		"service name": {ServiceName: "svc-\xff"},
		"labels":       {Labels: prometheus.Labels{"zone": "eu-\xff"}},
	} {
		t.Run(name, func(t *testing.T) {
			registry := prometheus.NewRegistry()
			cfg.Registerer = registry
			cfg.Gatherer = registry

			func() {
				expectNewPanic(t, cfg, "not valid UTF-8")
			}()

			requireEmptyRegistry(t, registry)
		})
	}
}

// TestTypedNilErrorLogPanics covers a nil *log.Logger in the interface, which
// promhttp tests against nil, passes, and then dereferences the first time a
// gather fails - long after the process started.
func TestTypedNilErrorLogPanics(t *testing.T) {
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("expected a panic for a typed nil logger")
		}
		if msg := fmt.Sprint(r); !strings.Contains(msg, "MetricsErrorLog") {
			t.Fatalf("expected the panic to name the field, got %v", r)
		}
	}()

	var logger *log.Logger
	_ = New(Config{MetricsErrorLog: logger})
}

// TestInvalidRoutePatternIsSanitised covers the last label value that reached
// Prometheus unchecked. A pattern is registration-time data, but one built from
// external config can hold raw bytes, and the panic lands on the connection.
func TestInvalidRoutePatternIsSanitised(t *testing.T) {
	// UnescapePath is what turns a percent-escaped request into the raw bytes
	// the pattern was registered with.
	app := fiber.New(fiber.Config{UnescapePath: true})
	app.Use(New(Config{}))
	app.Get("/caf\xe9", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/caf%E9", nil), noTimeoutConfig)
	if err != nil {
		t.Fatalf("the invalid route pattern reached the connection: %v", err)
	}
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("expected the response to be unaffected, got %d", resp.StatusCode)
	}

	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, "�") {
		t.Fatalf("expected the pattern to be recorded with a replacement rune, got %q", metrics)
	}
}

// TestInvalidNamesPanicBeforeRegistration covers the config shapes client_golang
// rejects while building a descriptor, which is after the runtime collectors
// have gone into a caller-supplied registry.
func TestInvalidNamesPanicBeforeRegistration(t *testing.T) {
	for name, cfg := range map[string]Config{
		"empty label name":     {Labels: prometheus.Labels{"": "x"}},
		"invalid label name":   {Labels: prometheus.Labels{"zone-\xff": "x"}},
		"empty dynamic name":   {DynamicLabels: map[string]func(fiber.Ctx) string{"": func(fiber.Ctx) string { return "x" }}},
		"invalid dynamic name": {DynamicLabels: map[string]func(fiber.Ctx) string{"z-\xff": func(fiber.Ctx) string { return "x" }}},
		"invalid namespace":    {Namespace: "ns-\xff"},
		"invalid subsystem":    {Subsystem: "sub-\xff"},
	} {
		t.Run(name, func(t *testing.T) {
			registry := prometheus.NewRegistry()
			cfg.Registerer = registry
			cfg.Gatherer = registry

			func() {
				defer func() {
					if recover() == nil {
						t.Fatal("expected the invalid config to be rejected")
					}
				}()

				_ = New(cfg)
			}()

			requireEmptyRegistry(t, registry)
		})
	}
}

// TestSkipAllExcludesTheInFlightGauge pins the documented meaning of a "/*" entry.
// The gauge is incremented before routing, so nothing downstream can drop it - it
// would be the one family still exporting for an app that asked for none.
func TestSkipAllExcludesTheInFlightGauge(t *testing.T) {
	app := newAppWithMiddleware(Config{SkipURIs: []string{"/*"}}, "")
	app.Get("/a", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	get(t, app, "/a")

	metrics := getMetrics(t, app, "")
	if strings.Contains(metrics, "http_requests_in_progress") {
		t.Fatalf("expected no in-flight gauge with everything excluded, got %q", metrics)
	}
	if !strings.Contains(metrics, "go_goroutines") {
		t.Fatalf("expected the runtime collectors to still be exposed, got %q", metrics)
	}
}

// TestBlankDisabledMetricIsIgnored matches the tolerance the skip lists have for
// the entry an unset environment variable produces.
func TestBlankDisabledMetricIsIgnored(t *testing.T) {
	app := newAppWithMiddleware(Config{DisabledMetrics: []Metric{"", "  "}}, "")
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	get(t, app, "/hello")

	metrics := getMetrics(t, app, "")
	for _, name := range []string{"http_requests_total", "http_request_duration_seconds", "http_requests_in_progress"} {
		if !strings.Contains(metrics, name) {
			t.Fatalf("expected %s to still be exposed, got %q", name, metrics)
		}
	}
}

// TestReservedPrefixLabelNamePanics covers the "__" prefix Prometheus keeps for
// itself, which client_golang rejects while building a descriptor - after the
// runtime collectors have gone into a caller's registry.
func TestReservedPrefixLabelNamePanics(t *testing.T) {
	for name, cfg := range map[string]Config{
		"constant": {Labels: prometheus.Labels{"__tenant": "x"}},
		"dynamic":  {DynamicLabels: map[string]func(fiber.Ctx) string{"__tenant": func(fiber.Ctx) string { return "x" }}},
	} {
		t.Run(name, func(t *testing.T) {
			registry := prometheus.NewRegistry()
			cfg.Registerer = registry
			cfg.Gatherer = registry

			func() {
				expectNewPanic(t, cfg, "__")
			}()

			requireEmptyRegistry(t, registry)
		})
	}
}

// TestDisabledMetricsTrimsWhitespace covers the padded entries that splitting a
// setting on "," produces, which the skip lists already tolerate.
func TestDisabledMetricsTrimsWhitespace(t *testing.T) {
	disabled := make([]Metric, 0, 2)
	for _, name := range strings.Split("requests_total, request_size_bytes", ",") {
		disabled = append(disabled, Metric(name))
	}

	app := newAppWithMiddleware(Config{DisabledMetrics: disabled}, "")
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	get(t, app, "/hello")

	metrics := getMetrics(t, app, "")
	for _, name := range []string{"http_requests_total", "http_request_size_bytes"} {
		if strings.Contains(metrics, name) {
			t.Fatalf("expected %s to be disabled, got %q", name, metrics)
		}
	}
	if !strings.Contains(metrics, "http_request_duration_seconds") {
		t.Fatalf("expected the other families to survive, got %q", metrics)
	}
}

// TestSkipURIMatchesSanitisedRoutePattern pins that both sides of the skip
// comparison get the same treatment. The route label is sanitised for
// Prometheus, so an entry kept in its raw bytes would never match it again.
func TestSkipURIMatchesSanitisedRoutePattern(t *testing.T) {
	app := fiber.New(fiber.Config{UnescapePath: true})
	app.Use(New(Config{SkipURIs: []string{"/caf\xe9"}}))
	app.Get("/caf\xe9", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})
	app.Get("/kept", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	for _, path := range []string{"/caf%E9", "/kept"} {
		get(t, app, path)
	}

	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, `path="/kept"`) {
		t.Fatalf("expected the unfiltered route to be recorded, got %q", metrics)
	}
	if strings.Contains(metrics, "caf") {
		t.Fatalf("expected the listed route to be skipped, got %q", metrics)
	}
}

// TestSkipAllRegistersNoFamilies is the general form of the in-flight gauge case:
// with every route excluded nothing can receive a sample, so claiming the metric
// names only invites a collision with the next middleware configured the same.
func TestSkipAllRegistersNoFamilies(t *testing.T) {
	registry := prometheus.NewRegistry()

	for range 2 {
		app := fiber.New()
		app.Use(New(Config{
			Registerer:              registry,
			Gatherer:                registry,
			SkipURIs:                []string{"/*"},
			DisableGoCollector:      true,
			DisableProcessCollector: true,
		}))
		app.Get("/a", func(c fiber.Ctx) error {
			return c.SendStatus(fiber.StatusOK)
		})

		get(t, app, "/a")
	}

	requireEmptyRegistry(t, registry)
}

// TestLegacyNameValidationIsHonoured pins that the middleware applies
// client_golang's own rule rather than approximating it. Under the legacy scheme a
// hyphen is invalid, and client_golang says so only while building the first Desc.
func TestLegacyNameValidationIsHonoured(t *testing.T) {
	previous := model.NameValidationScheme
	model.NameValidationScheme = model.LegacyValidation
	t.Cleanup(func() { model.NameValidationScheme = previous })

	for name, cfg := range map[string]Config{
		"namespace":     {Namespace: "my-app"},
		"subsystem":     {Subsystem: "my-sub"},
		"label":         {Labels: prometheus.Labels{"my-label": "x"}},
		"dynamic label": {DynamicLabels: map[string]func(fiber.Ctx) string{"my-label": func(fiber.Ctx) string { return "x" }}},
	} {
		t.Run(name, func(t *testing.T) {
			registry := prometheus.NewRegistry()
			cfg.Registerer = registry
			cfg.Gatherer = registry

			func() {
				defer func() {
					if recover() == nil {
						t.Fatal("expected the legacy-invalid name to be rejected")
					}
				}()

				_ = New(cfg)
			}()

			requireEmptyRegistry(t, registry)
		})
	}
}

// TestInertMiddlewarePassesErrorsThrough pins that a middleware with nothing left
// to record stays out of the way. Taking over the error handler would stop errors
// reaching middleware mounted before it, and move where the handler runs.
func TestInertMiddlewarePassesErrorsThrough(t *testing.T) {
	app := fiber.New()

	var seen error
	app.Use(func(c fiber.Ctx) error {
		err := c.Next()
		seen = err
		return err
	})
	app.Use(New(Config{SkipURIs: []string{"/*"}}))
	app.Get("/boom", func(fiber.Ctx) error {
		return fiber.ErrTeapot
	})

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/boom", nil), noTimeoutConfig)
	if err != nil {
		t.Fatalf("unexpected request error: %v", err)
	}
	if resp.StatusCode != fiber.StatusTeapot {
		t.Fatalf("expected status 418, got %d", resp.StatusCode)
	}
	if seen == nil {
		t.Fatal("expected the error to reach the middleware mounted before this one")
	}
}

// TestGaugeOnlyMiddlewarePassesErrorsThrough is the other half of the case above:
// the in-flight gauge is labelled by method alone and never reads the status, so
// keeping only the gauge is no reason to take over the error handler either.
func TestGaugeOnlyMiddlewarePassesErrorsThrough(t *testing.T) {
	app := fiber.New()

	var seen error
	app.Use(func(c fiber.Ctx) error {
		err := c.Next()
		seen = err
		return err
	})
	app.Use(New(Config{DisabledMetrics: []Metric{
		MetricRequestsTotal,
		MetricRequestsStatusClassTotal,
		MetricRequestDuration,
		MetricRequestSize,
		MetricResponseSize,
	}}))
	app.Get("/boom", func(fiber.Ctx) error {
		return fiber.ErrTeapot
	})

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/boom", nil), noTimeoutConfig)
	if err != nil {
		t.Fatalf("unexpected request error: %v", err)
	}
	if resp.StatusCode != fiber.StatusTeapot {
		t.Fatalf("expected status 418, got %d", resp.StatusCode)
	}
	if seen == nil {
		t.Fatal("expected the error to reach the middleware mounted before this one")
	}

	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, "http_requests_in_progress") {
		t.Fatalf("expected the gauge to still be exposed, got %q", metrics)
	}
}

// TestMetricNamesValidatedWhenEverythingIsExcluded pins that a bad Namespace is
// caught whatever is disabled. Gating the check would let it sit unnoticed until
// the day someone turns a family back on and the application stops booting.
func TestMetricNamesValidatedWhenEverythingIsExcluded(t *testing.T) {
	previous := model.NameValidationScheme
	model.NameValidationScheme = model.LegacyValidation
	t.Cleanup(func() { model.NameValidationScheme = previous })

	expectNewPanic(t, Config{Namespace: "my-app", SkipURIs: []string{"/*"}}, "valid metric name")
}

// TestInvalidNamespaceNamesTheSameMetricEveryTime pins the deterministic report.
// A startup panic pasted into a bug report has to be reproducible, and iterating
// a map would name whichever family the runtime yielded first.
func TestInvalidNamespaceNamesTheSameMetricEveryTime(t *testing.T) {
	previous := model.NameValidationScheme
	model.NameValidationScheme = model.LegacyValidation
	t.Cleanup(func() { model.NameValidationScheme = previous })

	messages := make(map[string]struct{})
	for range 16 {
		func() {
			defer func() {
				if r := recover(); r != nil {
					messages[fmt.Sprint(r)] = struct{}{}
				}
			}()

			_ = New(Config{Namespace: "my-app"})
		}()
	}

	if len(messages) != 1 {
		t.Fatalf("expected one panic message across runs, got %d: %v", len(messages), messages)
	}
}

// TestDoubledWildcardSkipsEverything covers the glob spelling an operator is
// likely to reach for. Recognising only a single trailing star turned it into a
// near-no-op that excluded nothing and said nothing.
func TestDoubledWildcardSkipsEverything(t *testing.T) {
	app := newAppWithMiddleware(Config{SkipURIs: []string{"/**"}}, "")
	app.Get("/a", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	get(t, app, "/a")

	metrics := getMetrics(t, app, "")
	for _, name := range []string{"http_requests_total", "http_requests_in_progress"} {
		if strings.Contains(metrics, name) {
			t.Fatalf("expected %s to be absent with everything excluded, got %q", name, metrics)
		}
	}
}

// TestInvalidServiceNamePanicsByName pins that the panic names the field the
// caller set. ServiceName becomes the "service" label, so validating it only
// after the merge would point at a key they never wrote.
func TestInvalidServiceNamePanicsByName(t *testing.T) {
	expectNewPanic(t, Config{ServiceName: "svc-\xff"}, "ServiceName")
}

// TestMetricsPathIsTrimmed covers the trailing newline an environment variable
// or a mounted secret picks up, which would otherwise leave the scrape endpoint
// unreachable with no warning at all.
func TestMetricsPathIsTrimmed(t *testing.T) {
	for _, path := range []string{"/telemetry\n", " /telemetry", "/telemetry "} {
		t.Run(strconv.Quote(path), func(t *testing.T) {
			app := newAppWithMiddleware(Config{MetricsPath: path}, "")
			if body := getMetrics(t, app, "/telemetry"); !strings.Contains(body, "go_goroutines") {
				t.Fatalf("expected /telemetry to be served, got %q", body)
			}
		})
	}
}

// TestDisabledDurationHistogram covers the path taken when the only consumer of
// the request clock is gone. It pins the behaviour - everything else is still
// recorded - not the saved clock reads, which produce no observable difference.
func TestDisabledDurationHistogram(t *testing.T) {
	app := newAppWithMiddleware(Config{DisabledMetrics: []Metric{MetricRequestDuration}}, "")
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	get(t, app, "/hello")

	metrics := getMetrics(t, app, "")
	if strings.Contains(metrics, "http_request_duration_seconds") {
		t.Fatalf("expected the duration histogram to be absent, got %q", metrics)
	}
	if !strings.Contains(metrics, `http_requests_total{method="GET",path="/hello",status_code="200"}`) {
		t.Fatalf("expected the request to still be counted, got %q", metrics)
	}
}

// TestDurationExcludesInstrumentationOverhead pins where the stopwatch stops.
// Everything between the chain unwinding and the observation is this middleware's
// own work, and charging it would put overhead into the metric people alert on.
func TestDurationExcludesInstrumentationOverhead(t *testing.T) {
	const labelCost = 120 * time.Millisecond

	app := newAppWithMiddleware(Config{
		DynamicLabels: map[string]func(fiber.Ctx) string{
			"slow": func(fiber.Ctx) string {
				time.Sleep(labelCost)
				return "x"
			},
		},
	}, "")
	app.Get("/fast", func(c fiber.Ctx) error {
		return c.SendString("ok")
	})

	get(t, app, "/fast")

	metrics := getMetrics(t, app, "")
	series := `http_request_duration_seconds_sum{method="GET",path="/fast",slow="x",status_code="200"}`
	if seconds := gaugeValue(t, metrics, series); seconds >= labelCost.Seconds()/2 {
		t.Fatalf("expected the label function's cost to stay out of the request duration, got %vs", seconds)
	}
}

// TestUnusableNativeHistogramFactorPanics covers a factor between 0 and 1 - 0.1
// where 1.1 was meant, which leaves a byte histogram bucketed in seconds - and an
// infinity, which clears a naive test then degrades to the coarsest schema.
func TestUnusableNativeHistogramFactorPanics(t *testing.T) {
	for _, factor := range []float64{-1, 0.1, 1, math.NaN(), math.Inf(1), math.Inf(-1)} {
		t.Run(fmt.Sprint(factor), func(t *testing.T) {
			expectNewPanic(t, Config{NativeHistogramBucketFactor: factor}, "NativeHistogramBucketFactor")
		})
	}
}

// TestSkipURIsMatchesUnmatchedLabel covers filtering unmatched traffic with the
// label spelled the way Config recommends. Forcing a leading slash onto the entry
// would leave the filter failing the moment the operator took that advice.
func TestSkipURIsMatchesUnmatchedLabel(t *testing.T) {
	for _, label := range []string{"unmatched", "/__unmatched__"} {
		t.Run(label, func(t *testing.T) {
			app := newAppWithMiddleware(Config{
				TrackUnmatchedRequests: true,
				UnmatchedRouteLabel:    label,
				SkipURIs:               []string{label},
			}, "")
			app.Get("/kept", func(c fiber.Ctx) error {
				return c.SendStatus(fiber.StatusOK)
			})

			for _, path := range []string{"/nothing/here", "/kept"} {
				get(t, app, path)
			}

			metrics := getMetrics(t, app, "")
			if !strings.Contains(metrics, `path="/kept"`) {
				t.Fatalf("expected the ordinary route to be recorded, got %q", metrics)
			}
			if strings.Contains(metrics, `path="`+label+`"`) {
				t.Fatalf("expected unmatched traffic to be skipped, got %q", metrics)
			}
		})
	}
}

// TestUnmatchedRouteLabelIsTrimmed covers the trailing newline a mounted secret
// picks up, which is valid UTF-8 and would otherwise become part of every
// unmatched series' label.
func TestUnmatchedRouteLabelIsTrimmed(t *testing.T) {
	app := newAppWithMiddleware(Config{
		TrackUnmatchedRequests: true,
		UnmatchedRouteLabel:    "unmatched\n",
	}, "")

	get(t, app, "/nothing/here")

	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, `path="unmatched"`) {
		t.Fatalf("expected the label to be trimmed, got %q", metrics)
	}
}

// TestMultipartUploadIsNotReMarshalled covers the request size of a pre-parsed
// multipart form. fasthttp keeps the parsed parts, spilling large ones to temp
// files, and Request.Body() would re-marshal the lot just to take its length.
func TestMultipartUploadIsNotReMarshalled(t *testing.T) {
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	part, err := writer.CreateFormFile("file", "payload.bin")
	if err != nil {
		t.Fatalf("creating the form file: %v", err)
	}
	if _, err := part.Write(bytes.Repeat([]byte("u"), 4096)); err != nil {
		t.Fatalf("writing the form file: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("closing the writer: %v", err)
	}
	announced := float64(body.Len())

	app := newAppWithMiddleware(Config{}, "")
	app.Post("/upload", func(c fiber.Ctx) error {
		if _, err := c.FormFile("file"); err != nil {
			return err
		}
		return c.SendStatus(fiber.StatusOK)
	})

	req := httptest.NewRequest(fiber.MethodPost, "/upload", body)
	req.Header.Set(fiber.HeaderContentType, writer.FormDataContentType())
	resp, err := app.Test(req, noTimeoutConfig)
	if err != nil {
		t.Fatalf("unexpected request error: %v", err)
	}
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("expected status 200, got %d", resp.StatusCode)
	}

	metrics := getMetrics(t, app, "")
	series := `http_request_size_bytes_sum{method="POST",path="/upload",status_code="200"}`
	if size := gaugeValue(t, metrics, series); size != announced {
		t.Fatalf("expected the announced %v bytes, got %v", announced, size)
	}
}

// TestRemovedFormFilesStillRecordTheUpload covers a handler that frees the parsed
// form, which fasthttp recommends and which leaves no form or body behind.
func TestRemovedFormFilesStillRecordTheUpload(t *testing.T) {
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	part, err := writer.CreateFormFile("file", "payload.bin")
	if err != nil {
		t.Fatalf("creating the form file: %v", err)
	}
	if _, err := part.Write(bytes.Repeat([]byte("u"), 4096)); err != nil {
		t.Fatalf("writing the form file: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("closing the writer: %v", err)
	}
	announced := float64(body.Len())

	app := newAppWithMiddleware(Config{}, "")
	app.Post("/upload", func(c fiber.Ctx) error {
		if _, err := c.FormFile("file"); err != nil {
			return err
		}
		c.Request().RemoveMultipartFormFiles()
		return c.SendStatus(fiber.StatusOK)
	})

	req := httptest.NewRequest(fiber.MethodPost, "/upload", body)
	req.Header.Set(fiber.HeaderContentType, writer.FormDataContentType())
	resp, err := app.Test(req, noTimeoutConfig)
	if err != nil {
		t.Fatalf("unexpected request error: %v", err)
	}
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("expected status 200, got %d", resp.StatusCode)
	}

	metrics := getMetrics(t, app, "")
	series := `http_request_size_bytes_sum{method="POST",path="/upload",status_code="200"}`
	if size := gaugeValue(t, metrics, series); size != announced {
		t.Fatalf("expected the announced %v bytes, got %v", announced, size)
	}
}

// TestChunkedFormIsLeftToTheHandler covers a form fasthttp does not pre-parse: the
// middleware must not parse it first and so bypass the handler's own limit.
func TestChunkedFormIsLeftToTheHandler(t *testing.T) {
	app := newAppWithMiddleware(Config{}, "")
	app.Post("/upload", func(c fiber.Ctx) error {
		if _, err := c.Request().MultipartFormWithLimit(100); err != nil {
			return c.SendStatus(fiber.StatusRequestEntityTooLarge)
		}
		return c.SendStatus(fiber.StatusOK)
	})

	body := "--zzz\r\nContent-Disposition: form-data; name=\"f\"\r\n\r\n" + strings.Repeat("x", 1024) + "\r\n--zzz--\r\n"
	send := dialRaw(t, app)
	status := send(fmt.Sprintf("POST /upload HTTP/1.1\r\nHost: example.com\r\n"+
		"Content-Type: multipart/form-data; boundary=zzz\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n0\r\n\r\n", len(body), body))
	if status != fiber.StatusRequestEntityTooLarge {
		t.Fatalf("expected the handler's own limit to answer 413, got %d", status)
	}
}

// TestFormIsLeftAlone covers forms that sizing must not touch. Parsed here, one still in the
// body would get past the handler's own limit, and Body() would write one that is parsed back
// into memory with its files.
func TestFormIsLeftAlone(t *testing.T) {
	const partSize = 1 << 20
	for name, tc := range map[string]struct {
		mediaType, boundary string
		stream              bool // middleware in front reads the form off it
	}{
		"left in the body":   {"multipart/form-data", "a*b", false},
		"parsed by fasthttp": {"Multipart/Form-Data", "b", false},
		"parsed in front":    {"multipart/form-data", "b", true},
	} {
		t.Run(name, func(t *testing.T) {
			var before, after runtime.MemStats
			app := fiber.New(fiber.Config{StreamRequestBody: tc.stream})
			app.Use(func(c fiber.Ctx) error {
				if tc.stream {
					_ = c.FormValue("token")
				}
				runtime.ReadMemStats(&before)
				defer runtime.ReadMemStats(&after)
				return c.Next()
			}, New(Config{}))
			app.Post("/upload", func(c fiber.Ctx) error {
				_, err := c.Request().MultipartFormWithLimit(1024)
				if limited := errors.Is(err, fasthttp.ErrBodyTooLarge); limited == tc.stream {
					t.Errorf("expected only a form read in front to pass the handler's limit, got %v", err)
				}
				return nil
			})

			form := "--" + tc.boundary + "\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a\"\r\n\r\n" +
				strings.Repeat("u", partSize) + "\r\n--" + tc.boundary + "\r\nContent-Disposition: form-data; name=\"text\"\r\n\r\n" +
				strings.Repeat("u", partSize) + "\r\n--" + tc.boundary + "--\r\n"
			req := httptest.NewRequest(fiber.MethodPost, "/upload", strings.NewReader(form))
			req.Header.Set(fiber.HeaderContentType, tc.mediaType+"; boundary="+tc.boundary)
			if _, err := app.Test(req, noTimeoutConfig); err != nil {
				t.Fatalf("unexpected request error: %v", err)
			}
			if allocated := after.TotalAlloc - before.TotalAlloc; allocated >= partSize {
				t.Fatalf("expected the form not to be copied, got %d bytes allocated", allocated)
			}
			series := `http_request_size_bytes_sum{method="POST",path="/upload",status_code="200"}`
			if size := gaugeValue(t, getMetrics(t, app, ""), series); size != float64(len(form)) {
				t.Fatalf("expected a size of %d bytes, got %v", len(form), size)
			}
		})
	}
}

// TestUnsampledTraceProducesNoExemplar pins that an exemplar points somewhere.
// Under head-based sampling every request has a valid trace ID, and one exemplar
// per bucket is overwritten, so unsampled traces would evict the useful links.
func TestUnsampledTraceProducesNoExemplar(t *testing.T) {
	prev := otel.GetTracerProvider()
	tp := tracesdk.NewTracerProvider(tracesdk.WithSampler(tracesdk.NeverSample()))
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		otel.SetTracerProvider(prev)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := tp.Shutdown(ctx); err != nil {
			t.Fatalf("shutting down tracer provider: %v", err)
		}
	})

	tracer := otel.Tracer("test")

	app := fiber.New()
	handler := New(Config{EnableOpenMetrics: true})
	app.Use(func(c fiber.Ctx) error {
		ctxWithSpan, span := tracer.Start(c.Context(), "test-request")
		defer span.End()
		c.SetContext(ctxWithSpan)
		return handler(c)
	})
	app.Get("/traced", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	get(t, app, "/traced")

	metricsReq := httptest.NewRequest(fiber.MethodGet, "/metrics", nil)
	metricsReq.Header.Set("Accept", openMetricsAccept)
	metricsResp, err := app.Test(metricsReq, noTimeoutConfig)
	if err != nil {
		t.Fatalf("fetching metrics: %v", err)
	}
	body, err := io.ReadAll(metricsResp.Body)
	if err != nil {
		t.Fatalf("reading metrics body: %v", err)
	}
	metrics := string(body)

	if !strings.Contains(metrics, `path="/traced"`) {
		t.Fatalf("expected the request to still be recorded, got %q", metrics)
	}
	if strings.Contains(metrics, "traceID=") {
		t.Fatalf("expected no exemplar for an unsampled trace, got %q", metrics)
	}
}

// TestSkipURIEntryFiltersBothMeanings covers an entry that names the unmatched
// label and a registered route at once: diverting it to the unmatched key alone
// would make the route filter the operator also asked for a silent no-op.
func TestSkipURIEntryFiltersBothMeanings(t *testing.T) {
	app := newAppWithMiddleware(Config{
		TrackUnmatchedRequests: true,
		UnmatchedRouteLabel:    "admin",
		SkipURIs:               []string{"admin"},
	}, "")
	app.Get("/admin", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})
	app.Get("/kept", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	for _, path := range []string{"/admin", "/kept", "/nothing/here"} {
		get(t, app, path)
	}

	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, `path="/kept"`) {
		t.Fatalf("expected the unfiltered route to be recorded, got %q", metrics)
	}
	if strings.Contains(metrics, `path="/admin"`) {
		t.Fatalf("expected the route of that name to be skipped, got %q", metrics)
	}
	if strings.Contains(metrics, `path="admin"`) {
		t.Fatalf("expected unmatched traffic to be skipped, got %q", metrics)
	}
}

// TestInflatedContentLengthIsNotRecorded covers the shape a client can send for
// free: a body over BodyLimit, which fasthttp rejects unread. Fiber replays the
// Use chain, so trusting the header would bill the histogram for what never came.
func TestInflatedContentLengthIsNotRecorded(t *testing.T) {
	// Both shapes: an ordinary body, and the multipart one whose announced
	// length the middleware does consult when the form was actually parsed.
	for _, contentType := range []string{"application/octet-stream", "multipart/form-data; boundary=zzz"} {
		t.Run(contentType, func(t *testing.T) {
			testInflatedContentLength(t, contentType)
		})
	}
}

func testInflatedContentLength(t *testing.T, contentType string) {
	t.Helper()

	app := fiber.New(fiber.Config{BodyLimit: 1024})
	app.Use(New(Config{TrackUnmatchedRequests: true}))
	app.Post("/upload", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	req := httptest.NewRequest(fiber.MethodPost, "/upload", strings.NewReader("tiny"))
	req.Header.Set(fiber.HeaderContentType, contentType)
	req.Header.Set(fiber.HeaderContentLength, "500000000")
	req.ContentLength = 500000000
	// fasthttp rejects the request at the connection level, which app.Test surfaces
	// as an error rather than a response - but Fiber has already replayed the Use
	// chain by then, so the middleware ran and may have recorded something.
	_, _ = app.Test(req, noTimeoutConfig)

	metrics := getMetrics(t, app, "")
	for _, line := range strings.Split(metrics, "\n") {
		if !strings.HasPrefix(line, "http_request_size_bytes_sum") {
			continue
		}
		_, value, _ := strings.Cut(line, " ")
		size, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil {
			t.Fatalf("parsing %q: %v", line, err)
		}
		if size > 4 {
			t.Fatalf("expected no size beyond what arrived, got %v in %q", size, line)
		}
	}
}

// TestUnreadFormIsNotRecorded covers a form announced below BodyLimit that fasthttp
// rejects unread for its invalid URI, so comparing the length with the limit tells nothing.
func TestUnreadFormIsNotRecorded(t *testing.T) {
	app := newAppWithMiddleware(Config{TrackUnmatchedRequests: true}, "")
	app.Post("/upload", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	send := dialRaw(t, app)
	status := send("POST http://[bad/ HTTP/1.1\r\nHost: example.com\r\n" +
		"Content-Type: multipart/form-data; boundary=zzz\r\nContent-Length: 2048\r\n\r\n")
	if status != fiber.StatusBadRequest {
		t.Fatalf("expected status 400, got %d", status)
	}

	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, `http_requests_total{method="POST",path="/__unmatched__"`) {
		t.Fatalf("expected the rejected request to be counted, got %q", metrics)
	}
	if strings.Contains(metrics, `http_request_size_bytes_sum{method="POST"`) {
		t.Fatalf("expected no size for a form that never arrived, got %q", metrics)
	}
}

// TestStreamedFormOverLimitIsNotRecorded covers a form fasthttp streams instead of
// rejecting: once the handler closes the stream, Body() still holds the prefetched part.
func TestStreamedFormOverLimitIsNotRecorded(t *testing.T) {
	app := fiber.New(fiber.Config{BodyLimit: 1024, StreamRequestBody: true})
	app.Use(New(Config{}))
	app.Post("/upload", func(c fiber.Ctx) error {
		if err := c.Request().CloseBodyStream(); err != nil {
			return err
		}
		return c.SendStatus(fiber.StatusRequestEntityTooLarge)
	})

	send := dialRaw(t, app)
	status := send("POST /upload HTTP/1.1\r\nHost: example.com\r\n" +
		"Content-Type: multipart/form-data; boundary=zzz\r\nContent-Length: 500000000\r\n\r\n" +
		strings.Repeat("x", 2048))
	if status != fiber.StatusRequestEntityTooLarge {
		t.Fatalf("expected status 413, got %d", status)
	}

	metrics := getMetrics(t, app, "")
	if strings.Contains(metrics, `http_request_size_bytes_sum{method="POST"`) {
		t.Fatalf("expected no size for a form over BodyLimit, got %q", metrics)
	}
}

// TestUnsentBodyIsNotRecorded covers clients that announce more than they send, where the
// request no longer tells once the chain has returned: its context was abandoned, or its
// stream closed, which leaves what fasthttp had read ahead.
func TestUnsentBodyIsNotRecorded(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	events := sse.New(sse.Config{Handler: func(fiber.Ctx, *sse.Stream) error { return nil }})
	late := timeout.New(func(fiber.Ctx) error {
		<-release
		return nil
	}, timeout.Config{Timeout: 10 * time.Millisecond})
	closeStream := func(c fiber.Ctx) error {
		if c.Method() == fiber.MethodPost && !c.Request().IsBodyStream() {
			t.Error("expected the stream to be left to the handler")
		}
		_ = c.Request().CloseBodyStream()
		return c.Next()
	}
	pass := func(c fiber.Ctx) error { return c.Next() }
	stream, form := fiber.Config{StreamRequestBody: true}, "multipart/form-data; boundary=b"

	for name, tc := range map[string]struct {
		config         fiber.Config
		contentType    string
		front, handler fiber.Handler
	}{
		"event stream":                 {stream, "", pass, events},
		"timed out":                    {stream, "", pass, late},
		"rejected over BodyLimit":      {fiber.Config{BodyLimit: 1024}, "", pass, events},
		"stream closed by the handler": {stream, form, pass, closeStream},
		"stream closed in front":       {stream, form, closeStream, pass},
	} {
		t.Run(name, func(t *testing.T) {
			app := fiber.New(tc.config)
			app.Use(tc.front, New(Config{TrackUnmatchedRequests: true}), tc.handler)
			dialRaw(t, app)("POST / HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n" +
				"Content-Type: " + tc.contentType + "\r\nContent-Length: 1000000\r\n\r\n" + strings.Repeat("x", 8192))

			metrics := getMetrics(t, app, "")
			if !strings.Contains(metrics, `http_requests_total{method="POST"`) ||
				strings.Contains(metrics, `http_request_size_bytes_sum{method="POST"`) {
				t.Fatalf("expected the request to be counted without a size, got %q", metrics)
			}
		})
	}
}

// TestZeroLengthStreamIsRecorded covers c.SendStream(reader, 0): the length is
// announced, not absent, so the observation belongs in the histogram - otherwise
// _count under-reports against http_requests_total.
func TestZeroLengthStreamIsRecorded(t *testing.T) {
	app := newAppWithMiddleware(Config{}, "")
	app.Get("/empty-stream", func(c fiber.Ctx) error {
		return c.SendStream(strings.NewReader(""), 0)
	})

	get(t, app, "/empty-stream")

	metrics := getMetrics(t, app, "")
	series := `http_response_size_bytes_count{method="GET",path="/empty-stream",status_code="200"}`
	if count := gaugeValue(t, metrics, series); count != 1 {
		t.Fatalf("expected the observation to be recorded, got %v", count)
	}
}

// TestDuplicateWildcardEntriesShareOnePrefix pins that the spellings documented
// as equivalent collapse to a single scan, rather than repeating an identical
// HasPrefix on every instrumented request for the process lifetime.
func TestDuplicateWildcardEntriesShareOnePrefix(t *testing.T) {
	// The prefix set is internal, so drive resolveFilters directly.
	mw := &middleware{
		skipURIs:          make(map[string]struct{}),
		skipStatusCodes:   make(map[int]struct{}),
		skipStatusClasses: make(map[string]struct{}),
		unmatchedLabel:    "/__unmatched__",
	}
	mw.resolveFilters(Config{SkipURIs: []string{"/admin/*", "/admin/**", "/admin/*/"}})

	if len(mw.skipPrefixes) != 1 {
		t.Fatalf("expected one prefix, got %v", mw.skipPrefixes)
	}
	if mw.skipPrefixes[0] != "/admin/" {
		t.Fatalf("expected the prefix to be /admin/, got %q", mw.skipPrefixes[0])
	}
}

// TestSkipURIsWildcardMatchesUnmatchedLabel covers the star spelling against a
// label without a leading slash - the one Config recommends. The comparison has
// to happen before the entry is given a slash it never wears itself.
func TestSkipURIsWildcardMatchesUnmatchedLabel(t *testing.T) {
	for _, label := range []string{"unmatched", "/__unmatched__"} {
		t.Run(label, func(t *testing.T) {
			app := newAppWithMiddleware(Config{
				TrackUnmatchedRequests: true,
				UnmatchedRouteLabel:    label,
				SkipURIs:               []string{label + "*"},
			}, "")
			app.Get("/kept", func(c fiber.Ctx) error {
				return c.SendStatus(fiber.StatusOK)
			})

			for _, path := range []string{"/nothing/here", "/kept"} {
				get(t, app, path)
			}

			metrics := getMetrics(t, app, "")
			if !strings.Contains(metrics, `path="/kept"`) {
				t.Fatalf("expected the ordinary route to be recorded, got %q", metrics)
			}
			if strings.Contains(metrics, `path="`+label+`"`) {
				t.Fatalf("expected unmatched traffic to be skipped, got %q", metrics)
			}
		})
	}
}

// TestPrefixSkipDoesNotSwallowUnmatchedLabel pins that a filter written for real
// routes cannot take 404 monitoring with it. The label is a value, not a path,
// so no prefix rule applies to it however it is spelled.
func TestPrefixSkipDoesNotSwallowUnmatchedLabel(t *testing.T) {
	app := newAppWithMiddleware(Config{
		TrackUnmatchedRequests: true,
		UnmatchedRouteLabel:    "/api/unmatched",
		SkipURIs:               []string{"/api/*"},
	}, "")
	app.Get("/api/users", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	for _, path := range []string{"/api/users", "/nothing/here"} {
		get(t, app, path)
	}

	metrics := getMetrics(t, app, "")
	if strings.Contains(metrics, `path="/api/users"`) {
		t.Fatalf("expected the API route to be skipped, got %q", metrics)
	}
	if !strings.Contains(metrics, `path="/api/unmatched"`) {
		t.Fatalf("expected unmatched traffic to survive a prefix filter, got %q", metrics)
	}
}

// TestServiceNameIsTrimmed covers the trailing newline an environment variable
// picks up. It is valid UTF-8, so nothing panics - the whole application's
// metrics simply stop matching any dashboard selecting on the service label.
func TestServiceNameIsTrimmed(t *testing.T) {
	app := newAppWithMiddleware(Config{ServiceName: "svc\n"}, "")
	app.Get("/kept", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	get(t, app, "/kept")

	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, `service="svc"`) {
		t.Fatalf("expected the service label to be trimmed, got %q", metrics)
	}
}

// TestConfigDefaultBucketsAreNotShared pins that ConfigDefault is a value a
// caller may copy and adjust in place. Aliasing the package defaults would let
// one bound edited on that copy reshape every later New that supplies none.
func TestConfigDefaultBucketsAreNotShared(t *testing.T) {
	// Captured by value first: were the slices shared, the write below would
	// corrupt the very array an assertion against it would read back.
	want := defaultRequestDurationBuckets[0]

	cfg := ConfigDefault
	cfg.RequestDurationBuckets[0] = 30
	t.Cleanup(func() {
		cfg.RequestDurationBuckets[0] = want
		defaultRequestDurationBuckets[0] = want
	})

	resolved := configDefault(Config{})
	if resolved.RequestDurationBuckets[0] != want {
		t.Fatalf("expected the defaults to survive, got %v", resolved.RequestDurationBuckets[0])
	}

	// The argument-less path starts from ConfigDefault so that a Next set there
	// still gates the endpoint, which puts the edited slice back in reach: the
	// bounds are no longer increasing, so a New that took them would panic.
	if resolved := configDefault(); resolved.RequestDurationBuckets[0] != want {
		t.Fatalf("expected the defaults to survive the argument-less call, got %v", resolved.RequestDurationBuckets[0])
	}
	New()
}

// TestRoutePatternTrailingSlashIsTrimmed pins the trimming that lets a SkipURIs
// entry match a pattern however it was spelled, and that keeps "/x" and "/x/"
// from becoming two series for one endpoint.
func TestRoutePatternTrailingSlashIsTrimmed(t *testing.T) {
	app := newAppWithMiddleware(Config{SkipURIs: []string{"/skipped"}}, "")
	app.Get("/trailing/", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})
	app.Get("/skipped/", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	for _, path := range []string{"/trailing/", "/skipped/"} {
		get(t, app, path)
	}

	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, `path="/trailing"`) {
		t.Fatalf("expected the pattern to be recorded without its trailing slash, got %q", metrics)
	}
	if strings.Contains(metrics, `path="/trailing/"`) {
		t.Fatalf("expected no series carrying the trailing slash, got %q", metrics)
	}
	// The entry was spelled without the slash the route carries, which only
	// matches because both sides are trimmed.
	if strings.Contains(metrics, "skipped") {
		t.Fatalf("expected the skip entry to match the pattern, got %q", metrics)
	}
}

// TestDynamicLabelsAreSortedDeterministically pins the ordering the label buffer
// depends on. Prometheus sorts pairs alphabetically for the exposition, so what
// map order would change is the Desc's declared order, which must stay stable.
func TestDynamicLabelsAreSortedDeterministically(t *testing.T) {
	fn := func(fiber.Ctx) string { return "x" }
	cfg := configDefault(Config{DynamicLabels: map[string]func(fiber.Ctx) string{
		"zone": fn, "tenant": fn, "region": fn, "cluster": fn, "shard": fn,
	}})

	// Repeated, because Go randomizes map iteration per range: one unsorted
	// build would be indistinguishable from a sorted one by luck.
	for range 20 {
		resolved := resolveDynamicLabels(cfg)
		names := make([]string, len(resolved))
		for i, label := range resolved {
			names[i] = label.name
		}
		if !slices.IsSorted(names) {
			t.Fatalf("expected the dynamic labels to be sorted, got %v", names)
		}
	}
}

// TestWildcardPrefixDoesNotSwallowUnmatchedLabel covers the exact key a wildcard
// entry leaves behind. "/api/*" registers "/api" so the route of that name is
// skipped too - but with the label set to "/api" that would take every 404.
func TestWildcardPrefixDoesNotSwallowUnmatchedLabel(t *testing.T) {
	app := newAppWithMiddleware(Config{
		TrackUnmatchedRequests: true,
		UnmatchedRouteLabel:    "/api",
		SkipURIs:               []string{"/api/*"},
	}, "")
	app.Get("/api/users", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})
	app.Get("/kept", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	for _, path := range []string{"/api/users", "/kept", "/nothing/here"} {
		get(t, app, path)
	}

	metrics := getMetrics(t, app, "")
	if strings.Contains(metrics, `path="/api/users"`) {
		t.Fatalf("expected the wildcard to still exclude routes below it, got %q", metrics)
	}
	if !strings.Contains(metrics, `path="/api"`) {
		t.Fatalf("expected unmatched traffic to survive the wildcard, got %q", metrics)
	}
	if !strings.Contains(metrics, `path="/kept"`) {
		t.Fatalf("expected the unfiltered route to be recorded, got %q", metrics)
	}
}

// TestExplicitEntryStillSkipsUnmatchedLabel is the counterpart: naming the label
// deliberately still works, wildcard or not.
func TestExplicitEntryStillSkipsUnmatchedLabel(t *testing.T) {
	app := newAppWithMiddleware(Config{
		TrackUnmatchedRequests: true,
		UnmatchedRouteLabel:    "/api",
		SkipURIs:               []string{"/api", "/api/*"},
	}, "")
	app.Get("/kept", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	for _, path := range []string{"/kept", "/nothing/here"} {
		get(t, app, path)
	}

	metrics := getMetrics(t, app, "")
	if strings.Contains(metrics, `path="/api"`) {
		t.Fatalf("expected the explicit entry to skip unmatched traffic, got %q", metrics)
	}
	if !strings.Contains(metrics, `path="/kept"`) {
		t.Fatalf("expected the unfiltered route to be recorded, got %q", metrics)
	}
}

// TestRealRouteAtUnmatchedLabelObeysPrefixRules pins that the two namespaces are
// separate. A route spelled the same as the label must still obey "/admin/*", and
// unmatched traffic must still survive it.
func TestRealRouteAtUnmatchedLabelObeysPrefixRules(t *testing.T) {
	app := newAppWithMiddleware(Config{
		TrackUnmatchedRequests: true,
		UnmatchedRouteLabel:    "/admin",
		SkipURIs:               []string{"/admin/*"},
	}, "")
	app.Get("/admin", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})
	app.Get("/admin/users", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	for _, path := range []string{"/admin", "/admin/users", "/nothing/here"} {
		get(t, app, path)
	}

	metrics := getMetrics(t, app, "")
	if strings.Contains(metrics, `path="/admin",status_code="200"`) {
		t.Fatalf("expected the wildcard to exclude the route of that name, got %q", metrics)
	}
	if strings.Contains(metrics, `path="/admin/users"`) {
		t.Fatalf("expected the wildcard to exclude routes below it, got %q", metrics)
	}
	if !strings.Contains(metrics, `path="/admin",status_code="404"`) {
		t.Fatalf("expected unmatched traffic to survive a route filter, got %q", metrics)
	}
}

// TestUnmatchedLabelEntryIgnoresTrailingSlash covers the spellings Config
// documents as equivalent: the slash is trimmed before the star, so the
// separator still distinguishes a label entry from a prefix rule.
func TestUnmatchedLabelEntryIgnoresTrailingSlash(t *testing.T) {
	for _, entry := range []string{"/api", "/api*", "/api*/", "/api/"} {
		t.Run(entry, func(t *testing.T) {
			app := newAppWithMiddleware(Config{
				TrackUnmatchedRequests: true,
				UnmatchedRouteLabel:    "/api",
				SkipURIs:               []string{entry},
			}, "")

			get(t, app, "/nothing/here")

			if metrics := getMetrics(t, app, ""); strings.Contains(metrics, `path="/api"`) {
				t.Fatalf("expected %q to filter unmatched traffic, got %q", entry, metrics)
			}
		})
	}
}

// TestNamespaceAndSubsystemAreTrimmed covers the newline an environment variable
// carries. The default validation scheme accepts it, so it renames every family
// instead of failing.
func TestNamespaceAndSubsystemAreTrimmed(t *testing.T) {
	app := newAppWithMiddleware(Config{Namespace: "svc\n", Subsystem: " api "}, "")
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	get(t, app, "/hello")

	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, "svc_api_requests_total") {
		t.Fatalf("expected the prefixes to be trimmed, got %q", metrics)
	}
}

// TestPanickingDynamicLabelIsReported pins that the drop is visible. Silently
// recording nothing looks exactly like no traffic at all.
func TestPanickingDynamicLabelIsReported(t *testing.T) {
	logger := &recordingLogger{}

	app := newAppWithMiddleware(Config{
		MetricsErrorLog: logger,
		DynamicLabels: map[string]func(fiber.Ctx) string{
			"tenant": func(c fiber.Ctx) string { return c.Locals("tenant").(string) },
		},
	}, "")
	app.Get("/tenanted", func(c fiber.Ctx) error {
		return c.SendString("ok")
	})

	get(t, app, "/tenanted")

	if logger.count() == 0 {
		t.Fatal("expected the dropped sample to reach MetricsErrorLog")
	}
}

// TestPanickingDynamicLabelIsReportedOnce covers the volume of that report. A bad
// type assertion panics on every request, so reporting per request would funnel
// every connection goroutine through the sink for a one-line fault.
func TestPanickingDynamicLabelIsReportedOnce(t *testing.T) {
	logger := &recordingLogger{}

	app := newAppWithMiddleware(Config{
		MetricsErrorLog: logger,
		DynamicLabels: map[string]func(fiber.Ctx) string{
			"tenant": func(c fiber.Ctx) string { return c.Locals("tenant").(string) },
		},
	}, "")
	app.Get("/tenanted", func(c fiber.Ctx) error {
		return c.SendString("ok")
	})

	for range 5 {
		get(t, app, "/tenanted")
	}

	if lines := logger.count(); lines != 1 {
		t.Fatalf("expected the repeated panic to be reported once, got %d lines", lines)
	}
}

// TestPanickingNextIsContained covers a Config.Next that panics. It runs before the
// handler chain, so nothing downstream can catch it and the panic would reach the
// connection goroutine and take the process with it. The middleware stands aside
// because that is also the safe default for its potentially sensitive endpoint.
func TestPanickingNextIsContained(t *testing.T) {
	logger := &recordingLogger{}

	app := newAppWithMiddleware(Config{
		MetricsErrorLog: logger,
		Next: func(c fiber.Ctx) bool {
			return c.Locals("skip").(bool)
		},
	}, "")
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendString("hi")
	})

	for range 3 {
		resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/hello", nil), noTimeoutConfig)
		if err != nil {
			t.Fatalf("unexpected request error: %v", err)
		}
		if resp.StatusCode != fiber.StatusOK {
			t.Fatalf("expected the downstream handler to serve the request, got %d", resp.StatusCode)
		}
	}

	if lines := logger.count(); lines != 1 {
		t.Fatalf("expected the repeated panic to be reported once, got %d lines", lines)
	}
}

// TestPanickingNextAndLabelAreReportedSeparately covers two independent faults
// sharing one report budget. Collapsing them onto a single sync.Once would let
// whichever panicked first silence the other for the process lifetime.
func TestPanickingNextAndLabelAreReportedSeparately(t *testing.T) {
	logger := &recordingLogger{}

	app := newAppWithMiddleware(Config{
		MetricsErrorLog: logger,
		Next: func(c fiber.Ctx) bool {
			if c.Path() == "/next" {
				panic("next")
			}
			return false
		},
		DynamicLabels: map[string]func(fiber.Ctx) string{
			"tenant": func(c fiber.Ctx) string { return c.Locals("tenant").(string) },
		},
	}, "")
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendString("hi")
	})

	get(t, app, "/next")
	get(t, app, "/hello")

	if lines := logger.count(); lines != 2 {
		t.Fatalf("expected each fault to be reported once, got %d lines", lines)
	}
}

// TestNegativeScrapeBoundsPanic covers the two promhttp limits that read a
// negative as "unlimited", which is the opposite of what an operator whose
// environment parse produced one is asking for.
func TestNegativeScrapeBoundsPanic(t *testing.T) {
	for field, cfg := range map[string]Config{
		"MetricsTimeout":             {MetricsTimeout: -time.Second},
		"MetricsMaxRequestsInFlight": {MetricsMaxRequestsInFlight: -1},
	} {
		t.Run(field, func(t *testing.T) {
			expectNewPanic(t, cfg, field)
		})
	}
}

// refusingRegisterer rejects the runtime collectors with an error that is
// neither AlreadyRegistered nor a duplicate-descriptor collision, standing in
// for a wrapping Registerer that enforces rules of its own.
type refusingRegisterer struct {
	*prometheus.Registry
}

func (r *refusingRegisterer) Register(collector prometheus.Collector) error {
	if runtimeCollector(collector) {
		return errors.New("this registry does not accept runtime collectors")
	}

	return r.Registry.Register(collector)
}

// runtimeCollector reports whether every descriptor the collector describes
// belongs to the Go or process runtime. The channel is drained to completion
// either way, since Describe runs on its own goroutine and blocks on the send.
func runtimeCollector(collector prometheus.Collector) bool {
	descs := make(chan *prometheus.Desc)
	go func() {
		defer close(descs)
		collector.Describe(descs)
	}()

	described, runtime := 0, 0
	for desc := range descs {
		described++
		if name := desc.String(); strings.Contains(name, `fqName: "go_`) || strings.Contains(name, `fqName: "process_`) {
			runtime++
		}
	}

	return described > 0 && described == runtime
}

// TestRuntimeCollectorFailureIsNotFatal covers a registry that refuses the runtime
// collectors. They are conveniences the caller can turn off, so refusing to start
// would take down an application over metrics it never asked for.
func TestRuntimeCollectorFailureIsNotFatal(t *testing.T) {
	logger := &recordingLogger{}
	registry := prometheus.NewRegistry()

	app := fiber.New()
	app.Use(New(Config{
		Registerer:      &refusingRegisterer{Registry: registry},
		Gatherer:        registry,
		MetricsErrorLog: logger,
	}))
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	get(t, app, "/hello")

	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, `http_requests_total{method="GET",path="/hello",status_code="200"}`) {
		t.Fatalf("expected the request metrics to survive the refusal, got %q", metrics)
	}
	if lines := logger.count(); lines != 2 {
		t.Fatalf("expected both refusals to reach MetricsErrorLog, got %d lines", lines)
	}
}

// TestInvalidErrorHandlingPanics covers a value outside promhttp's three: its
// switch has no default, so the failure is served as if healthy.
func TestInvalidErrorHandlingPanics(t *testing.T) {
	expectNewPanic(t, Config{MetricsErrorHandling: promhttp.HandlerErrorHandling(9)}, "MetricsErrorHandling")
}

// TestDegenerateBucketsPanic covers bounds that leave a histogram with nothing
// useful: a lone +Inf (client_golang substitutes defaults before dropping it, so
// the substitution never runs) and -Inf (a permanently empty bucket per scrape).
func TestDegenerateBucketsPanic(t *testing.T) {
	for name, cfg := range map[string]Config{
		"only +Inf": {RequestDurationBuckets: []float64{math.Inf(1)}},
		"-Inf":      {RequestSizeBuckets: []float64{math.Inf(-1), 1, 2}},
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("expected the degenerate bounds to be rejected")
				}
			}()

			_ = New(cfg)
		})
	}
}

// TestExtendedGoCollectorIsTolerated covers a caller-supplied registry that
// already holds its own Go collector. That collides per descriptor rather than
// as AlreadyRegistered, and it is a deliberate opt-in, not a misconfiguration.
func TestExtendedGoCollectorIsTolerated(t *testing.T) {
	registry := prometheus.NewRegistry()
	registry.MustRegister(collectors.NewGoCollector(
		collectors.WithGoCollectorRuntimeMetrics(collectors.MetricsScheduler),
	))

	app := fiber.New()
	app.Use(New(Config{Registerer: registry, Gatherer: registry}))
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	get(t, app, "/hello")

	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, `http_requests_total{method="GET",path="/hello",status_code="200"}`) {
		t.Fatalf("expected the middleware to register alongside the extended collector, got %q", metrics)
	}
}

// TestFiberTimeoutIsRecordedAsTimeout covers Fiber's timeout middleware, which
// parks its 503 and copies it over the live response only after the chain unwinds
// - so reading ctx.Response() would report every production timeout as a success.
func TestFiberTimeoutIsRecordedAsTimeout(t *testing.T) {
	app := newAppWithMiddleware(Config{}, "")
	app.Get("/slow", timeout.New(func(c fiber.Ctx) error {
		select {
		case <-c.Context().Done():
			return c.Context().Err()
		case <-time.After(2 * time.Second):
			return c.SendString("too late")
		}
	}, timeout.Config{Timeout: 20 * time.Millisecond}))

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/slow", nil), noTimeoutConfig)
	if err != nil {
		t.Fatalf("unexpected request error: %v", err)
	}
	if resp.StatusCode != fiber.StatusServiceUnavailable {
		t.Fatalf("expected the client to receive 503, got %d", resp.StatusCode)
	}

	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, `http_requests_total{method="GET",path="/slow",status_code="503"} 1`) {
		t.Fatalf("expected the timeout to be recorded as 503, got %q", metrics)
	}
	if strings.Contains(metrics, `path="/slow",status_code="200"`) {
		t.Fatalf("expected no 200 series for the timed-out request, got %q", metrics)
	}
}

type spyContext struct {
	context.Context
	lookups *atomic.Int64
}

func (s spyContext) Value(key any) any {
	s.lookups.Add(1)
	return s.Context.Value(key)
}

func TestFiberTimeoutLeavesTheRequestToItsHandler(t *testing.T) {
	var lookups atomic.Int64
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	app := newAppWithMiddleware(Config{}, "")
	app.Get("/slow", timeout.New(func(c fiber.Ctx) error {
		c.SetContext(spyContext{Context: c.Context(), lookups: &lookups})
		<-release
		return c.SendString("late")
	}, timeout.Config{Timeout: 10 * time.Millisecond}))

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/slow", strings.NewReader("abcde")), noTimeoutConfig)
	if err != nil {
		t.Fatalf("unexpected request error: %v", err)
	}
	if resp.StatusCode != fiber.StatusServiceUnavailable {
		t.Fatalf("expected the client to receive 503, got %d", resp.StatusCode)
	}
	if n := lookups.Load(); n != 0 {
		t.Fatalf("expected the timed-out request's context to be left to its handler, got %d lookups", n)
	}

	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, `http_requests_total{method="GET",path="/slow",status_code="503"} 1`) {
		t.Fatalf("expected the timeout to be recorded as 503, got %q", metrics)
	}
	if !strings.Contains(metrics, `http_request_size_bytes_sum{method="GET",path="/slow",status_code="503"} 5`) {
		t.Fatalf("expected the timed-out request's announced length as its size, got %q", metrics)
	}
}

// TestTimedOutRequestIsLeftToItsHandler covers a handler that is still using its request:
// even a header lookup writes to it. In an app run by hand, timeout.New abandons only the
// Ctx of that app.
func TestTimedOutRequestIsLeftToItsHandler(t *testing.T) {
	for name, tc := range map[string]struct {
		target  string                // "/fails" gets to the handler by a restart of the error handler
		returns func(err error) error // which may return another error than that chain
		byHand  bool
	}{
		"same app":                     {target: "/slow"},
		"restarted chain":              {target: "/fails"},
		"restarted chain, error kept":  {target: "/fails", returns: func(error) error { return nil }},
		"restarted chain, other error": {target: "/fails", returns: func(error) error { return fiber.ErrNotFound }},
		"app run by hand":              {target: "/slow", byHand: true},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMiddleware(Config{DynamicLabels: map[string]func(fiber.Ctx) string{
				"tenant": func(fiber.Ctx) string { return "called" },
			}})
			var status int
			var mark any
			answered, done := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(answered) })
			t.Cleanup(release) // also if the request fails
			handler := timeout.New(func(c fiber.Ctx) error {
				defer close(done)
				c.Status(fiber.StatusOK)
				<-answered
				status, mark = c.Response().StatusCode(), c.Locals(handlingErrorKey{m})
				return nil
			}, timeout.Config{Timeout: 10 * time.Millisecond})
			if tc.byHand {
				inner := fiber.New()
				inner.Get("/slow", handler)
				handler = func(c fiber.Ctx) error {
					inner.Handler()(c.RequestCtx())
					return nil
				}
			}

			app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, _ error) error {
				c.Path("/slow")
				err := c.RestartRouting()
				if tc.returns != nil {
					return tc.returns(err)
				}
				return err
			}})
			var returned *fiber.Error
			var abandoned bool
			app.Use(func(c fiber.Ctx) error {
				err := c.Next()
				errors.As(err, &returned)
				abandoned = c.IsAbandoned()
				return err
			}, m.handle)
			app.Get("/slow", handler)
			app.Get("/fails", func(fiber.Ctx) error { return fiber.ErrTeapot })

			get(t, app, tc.target)
			release()
			<-done
			if returned == nil || returned.Code != fiber.StatusServiceUnavailable || !abandoned {
				t.Fatalf("expected middleware in front to see the timeout, got error %v, abandoned %v", returned, abandoned)
			}
			if status != fiber.StatusOK || mark == nil {
				t.Fatalf("expected the request not to be written to, got status %d and mark %v", status, mark)
			}
			want := `http_requests_total{method="GET",path="` + tc.target + `",status_code="503",tenant=""} 1`
			if metrics := getMetrics(t, app, ""); !strings.Contains(metrics, want) {
				t.Fatalf("expected %s, got %q", want, metrics)
			}
		})
	}
}

func TestFiberTimeoutReturnsTheTimeoutError(t *testing.T) {
	for name, cfg := range map[string]Config{
		"recorded":     {},
		"not recorded": {SkipStatusCodes: []int{fiber.StatusServiceUnavailable, fiber.StatusBadRequest}},
	} {
		t.Run(name, func(t *testing.T) {
			errs := make(chan error, 1)
			// Released only after the test: a handler done before the deadline could win timeout's select.
			release := make(chan struct{})
			t.Cleanup(func() { close(release) })
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				err := c.Next()
				errs <- err
				return err
			})
			app.Use(New(cfg))
			app.Get("/slow", timeout.New(func(c fiber.Ctx) error {
				<-release
				return c.SendString("late")
			}, timeout.Config{Timeout: 10 * time.Millisecond}))
			app.Get("/bad", func(fiber.Ctx) error { return fiber.ErrBadRequest })

			resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/slow", nil), noTimeoutConfig)
			if err != nil {
				t.Fatalf("unexpected request error: %v", err)
			}
			if resp.StatusCode != fiber.StatusServiceUnavailable {
				t.Fatalf("expected the client to receive 503, got %d", resp.StatusCode)
			}
			if err := <-errs; !errors.Is(err, fiber.ErrServiceUnavailable) {
				t.Fatalf("expected the timeout error to reach middleware mounted before, got %v", err)
			}

			resp, err = app.Test(httptest.NewRequest(fiber.MethodGet, "/bad", nil), noTimeoutConfig)
			if err != nil {
				t.Fatalf("unexpected request error: %v", err)
			}
			if resp.StatusCode != fiber.StatusBadRequest {
				t.Fatalf("expected the client to receive 400, got %d", resp.StatusCode)
			}
			if err := <-errs; err != nil {
				t.Fatalf("expected the answered error to be consumed, got %v", err)
			}
		})
	}
}

// TestSkippedURIErrorPropagates covers a route excluded by SkipURIs that returns
// an error. A skipped route records nothing, so there is no status to buy by
// consuming it - and the two other stand-aside paths already return it.
func TestSkippedURIErrorPropagates(t *testing.T) {
	var upstream []string

	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		err := c.Next()
		if err != nil {
			// Cloned: c.Path() aliases the request buffer, which the next
			// request reuses.
			upstream = append(upstream, strings.Clone(c.Path()))
		}
		return err
	})
	app.Use(New(Config{SkipURIs: []string{"/skipped"}}))

	boom := func(c fiber.Ctx) error {
		return fiber.NewError(fiber.StatusTeapot, "boom")
	}
	app.Get("/skipped", boom)
	app.Get("/tracked", boom)

	for _, path := range []string{"/skipped", "/tracked"} {
		resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, path, nil), noTimeoutConfig)
		if err != nil {
			t.Fatalf("unexpected request error for %s: %v", path, err)
		}
		if resp.StatusCode != fiber.StatusTeapot {
			t.Fatalf("expected %s to answer 418, got %d", path, resp.StatusCode)
		}
	}

	if !slices.Equal(upstream, []string{"/skipped"}) {
		t.Fatalf("expected only the skipped route's error to reach the middleware mounted first, got %v", upstream)
	}

	// The control: the tracked route is still recorded with the status the
	// error handler produced, which is what consuming the error buys.
	metrics := getMetrics(t, app, "")
	if !strings.Contains(metrics, `http_requests_total{method="GET",path="/tracked",status_code="418"}`) {
		t.Fatalf("expected the tracked route to be recorded as 418, got %q", metrics)
	}
	if strings.Contains(metrics, `path="/skipped"`) {
		t.Fatalf("expected the skipped route to record nothing, got %q", metrics)
	}
}

// TestSkipBodyResponseRecordsZero covers a handler that sets SkipBody itself.
// fasthttp drops the buffer however much was written, so measuring it reports
// bytes that never left. HEAD, 204 and 304 are settled by method and status.
func TestSkipBodyResponseRecordsZero(t *testing.T) {
	app := newAppWithMiddleware(Config{}, "")
	app.Get("/suppressed", func(c fiber.Ctx) error {
		if err := c.SendString(strings.Repeat("x", 4096)); err != nil {
			return err
		}
		c.Response().SkipBody = true
		return nil
	})
	app.Get("/sent", func(c fiber.Ctx) error {
		return c.SendString(strings.Repeat("x", 4096))
	})

	for _, path := range []string{"/suppressed", "/sent"} {
		get(t, app, path)
	}

	metrics := getMetrics(t, app, "")
	if size := gaugeValue(t, metrics, `http_response_size_bytes_sum{method="GET",path="/suppressed",status_code="200"}`); size != 0 {
		t.Fatalf("expected the suppressed body to be recorded as 0 bytes, got %v", size)
	}
	if size := gaugeValue(t, metrics, `http_response_size_bytes_sum{method="GET",path="/sent",status_code="200"}`); size != 4096 {
		t.Fatalf("expected the sent body to be recorded as 4096 bytes, got %v", size)
	}
}

// TestManyDynamicLabelsOverflowTheStackBuffer covers a label count past the
// fixed-size buffer instrument uses, which has to fall back to the heap.
func TestManyDynamicLabelsOverflowTheStackBuffer(t *testing.T) {
	dynamic := make(map[string]func(fiber.Ctx) string, 6)
	for i := range 6 {
		name := fmt.Sprintf("tenant%d", i)
		dynamic[name] = func(fiber.Ctx) string { return name }
	}

	app := newAppWithMiddleware(Config{DynamicLabels: dynamic}, "")
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})
	get(t, app, "/hello")

	metrics := getMetrics(t, app, "")
	want := `http_requests_total{method="GET",path="/hello",status_code="200",` +
		`tenant0="tenant0",tenant1="tenant1",tenant2="tenant2",` +
		`tenant3="tenant3",tenant4="tenant4",tenant5="tenant5"}`
	if !strings.Contains(metrics, want) {
		t.Fatalf("expected every dynamic label to survive the heap fallback, got %q", metrics)
	}
}

// TestPreParsedFormNeverReadsTheBody pins that no pre-parsed multipart path calls
// Request.Body(). fasthttp keeps the parsed parts and spills the large ones to
// temp files, so Body() re-marshals the whole upload just to take its length.
func TestPreParsedFormNeverReadsTheBody(t *testing.T) {
	for _, contentLength := range []int{-1, 0, 2048, 500000000} {
		t.Run(fmt.Sprint(contentLength), func(t *testing.T) {
			calls := 0
			payload := fakePayload{bodyCalls: &calls}

			requestBodySize(contentLength, 4096, true, payload)

			if calls != 0 {
				t.Fatalf("expected Body() never to be called for a pre-parsed form, got %d calls", calls)
			}
		})
	}
}

// TestUnmatchedLabelEndingInStarIsSkippable covers a label that itself ends in
// "*". Stripping the star off the entry before comparing left an identical
// SkipURIs entry matching nothing, so the traffic stayed recorded.
func TestUnmatchedLabelEndingInStarIsSkippable(t *testing.T) {
	app := newAppWithMiddleware(Config{
		TrackUnmatchedRequests: true,
		UnmatchedRouteLabel:    "missing*",
		SkipURIs:               []string{"missing*"},
	}, "")
	app.Get("/kept", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	get(t, app, "/nothing/here")
	get(t, app, "/kept")

	metrics := getMetrics(t, app, "")
	if strings.Contains(metrics, `path="missing*"`) {
		t.Fatalf("expected the entry to exclude the unmatched label, got %q", metrics)
	}
	if !strings.Contains(metrics, `path="/kept"`) {
		t.Fatalf("expected the real route to survive, got %q", metrics)
	}
}

// TestConcurrentRequestsShareSeries drives a few label sets from several
// goroutines at once: the race detector covers the cache, and the exact counts
// show racing inserts share one series.
func TestConcurrentRequestsShareSeries(t *testing.T) {
	app := newAppWithMiddleware(Config{
		DynamicLabels: map[string]func(fiber.Ctx) string{
			"tenant": func(c fiber.Ctx) string { return c.Get("X-Tenant", "none") },
		},
	}, "")
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendString("hi")
	})
	app.Get("/missing", func(c fiber.Ctx) error {
		return fiber.ErrNotFound
	})

	paths := []string{"/hello", "/missing"}
	tenants := []string{"acme", "globex", "initech"}
	// A multiple of both lengths, so every (path, tenant) pair is hit equally often.
	const workers, perWorker = 8, 60
	const perSeries = workers * perWorker / 6

	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range perWorker {
				req := httptest.NewRequest(fiber.MethodGet, paths[i%len(paths)], nil)
				req.Header.Set("X-Tenant", tenants[i%len(tenants)])
				if _, err := app.Test(req, noTimeoutConfig); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("unexpected request error: %v", err)
	}

	metrics := getMetrics(t, app, "")
	for _, tenant := range tenants {
		for path, status := range map[string]string{"/hello": "200", "/missing": "404"} {
			labels := fmt.Sprintf(`{method="GET",path=%q,status_code=%q,tenant=%q}`, path, status, tenant)
			if got := gaugeValue(t, metrics, "http_requests_total"+labels); got != perSeries {
				t.Fatalf("expected %d requests for %s, got %v", perSeries, labels, got)
			}
			if got := gaugeValue(t, metrics, "http_request_duration_seconds_count"+labels); got != perSeries {
				t.Fatalf("expected %d observations for %s, got %v", perSeries, labels, got)
			}
		}
	}
	if got := gaugeValue(t, metrics, `http_requests_in_progress{method="GET"}`); got != 0 {
		t.Fatalf("expected the in-flight gauge to settle back to 0, got %v", got)
	}
}

// TestManyDynamicLabelsShareOneKey covers a label set wider than the stack
// buffer in resolveSeries.
func TestManyDynamicLabelsShareOneKey(t *testing.T) {
	const count = 9

	labels := make(map[string]func(fiber.Ctx) string, count)
	for i := range count {
		header := "X-Label-" + strconv.Itoa(i)
		labels["l"+strconv.Itoa(i)] = func(c fiber.Ctx) string { return c.Get(header, "none") }
	}

	app := newAppWithMiddleware(Config{DynamicLabels: labels}, "")
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendString("hi")
	})

	// Rounds 0 and 2 share one label set, round 1 has its own.
	for round := range 3 {
		req := httptest.NewRequest(fiber.MethodGet, "/hello", nil)
		for i := range count {
			req.Header.Set("X-Label-"+strconv.Itoa(i), fmt.Sprintf("v%d-%d", i, round%2))
		}
		if _, err := app.Test(req, noTimeoutConfig); err != nil {
			t.Fatalf("unexpected request error: %v", err)
		}
	}

	series := func(variant int) string {
		var b strings.Builder
		b.WriteString("http_requests_total{")
		for i := range count {
			fmt.Fprintf(&b, "l%d=%q,", i, fmt.Sprintf("v%d-%d", i, variant))
		}
		b.WriteString(`method="GET",path="/hello",status_code="200"}`)
		return b.String()
	}

	metrics := getMetrics(t, app, "")
	if got := gaugeValue(t, metrics, series(0)); got != 2 {
		t.Fatalf("expected the repeated label set to count 2, got %v", got)
	}
	if got := gaugeValue(t, metrics, series(1)); got != 1 {
		t.Fatalf("expected the single label set to count 1, got %v", got)
	}
}

// TestInFlightGaugeCachesOnlyRoutableMethods pins that an unroutable method
// takes no cache entry, or the cache would grow with every method a client
// invents.
func TestInFlightGaugeCachesOnlyRoutableMethods(t *testing.T) {
	registry := prometheus.NewRegistry()
	m := &middleware{
		requestInFlight: promauto.With(registry).NewGaugeVec(
			prometheus.GaugeOpts{Name: "in_progress"}, []string{"method"}),
		inFlightGauges: newCache[inFlightKey, prometheus.Gauge](),
	}
	app := fiber.New()

	for i := range 1000 {
		m.inFlightGauge(app, "ATTACK"+strconv.Itoa(i)).Inc()
	}
	if n := m.inFlightGauges.size(); n != 0 {
		t.Fatalf("expected no cache entries for unroutable methods, got %d", n)
	}

	first := m.inFlightGauge(app, fiber.MethodGet)
	if again := m.inFlightGauge(app, fiber.MethodGet); again != first {
		t.Fatal("expected the cached gauge child to be returned on the second lookup")
	}
	if n := m.inFlightGauges.size(); n != 1 {
		t.Fatalf("expected one cache entry for a routable method, got %d", n)
	}

	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("gathering: %v", err)
	}
	if len(families) != 1 {
		t.Fatalf("expected one family, got %d", len(families))
	}
	for _, metric := range families[0].GetMetric() {
		if method := metric.GetLabel()[0].GetValue(); method != otherMethodLabel {
			continue
		}
		if got := metric.GetGauge().GetValue(); got != 1000 {
			t.Fatalf("expected the OTHER series to hold 1000, got %v", got)
		}
		return
	}
	t.Fatal("expected an OTHER series for the unroutable methods")
}

// TestInFlightGaugeHonorsEachAppsMethods covers one handler mounted on two apps
// whose RequestMethods differ.
func TestInFlightGaugeHonorsEachAppsMethods(t *testing.T) {
	registry := prometheus.NewRegistry()
	handler := New(Config{
		Registerer:              registry,
		Gatherer:                registry,
		DisableGoCollector:      true,
		DisableProcessCollector: true,
	})

	ok := func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	}

	dav := fiber.New(fiber.Config{RequestMethods: append(slices.Clone(fiber.DefaultMethods), "PROPFIND")})
	dav.Use(handler)
	dav.Add([]string{"PROPFIND"}, "/dav", ok)

	plain := fiber.New()
	plain.Use(handler)
	plain.Get("/hello", ok)

	for _, step := range []struct {
		app    *fiber.App
		method string
		path   string
	}{
		{plain, fiber.MethodGet, "/hello"},
		{dav, "PROPFIND", "/dav"},
		{dav, fiber.MethodGet, "/dav"},
	} {
		resp, err := step.app.Test(httptest.NewRequest(step.method, step.path, nil), noTimeoutConfig)
		if err != nil {
			t.Fatalf("%s %s: %v", step.method, step.path, err)
		}
		if step.method == "PROPFIND" && resp.StatusCode != fiber.StatusOK {
			t.Fatalf("expected PROPFIND /dav to be served, got %d", resp.StatusCode)
		}
	}

	methods := map[string]bool{}
	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("gathering: %v", err)
	}
	for _, family := range families {
		if family.GetName() != "http_requests_in_progress" {
			continue
		}
		for _, metric := range family.GetMetric() {
			methods[metric.GetLabel()[0].GetValue()] = true
		}
	}
	if !methods["PROPFIND"] || !methods[fiber.MethodGet] || methods[otherMethodLabel] {
		t.Fatalf("expected PROPFIND and GET series and no OTHER, got %v", methods)
	}
}

// TestResponseSizeSeriesAppearsOnFirstKnownObservation covers the lazy size
// children: a stream of unknown length creates no size series, a later sized
// response on the same series does.
func TestResponseSizeSeriesAppearsOnFirstKnownObservation(t *testing.T) {
	var sized atomic.Bool
	app := newAppWithMiddleware(Config{}, "")
	app.Get("/body", func(c fiber.Ctx) error {
		if sized.Load() {
			return c.SendString(strings.Repeat("s", 5000))
		}
		return c.SendStream(strings.NewReader(strings.Repeat("s", 5000)))
	})

	get(t, app, "/body")
	metrics := getMetrics(t, app, "")
	if got := gaugeValue(t, metrics, `http_requests_total{method="GET",path="/body",status_code="200"}`); got != 1 {
		t.Fatalf("expected the streamed request to be counted once, got %v", got)
	}
	if strings.Contains(metrics, `http_response_size_bytes_count{method="GET",path="/body",status_code="200"}`) {
		t.Fatalf("expected no response size series while every response on it streamed, got %q", metrics)
	}

	sized.Store(true)
	get(t, app, "/body")
	metrics = getMetrics(t, app, "")
	if got := gaugeValue(t, metrics, `http_response_size_bytes_count{method="GET",path="/body",status_code="200"}`); got != 1 {
		t.Fatalf("expected exactly the sized response to be observed, got %v", got)
	}
	if got := gaugeValue(t, metrics, `http_response_size_bytes_sum{method="GET",path="/body",status_code="200"}`); got != 5000 {
		t.Fatalf("expected response size 5000, got %v", got)
	}
}

// size counts the entries a cache holds.
func (c *cache[K, V]) size() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(*c.snapshot.Load()) + len(c.pending)
}

// TestCacheFoldsPendingIntoSnapshot pins when pending entries are folded: on
// every insert while small, then by batch size or by reader hits.
func TestCacheFoldsPendingIntoSnapshot(t *testing.T) {
	c := newCache[int, int]()

	snapshotLen := func() int { return len(*c.snapshot.Load()) }
	pendingLen := func() int {
		c.mu.RLock()
		defer c.mu.RUnlock()
		return len(c.pending)
	}

	// Below eight entries the threshold is one, so every insert folds.
	for i := range 8 {
		c.insert(i, i)
		if snapshotLen() != i+1 || pendingLen() != 0 {
			t.Fatalf("after insert %d: snapshot %d pending %d, expected everything folded", i, snapshotLen(), pendingLen())
		}
	}

	// At 16 entries the threshold is two: one insert waits in pending.
	for i := 8; i < 16; i++ {
		c.insert(i, i)
	}
	if snapshotLen() != 16 || pendingLen() != 0 {
		t.Fatalf("expected 16 folded entries, got snapshot %d pending %d", snapshotLen(), pendingLen())
	}
	c.insert(16, 16)
	if snapshotLen() != 16 || pendingLen() != 1 {
		t.Fatalf("expected the 17th entry to wait in pending, got snapshot %d pending %d", snapshotLen(), pendingLen())
	}
	if v, ok := c.lookup(16); !ok || v != 16 {
		t.Fatalf("expected the pending entry to be found, got %v %v", v, ok)
	}

	// A second insert reaches the threshold and folds both.
	c.insert(17, 17)
	if snapshotLen() != 18 || pendingLen() != 0 {
		t.Fatalf("expected both pending entries folded, got snapshot %d pending %d", snapshotLen(), pendingLen())
	}

	// Readers fold a lone pending entry after enough hits.
	c.insert(18, 18)
	for range foldAfterPendingHits - 1 {
		if _, ok := c.lookup(18); !ok {
			t.Fatal("expected the pending entry to be found")
		}
	}
	if pendingLen() != 1 {
		t.Fatalf("expected the entry to still be pending after %d hits, got pending %d", foldAfterPendingHits-1, pendingLen())
	}
	if _, ok := c.lookup(18); !ok {
		t.Fatal("expected the pending entry to be found")
	}
	if snapshotLen() != 19 || pendingLen() != 0 {
		t.Fatalf("expected the hit count to fold the entry, got snapshot %d pending %d", snapshotLen(), pendingLen())
	}

	// An insert that lost a race keeps the existing value.
	if kept := c.insert(5, 500); kept != 5 {
		t.Fatalf("expected the first value to be kept, got %d", kept)
	}
	for i := range 19 {
		if v, ok := c.lookup(i); !ok || v != i {
			t.Fatalf("lookup(%d) = %v, %v", i, v, ok)
		}
	}
	if _, ok := c.lookup(99); ok {
		t.Fatal("expected a missing key to be reported missing")
	}
}

// TestDynamicLabelHashCollisionFallsBack plants a cache entry for another value
// set under the hash a request produces: the request must still be recorded
// with its own values and leave the entry alone.
func TestDynamicLabelHashCollisionFallsBack(t *testing.T) {
	registry := prometheus.NewRegistry()
	m := newMiddleware(Config{
		Registerer:              registry,
		Gatherer:                registry,
		DisableGoCollector:      true,
		DisableProcessCollector: true,
		DynamicLabels: map[string]func(fiber.Ctx) string{
			"tenant": func(c fiber.Ctx) string { return c.Get("X-Tenant", "none") },
		},
	})
	app := fiber.New()
	app.Use(m.handle)
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendString("hi")
	})

	// The planted series is a real one, resolved for "globex", stored where
	// "acme" will look.
	planted := m.newSeries([]string{"globex"}, "/hello", fiber.MethodGet, fiber.StatusOK, "2xx")
	key := seriesKey{path: "/hello", method: fiber.MethodGet, status: fiber.StatusOK, dynamic: hashDynamic(m.seed, []string{"acme"})}
	m.series.insert(key, planted)

	for range 3 {
		req := httptest.NewRequest(fiber.MethodGet, "/hello", nil)
		req.Header.Set("X-Tenant", "acme")
		if _, err := app.Test(req, noTimeoutConfig); err != nil {
			t.Fatalf("unexpected request error: %v", err)
		}
	}

	metrics := getMetrics(t, app, "")
	if got := gaugeValue(t, metrics, `http_requests_total{method="GET",path="/hello",status_code="200",tenant="acme"}`); got != 3 {
		t.Fatalf("expected the colliding requests to be recorded under their own tenant, got %v", got)
	}
	if strings.Contains(metrics, `tenant="globex"} 1`) || strings.Contains(metrics, `tenant="globex"} 2`) || strings.Contains(metrics, `tenant="globex"} 3`) {
		t.Fatalf("expected the planted series to stay untouched, got %q", metrics)
	}
	if cached, ok := m.series.lookup(key); !ok || cached != planted {
		t.Fatal("expected the planted entry to keep its slot")
	}
	if n := m.series.size(); n != 1 {
		t.Fatalf("expected the colliding requests to add no entry, got %d", n)
	}
}

// TestInvalidUTF8DynamicValueIsNotCached covers a value with invalid UTF-8: it
// is recorded with the replacement every time and never enters the cache, which
// would otherwise grow with every distinct invalid input mapping to one label.
func TestInvalidUTF8DynamicValueIsNotCached(t *testing.T) {
	registry := prometheus.NewRegistry()
	m := newMiddleware(Config{
		Registerer:              registry,
		Gatherer:                registry,
		DisableGoCollector:      true,
		DisableProcessCollector: true,
		DynamicLabels: map[string]func(fiber.Ctx) string{
			"tenant": func(c fiber.Ctx) string { return c.Get("X-Tenant") },
		},
	})
	app := fiber.New()
	app.Use(m.handle)
	app.Get("/hello", func(c fiber.Ctx) error {
		return c.SendString("hi")
	})

	// Three distinct invalid inputs that all normalize to one label.
	for _, raw := range []string{"\xff\xfe", "\xfe", "\xff\xff\xfe"} {
		req := httptest.NewRequest(fiber.MethodGet, "/hello", nil)
		req.Header.Set("X-Tenant", raw)
		if _, err := app.Test(req, noTimeoutConfig); err != nil {
			t.Fatalf("unexpected request error: %v", err)
		}
	}

	metrics := getMetrics(t, app, "")
	if got := gaugeValue(t, metrics, `http_requests_total{method="GET",path="/hello",status_code="200",tenant="�"}`); got != 3 {
		t.Fatalf("expected every request to be recorded with the replacement, got %v", got)
	}
	if n := m.series.size(); n != 0 {
		t.Fatalf("expected invalid values to take no cache entry, got %d", n)
	}
}

// TestDurationStartsWhereFasthttpHandsOver pins that middleware mounted before
// this one is part of the recorded duration.
func TestDurationStartsWhereFasthttpHandsOver(t *testing.T) {
	const upstreamCost = 80 * time.Millisecond

	for _, track := range []bool{false, true} {
		t.Run(fmt.Sprintf("TrackUnmatchedRequests=%t", track), func(t *testing.T) {
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				time.Sleep(upstreamCost)
				return c.Next()
			})
			app.Use(New(Config{
				DisableGoCollector:      true,
				DisableProcessCollector: true,
				TrackUnmatchedRequests:  track,
			}))
			app.Get("/fast", func(c fiber.Ctx) error {
				return c.SendString("ok")
			})

			get(t, app, "/fast")

			metrics := getMetrics(t, app, "")
			series := `http_request_duration_seconds_sum{method="GET",path="/fast",status_code="200"}`
			if seconds := gaugeValue(t, metrics, series); seconds < upstreamCost.Seconds() {
				t.Fatalf("expected the upstream middleware's %s to be part of the duration, got %vs", upstreamCost, seconds)
			}
		})
	}
}

// TestDurationWithoutFasthttpTimestampReadsTheClock covers a handler driven
// outside fasthttp's server, whose context carries no timestamp.
func TestDurationWithoutFasthttpTimestampReadsTheClock(t *testing.T) {
	registry := prometheus.NewRegistry()
	app := fiber.New()
	app.Use(New(Config{
		Registerer:              registry,
		Gatherer:                registry,
		DisableGoCollector:      true,
		DisableProcessCollector: true,
	}))
	app.Get("/fast", func(c fiber.Ctx) error {
		return c.SendString("ok")
	})

	// Init stamps the context since fasthttp 1.75, so fill a zero one instead.
	var fctx fasthttp.RequestCtx
	fctx.Request.Header.SetMethod(fiber.MethodGet)
	fctx.Request.SetRequestURI("/fast")
	if !fctx.Time().IsZero() {
		t.Fatal("expected a request context initialised outside the server to carry no timestamp")
	}
	app.Handler()(&fctx)
	if status := fctx.Response.StatusCode(); status != fiber.StatusOK {
		t.Fatalf("expected 200, got %d", status)
	}

	histogram := durationHistogram(t, registry)
	if histogram.GetSampleCount() != 1 {
		t.Fatalf("expected one observation, got %d", histogram.GetSampleCount())
	}
	if seconds := histogram.GetSampleSum(); seconds < 0 || seconds > 1 {
		t.Fatalf("expected a duration measured from the middleware's own clock read, got %vs", seconds)
	}
}

// TestRejectedRequestIsLeftToFiber covers requests fasthttp refuses to read. Fiber runs the
// Use chain for them, keeps the headers set there for its own answer, and then runs the
// error handler, once, for the rejection.
func TestRejectedRequestIsLeftToFiber(t *testing.T) {
	tooLarge := fiber.ErrRequestEntityTooLarge
	for name, tc := range map[string]struct {
		target           string
		transferEncoding []string
		answer           int // of the Use chain, 0 for an error
		rejection        *fiber.Error
	}{
		"chain fails":   {"/", nil, 0, tooLarge},
		"chain answers": {"/", []string{"chunked"}, fiber.StatusServiceUnavailable, tooLarge},
		"scrape":        {"/metrics", nil, fiber.StatusOK, tooLarge},
		"not recorded":  {"/", []string{"gzip", "chunked"}, fiber.StatusNotFound, fiber.ErrNotImplemented},
	} {
		t.Run(name, func(t *testing.T) {
			var handled []error
			var cacheControl string
			app := fiber.New(fiber.Config{BodyLimit: 1, ErrorHandler: func(c fiber.Ctx, err error) error {
				cacheControl += c.GetRespHeader(fiber.HeaderCacheControl)
				if handled = append(handled, err); len(handled) < 10 {
					_ = c.RestartRouting()
				}
				return fiber.DefaultErrorHandler(c, err)
			}})
			app.Use(New(Config{TrackUnmatchedRequests: true}), func(c fiber.Ctx) error {
				if tc.answer == 0 {
					return fiber.ErrForbidden
				}
				return c.SendStatus(tc.answer)
			})

			req := httptest.NewRequest(fiber.MethodPost, tc.target, strings.NewReader("too large"))
			req.TransferEncoding = tc.transferEncoding
			_, _ = app.Test(req, noTimeoutConfig) // reports the read error instead of a response
			if !slices.Equal(handled, []error{tc.rejection}) || cacheControl != "" {
				t.Fatalf("expected Fiber to answer %v, got %v handled, Cache-Control %q", tc.rejection, handled, cacheControl)
			}

			metrics, want := getMetrics(t, app, ""), 0
			if tc.rejection == tooLarge {
				want = 1
			}
			if strings.Count(metrics, "\nhttp_requests_total{") != want ||
				strings.Count(metrics, `http_requests_total{method="POST",path="/__unmatched__",status_code="413"} 1`) != want ||
				strings.Contains(metrics, "_size_bytes_count{") {
				t.Fatalf("expected %d rejections recorded, without sizes, got %q", want, metrics)
			}
		})
	}
}

// A request rejected before routing must not be charged the keep-alive idle time.
func TestRejectedRequestDurationExcludesKeepAliveIdle(t *testing.T) {
	const idle = 300 * time.Millisecond

	registry := prometheus.NewRegistry()
	app := fiber.New(fiber.Config{BodyLimit: 16})
	app.Use(New(Config{
		Registerer:              registry,
		Gatherer:                registry,
		DisableGoCollector:      true,
		DisableProcessCollector: true,
		TrackUnmatchedRequests:  true,
	}))
	app.Post("/upload", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusNoContent)
	})

	send := dialRaw(t, app)
	post := func(body string) int {
		t.Helper()
		return send(fmt.Sprintf("POST /upload HTTP/1.1\r\nHost: example.com\r\nContent-Length: %d\r\n\r\n%s", len(body), body))
	}

	if status := post("ok"); status != fiber.StatusNoContent {
		t.Fatalf("expected 204, got %d", status)
	}
	time.Sleep(idle)
	if status := post(strings.Repeat("x", 64)); status != fiber.StatusRequestEntityTooLarge {
		t.Fatalf("expected the body over BodyLimit to be rejected with 413, got %d", status)
	}

	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("gathering metrics: %v", err)
	}
	var rejected *dto.Histogram
	for _, family := range families {
		if family.GetName() != "http_request_duration_seconds" {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "path" && label.GetValue() == "/__unmatched__" {
					rejected = metric.GetHistogram()
				}
			}
		}
	}
	if rejected.GetSampleCount() != 1 {
		t.Fatalf("expected the rejected request to be recorded once as unmatched, got %d", rejected.GetSampleCount())
	}
	if seconds := rejected.GetSampleSum(); seconds >= (idle / 2).Seconds() {
		t.Fatalf("expected the duration to exclude the %s the connection sat idle, got %vs", idle, seconds)
	}
}
