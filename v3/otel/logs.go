package otel

import (
	"context"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
	"go.opentelemetry.io/otel/attribute"
	otellog "go.opentelemetry.io/otel/log"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
)

// startLog reads what the record needs while c is ours: once timeout.New gives up, the handler owns it.
func (m *middleware) startLog(c fiber.Ctx, r *request) {
	r.scheme = c.Scheme()
	r.path = validString(utils.CopyString(c.Path()))
	r.serverPort = m.serverPort(c)
}

// emitLog records a structured OpenTelemetry log record for the completed or panicked request.
func (m *middleware) emitLog(ctx context.Context, r *request) {
	severity, severityText := logSeverity(r.phase, r.status)
	if !m.logger.Enabled(ctx, otellog.EnabledParameters{Severity: severity}) {
		return
	}

	target := r.route
	if target == "" {
		target = r.path
	}

	now := time.Now()
	var rec otellog.Record
	rec.SetTimestamp(now)
	rec.SetObservedTimestamp(now)
	rec.SetSeverity(severity)
	rec.SetSeverityText(severityText)
	rec.SetBody(attribute.StringValue(r.method + " " + target))

	attrs := make([]attribute.KeyValue, 0, 11)
	attrs = append(attrs,
		semconv.HTTPRequestMethodKey.String(r.method),
		semconv.URLScheme(r.scheme),
		semconv.URLPath(r.path),
	)
	if r.route != "" {
		attrs = append(attrs, semconv.HTTPRoute(r.route))
	}
	if r.phase == phaseDone {
		attrs = append(attrs, semconv.HTTPResponseStatusCode(r.status))
	}
	if r.requestSizeKnown {
		attrs = append(attrs, semconv.HTTPRequestBodySize(int(r.requestSize)))
	}
	if r.phase == phaseDone && r.responseSizeKnown {
		attrs = append(attrs, semconv.HTTPResponseBodySize(int(r.responseSize)))
	}
	if r.serverPort.Valid() {
		attrs = append(attrs, r.serverPort)
	}
	switch r.phase {
	case phaseChain:
		attrs = append(attrs, panicErrorType)
	case phaseCallbacks:
		attrs = append(attrs, callbackPanicErrorType)
	default:
		if r.status < 100 || r.status >= 500 {
			attrs = append(attrs, statusErrorType(r.status))
		}
	}
	if r.chainErr != nil {
		attrs = append(attrs, exceptionAttributes(r.chainErr)...)
	}

	rec.AddAttributes(attrs...)
	m.logger.Emit(ctx, rec)
}

func logSeverity(phase requestPhase, status int) (otellog.Severity, string) {
	if phase != phaseDone || status < 100 || status >= 500 {
		return otellog.SeverityError, "ERROR"
	}
	if status >= 400 {
		return otellog.SeverityWarn, "WARN"
	}
	return otellog.SeverityInfo, "INFO"
}
