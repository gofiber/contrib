package otel

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/timeout"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	otellog "go.opentelemetry.io/otel/log"
	lognoop "go.opentelemetry.io/otel/log/noop"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"
)

type recordedLog struct {
	spanContext oteltrace.SpanContext
	record      otellog.Record
	attrs       map[string]attribute.Value
}

type recordingLoggerProvider struct {
	lognoop.LoggerProvider

	mu      sync.Mutex
	enabled func(context.Context, otellog.EnabledParameters) bool
	logs    []recordedLog
}

func (p *recordingLoggerProvider) Logger(_ string, _ ...otellog.LoggerOption) otellog.Logger {
	return &recordingLogger{provider: p}
}

func (p *recordingLoggerProvider) records() []recordedLog {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]recordedLog, len(p.logs))
	copy(out, p.logs)
	return out
}

type recordingLogger struct {
	lognoop.Logger
	provider *recordingLoggerProvider
}

func (l *recordingLogger) Enabled(ctx context.Context, param otellog.EnabledParameters) bool {
	if l.provider.enabled != nil {
		return l.provider.enabled(ctx, param)
	}
	return true
}

func (l *recordingLogger) Emit(ctx context.Context, record otellog.Record) {
	attrs := make(map[string]attribute.Value, record.AttributesLen())
	record.WalkAttributes(func(kv attribute.KeyValue) bool {
		attrs[string(kv.Key)] = kv.Value
		return true
	})
	l.provider.mu.Lock()
	l.provider.logs = append(l.provider.logs, recordedLog{
		spanContext: oteltrace.SpanContextFromContext(ctx),
		record:      record,
		attrs:       attrs,
	})
	l.provider.mu.Unlock()
}

type panickingLoggerProvider struct {
	lognoop.LoggerProvider
}

func (panickingLoggerProvider) Logger(string, ...otellog.LoggerOption) otellog.Logger {
	return panickingLogger{}
}

type panickingLogger struct {
	lognoop.Logger
}

func (panickingLogger) Enabled(context.Context, otellog.EnabledParameters) bool { return true }

func (panickingLogger) Emit(context.Context, otellog.Record) { panic("exporter failed") }

func Test_LoggerProvider_EmitsCorrelatedRecords(t *testing.T) {
	t.Parallel()

	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	lp := &recordingLoggerProvider{}

	app := fiber.New()
	app.Use(New(
		WithTracerProvider(tp),
		WithLoggerProvider(lp),
		WithPort(8080),
	))
	app.Post("/users/:id", func(c fiber.Ctx) error {
		return c.Status(fiber.StatusCreated).SendString("created")
	})

	req := httptest.NewRequest(fiber.MethodPost, "/users/42", strings.NewReader("payload"))
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	require.NoError(t, resp.Body.Close())

	spans := sr.Ended()
	require.Len(t, spans, 1)

	recs := lp.records()
	require.Len(t, recs, 1)
	got := recs[0]

	require.Equal(t, spans[0].SpanContext().TraceID(), got.spanContext.TraceID())
	require.Equal(t, spans[0].SpanContext().SpanID(), got.spanContext.SpanID())
	require.Equal(t, otellog.SeverityInfo, got.record.Severity())
	require.Equal(t, "INFO", got.record.SeverityText())
	require.Equal(t, "POST /users/:id", got.record.Body().AsString())
	require.False(t, got.record.Timestamp().IsZero())
	require.False(t, got.record.ObservedTimestamp().IsZero())

	require.Equal(t, "POST", got.attrs["http.request.method"].AsString())
	require.Equal(t, "http", got.attrs["url.scheme"].AsString())
	require.Equal(t, "/users/42", got.attrs["url.path"].AsString())
	require.Equal(t, "/users/:id", got.attrs["http.route"].AsString())
	require.Equal(t, int64(http.StatusCreated), got.attrs["http.response.status_code"].AsInt64())
	require.Equal(t, int64(len("payload")), got.attrs["http.request.body.size"].AsInt64())
	require.Equal(t, int64(len("created")), got.attrs["http.response.body.size"].AsInt64())
	require.Equal(t, int64(8080), got.attrs["server.port"].AsInt64())
	_, hasErrType := got.attrs["error.type"]
	require.False(t, hasErrType)
}

func Test_LoggerProvider_SeveritiesAndErrors(t *testing.T) {
	t.Parallel()

	lp := &recordingLoggerProvider{}
	app := fiber.New()
	app.Use(New(WithLoggerProvider(lp)))
	app.Get("/bad", func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusBadRequest)
	})
	app.Get("/fail", func(fiber.Ctx) error {
		return errors.New("boom \xff")
	})

	resp400, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/bad", nil))
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, resp400.StatusCode)
	require.NoError(t, resp400.Body.Close())

	resp500, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/fail", nil))
	require.NoError(t, err)
	require.Equal(t, http.StatusInternalServerError, resp500.StatusCode)
	require.NoError(t, resp500.Body.Close())

	recs := lp.records()
	require.Len(t, recs, 2)

	require.Equal(t, otellog.SeverityWarn, recs[0].record.Severity())
	require.Equal(t, "WARN", recs[0].record.SeverityText())
	require.Equal(t, int64(http.StatusBadRequest), recs[0].attrs["http.response.status_code"].AsInt64())
	_, hasErrType400 := recs[0].attrs["error.type"]
	require.False(t, hasErrType400)

	require.Equal(t, otellog.SeverityError, recs[1].record.Severity())
	require.Equal(t, "ERROR", recs[1].record.SeverityText())
	require.Equal(t, "500", recs[1].attrs["error.type"].AsString())
	require.Equal(t, "*errors.errorString", recs[1].attrs["exception.type"].AsString())
	excMsg := recs[1].attrs["exception.message"].AsString()
	require.True(t, utf8.ValidString(excMsg))
	require.Contains(t, excMsg, "boom ")
}

// An error may quote the whole request body, and the text is kept until the next export.
func Test_LongErrorTextIsCut(t *testing.T) {
	t.Parallel()

	kept := strings.Repeat("a", 4095)
	for text, want := range map[string]string{
		kept + "é and more":           kept,                            // the limit falls inside the two-byte rune
		strings.Repeat("\xffa", 4096): strings.Repeat("\uFFFDa", 1024), // mending makes it longer
	} {
		lp := &recordingLoggerProvider{}
		app, sr := newTracedApp(t, fiber.Config{}, WithLoggerProvider(lp))
		app.Get("/fail", func(fiber.Ctx) error { return errors.New(text) })
		_, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/fail", nil))
		require.NoError(t, err)

		spans := sr.Ended()
		require.Len(t, spans, 1)
		require.Len(t, spans[0].Events(), 1)
		require.Contains(t, spans[0].Events()[0].Attributes, attribute.String("exception.message", want))
		recs := lp.records()
		require.Len(t, recs, 1)
		require.Equal(t, want, recs[0].attrs["exception.message"].AsString())
	}
}

func Test_LoggerProvider_PanicEmitsErrorRecord(t *testing.T) {
	t.Parallel()

	lp := &recordingLoggerProvider{}
	app := fiber.New()
	app.Use(func(c fiber.Ctx) (err error) {
		defer func() {
			if r := recover(); r != nil {
				err = c.SendStatus(fiber.StatusInternalServerError)
			}
		}()
		return c.Next()
	})
	app.Use(New(WithLoggerProvider(lp)))
	app.Get("/panic", func(fiber.Ctx) error {
		panic("kaboom")
	})

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/panic", nil))
	require.NoError(t, err)
	require.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	require.NoError(t, resp.Body.Close())

	recs := lp.records()
	require.Len(t, recs, 1)
	require.Equal(t, otellog.SeverityError, recs[0].record.Severity())
	require.Equal(t, "panic", recs[0].attrs["error.type"].AsString())
	require.Equal(t, "/panic", recs[0].attrs["http.route"].AsString())
}

func Test_LoggerProvider_DisabledAndNoop(t *testing.T) {
	t.Parallel()

	t.Run("no logger provider leaves logger nil", func(t *testing.T) {
		t.Parallel()
		m := newMiddleware(config{})
		require.Nil(t, m.logger)
	})

	t.Run("noop logger provider leaves logger nil", func(t *testing.T) {
		t.Parallel()
		m := newMiddleware(config{LoggerProvider: lognoop.NewLoggerProvider()})
		require.Nil(t, m.logger)
	})

	t.Run("Enabled returning false skips emission", func(t *testing.T) {
		t.Parallel()
		lp := &recordingLoggerProvider{
			enabled: func(_ context.Context, p otellog.EnabledParameters) bool {
				return p.Severity >= otellog.SeverityError
			},
		}
		app := fiber.New()
		app.Use(New(WithLoggerProvider(lp)))
		app.Get("/ok", func(c fiber.Ctx) error { return c.SendString("ok") })
		app.Get("/err", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusInternalServerError) })

		resp1, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/ok", nil))
		require.NoError(t, err)
		require.NoError(t, resp1.Body.Close())

		resp2, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/err", nil))
		require.NoError(t, err)
		require.NoError(t, resp2.Body.Close())

		recs := lp.records()
		require.Len(t, recs, 1)
		require.Equal(t, otellog.SeverityError, recs[0].record.Severity())
	})
}

func Test_LoggerProvider_ServerPortFromHost(t *testing.T) {
	t.Parallel()

	lp := &recordingLoggerProvider{}
	app := fiber.New()
	app.Use(New(WithLoggerProvider(lp)))
	app.Get("/ok", func(c fiber.Ctx) error { return c.SendString("ok") })

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "http://example.com:9090/ok", nil))
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	recs := lp.records()
	require.Len(t, recs, 1)
	require.Equal(t, int64(9090), recs[0].attrs["server.port"].AsInt64())
}

func Test_LoggerProvider_TimedOutHandlerKeepsRequestValues(t *testing.T) {
	t.Parallel()

	lp := &recordingLoggerProvider{}
	done := make(chan struct{})
	app := fiber.New()
	app.Use(New(WithLoggerProvider(lp)))
	app.Get("/slow", timeout.New(func(c fiber.Ctx) error {
		defer close(done)
		<-c.Context().Done()
		for range 1000 {
			c.Path("/rewritten")
		}
		return nil
	}, timeout.Config{Timeout: 10 * time.Millisecond}))

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/slow", nil))
	require.NoError(t, err)
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	require.NoError(t, resp.Body.Close())
	<-done

	recs := lp.records()
	require.Len(t, recs, 1)
	require.Equal(t, "/slow", recs[0].attrs["url.path"].AsString())
	require.Equal(t, "GET /slow", recs[0].record.Body().AsString())
}

func Test_LoggerProvider_PanicInEmitKeepsCleanup(t *testing.T) {
	t.Parallel()

	var parent, restored, handlerCtx context.Context
	app := fiber.New()
	app.Use(func(c fiber.Ctx) (err error) {
		parent = c.Context()
		defer func() {
			if recover() != nil {
				restored = c.Context()
				err = c.SendStatus(fiber.StatusInternalServerError)
			}
		}()
		return c.Next()
	})
	app.Use(New(WithLoggerProvider(panickingLoggerProvider{})))
	app.Get("/ok", func(c fiber.Ctx) error {
		handlerCtx = c.Context()
		return c.SendString("ok")
	})

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/ok", nil))
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	require.True(t, restored == parent, "the outer middleware gets its context back")
	require.ErrorIs(t, handlerCtx.Err(), context.Canceled)
}

func Test_LoggerProvider_PanicInFormatterKeepsRecord(t *testing.T) {
	t.Parallel()

	lp := &recordingLoggerProvider{}
	app := fiber.New()
	app.Use(func(c fiber.Ctx) (err error) {
		defer func() {
			if recover() != nil {
				err = c.SendStatus(fiber.StatusInternalServerError)
			}
		}()
		return c.Next()
	})
	app.Use(New(
		WithTracerProvider(sdktrace.NewTracerProvider()),
		WithLoggerProvider(lp),
		WithSpanNameFormatter(func(fiber.Ctx) string { panic("formatter failed") }),
	))
	app.Get("/panic", func(fiber.Ctx) error {
		panic("kaboom")
	})

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/panic", nil))
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	recs := lp.records()
	require.Len(t, recs, 1)
	require.Equal(t, otellog.SeverityError, recs[0].record.Severity())
	require.Equal(t, "panic", recs[0].attrs["error.type"].AsString())
}

// fasthttp's own path resolves an encoded slash and empty segments before "..", and so names another resource.
func Test_RecordedPathIsTheRoutedPath(t *testing.T) {
	t.Parallel()

	lp := &recordingLoggerProvider{}
	app, sr := newTracedApp(t, fiber.Config{}, WithLoggerProvider(lp))
	_, err := app.Test(httptest.NewRequest(http.MethodGet, "/users/42/..%2f77%2fx/..", nil))
	require.NoError(t, err)

	spans := sr.Ended()
	require.Len(t, spans, 1)
	require.Contains(t, spans[0].Attributes(), attribute.String("url.path", "/users/42/"))
	recs := lp.records()
	require.Len(t, recs, 1)
	require.Equal(t, "/users/42/", recs[0].attrs["url.path"].AsString())
	require.Equal(t, "GET /users/42/", recs[0].record.Body().AsString())
}
