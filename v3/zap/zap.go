package zap

import (
	"errors"
	"net/textproto"
	"os"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
	utilsstrings "github.com/gofiber/utils/v2/strings"
	"github.com/valyala/fasthttp"
	"go.uber.org/zap"
)

// handlingErrorKey is the key of the user value that marks a request while the logger with this config
// logs it and is the one to handle its error.
type handlingErrorKey struct{ cfg *Config }

// New creates a new middleware handler
func New(config ...Config) fiber.Handler {
	// Set default config
	cfg := configDefault(config...)
	mark := handlingErrorKey{&cfg}

	// Set PID once
	pid := utils.FormatInt(int64(os.Getpid()))

	// Set variables
	var once sync.Once

	var errPadding = 15
	var latencyEnabled = contains("latency", cfg.Fields)

	// put ignore uri into a map for faster match
	skipURIs := make(map[string]struct{})
	for _, uri := range cfg.SkipURIs {
		skipURIs[uri] = struct{}{}
	}

	// Return new handler
	return func(c fiber.Ctx) (err error) {
		// Routing was restarted. The pass under way logs the request, or skips it, and the error of this chain
		// goes to whoever restarted it.
		request := c.RequestCtx()
		if request.UserValue(mark) != nil {
			return c.Next()
		}
		skip := cfg.Next != nil && cfg.Next(c) // it may panic, so there is no mark yet
		// Kept by a request that is skipped below: it stays out of the log when it is rerouted.
		request.SetUserValue(mark, true)

		// Don't execute middleware if Next returns true
		if skip {
			return c.Next()
		}

		// skip uri
		if _, ok := skipURIs[c.Path()]; ok {
			return c.Next()
		}

		// Compute the error padding once
		once.Do(func() {
			// get longested possible path
			stack := c.App().Stack()
			for m := range stack {
				for r := range stack[m] {
					if len(stack[m][r].Path) > errPadding {
						errPadding = len(stack[m][r].Path)
					}
				}
			}
		})

		var start, stop time.Time

		if latencyEnabled {
			start = time.Now()
		}

		// As in Fiber's logger: read before the chain, since a handler that times out may go on rewriting the request.
		received := make(map[string]string)
		copyRequestLine(received, c, cfg.Fields)
		announced := c.Request().Header.ContentLength()
		refusal := refusalStatus(c)
		defer func() { // the chain may panic
			// Not after a timeout, as the handler may still be using the user values, and not for a refusal:
			// Fiber runs the error handler for it next, which may restart routing.
			if refusal == 0 && request.LastTimeoutErrorResponse() == nil {
				request.SetUserValue(mark, nil)
			}
		}()

		// Handle request, store err for logging
		chainErr := c.Next()

		// Manually call error handler. For a refusal Fiber runs it, and the headers a run here set would go out
		// with that answer.
		if chainErr != nil && refusal == 0 && request.LastTimeoutErrorResponse() == nil {
			// Resolved per request: c.App() is the app serving this request.
			err := c.App().ErrorHandler(c, chainErr)
			if timedOut := request.LastTimeoutErrorResponse(); timedOut != nil {
				// It restarted a chain that timed out, whose handler may still be using the response. The entry and
				// middleware before us get that error, not another one the error handler may return.
				if fiberErr, ok := errors.AsType[*fiber.Error](err); !ok || fiberErr == nil || fiberErr.Code != timedOut.StatusCode() {
					err = nil
				}
				chainErr = err
			} else if err != nil {
				_ = c.SendStatus(fiber.StatusInternalServerError)
			}
		}

		// Set latency stop time
		if latencyEnabled {
			stop = time.Now()
		}

		response := sentResponse(c)
		// After a timeout the handler may still be using c, so no callback gets it.
		timedOut := response != c.Response()
		var result error
		switch {
		case timedOut:
			if chainErr == nil {
				// An app run on c.RequestCtx() answers its own errors, and the error handler may keep that of a restart.
				chainErr = fiber.NewError(response.StatusCode())
			}
			// As in Fiber's logger: the timeout error keeps middleware before us off the handler's response.
			result = chainErr
		case refusal != 0:
			// Fiber keeps only the headers of what the chain wrote, and answers after the logger.
			response = new(fasthttp.Response)
			c.Response().Header.CopyTo(&response.Header)
			response.SetStatusCode(refusal)
		}

		// Check if the logger has the appropriate level
		var (
			s     = response.StatusCode()
			index int
		)
		switch {
		case s >= 500:
			// error index is zero
		case s >= 400:
			index = 1
		default:
			index = 2
		}
		levelIndex := index
		if levelIndex >= len(cfg.Levels) {
			levelIndex = len(cfg.Levels) - 1
		}
		messageIndex := index
		if messageIndex >= len(cfg.Messages) {
			messageIndex = len(cfg.Messages) - 1
		}

		ce := cfg.Logger.Check(cfg.Levels[levelIndex], cfg.Messages[messageIndex])
		if ce == nil {
			return result
		}

		// Add fields
		fields := make([]zap.Field, 0, len(cfg.Fields)+1)
		fields = append(fields, zap.Error(err))

		if cfg.FieldsFunc != nil && !timedOut {
			fields = append(fields, cfg.FieldsFunc(c)...)
		}

		for _, field := range cfg.Fields {
			if timedOut {
				// As in Fiber's logger: even reading the request writes to it.
				if readsRequest(c, field) {
					continue
				}
				if value, ok := received[field]; ok {
					fields = append(fields, zap.String(field, value))
					continue
				}
			}
			switch field {
			case "referer":
				fields = append(fields, zap.String("referer", c.Get(fiber.HeaderReferer)))
			case "protocol":
				fields = append(fields, zap.String("protocol", c.Protocol()))
			case "pid":
				fields = append(fields, zap.String("pid", pid))
			case "port":
				fields = append(fields, zap.String("port", c.Port()))
			case "ip":
				fields = append(fields, zap.String("ip", c.IP()))
			case "ips":
				fields = append(fields, zap.String("ips", c.Get(fiber.HeaderXForwardedFor)))
			case "host":
				fields = append(fields, zap.String("host", c.Hostname()))
			case "path":
				fields = append(fields, zap.String("path", c.Path()))
			case "url":
				fields = append(fields, zap.String("url", c.OriginalURL()))
			case "ua":
				fields = append(fields, zap.String("ua", c.Get(fiber.HeaderUserAgent)))
			case "latency":
				fields = append(fields, zap.String("latency", stop.Sub(start).String()))
			case "status":
				fields = append(fields, zap.Int("status", s))
			case "resBody":
				// After a timeout SkipResBody cannot be asked, so the body is left out.
				if cfg.SkipResBody == nil || (!timedOut && !cfg.SkipResBody(c)) {
					// GetResBody reads c, whose response is not the one sent after a timeout or a refusal.
					if cfg.GetResBody == nil || response != c.Response() {
						fields = append(fields, zap.ByteString("resBody", responseBody(response)))
					} else {
						fields = append(fields, zap.ByteString("resBody", cfg.GetResBody(c)))
					}
				}
			case "queryParams":
				fields = append(fields, zap.String("queryParams", c.Request().URI().QueryArgs().String()))
			case "body":
				if cfg.SkipBody == nil || !cfg.SkipBody(c) {
					fields = append(fields, zap.ByteString("body", requestBody(c)))
				}
			case "bytesReceived":
				fields = append(fields, zap.Int("bytesReceived", bytesReceived(c, announced, timedOut)))
			case "bytesSent":
				fields = append(fields, zap.Int("bytesSent", bytesSent(response)))
			case "route":
				// Also after a timeout: at worst it is the route the handler has moved on to.
				fields = append(fields, zap.String("route", c.Route().Path))
			case "method":
				fields = append(fields, zap.String("method", c.Method()))
			case "requestId":
				fields = append(fields, zap.String("requestId", string(response.Header.Peek(fiber.HeaderXRequestID))))
			case "error":
				if chainErr != nil {
					fields = append(fields, zap.String("error", chainErr.Error()))
				}
			case "reqHeaders":
				for header, values := range requestHeaders(c.Request()) {
					sanitized := sanitizeHeaderValues(header, values)

					if len(sanitized) == 1 {
						fields = append(fields, zap.String(header, sanitized[0]))
						continue
					}

					fields = append(fields, zap.Strings(header, sanitized))
				}
			}
		}

		ce.Write(fields...)

		return result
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

// sentResponse is what the client gets. A timeout answers with a response of its own; the one on c then
// stays with the handler, which may still be writing it.
func sentResponse(c fiber.Ctx) *fasthttp.Response {
	// An atomic load: a timeout.New in front may be storing the response right now.
	parked := c.RequestCtx().LastTimeoutErrorResponse()
	if parked == nil {
		return c.Response()
	}

	// A timeout.New in an app run on c.RequestCtx() abandons that app's Ctx only. Fiber would
	// release this one, and with it clear the context the handler still uses.
	c.Abandon()
	// A copy: looking up a header writes to it, and another logger may be doing so at the same time.
	sent := new(fasthttp.Response)
	parked.CopyTo(sent)

	return sent
}

// readsRequest reports whether field reads the headers, query or body, which fasthttp parses on first use.
func readsRequest(c fiber.Ctx, field string) bool {
	switch field {
	case "referer", "ips", "ua", "queryParams", "body", "reqHeaders":
		return true
	case "ip", "host":
		// From the proxy's headers once it is trusted, from the connection and the URI otherwise.
		return c.IsProxyTrusted()
	}

	return false
}

// copyRequestLine fills dst with the fields a timed-out request's entry still shows, detached from the request.
func copyRequestLine(dst map[string]string, c fiber.Ctx, fields []string) {
	for _, field := range fields {
		switch field {
		case "protocol":
			dst[field] = utils.CopyString(c.Protocol())
		case "host":
			dst[field] = utils.CopyString(c.Hostname())
		case "path":
			dst[field] = utils.CopyString(c.Path())
		case "url":
			dst[field] = utils.CopyString(c.OriginalURL())
		case "method":
			dst[field] = c.Method()
		}
	}
}

// requestHeaders merges the lines of each header under its canonical name, as Fiber does by default: with
// DisableHeaderNormalizing, one sent as "ip" or "level" would pass for that field of the entry.
func requestHeaders(req *fasthttp.Request) map[string][]string {
	headers := make(map[string][]string)
	for name, value := range req.Header.All() {
		header := textproto.CanonicalMIMEHeaderKey(string(name))
		headers[header] = append(headers[header], string(value))
	}

	return headers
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

// requestBody is the body as received; a stream or a body past BodyLimit is skipped,
// as reading it buffers all of it. c.Body() would also decode it and can set the status.
func requestBody(c fiber.Ctx) []byte {
	req := c.Request()
	if bodyStreamed(req) || req.Header.ContentLength() > c.App().Config().BodyLimit {
		return nil
	}

	return c.BodyRaw()
}

// bytesReceived is the announced Content-Length, as in Fiber's logger, so no stream or timed-out body is read.
func bytesReceived(c fiber.Ctx, announced int, timedOut bool) int {
	if announced > 0 || timedOut || bodyStreamed(c.Request()) {
		return max(announced, 0)
	}

	return len(c.Request().Body())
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

func contains(needle string, slice []string) bool {
	return slices.Contains(slice, needle)
}

var sensitiveRequestHeaders = map[string]struct{}{
	"authorization":       {},
	"proxy-authorization": {},
	"cookie":              {},
	"x-api-key":           {},
	"x-auth-token":        {},
}

func sanitizeHeaderValues(header string, values []string) []string {
	if len(values) == 0 {
		return values
	}

	if _, ok := sensitiveRequestHeaders[utilsstrings.ToLower(header)]; !ok {
		return values
	}

	sanitized := make([]string, len(values))
	for i := range sanitized {
		sanitized[i] = "[REDACTED]"
	}

	return sanitized
}
