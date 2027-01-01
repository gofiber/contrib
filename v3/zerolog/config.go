package zerolog

import (
	"io"
	"os"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"
	"github.com/rs/zerolog"
	"github.com/valyala/fasthttp"
)

const (
	FieldReferer       = "referer"
	FieldProtocol      = "protocol"
	FieldPID           = "pid"
	FieldPort          = "port"
	FieldIP            = "ip"
	FieldIPs           = "ips"
	FieldHost          = "host"
	FieldPath          = "path"
	FieldURL           = "url"
	FieldUserAgent     = "ua"
	FieldLatency       = "latency"
	FieldStatus        = "status"
	FieldResBody       = "resBody"
	FieldQueryParams   = "queryParams"
	FieldBody          = "body"
	FieldBytesReceived = "bytesReceived"
	FieldBytesSent     = "bytesSent"
	FieldRoute         = "route"
	FieldMethod        = "method"
	FieldRequestID     = "requestId"
	FieldError         = "error"
	FieldReqHeaders    = "reqHeaders"
	FieldResHeaders    = "resHeaders"

	fieldResBody_       = "res_body"
	fieldQueryParams_   = "query_params"
	fieldBytesReceived_ = "bytes_received"
	fieldBytesSent_     = "bytes_sent"
	fieldRequestID_     = "request_id"
	fieldReqHeaders_    = "req_headers"
	fieldResHeaders_    = "res_headers"
)

// Config defines the config for middleware.
type Config struct {
	// Next defines a function to skip this middleware when returned true.
	//
	// Optional. Default: nil
	Next func(c fiber.Ctx) bool

	// Skip defines a function that is called after the request has been processed
	// but before the log entry is assembled. If it returns true, logging is skipped
	// entirely. This allows access to the full request context set by downstream
	// middlewares.
	//
	// Optional. Default: nil
	Skip func(c fiber.Ctx) bool

	// SkipField defines a function that returns true if a specific field should be skipped from logging.
	//
	// Optional. Default: nil
	SkipField func(field string, c fiber.Ctx) bool

	// GetResBody defines a function to get a custom response body.
	// e.g. when using compress middleware, the original response body may be unreadable.
	// You can use GetResBody to provide a readable body.
	//
	// Optional. Default: nil
	GetResBody func(c fiber.Ctx) []byte

	// Add a custom zerolog logger.
	//
	// Optional. Default: zerolog.New(os.Stderr).With().Timestamp().Logger()
	Logger *zerolog.Logger

	// GetLogger defines a function to get a custom zerolog logger.
	// e.g. when creating a new logger for each request.
	//
	// GetLogger will override Logger.
	//
	// Optional. Default: nil
	GetLogger func(c fiber.Ctx) zerolog.Logger

	// Add the fields you want to log.
	//
	// Optional. Default: {"ip", "latency", "status", "method", "url", "error"}
	Fields []string

	// Defines a function that returns true if a header should not be logged.
	// Only relevant if `FieldReqHeaders` and/or `FieldResHeaders` are logged.
	//
	// Optional. Default: nil
	SkipHeader func(header string, c fiber.Ctx) bool

	// RedactHeader defines a function that returns true if a header value should be redacted.
	// Every value of a redacted header is replaced with "[REDACTED]", so multi-value
	// headers keep their original cardinality.
	// Only relevant if `FieldReqHeaders` and/or `FieldResHeaders` are logged.
	// Set this explicitly to customize which headers are redacted.
	//
	// Optional. Default: redacts common credential-bearing headers
	RedactHeader func(header string, c fiber.Ctx) bool

	// Wrap headers into a dictionary.
	// If false: {"method":"POST", "header-key":"header value"}
	// If true: {"method":"POST", "reqHeaders": {"header-key":"header value"}}
	//
	// Optional. Default: false
	WrapHeaders bool

	// Use snake case for fields: FieldResBody, FieldQueryParams, FieldBytesReceived, FieldBytesSent, FieldRequestID, FieldReqHeaders, FieldResHeaders.
	// If false: {"method":"POST", "resBody":"v", "queryParams":"v"}
	// If true: {"method":"POST", "res_body":"v", "query_params":"v"}
	//
	// Optional. Default: false
	FieldsSnakeCase bool

	// Custom response messages.
	// Response codes >= 500 will be logged with Messages[0].
	// Response codes >= 400 will be logged with Messages[1].
	// Other response codes will be logged with Messages[2].
	// You can specify fewer than 3 messages, but you must specify at least 1.
	// Specifying more than 3 messages is useless.
	//
	// Optional. Default: {"Server error", "Client error", "Success"}
	Messages []string

	// Custom response levels.
	// Response codes >= 500 will be logged with Levels[0].
	// Response codes >= 400 will be logged with Levels[1].
	// Other response codes will be logged with Levels[2].
	// You can specify fewer than 3 levels, but you must specify at least 1.
	// Specifying more than 3 levels is useless.
	//
	// Optional. Default: {zerolog.ErrorLevel, zerolog.WarnLevel, zerolog.InfoLevel}
	Levels []zerolog.Level
}

func (c *Config) loggerCtx(fc fiber.Ctx) zerolog.Context {
	if c.GetLogger != nil {
		return c.GetLogger(fc).With()
	}

	return c.Logger.With()
}

func (c *Config) logger(fc fiber.Ctx, resp *fasthttp.Response, timedOut bool, received []string, announced int, latency time.Duration, err error) zerolog.Logger {
	zc := c.loggerCtx(fc)

	for i, field := range c.Fields {
		// As in Fiber's logger: the timed-out handler may still use the request, and reading it writes.
		if timedOut && readsRequest(fc, field) {
			continue
		}
		if c.SkipField != nil && c.SkipField(field, fc) {
			continue
		}
		switch field {
		case FieldReferer:
			zc = zc.Str(field, fc.Get(fiber.HeaderReferer))
		case FieldProtocol, FieldHost, FieldPath, FieldURL, FieldMethod:
			value := received[i]
			if !timedOut {
				value = requestLine(fc, field)
			}
			zc = zc.Str(field, value)
		case FieldPID:
			zc = zc.Int(field, os.Getpid())
		case FieldPort:
			zc = zc.Str(field, fc.Port())
		case FieldIP:
			zc = zc.Str(field, fc.IP())
		case FieldIPs:
			zc = zc.Str(field, fc.Get(fiber.HeaderXForwardedFor))
		case FieldUserAgent:
			zc = zc.Str(field, fc.Get(fiber.HeaderUserAgent))
		case FieldLatency:
			zc = zc.Str(field, latency.String())
		case FieldStatus:
			zc = zc.Int(field, resp.StatusCode())
		case FieldBody:
			zc = zc.Str(field, string(requestBody(fc)))
		case FieldResBody:
			if c.FieldsSnakeCase {
				field = fieldResBody_
			}
			resBody := responseBody(resp)
			// GetResBody reads fc, whose response is not resp after a timeout or a refusal.
			if c.GetResBody != nil && resp == fc.Response() {
				if customResBody := c.GetResBody(fc); customResBody != nil {
					resBody = customResBody
				}
			}
			zc = zc.Str(field, string(resBody))
		case FieldQueryParams:
			if c.FieldsSnakeCase {
				field = fieldQueryParams_
			}
			zc = zc.Stringer(field, fc.Request().URI().QueryArgs())
		case FieldBytesReceived:
			if c.FieldsSnakeCase {
				field = fieldBytesReceived_
			}
			zc = zc.Int(field, bytesReceived(fc, announced, timedOut))
		case FieldBytesSent:
			if c.FieldsSnakeCase {
				field = fieldBytesSent_
			}
			zc = zc.Int(field, bytesSent(resp))
		case FieldRoute:
			// After a timeout too: at worst it is the route that the handler has moved on to.
			zc = zc.Str(field, fc.Route().Path)
		case FieldRequestID:
			if c.FieldsSnakeCase {
				field = fieldRequestID_
			}
			zc = zc.Str(field, fc.App().GetString(utils.UnsafeString(resp.Header.Peek(fiber.HeaderXRequestID))))
		case FieldError:
			if err != nil {
				zc = zc.Err(err)
			}
		case FieldReqHeaders:
			if c.FieldsSnakeCase {
				field = fieldReqHeaders_
			}
			if c.WrapHeaders {
				dict := zerolog.Dict()
				for header, values := range fc.GetReqHeaders() {
					if len(values) == 0 {
						continue
					}

					if c.SkipHeader != nil && c.SkipHeader(header, fc) {
						continue
					}
					if c.RedactHeader != nil && c.RedactHeader(header, fc) {
						values = redactHeaderValues(values)
					}

					if len(values) == 1 {
						dict.Str(header, values[0])
						continue
					}

					dict.Strs(header, values)
				}
				zc = zc.Dict(field, dict)
			} else {
				for header, values := range fc.GetReqHeaders() {
					if len(values) == 0 {
						continue
					}

					if c.SkipHeader != nil && c.SkipHeader(header, fc) {
						continue
					}
					if c.RedactHeader != nil && c.RedactHeader(header, fc) {
						values = redactHeaderValues(values)
					}

					if len(values) == 1 {
						zc = zc.Str(header, values[0])
						continue
					}

					zc = zc.Strs(header, values)
				}
			}
		case FieldResHeaders:
			if c.FieldsSnakeCase {
				field = fieldResHeaders_
			}
			if c.WrapHeaders {
				dict := zerolog.Dict()
				for header, values := range responseHeaders(fc.App(), resp) {
					if len(values) == 0 {
						continue
					}

					if c.SkipHeader != nil && c.SkipHeader(header, fc) {
						continue
					}
					if c.RedactHeader != nil && c.RedactHeader(header, fc) {
						values = redactHeaderValues(values)
					}

					if len(values) == 1 {
						dict.Str(header, values[0])
						continue
					}

					dict.Strs(header, values)
				}
				zc = zc.Dict(field, dict)
			} else {
				for header, values := range responseHeaders(fc.App(), resp) {
					if len(values) == 0 {
						continue
					}

					if c.SkipHeader != nil && c.SkipHeader(header, fc) {
						continue
					}
					if c.RedactHeader != nil && c.RedactHeader(header, fc) {
						values = redactHeaderValues(values)
					}

					if len(values) == 1 {
						zc = zc.Str(header, values[0])
						continue
					}

					zc = zc.Strs(header, values)
				}
			}
		}
	}

	return zc.Logger()
}

// readsRequest reports whether field reads the headers, query or body, which fasthttp parses on first use.
func readsRequest(fc fiber.Ctx, field string) bool {
	switch field {
	case FieldReferer, FieldIPs, FieldUserAgent, FieldQueryParams, FieldBody, FieldReqHeaders:
		return true
	case FieldIP, FieldHost:
		// From the proxy's headers once it is trusted, from the connection and the URI otherwise.
		return fc.IsProxyTrusted()
	}

	return false
}

// requestLine is field if it is part of the request line or the host, and "" otherwise.
func requestLine(fc fiber.Ctx, field string) string {
	switch field {
	case FieldProtocol:
		return fc.Protocol()
	case FieldHost:
		return fc.Hostname()
	case FieldPath:
		return fc.Path()
	case FieldURL:
		return fc.OriginalURL()
	case FieldMethod:
		return fc.Method()
	}

	return ""
}

// copyRequestLine copies requestLine for each of fields, as a handler that times out may go on rewriting the request.
func copyRequestLine(fc fiber.Ctx, fields []string) []string {
	received := make([]string, len(fields))
	for i, field := range fields {
		received[i] = utils.CopyString(requestLine(fc, field))
	}

	return received
}

// requestBody is the body as received; a stream or a body past BodyLimit is skipped,
// as reading it buffers all of it. fc.Body() would also decode it and can set the status.
func requestBody(fc fiber.Ctx) []byte {
	req := fc.Request()
	if bodyStreamed(req) || req.Header.ContentLength() > fc.App().Config().BodyLimit {
		return nil
	}

	return fc.BodyRaw()
}

// bodyStreamed reports whether the body is a stream, or a form that was read off one:
// Body would write that form back into memory, files included.
func bodyStreamed(req *fasthttp.Request) bool {
	if req.IsBodyStream() {
		return true
	}

	// A limit of one byte parses nothing. It returns a form that was parsed on demand,
	// but neither one that fasthttp parsed along with the request nor one still unparsed.
	_, err := req.MultipartFormWithLimit(1)
	return err == nil && !bodyHeld(req)
}

// bodyHeld reports whether the request has more than a parsed form left of its body:
// the bytes of a body are written at once, a form in parts.
func bodyHeld(req *fasthttp.Request) bool {
	return req.BodyWriteTo(new(oneWrite)) == nil
}

// oneWrite refuses every write after the first.
type oneWrite bool

func (w *oneWrite) Write(p []byte) (int, error) {
	if *w {
		return 0, io.ErrShortWrite
	}
	*w = true

	return len(p), nil
}

// bytesReceived is the announced Content-Length, as in Fiber's logger, so no stream or timed-out body is read.
func bytesReceived(fc fiber.Ctx, announced int, timedOut bool) int {
	if announced > 0 || timedOut || bodyStreamed(fc.Request()) {
		return max(announced, 0)
	}

	return len(fc.Request().Body())
}

// responseBody skips a streamed response, which is sent after the handler returns.
func responseBody(resp *fasthttp.Response) []byte {
	if resp.IsBodyStream() {
		return nil
	}

	return resp.Body()
}

// bytesSent is the announced length of a streamed response, so the stream is not read.
func bytesSent(resp *fasthttp.Response) int {
	if resp.IsBodyStream() {
		return max(resp.Header.ContentLength(), 0)
	}

	return len(resp.Body())
}

// responseHeaders is fc.GetRespHeaders for resp, copying only under Immutable as it does.
func responseHeaders(app *fiber.App, resp *fasthttp.Response) map[string][]string {
	headers := make(map[string][]string, resp.Header.Len())
	for k, v := range resp.Header.All() {
		key := app.GetString(utils.UnsafeString(k))
		headers[key] = append(headers[key], app.GetString(utils.UnsafeString(v)))
	}

	return headers
}

var logger = zerolog.New(os.Stderr).With().Timestamp().Logger()

const redactedHeaderValue = "[REDACTED]"

func redactSensitiveHeader(header string, _ fiber.Ctx) bool {
	switch utilsstrings.ToLower(header) {
	case "authorization", "proxy-authorization", "cookie", "set-cookie", "location",
		"x-api-key", "x-auth-token", "x-csrf-token", "x-xsrf-token":
		return true
	default:
		return false
	}
}

// redactHeaderValues replaces every header value with the redaction marker while
// preserving the number of values, so a multi-value header (e.g. `Set-Cookie`)
// keeps being logged as an array instead of collapsing into a single string.
func redactHeaderValues(values []string) []string {
	redacted := make([]string, len(values))
	for i := range redacted {
		redacted[i] = redactedHeaderValue
	}

	return redacted
}

// ConfigDefault is the default config
var ConfigDefault = Config{
	Next:         nil,
	Logger:       &logger,
	Fields:       []string{FieldIP, FieldLatency, FieldStatus, FieldMethod, FieldURL, FieldError},
	RedactHeader: redactSensitiveHeader,
	Messages:     []string{"Server error", "Client error", "Success"},
	Levels:       []zerolog.Level{zerolog.ErrorLevel, zerolog.WarnLevel, zerolog.InfoLevel},
}

// Helper function to set default values
func configDefault(config ...Config) Config {
	// Return default config if nothing provided
	if len(config) < 1 {
		return ConfigDefault
	}

	// Override default config
	cfg := config[0]

	// Set default values
	if cfg.Next == nil {
		cfg.Next = ConfigDefault.Next
	}

	if cfg.Logger == nil {
		cfg.Logger = ConfigDefault.Logger
	}

	if cfg.Fields == nil {
		cfg.Fields = ConfigDefault.Fields
	}

	if cfg.RedactHeader == nil {
		cfg.RedactHeader = ConfigDefault.RedactHeader
	}

	if cfg.Messages == nil {
		cfg.Messages = ConfigDefault.Messages
	}

	if cfg.Levels == nil {
		cfg.Levels = ConfigDefault.Levels
	}

	return cfg
}
