package sentry

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"unicode/utf8"

	"github.com/getsentry/sentry-go"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
)

// maxRequestBodyBytes mirrors sentry-go's httputils.MaxBodyBytes; keep the two in step.
const maxRequestBodyBytes = 10 * 1024

// maxPanicTextBytes limits each text in the event of a recovered panic, which can quote the whole request: sentry-go
// bounds its queues by the number of events, not by their size.
const maxPanicTextBytes = 4096

// New creates a new middleware handler
func New(config ...Config) fiber.Handler {
	// Set default config
	cfg := configDefault(config...)

	// Return new handler
	return func(c fiber.Ctx) (retErr error) {
		// Init sentry hub
		hub := sentry.CurrentHub().Clone()
		scope := hub.Scope()
		scope.SetRequest(convertRequest(c))
		scope.SetRequestBody(requestBody(c))
		fiber.StoreInContext(c, hubKey, hub)

		// Catch panics
		defer func() {
			if recovered := recover(); recovered != nil {
				hub.Scope().AddEventProcessor(copyPanicText)
				eventID, value := capturePanic(context.WithValue(context.Background(), sentry.RequestContextKey, c), hub, recovered)

				if eventID != nil && cfg.WaitForDelivery {
					hub.Flush(cfg.Timeout)
				}

				if cfg.Repanic {
					panic(value)
				}

				// The request failed: let the ErrorHandler answer it instead of sending a 200.
				retErr = fiber.ErrInternalServerError
			}
		}()

		// Return err if exist, else move to next handler
		return c.Next()
	}
}

// convertRequest returns a copy of the request for the scope. The adaptor refuses a target net/http cannot parse, such
// as "/100%", which is for the app to decide. It then converts "/" instead, and the path is put in here.
func convertRequest(c fiber.Ctx) *http.Request {
	bc := withoutBody(c)
	r, err := adaptor.ConvertRequest(bc, true)
	if err != nil {
		bc.path = "/"
		if r, err = adaptor.ConvertRequest(bc, true); err == nil {
			r.URL.Path = utils.CopyString(c.Path())
		}
	}
	return r
}

// requestBody returns a copy of the body as received, or nil for a stream, which is the handler's to read, and for a
// multipart form, which would be written out again, files included, once it is parsed.
func requestBody(c fiber.Ctx) []byte {
	if c.Request().IsBodyStream() || c.IsMultipart() {
		return nil
	}

	// Raw like sentry-go's net/http integration: c.Body() decodes on every path and can rewrite the status.
	body := c.BodyRaw()
	if len(body) > maxRequestBodyBytes {
		// One byte past the limit keeps sentry-go's "too large, omitted" result.
		body = body[:maxRequestBodyBytes+1]
	}
	return utils.CopyBytes(body)
}

// bodylessCtx is a fiber.Ctx with a copy of its request that has no body, and with a path of its own.
type bodylessCtx struct {
	fiber.Ctx
	fctx fasthttp.RequestCtx
	path string
}

// withoutBody wraps c for adaptor.ConvertRequest, which reads the whole body and changes the request line. What it
// returns may alias the copy, so that is never reused: sentry-go reads the request after the handler has returned.
func withoutBody(c fiber.Ctx) *bodylessCtx {
	bc, fctx := &bodylessCtx{Ctx: c, path: c.Path()}, c.RequestCtx()
	bc.fctx.Init2(fctx.Conn(), nil, true)
	bc.fctx.SetRemoteAddr(fctx.RemoteAddr())
	fctx.Request.Header.CopyTo(&bc.fctx.Request.Header)
	bc.fctx.Request.SetURI(fctx.URI())
	fctx.VisitUserValuesAll(bc.fctx.SetUserValue)
	return bc
}

func (c *bodylessCtx) Path(...string) string            { return c.path }
func (c *bodylessCtx) Request() *fasthttp.Request       { return &c.fctx.Request }
func (c *bodylessCtx) RequestCtx() *fasthttp.RequestCtx { return &c.fctx }

// Context leaves out a user context built on the Ctx itself, which would answer with the values of the next request it
// serves. The adaptor does so too, but it looks for its mark on the copy.
func (c *bodylessCtx) Context() context.Context {
	type mark struct{}
	user, fctx := c.Ctx.Context(), c.Ctx.RequestCtx()
	fctx.SetUserValue(mark{}, true)
	defer fctx.RemoveUserValue(mark{})
	if user.Value(mark{}) != nil {
		return context.Background()
	}
	return user
}

// capturePanic reports a recovered panic, as hub.RecoverWithContext does, and returns the value to raise again. Reading
// an error, or one that it wraps, may panic as well, as it does for a nil pointer. The event then has the type of the
// error and what fmt prints for it, and an error with this text is raised, since a recover in front reads it, too.
func capturePanic(ctx context.Context, hub *sentry.Hub, value any) (*sentry.EventID, any) {
	client, hint := hub.Client(), &sentry.EventHint{Context: ctx, RecoveredException: value}
	err, ok := value.(error)
	if !ok {
		return client.RecoverWithContext(ctx, value, hint, hub.Scope()), value
	}

	event := errorEvent(client, err)
	if event == nil {
		exception := sentry.Exception{
			Type:       fmt.Sprintf("%T", err),
			Value:      fmt.Sprint(err),
			Stacktrace: sentry.NewStacktrace(),
		}
		value = errors.New(exception.Type + ": " + exception.Value)
		event = sentry.NewEvent()
		event.Level = sentry.LevelFatal
		event.Exception = []sentry.Exception{exception}
	}
	return client.CaptureEvent(event, hint, hub.Scope()), value
}

// errorEvent returns the event sentry-go makes of err, or nil if a method of err panics.
func errorEvent(client *sentry.Client, err error) *sentry.Event {
	defer func() { _ = recover() }()
	return client.EventFromException(err, sentry.LevelFatal)
}

// copyPanicText cuts the event's text and copies it off a panic value that may alias request buffers.
func copyPanicText(event *sentry.Event, _ *sentry.EventHint) *sentry.Event {
	event.Message = copyText(event.Message)
	for i := range event.Exception {
		event.Exception[i].Value = copyText(event.Exception[i].Value)
	}
	return event
}

func copyText(text string) string {
	end := min(len(text), maxPanicTextBytes)
	for end < len(text) && end > maxPanicTextBytes-utf8.UTFMax && !utf8.RuneStart(text[end]) {
		end-- // not in the middle of a character
	}
	return utils.CopyString(text[:end])
}

// MustGetHubFromContext returns the Sentry hub from context.
// It accepts fiber.CustomCtx, fiber.Ctx, *fasthttp.RequestCtx, and context.Context.
// Panics if the hub is not found or has an unexpected type.
func MustGetHubFromContext(ctx any) *sentry.Hub {
	hub := GetHubFromContext(ctx)
	if hub == nil {
		panic("sentry: hub not found in context or has unexpected type")
	}

	return hub
}

// GetHubFromContext returns the Sentry hub from context.
// It accepts fiber.CustomCtx, fiber.Ctx, *fasthttp.RequestCtx, and context.Context.
func GetHubFromContext(ctx any) *sentry.Hub {
	hub, ok := fiber.ValueFromContext[*sentry.Hub](ctx, hubKey)
	if !ok {
		return nil
	}
	return hub
}
