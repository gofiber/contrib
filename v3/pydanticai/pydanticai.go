// Package pydanticai provides Fiber v3 handlers for agents built with
// pydantic-ai-go: AGUI and Vercel stream a run to a chat frontend, Run answers
// with one JSON response and MCP serves the agent as an MCP server. The
// dependencies of the agent come from the Fiber context of each request.
package pydanticai

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"mime"
	"slices"
	"strings"

	ai "github.com/Kludex/pydantic-ai-go/ai"
	"github.com/Kludex/pydantic-ai-go/ai/ui/agui"
	"github.com/Kludex/pydantic-ai-go/ai/ui/vercel"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
)

// errDeferred reports a run that stopped for approvals or external tool results.
var errDeferred = fiber.NewError(
	fiber.StatusNotImplemented,
	"pydanticai: the run ended with deferred tool calls, which Run cannot resume; serve the agent with AGUI or Vercel",
)

// Error is returned by Run when the agent run fails, and by every handler for a
// request whose context ended before the run. Its message is the reason phrase
// of Code, so provider details do not reach the client; errors.Is and errors.As
// see the agent error, and errors.Is matches fiber.Error values by status code.
type Error struct {
	// Err is the error that failed the run, left out when an Error is encoded as JSON.
	Err error `json:"-"`

	// Code is the HTTP status code that StatusCode derived from Err.
	Code int `json:"code"`
}

func newError(err error) *Error {
	return &Error{Err: err, Code: StatusCode(err)}
}

// Error returns the reason phrase of the status code.
func (e *Error) Error() string {
	return utils.StatusMessage(e.Code)
}

// Unwrap returns the *fiber.Error that carries the status code and the agent error.
func (e *Error) Unwrap() []error {
	if e.Err == nil {
		return []error{fiber.NewError(e.Code)}
	}
	return []error{fiber.NewError(e.Code), e.Err}
}

// Is reports whether target is a *fiber.Error with the status code of e.
func (e *Error) Is(target error) bool {
	status, ok := target.(*fiber.Error)
	return ok && status != nil && status.Code == e.Code
}

// StatusCode returns the HTTP status code that describes err best: that of a
// *fiber.Error in the chain, else 400 for input that the AG-UI or the Vercel AI
// adapter rejects, 429 for a usage limit, 504 for a deadline, 503 for a
// cancellation, 422 for a content filter, 502 for a failing model and 500; 200
// for nil.
func StatusCode(err error) int {
	if err == nil {
		return fiber.StatusOK
	}
	if fiberErr, ok := errors.AsType[*fiber.Error](err); ok && isErrorStatus(fiberErr) {
		return fiberErr.Code
	}
	switch {
	case errors.Is(err, agui.ErrInvalidInput), errors.Is(err, vercel.ErrInvalidInput):
		return fiber.StatusBadRequest
	case errors.Is(err, ai.ErrUsageLimitExceeded):
		return fiber.StatusTooManyRequests
	case errors.Is(err, context.DeadlineExceeded):
		return fiber.StatusGatewayTimeout
	case errors.Is(err, ai.ErrRunCancelled), errors.Is(err, context.Canceled):
		return fiber.StatusServiceUnavailable
	}
	if _, ok := errors.AsType[*ai.ContentFilterError](err); ok {
		return fiber.StatusUnprocessableEntity
	}
	if _, ok := errors.AsType[*ai.UnexpectedModelBehaviorError](err); ok || errors.Is(err, ai.ErrMaxRetriesExceeded) {
		return fiber.StatusBadGateway
	}
	if api, ok := errors.AsType[ai.ModelAPIError](err); ok && api.IsModelAPIError() {
		return fiber.StatusBadGateway
	}
	return fiber.StatusInternalServerError
}

// statusText is the message that a client receives for err unless ErrorMessage
// says otherwise: the reason phrase of its status code, which tells what kind of
// failure it was and none of its details.
func statusText(err error) string {
	return utils.StatusMessage(StatusCode(err))
}

// messageFor returns the ErrorMessage of a config, or statusText without one.
func messageFor(configured func(err error) string) func(err error) string {
	if configured == nil {
		return statusText
	}
	return configured
}

// isErrorStatus reports whether err is a client or server error with a reason phrase.
func isErrorStatus(err *fiber.Error) bool {
	return err != nil && err.Code >= 400 && err.Code <= 599 && utils.StatusMessage(err.Code) != ""
}

const (
	// defaultMaxRequestBytes mirrors the default of the pydantic-ai-go adapters.
	defaultMaxRequestBytes int64 = 10 << 20

	releaseBodySize = 64 << 10
)

var (
	defaultContentTypes = []string{fiber.MIMEApplicationJSON}

	errBodyTooLarge = fiber.NewError(fiber.StatusRequestEntityTooLarge, "request body too large")
)

// requestLimits repeats the checks of the net/http handlers of pydantic-ai-go.
type requestLimits struct {
	contentTypes []string
	// plain are the bare media types: a header that spells one is accepted unparsed.
	plain                []string
	maxBytes             int64
	skipContentTypeCheck bool
	// releaseBody lets admit release a large body once it is decoded: for a stream,
	// whose response can take minutes. Run keeps it for Respond and the middleware.
	releaseBody bool
}

func newRequestLimits(contentTypes []string, maxBytes int64, skipContentTypeCheck bool) requestLimits {
	if contentTypes == nil {
		contentTypes = defaultContentTypes
	}
	limits := requestLimits{
		contentTypes:         make([]string, len(contentTypes)),
		maxBytes:             cmp.Or(maxBytes, defaultMaxRequestBytes),
		skipContentTypeCheck: skipContentTypeCheck,
	}
	for i, contentType := range contentTypes {
		contentType = strings.TrimSpace(contentType)
		limits.contentTypes[i] = contentType
		if mediaType, _, err := mime.ParseMediaType(contentType); err == nil && mediaType == strings.ToLower(contentType) {
			limits.plain = append(limits.plain, contentType)
		}
	}
	return limits
}

func (l requestLimits) allowsContentType(contentType string) bool {
	// Fast path: the type alone or with the charset, without the map that
	// mime.ParseMediaType builds. The other headers are parsed.
	for _, plain := range l.plain {
		if !utils.HasPrefixFold(contentType, plain) {
			continue
		}
		rest := contentType[len(plain):]
		if rest == "" || utils.EqualFold(rest, "; charset=utf-8") || utils.EqualFold(rest, ";charset=utf-8") {
			return true
		}
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(l.contentTypes, func(candidate string) bool {
		return strings.EqualFold(candidate, mediaType)
	})
}

func (l requestLimits) check(c fiber.Ctx) error {
	if c.Method() != fiber.MethodPost {
		c.Set(fiber.HeaderAllow, fiber.MethodPost)
		return fiber.ErrMethodNotAllowed
	}
	if !l.skipContentTypeCheck && !l.allowsContentType(c.Get(fiber.HeaderContentType)) {
		return fiber.NewError(fiber.StatusUnsupportedMediaType, "unsupported content type")
	}
	// A compressed body would fail as a 400 about its content: say what is wrong.
	// Every header line counts, however the peer spelled the name: GetAll compares it
	// without regard to case, which the header of fasthttp does not with
	// DisableHeaderNormalizing, and it leaves out the empty lines.
	for _, encoding := range c.GetAll(fiber.HeaderContentEncoding) {
		if !utils.EqualFold(encoding, fiber.StrIdentity) {
			return fiber.NewError(fiber.StatusUnsupportedMediaType, "unsupported content encoding")
		}
	}
	return nil
}

func (l requestLimits) read(c fiber.Ctx) ([]byte, error) {
	var body []byte
	if stream := c.BodyStream(); stream != nil {
		// Like the adapters, read at most one byte beyond the limit, to keep a huge
		// body out of memory.
		if int64(c.ContentLength()) > l.maxBytes {
			return nil, errBodyTooLarge
		}
		// No +1 on math.MaxInt64: it would wrap around and read nothing.
		var err error
		if body, err = io.ReadAll(io.LimitReader(stream, min(l.maxBytes, math.MaxInt64-1)+1)); err != nil {
			return nil, fiber.NewError(fiber.StatusBadRequest, "read request body")
		}
	} else {
		body = c.BodyRaw()
	}
	if int64(len(body)) > l.maxBytes {
		return nil, errBodyTooLarge
	}
	return body, nil
}

func resolve[Deps any](
	c fiber.Ctx,
	deps func(fiber.Ctx) (Deps, error),
	options func(fiber.Ctx) ([]ai.RunOption, error),
) (value Deps, extra []ai.RunOption, err error) {
	if deps != nil {
		if value, err = deps(c); err != nil {
			return value, nil, err
		}
	}
	if options != nil {
		if extra, err = options(c); err != nil {
			return value, nil, err
		}
	}
	return value, extra, nil
}

// serverDone returns the shutdown channel of fasthttp, or nil for a RequestCtx
// without a server, where Done panics.
func serverDone(ctx *fasthttp.RequestCtx) (done <-chan struct{}) {
	defer func() {
		if recover() != nil {
			done = nil
		}
	}()
	return ctx.Done()
}

// shutdownSignal is serverDone if cancelOnShutdown, else nil.
func shutdownSignal(c fiber.Ctx, cancelOnShutdown bool) <-chan struct{} {
	if !cancelOnShutdown {
		return nil
	}
	return serverDone(c.RequestCtx())
}

type admission[Deps, In any] struct {
	input   In
	deps    Deps
	options []ai.RunOption
}

// admit checks the headers, resolves the dependencies and only then reads the
// body, so a rejection is cheap.
func admit[Deps, In any](
	c fiber.Ctx,
	limits requestLimits,
	protocol string,
	deps func(fiber.Ctx) (Deps, error),
	options func(fiber.Ctx) ([]ai.RunOption, error),
) (*admission[Deps, In], error) {
	if err := limits.check(c); err != nil {
		return nil, err
	}
	request := new(admission[Deps, In])
	var err error
	if request.deps, request.options, err = resolve(c, deps, options); err != nil {
		return nil, err
	}
	body, err := limits.read(c)
	if err != nil {
		return nil, err
	}
	// encoding/json, not the app's decoder: the protocol types are specified for it.
	if err := json.Unmarshal(body, &request.input); err != nil {
		return nil, fiber.NewError(fiber.StatusBadRequest, "invalid "+protocol+" request")
	}
	if limits.releaseBody && len(body) > releaseBodySize {
		// Fiber keeps the request while the response is written, which can take minutes:
		// release a large buffer, as the input holds all the run needs.
		c.Request().ReleaseBody(0)
	}
	return request, nil
}
