package newrelic

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strings"

	"github.com/gofiber/utils/v2"

	"github.com/gofiber/fiber/v3"
	"github.com/newrelic/go-agent/v3/newrelic"
	"github.com/newrelic/go-agent/v3/newrelic/integrationsupport"
)

// The contextKey type is unexported to prevent collisions with context keys defined in
// other packages.
type contextKey int

const (
	transactionKey contextKey = iota
)

type Config struct {
	// License parameter is required to initialize newrelic application
	License string
	// AppName parameter passed to set app name, default is fiber-api
	AppName string
	// Enabled parameter passed to enable/disable newrelic
	Enabled bool
	// TransportType can be HTTP or HTTPS, default is HTTP
	// Deprecated: The Transport type now acquiring from request URL scheme internally
	TransportType string
	// Application field is required to use an existing newrelic application
	Application *newrelic.Application
	// ErrorStatusCodeHandler is executed when an error is returned from handler,
	// but not for a request that timed out, whose handler may still be using c.
	// Optional. Default: DefaultErrorStatusCodeHandler
	ErrorStatusCodeHandler func(c fiber.Ctx, err error) int
	// Next defines a function to skip this middleware when returned true.
	// Optional. Default: nil
	Next func(c fiber.Ctx) bool
	// RequestHeaderFilter controls which inbound request headers are forwarded to
	// New Relic via WebRequest.Header.
	// Return true to include a header, false to exclude it.
	// Optional. Default: DefaultRequestHeaderFilter
	RequestHeaderFilter func(key, value string) bool
}

var ConfigDefault = Config{
	Application:            nil,
	License:                "",
	AppName:                "fiber-api",
	Enabled:                false,
	ErrorStatusCodeHandler: DefaultErrorStatusCodeHandler,
	Next:                   nil,
	RequestHeaderFilter:    DefaultRequestHeaderFilter,
}

func New(cfg Config) fiber.Handler {
	var app *newrelic.Application
	var err error

	if cfg.ErrorStatusCodeHandler == nil {
		cfg.ErrorStatusCodeHandler = ConfigDefault.ErrorStatusCodeHandler
	}
	if cfg.RequestHeaderFilter == nil {
		cfg.RequestHeaderFilter = ConfigDefault.RequestHeaderFilter
	}

	if cfg.Application != nil {
		app = cfg.Application
	} else {
		if cfg.AppName == "" {
			cfg.AppName = ConfigDefault.AppName
		}

		if cfg.License == "" {
			panic(fmt.Errorf("unable to create New Relic Application -> License can not be empty"))
		}

		app, err = newrelic.NewApplication(
			newrelic.ConfigAppName(cfg.AppName),
			newrelic.ConfigLicense(cfg.License),
			newrelic.ConfigEnabled(cfg.Enabled),
		)

		if err != nil {
			panic(fmt.Errorf("unable to create New Relic Application -> %w", err))
		}
	}

	return func(c fiber.Ctx) error {
		if cfg.Next != nil && cfg.Next(c) {
			return c.Next()
		}

		// A request refused with a 5xx (the peer reset the connection, an unsupported transfer coding)
		// tells nothing about the service, so no transaction is started for it.
		refusal := refusalStatus(c)
		if refusal >= fiber.StatusInternalServerError {
			return c.Next()
		}

		txn := app.StartTransaction(createTransactionName(c))
		defer txn.End()

		var (
			host   = utils.CopyString(c.Host())
			method = utils.CopyString(c.Method())
		)

		scheme := string(c.Request().URI().Scheme())
		webRequest := createWebRequest(c, host, method, scheme, cfg.RequestHeaderFilter)
		txn.SetWebRequest(webRequest)
		if path := webRequest.URL.RawPath; path != "" {
			// The agent encodes Path instead, which makes a separator of an encoded slash.
			integrationsupport.AddAgentAttribute(txn, newrelic.AttributeRequestURI, scheme+"://"+host+path, nil)
		}

		fiber.StoreInContext(c, transactionKey, txn)
		c.SetContext(newrelic.NewContext(c.Context(), txn))

		defer timedOutStatus(c) // the chain may panic after a timeout
		handlerErr := c.Next()
		timedOut := timedOutStatus(c)

		var statusCode int
		switch {
		case timedOut != 0:
			statusCode = timedOut
		case refusal != 0:
			statusCode = refusal
		case handlerErr != nil:
			statusCode = cfg.ErrorStatusCodeHandler(c, handlerErr)
		default:
			statusCode = c.RequestCtx().Response.StatusCode()
		}

		if handlerErr != nil {
			txn.NoticeError(newNoticedError(handlerErr))
		}

		txn.SetWebResponse(nil).WriteHeader(statusCode)

		return handlerErr
	}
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

// timedOutStatus returns 0, or the status of what fasthttp sends for a request a timeout gave up on.
// The request and the response on c then stay with the handler, which may still be using them.
func timedOutStatus(c fiber.Ctx) int {
	// An atomic load: a timeout.New in front may be storing the response right now.
	response := c.RequestCtx().LastTimeoutErrorResponse()
	if response == nil {
		return 0
	}

	// A timeout.New in an app run on c.RequestCtx() abandons that app's Ctx only. Fiber would
	// release this one, and with it clear the context the handler still uses.
	c.Abandon()

	return response.StatusCode()
}

// noticedError copies what the agent keeps from an error until its harvest: text, class and attributes.
type noticedError struct {
	err        error
	msg        string
	class      string
	attributes map[string]any
	stack      []uintptr
}

func (e *noticedError) Error() string { return e.msg }

// Unwrap keeps the handler's error matchable with errors.Is and errors.As.
func (e *noticedError) Unwrap() error { return e.err }

func (e *noticedError) ErrorClass() string { return e.class }

func (e *noticedError) ErrorAttributes() map[string]any { return e.attributes }

func (e *noticedError) StackTrace() []uintptr { return e.stack }

// newNoticedError looks where the agent does: on err, then on its deepest cause.
func newNoticedError(err error) *noticedError {
	if isNilPointer(err) {
		// Not kept: the agent would call methods on it too. fmt prints "<nil>" if Error panics on it.
		return &noticedError{msg: fmt.Sprint(err), class: fmt.Sprintf("%T", err)}
	}

	noticed := &noticedError{err: err, msg: utils.CopyString(err.Error())}

	for _, e := range [...]error{err, errorCause(err)} {
		if classer, ok := e.(interface{ ErrorClass() string }); ok && noticed.class == "" {
			noticed.class = utils.CopyString(classer.ErrorClass())
		}
		if attributer, ok := e.(interface{ ErrorAttributes() map[string]any }); ok && noticed.attributes == nil {
			noticed.attributes = copyAttributes(attributer.ErrorAttributes())
		}
		if tracer, ok := e.(interface{ StackTrace() []uintptr }); ok && noticed.stack == nil {
			noticed.stack = tracer.StackTrace()
		}
	}

	return noticed
}

// copyAttributes copies keys and string values, the only accepted values that can alias.
func copyAttributes(attributes map[string]any) map[string]any {
	if attributes == nil {
		return nil
	}

	owned := make(map[string]any, len(attributes))
	for key, value := range attributes {
		if text, ok := value.(string); ok {
			value = utils.CopyString(text)
		}
		owned[utils.CopyString(key)] = value
	}

	return owned
}

// isNilPointer reports whether err holds a nil pointer, whose methods may panic.
func isNilPointer(err error) bool {
	v := reflect.ValueOf(err)
	return v.Kind() == reflect.Pointer && v.IsNil()
}

func errorCause(err error) error {
	for {
		next := errors.Unwrap(err)
		if next == nil {
			return err
		}
		err = next
	}
}

// FromContext returns the Transaction from the context if present, and nil otherwise.
// It accepts fiber.CustomCtx, fiber.Ctx, *fasthttp.RequestCtx, and context.Context.
func FromContext(ctx any) *newrelic.Transaction {
	if txn, ok := fiber.ValueFromContext[*newrelic.Transaction](ctx, transactionKey); ok {
		return txn
	}

	if ctx, ok := ctx.(context.Context); ok {
		return newrelic.FromContext(ctx)
	}

	return nil
}

// createTransactionName returns "{method} {route}", or "{method}" without a route.
// Never the raw path: the agent keeps uncapped metrics per name.
func createTransactionName(c fiber.Ctx) string {
	if endpoint := c.Endpoint(); endpoint != nil {
		return c.Method() + " " + endpoint.Path
	}

	return c.Method()
}

func createWebRequest(c fiber.Ctx, host, method, scheme string, filter func(key, value string) bool) newrelic.WebRequest {
	headers := make(http.Header, c.Request().Header.Len())
	for key, value := range c.Request().Header.All() {
		headerKey := string(key)
		headerValue := string(value)

		if filter != nil && !filter(headerKey, headerValue) {
			continue
		}

		headers.Add(headerKey, headerValue)
	}

	target := &url.URL{
		Host:   host,
		Scheme: scheme,
		// Not URI().Path(), which resolves an encoded slash before "..", and so may name another path than the routed one.
		Path:     utils.CopyString(c.Path()),
		RawQuery: string(c.Request().URI().QueryString()),
	}
	// Fiber leaves the path encoded unless UnescapePath is set.
	if strings.Contains(target.Path, "%") && !c.App().Config().UnescapePath {
		target.RawPath = target.Path
		if decoded, err := url.PathUnescape(target.RawPath); err == nil {
			target.Path = decoded
		}
	}

	return newrelic.WebRequest{
		Header:    headers,
		Host:      host,
		Method:    method,
		Transport: transport(scheme),
		URL:       target,
	}
}

// DefaultRequestHeaderFilter allows only the headers the New Relic agent itself
// consumes from WebRequest.Header: distributed tracing headers, the synthetic
// monitor headers and the queue timing headers. Everything else, including
// W3C baggage, has to be opted into with a custom RequestHeaderFilter.
func DefaultRequestHeaderFilter(key, _ string) bool {
	switch {
	case utils.EqualFold(key, "traceparent"),
		utils.EqualFold(key, "tracestate"),
		utils.EqualFold(key, "newrelic"),
		utils.EqualFold(key, "x-newrelic-synthetics"),
		utils.EqualFold(key, "x-newrelic-synthetics-info"),
		utils.EqualFold(key, "x-request-start"),
		utils.EqualFold(key, "x-queue-start"):
		return true
	default:
		return false
	}
}

func transport(schema string) newrelic.TransportType {
	if strings.HasPrefix(schema, "https") {
		return newrelic.TransportHTTPS
	}

	if strings.HasPrefix(schema, "http") {
		return newrelic.TransportHTTP
	}

	return newrelic.TransportUnknown
}

// DefaultErrorStatusCodeHandler returns the code of the *fiber.Error that err
// is or wraps, found with errors.As, and 500 for any other error, as Fiber's
// default ErrorHandler answers it. The middleware calls it before the
// ErrorHandler runs, so an app whose ErrorHandler maps errors to other statuses
// has to map them in Config.ErrorStatusCodeHandler too.
// Without an error it returns the response's status code.
func DefaultErrorStatusCodeHandler(c fiber.Ctx, err error) int {
	if err == nil {
		return c.RequestCtx().Response.StatusCode()
	}

	if isNilPointer(err) {
		return fiber.StatusInternalServerError
	}

	if fiberErr, ok := errors.AsType[*fiber.Error](err); ok && fiberErr != nil {
		return fiberErr.Code
	}

	return fiber.StatusInternalServerError
}
