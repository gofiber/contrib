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

// emitLog records a structured OpenTelemetry log record for the completed or panicked request.
func (m *middleware) emitLog(ctx context.Context, c fiber.Ctx, r *request) {
	if m.logger == nil {
		return
	}

	severity, severityText := logSeverity(r.phase, r.status)
	if !m.logger.Enabled(ctx, otellog.EnabledParameters{Severity: severity}) {
		return
	}

	now := time.Now()
	method := validString(utils.CopyString(c.Method()))
	scheme := validString(utils.CopyString(c.Scheme()))
	urlPath := validString(utils.CopyString(c.Path()))

	target := r.route
	if target == "" {
		target = urlPath
	}

	var rec otellog.Record
	rec.SetTimestamp(now)
	rec.SetObservedTimestamp(now)
	rec.SetSeverity(severity)
	rec.SetSeverityText(severityText)
	rec.SetBody(attribute.StringValue(method + " " + target))

	attrs := make([]attribute.KeyValue, 0, 11)
	attrs = append(attrs,
		semconv.HTTPRequestMethodKey.String(method),
		semconv.URLScheme(scheme),
		semconv.URLPath(urlPath),
		attribute.Float64(MetricNameHTTPServerRequestDuration, now.Sub(r.start).Seconds()),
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
	if m.Port != nil {
		attrs = append(attrs, m.serverPortAttr)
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
		attrs = append(attrs, semconv.ExceptionMessage(validString(utils.CopyString(r.chainErr.Error()))))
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
