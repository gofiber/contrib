package otel

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"reflect"
	"sync/atomic"
	"time"

	"github.com/gofiber/contrib/v3/otel/internal"

	"github.com/gofiber/fiber/v3"
	"github.com/valyala/fasthttp"
	otelcontrib "go.opentelemetry.io/contrib"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/codes"
	otellog "go.opentelemetry.io/otel/log"
	lognoop "go.opentelemetry.io/otel/log/noop"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	oteltrace "go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
)

const (
	tracerKey           = "gofiber-contrib-tracer-fiber"
	instrumentationName = "github.com/gofiber/contrib/v3/otel"

	MetricNameHTTPServerRequestDuration  = "http.server.request.duration"
	MetricNameHTTPServerRequestBodySize  = "http.server.request.body.size"
	MetricNameHTTPServerResponseBodySize = "http.server.response.body.size"
	MetricNameHTTPServerActiveRequests   = "http.server.active_requests"

	// Unit constants for deprecated metric units
	UnitDimensionless = "1"
	UnitBytes         = "By"
	UnitSeconds       = "s"
	UnitRequest       = "{request}"

	// Deprecated: use MetricNameHTTPServerRequestDuration.
	MetricNameHttpServerDuration = MetricNameHTTPServerRequestDuration
	// Deprecated: use MetricNameHTTPServerRequestBodySize.
	MetricNameHttpServerRequestSize = MetricNameHTTPServerRequestBodySize
	// Deprecated: use MetricNameHTTPServerResponseBodySize.
	MetricNameHttpServerResponseSize = MetricNameHTTPServerResponseBodySize
	// Deprecated: use MetricNameHTTPServerActiveRequests.
	MetricNameHttpServerActiveRequests = MetricNameHTTPServerActiveRequests
	// Deprecated: kept for backward compatibility with legacy millisecond-based metrics.
	// New duration metrics use UnitSeconds.
	UnitMilliseconds = "ms"
)

// httpServerRequestDurationBoundaries are the buckets semconv recommends, in seconds.
var httpServerRequestDurationBoundaries = []float64{0.005, 0.01, 0.025, 0.05, 0.075, 0.1, 0.25, 0.5, 0.75, 1, 2.5, 5, 7.5, 10}

var (
	panicErrorType         = semconv.ErrorTypeKey.String("panic")
	callbackPanicErrorType = semconv.ErrorTypeKey.String("response_callback_panic")
)

// spanEndOptions make span.End record the stack of an in-flight panic.
var spanEndOptions = []oteltrace.SpanEndOption{oteltrace.WithStackTrace(true)}

var serverSpanKind = oteltrace.WithSpanKind(oteltrace.SpanKindServer)

var newRootSpan = oteltrace.WithNewRoot()

// New returns a fiber handler that traces and measures incoming requests.
func New(opts ...Option) fiber.Handler {
	cfg := config{
		clientIP: true,
	}
	for _, opt := range opts {
		opt.apply(&cfg)
	}

	return newMiddleware(cfg).handle
}

// Middleware returns fiber handler which will trace incoming requests.
//
// Deprecated: use New.
func Middleware(opts ...Option) fiber.Handler {
	return New(opts...)
}

type middleware struct {
	config

	tracer oteltrace.Tracer
	// tracing is false for an explicit no-op tracer provider.
	tracing bool
	metrics *serverMetrics // nil with WithoutMetrics
	logger  otellog.Logger // nil without WithLoggerProvider or with a no-op one

	serverPortAttr attribute.KeyValue

	requestHeaders  []capturedHeader
	responseHeaders []capturedHeader

	settings atomic.Pointer[appSettings]
}

// appSettings caches what requests need from App.Config, which copies the whole config.
type appSettings struct {
	app                      *fiber.App
	disableHeaderNormalizing bool
}

func newMiddleware(cfg config) *middleware {
	m := &middleware{config: cfg}

	if m.TracerProvider == nil {
		m.TracerProvider = otel.GetTracerProvider()
	}
	m.tracer = m.TracerProvider.Tracer(
		instrumentationName,
		oteltrace.WithInstrumentationVersion(otelcontrib.Version()),
		oteltrace.WithSchemaURL(semconv.SchemaURL),
	)
	switch m.TracerProvider.(type) {
	case tracenoop.TracerProvider, *tracenoop.TracerProvider:
	default:
		m.tracing = true
	}

	if !m.withoutMetrics {
		if m.MeterProvider == nil {
			m.MeterProvider = otel.GetMeterProvider()
		}
		m.metrics = newServerMetrics(m.MeterProvider.Meter(
			instrumentationName,
			metric.WithInstrumentationVersion(otelcontrib.Version()),
			metric.WithSchemaURL(semconv.SchemaURL),
		))
		// Without attribute callbacks the attribute sets are bounded, so they can be cached.
		m.metrics.cacheable = m.CustomMetricAttributes == nil && m.CustomResponseMetricAttributes == nil
	}

	switch m.LoggerProvider.(type) {
	case nil, lognoop.LoggerProvider, *lognoop.LoggerProvider:
	default:
		m.logger = m.LoggerProvider.Logger(
			instrumentationName,
			otellog.WithInstrumentationVersion(otelcontrib.Version()),
			otellog.WithSchemaURL(semconv.SchemaURL),
		)
	}

	if m.Propagators == nil {
		m.Propagators = otel.GetTextMapPropagator()
	}
	m.requestHeaders = capturedHeaders("http.request.header.", m.CapturedRequestHeaders)
	m.responseHeaders = capturedHeaders("http.response.header.", m.CapturedResponseHeaders)
	if m.Port != nil {
		m.serverPortAttr = semconv.ServerPort(*m.Port)
	}

	return m
}

// requestPhase tells the deferred end what a panic interrupted.
type requestPhase uint8

const (
	phaseChain     requestPhase = iota // handler chain and error handler
	phaseCallbacks                     // response attribute callbacks
	phaseDone
)

// request is the state of one request, kept on the stack.
type request struct {
	ctx    context.Context
	parent context.Context // restored when the request ends
	cancel context.CancelFunc
	span   oteltrace.Span
	start  time.Time
	phase  requestPhase
	method string
	// refusal is what refusalStatus returned.
	refusal int

	requestSize       int64
	responseSize      int64
	requestSizeKnown  bool
	responseSizeKnown bool

	// Set once the chain is done.
	timedOut *fasthttp.Response // what timedOutResponse returned
	status   int
	route    string
	chainErr error
	naming   bool // set while SpanNameFormatter runs, so one that panics is not called again

	// Set at start only with logs.
	path       string
	serverPort attribute.KeyValue

	// The fields below are set only when metrics is true; scheme also with logs.
	metrics           bool
	scheme            string
	http11            bool
	metricAttrs       []attribute.KeyValue // for uncached attribute sets
	activeOpts        []metric.AddOption   // nil when active_requests was not incremented
	customMetricAttrs []attribute.KeyValue
}

// handlingErrorKey is the key of the user value that marks a request while m records it and is the one to
// handle its error.
type handlingErrorKey struct{ m *middleware }

func (m *middleware) handle(c fiber.Ctx) error {
	// Routing was restarted. The pass under way records the request, and the error of this chain goes to
	// whoever restarted it.
	if c.RequestCtx().UserValue(handlingErrorKey{m}) != nil {
		return c.Next()
	}
	skip := m.Next != nil && m.Next(c) // it may panic, so there is no mark yet
	c.RequestCtx().SetUserValue(handlingErrorKey{m}, true)

	// Don't execute middleware if Next returns true
	if skip {
		return c.Next()
	}

	// A request refused with a 5xx (the peer reset the connection, an unsupported transfer coding)
	// tells nothing about the service, so it gets no telemetry.
	refusal := refusalStatus(c)
	if refusal >= fiber.StatusInternalServerError {
		return c.Next()
	}

	fiber.StoreInContext(c, tracerKey, m.tracer)

	// What is recorded of the request is read now: after a timeout, its handler goes on using it.
	r := request{start: time.Now(), method: c.Method(), refusal: refusal}
	// Handlers get a context canceled when the request ends; outer middleware gets its own back.
	r.parent = c.Context()
	base, cancel := context.WithCancel(r.parent)
	r.cancel = cancel
	r.requestSize, r.requestSizeKnown = requestBodySize(c)

	settings := m.appSettings(c.App())
	ctx := m.Propagators.Extract(base, requestCarrierFor(&c.Request().Header, settings))
	if m.tracing {
		opts := make([]oteltrace.SpanStartOption, 0, 5+len(m.SpanStartOptions))
		opts = append(opts,
			oteltrace.WithAttributes(m.startAttributes(c, &r, settings)...),
			serverSpanKind,
			oteltrace.WithTimestamp(r.start),
		)
		if m.PublicEndpointFn != nil && m.PublicEndpointFn(c) {
			// Untrusted callers get a new trace, linked to theirs.
			opts = append(opts, newRootSpan)
			if caller := oteltrace.SpanContextFromContext(ctx); caller.IsValid() && caller.IsRemote() {
				opts = append(opts, oteltrace.WithLinks(oteltrace.Link{SpanContext: caller}))
			}
			ctx = withoutCaller(base, ctx)
		}
		opts = append(opts, m.SpanStartOptions...)

		// Named after the method until the route is known.
		ctx, r.span = m.tracer.Start(ctx, r.method, opts...)
	} else {
		if m.PublicEndpointFn != nil && m.PublicEndpointFn(c) {
			ctx = withoutCaller(base, ctx)
		}
		// Hand on the caller's span context, as a no-op tracer would.
		r.span = oteltrace.SpanFromContext(ctx)
		if r.span.IsRecording() {
			// Another component's span: wrapped so nothing here ends or annotates it.
			ctx, r.span = m.tracer.Start(ctx, "")
		}
	}
	r.ctx = ctx
	// Deferred directly so the SDK records an in-flight panic.
	defer r.span.End(spanEndOptions...)

	// pass the span through userContext
	c.SetContext(ctx)

	// Deferred before any callback or handler runs, so a panic still ends the telemetry.
	defer m.end(c, &r)

	if m.logger != nil {
		m.startLog(c, &r)
	}
	if m.metrics != nil && m.metrics.enabled(ctx) {
		m.startMetrics(c, &r)
	}

	// serve the request to the next middleware
	err := c.Next()
	r.chainErr = err
	if err != nil {
		// Not RecordError: it keeps the error's own text, which may alias this request's buffers.
		if r.span.IsRecording() {
			r.span.AddEvent(semconv.ExceptionEventName, oteltrace.WithAttributes(exceptionAttributes(err)...))
		}
		// Run the error handler now, as Fiber's logger does, so the recorded status is the one sent.
		// For a refusal Fiber runs it, and the headers a run here set would go out with that answer.
		if refusal == 0 && timedOutResponse(c) == nil {
			err = c.App().ErrorHandler(c, err)
			if timedOut := timedOutResponse(c); timedOut != nil {
				// The chain it restarted has timed out, so the response is in use there. Middleware before
				// us gets that error, not another one the error handler may return.
				if fiberErr, ok := errors.AsType[*fiber.Error](err); !ok || fiberErr == nil || fiberErr.Code != timedOut.StatusCode() {
					err = nil
				}
			} else if err != nil {
				_ = c.SendStatus(fiber.StatusInternalServerError) //nolint:errcheck // mirrors Fiber's own fallback
			}
		}
	}
	r.phase = phaseCallbacks

	r.timedOut = timedOutResponse(c)
	response := r.sentResponse(c)
	r.status = response.StatusCode()
	r.route = routePattern(c)
	r.responseSize, r.responseSizeKnown = responseBodySize(r.method, response)
	if refusal != 0 && r.timedOut == nil {
		// Fiber drops what the chain wrote and runs the error handler for the refusal next.
		r.status, r.responseSizeKnown = refusal, false
	}

	// No callback gets c after a timeout: even reading a header writes to the request its handler uses.
	if r.timedOut == nil && r.metrics && m.CustomResponseMetricAttributes != nil {
		r.customMetricAttrs = m.CustomResponseMetricAttributes(c)
	}
	recording := r.span.IsRecording()
	var (
		customSpanAttrs []attribute.KeyValue
		spanName        string
	)
	if recording {
		if r.timedOut == nil && m.CustomResponseAttributes != nil {
			customSpanAttrs = m.CustomResponseAttributes(c)
		}
		spanName = m.spanName(c, &r)
	}
	r.phase = phaseDone
	// Handlers may have replaced the context.
	if r.timedOut == nil {
		ctx = c.Context()
	}
	m.setTraceHeaders(c, ctx, &r)

	if recording {
		spanStatus, spanMessage := internal.SpanStatusFromHTTPStatusCodeAndSpanKind(r.status, oteltrace.SpanKindServer)

		attrs := make([]attribute.KeyValue, 0, 4+len(m.responseHeaders)+len(customSpanAttrs))
		attrs = append(attrs, semconv.HTTPResponseStatusCode(r.status))
		if r.route != "" {
			attrs = append(attrs, semconv.HTTPRoute(r.route))
		}
		if spanStatus == codes.Error {
			attrs = append(attrs, statusErrorType(r.status))
		}
		if r.responseSizeKnown {
			attrs = append(attrs, semconv.HTTPResponseBodySize(int(r.responseSize)))
		}
		sentHeader := &response.Header
		if r.timedOut != nil {
			// A lookup writes to the header, and behind a timeout.New fasthttp may be sending this one.
			sentHeader = new(fasthttp.ResponseHeader)
			response.Header.CopyTo(sentHeader)
		}
		for _, header := range m.responseHeaders {
			if headerValues := responseHeaderValues(sentHeader, header.name, settings.disableHeaderNormalizing); len(headerValues) > 0 {
				attrs = append(attrs, header.key.StringSlice(headerValues))
			}
		}
		r.span.SetAttributes(appendValid(attrs, customSpanAttrs)...)
		r.span.SetName(validString(spanName))
		r.span.SetStatus(spanStatus, spanMessage)
	}

	// As in Fiber's logger: the timeout error keeps middleware before us off the handler's response.
	if r.timedOut != nil {
		// An app run on c.RequestCtx() answers its own errors, and the error handler may keep that of a restart.
		return cmp.Or[error](err, fiber.NewError(r.status))
	}
	return nil
}

// withoutCaller keeps only the extracted baggage: the global tracer ignores WithNewRoot until an
// SDK is installed, and B3 keeps its debug flag beside the span context.
func withoutCaller(base, extracted context.Context) context.Context {
	ctx := baggage.ContextWithBaggage(base, baggage.FromContext(extracted))
	if oteltrace.SpanContextFromContext(ctx).IsRemote() {
		ctx = oteltrace.ContextWithSpanContext(ctx, oteltrace.SpanContext{})
	}

	return ctx
}

// replayPackage is the package of the key Fiber marks a refused request with. Being internal, it
// cannot be imported, so the key is recognised by the package its type belongs to.
var replayPackage = reflect.TypeFor[fiber.App]().PkgPath() + "/internal/errorreplay"

// refusalStatus returns 0, or the status Fiber gave a request the server refused while reading it.
// Fiber runs the Use chain for such a request all the same, with the routes skipped, discards the
// error and the body the chain produced, and sends its own answer with the headers the chain left.
// Call it before the chain runs: the chain may overwrite the status. Middleware in front may have
// done so already, which cannot be told, as Fiber keeps the status nowhere else.
func refusalStatus(c fiber.Ctx) (status int) {
	c.RequestCtx().VisitUserValuesAll(func(key, _ any) {
		if key != nil && reflect.TypeOf(key).PkgPath() == replayPackage {
			status = c.Response().StatusCode()
		}
	})
	return status
}

// timedOutResponse returns what fasthttp sends for a request a timeout gave up on, or nil.
// The request and the response on c then stay with the handler, which may still be using them.
func timedOutResponse(c fiber.Ctx) *fasthttp.Response {
	// An atomic load: a timeout.New in front may be storing the response right now.
	response := c.RequestCtx().LastTimeoutErrorResponse()
	if response != nil {
		// A timeout.New in an app run on c.RequestCtx() abandons that app's Ctx only. Fiber would
		// release this one, and with it clear the context the handler still uses.
		c.Abandon()
	}

	return response
}

// sentResponse returns the response the client receives, to read from.
func (r *request) sentResponse(c fiber.Ctx) *fasthttp.Response {
	if r.timedOut != nil {
		return r.timedOut
	}

	return c.Response()
}

// setTraceHeaders writes the trace ID header and the response propagators' fields.
func (m *middleware) setTraceHeaders(c fiber.Ctx, ctx context.Context, r *request) {
	// Neither response is ours after a timeout: c's is the handler's, the other may be in flight.
	if r.timedOut != nil {
		return
	}

	header := &c.Response().Header
	folding := m.appSettings(c.App()).disableHeaderNormalizing

	if m.TraceResponseHeader != "" {
		if traceID := r.span.SpanContext().TraceID(); traceID.IsValid() {
			var encoded [2 * len(traceID)]byte
			hex.Encode(encoded[:], traceID[:])
			if folding {
				deleteOtherSpellings(header, m.TraceResponseHeader)
			}
			header.SetBytesV(m.TraceResponseHeader, encoded[:])
		}
	}

	// A shared cache serves the headers it stored to other clients. So no propagator is given the span's
	// tracestate, and only one chosen for responses the baggage and whatever else ctx holds.
	spanContext := oteltrace.SpanContextFromContext(ctx).WithTraceState(oteltrace.TraceState{})
	propagators := m.ResponsePropagators
	if propagators == nil {
		propagators, ctx = m.Propagators, context.Background()
	}

	// Propagate tracing context as headers in outbound response
	var carrier propagation.TextMapCarrier = (*responseCarrier)(header)
	if folding {
		carrier = foldingResponseCarrier{(*responseCarrier)(header)}
	}
	propagators.Inject(oteltrace.ContextWithSpanContext(ctx, spanContext), carrier)
}

// end finishes the request's telemetry, on a panic too, which it does not recover.
func (m *middleware) end(c fiber.Ctx, r *request) {
	switch r.phase {
	case phaseChain:
		// A handler panicked; the recovery middleware decides the status later.
		r.timedOut = timedOutResponse(c)
		r.route = routePattern(c)
		if r.route != "" {
			r.span.SetAttributes(semconv.HTTPRoute(r.route))
		}
		r.span.SetAttributes(panicErrorType)
		r.span.SetStatus(codes.Error, "")
	case phaseCallbacks:
		if r.route != "" {
			r.span.SetAttributes(semconv.HTTPRoute(r.route))
		}
		r.span.SetAttributes(callbackPanicErrorType)
		r.span.SetStatus(codes.Error, "")
	}

	if r.metrics {
		m.recordMetrics(r)
	}

	ctx := r.ctx
	// A timed-out handler keeps the context it was given, and its user values to itself.
	if r.timedOut == nil {
		if r.phase != phaseDone {
			ctx = c.Context()
		}
		c.SetContext(r.parent)
		// After a refusal Fiber runs the error handler next, and that may restart routing.
		if r.refusal == 0 {
			c.RequestCtx().SetUserValue(handlingErrorKey{m}, nil)
		}
	}
	// A body stream is written after return and may watch ctx.Done(), so its context is
	// left uncanceled - unless the parent is cancelable, where that would leak.
	if !r.sentResponse(c).IsBodyStream() || r.parent.Done() != nil {
		r.cancel()
	}

	if m.logger != nil {
		// Deferred: runs last, also when the formatter or a propagator below panics.
		defer m.emitLog(context.WithoutCancel(r.ctx), r)
	}

	if r.phase != phaseDone {
		// After the cleanup: the propagators and the formatter are application code and may panic.
		m.setTraceHeaders(c, ctx, r)
		if r.span.IsRecording() {
			r.span.SetName(validString(m.spanName(c, r)))
		}
	}
}

func requestCarrierFor(header *fasthttp.RequestHeader, settings *appSettings) propagation.TextMapCarrier {
	if settings.disableHeaderNormalizing {
		return (*foldingRequestCarrier)(header)
	}

	return (*requestCarrier)(header)
}

// appSettings caches the last app's settings: a middleware usually serves one app.
func (m *middleware) appSettings(app *fiber.App) *appSettings {
	if settings := m.settings.Load(); settings != nil && settings.app == app {
		return settings
	}

	settings := &appSettings{
		app:                      app,
		disableHeaderNormalizing: app.Config().DisableHeaderNormalizing,
	}
	m.settings.Store(settings)

	return settings
}

// spanName returns what SpanNameFormatter makes of c. Without one, after a timeout and when it has
// panicked before, that is "{method} {route}", or "{method}" without a route.
func (m *middleware) spanName(c fiber.Ctx, r *request) string {
	switch {
	case m.SpanNameFormatter != nil && r.timedOut == nil && !r.naming:
		r.naming = true
		name := m.SpanNameFormatter(c)
		r.naming = false
		return name
	case r.route == "":
		return r.method
	default:
		return r.method + " " + r.route
	}
}
