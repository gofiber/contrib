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
	"fmt"
	"io"
	"math"
	"mime"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	ai "github.com/Kludex/pydantic-ai-go/ai"
	"github.com/Kludex/pydantic-ai-go/ai/ui/agui"
	"github.com/Kludex/pydantic-ai-go/ai/ui/vercel"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/log"
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
)

// RunConfig defines the config for the Run handler.
type RunConfig[Deps, Output any] struct {
	// Next defines a function to skip this handler when it returns true.
	//
	// Optional. Default: nil
	Next func(c fiber.Ctx) bool

	// Deps resolves the dependencies of the agent for one request, for example from
	// c.Locals. It runs before the body is read, and an error is returned as it is:
	// set WWW-Authenticate and return fiber.ErrUnauthorized to turn away a caller.
	//
	// Optional. Default: the zero value of Deps
	Deps func(c fiber.Ctx) (Deps, error)

	// RunOptions returns additional agent run options for one request, after the
	// ai.WithConversationID of the body. ai.WithConversation is rejected with 500
	// when the body has an ID.
	//
	// Optional. Default: nil
	RunOptions func(c fiber.Ctx) ([]ai.RunOption, error)

	// Prompt reads the user prompt from the request; an error is returned as it is.
	// With it the handler applies none of its request checks, so the route needs its
	// own protection against cross-site requests and GET, which would run the agent.
	//
	// Optional. Default: the "prompt" field of a POST application/json body; the
	// optional "conversation_id" field becomes the conversation ID of the run, where
	// "new" asks for a fresh one, as for ai.WithConversationID. A blank prompt or
	// conversation ID is answered with 400.
	Prompt func(c fiber.Ctx) (string, error)

	// Respond writes the response for a completed run, also one with deferred tool
	// calls (ai.RunResult.Deferred).
	//
	// Optional. Default: JSON {"output", "run_id", "conversation_id"}; 501 if deferred
	Respond func(c fiber.Ctx, result *ai.RunResult[Output]) error

	// OnRunEnd is called once the agent has run, with what the run consumed and the
	// error that ended it: the place to record token usage. run is nil if the agent
	// did not start the run. A panic in the model or a callback goes on to the app
	// after it, one in a tool fails with 500.
	//
	// Optional. Default: nil
	OnRunEnd func(deps Deps, run *ai.RunInfo, err error)

	// MaxRequestBytes bounds the body that the default Prompt reads. The BodyLimit of
	// the app applies too (the smaller wins), unless StreamRequestBody is enabled.
	//
	// Optional. Default: 10 MiB
	MaxRequestBytes int64

	// MaxIDBytes bounds the conversation ID that the default Prompt reads: a longer one
	// is answered with 400. pydantic-ai-go remembers the last conversations by their ID,
	// for as long as a day.
	//
	// Optional. Default: 256
	MaxIDBytes int

	// Timeout bounds the duration of one run, which fails with 504 Gateway Timeout.
	// A negative value turns it off.
	//
	// Optional. Default: 5 * time.Minute
	Timeout time.Duration

	// CancelOnShutdown cancels the run when the server starts shutting down, which
	// fails with 503 Service Unavailable. Without it the shutdown waits for the run.
	//
	// Optional. Default: false
	CancelOnShutdown bool
}

type runRequest struct {
	Prompt string `json:"prompt"`
	// ConversationID is nil when the field is missing or null.
	ConversationID *string `json:"conversation_id"`
}

type runResponse[Output any] struct {
	Output         Output `json:"output"`
	RunID          string `json:"run_id,omitempty"`
	ConversationID string `json:"conversation_id,omitempty"`
}

// Run returns a handler that runs agent once per request and answers with its
// output as JSON (see Prompt for the request). A failed run returns an *Error
// with the status that StatusCode derives. It panics when agent is nil or the
// config is invalid.
func Run[Deps, Output any](agent *ai.Agent[Deps, Output], config ...RunConfig[Deps, Output]) fiber.Handler {
	if agent == nil {
		panic("pydanticai: agent must not be nil")
	}
	var cfg RunConfig[Deps, Output]
	if len(config) > 0 {
		cfg = config[0]
	}
	if cfg.MaxRequestBytes < 0 {
		panic("pydanticai: maximum request bytes must not be negative")
	}
	limits := newRequestLimits(nil, cfg.MaxRequestBytes, false)
	limits.maxIDBytes = limitOf(cfg.MaxIDBytes, defaultMaxIDBytes, "ID bytes")

	return func(c fiber.Ctx) error {
		if cfg.Next != nil && cfg.Next(c) {
			return c.Next()
		}

		var (
			prompt  string
			deps    Deps
			options []ai.RunOption
		)
		if cfg.Prompt != nil {
			var err error
			if deps, options, err = resolve(c, cfg.Deps, cfg.RunOptions); err != nil {
				return err
			}
			if prompt, err = cfg.Prompt(c); err != nil {
				return err
			}
			// The run keeps it in its messages, which the application can store, while what c
			// returns can point into the pooled request.
			prompt = utils.CopyString(prompt)
		} else {
			request, err := admit[Deps, runRequest](c, limits, "run", cfg.Deps, cfg.RunOptions)
			if err != nil {
				return err
			}
			if utils.TrimSpace(request.input.Prompt) == "" {
				return fiber.NewError(fiber.StatusBadRequest, "prompt is required")
			}
			prompt, deps, options = request.input.Prompt, request.deps, request.options
			if id := request.input.ConversationID; id != nil {
				if utils.TrimSpace(*id) == "" {
					return fiber.NewError(fiber.StatusBadRequest, "conversation_id must not be blank")
				}
				if err = limits.checkIDs(*id); err != nil {
					return err
				}
				options = append([]ai.RunOption{ai.WithConversationID(*id)}, options...)
			}
		}

		// A request that a middleware gave up on is never answered, so run nothing: the
		// agent itself only stops before the model for a deadline that passed.
		if err := context.Cause(c.Context()); err != nil {
			return newError(err)
		}

		// A panic of the model or a callback goes on, after OnRunEnd.
		var deferred error
		if cfg.Respond == nil {
			// The default response fails a deferred run: OnRunEnd is told so too.
			deferred = errDeferred
		}
		result, err := runSupervised(c.Context(), agent, prompt, options, supervision[Deps]{
			Deps:     deps,
			OnRunEnd: cfg.OnRunEnd,
			Timeout:  oneShotTimeout(cfg.Timeout),
			Shutdown: shutdownSignal(c, cfg.CancelOnShutdown),
			Deferred: deferred,
		})
		if err != nil {
			return newError(err)
		}
		if cfg.Respond != nil {
			return cfg.Respond(c, result)
		}
		return respondJSON(c, result)
	}
}

// respondJSON writes the default response. A deferred run does not get here:
// runSupervised fails it with errDeferred.
func respondJSON[Output any](c fiber.Ctx, result *ai.RunResult[Output]) error {
	err := c.JSON(runResponse[Output]{
		Output:         result.Output,
		RunID:          result.RunID(),
		ConversationID: result.ConversationID(),
	})
	if err != nil {
		return newError(err)
	}
	return nil
}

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

// StatusCode returns the HTTP status code that describes err best: that of the
// first *fiber.Error in the chain if it is an error status, else 400 for input
// that the AG-UI or the Vercel AI adapter rejects, 429 for a usage limit, 504 for
// a deadline, 503 for a cancellation, 422 for a content filter, 502 for a failing
// model and 500; 200 for nil.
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

	defaultMaxIDBytes = 256

	defaultMaxArrayElements = 100_000

	releaseBodySize = 64 << 10
)

var (
	defaultContentTypes = []string{fiber.MIMEApplicationJSON}

	errBodyTooLarge = fiber.NewError(fiber.StatusRequestEntityTooLarge, "request body too large")

	errTooManyElements = fiber.NewError(fiber.StatusRequestEntityTooLarge, "too many array elements in the request body")
)

// requestLimits repeats the checks of the net/http handlers of pydantic-ai-go.
type requestLimits struct {
	contentTypes []string
	// plain are the bare media types: a header that spells one is accepted unparsed.
	plain                []string
	maxBytes             int64
	maxIDBytes           int
	maxArrayElements     int // zero is none: the request of Run has no arrays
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

// limitOf returns the limit that a config sets, fallback if it sets none.
func limitOf(configured, fallback int, what string) int {
	if configured < 0 {
		panic("pydanticai: maximum " + what + " must not be negative")
	}
	return cmp.Or(configured, fallback)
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
	// Not the parameters, which do not change the media type: mime rejects empty and
	// repeated ones, which RFC 9110 Section 5.6.6 allows.
	essence, _, _ := strings.Cut(contentType, ";")
	mediaType, _, err := mime.ParseMediaType(essence)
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
	for _, line := range c.GetAll(fiber.HeaderContentEncoding) {
		for encoding := range utils.SplitTrimSeq(line, ',') {
			if !utils.EqualFold(encoding, fiber.StrIdentity) {
				return fiber.NewError(fiber.StatusUnsupportedMediaType, "unsupported content encoding")
			}
		}
	}
	return nil
}

// checkIDs returns the 400 for a decoded ID of the client that is too long.
func (l requestLimits) checkIDs(ids ...string) error {
	for _, id := range ids {
		if len(id) > l.maxIDBytes {
			return fiber.NewError(fiber.StatusBadRequest, fmt.Sprintf("an ID is longer than %d bytes", l.maxIDBytes))
		}
	}
	return nil
}

// checkElements returns the 413 for a body with too many array elements. Decoded, one
// can take hundreds of times the memory of its bytes.
func (l requestLimits) checkElements(elements int) error {
	if l.maxArrayElements > 0 && elements > l.maxArrayElements {
		return errTooManyElements
	}
	return nil
}

// arrayElements returns how many elements the arrays of a JSON text have in total. What
// follows a [, a { or a comma is an element or the member of an object, and each member
// has a colon. An empty array or object counts as one element. Invalid text never counts
// as less than zero, which would make room for another one.
func arrayElements[T string | []byte](text T) (elements int) {
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '[', '{', ',':
			elements++
		case ':':
			elements--
		case '"':
			for i++; i < len(text) && text[i] != '"'; i++ {
				if text[i] == '\\' {
					i++
				}
			}
		}
	}
	return max(elements, 0)
}

// read returns the body if it is within the limits. A streamed body that it reads
// stays the body of the request, as a buffered one does, for Respond and the
// middleware.
func (l requestLimits) read(c fiber.Ctx) ([]byte, error) {
	stream := c.BodyStream()
	if stream == nil {
		if body := c.BodyRaw(); int64(len(body)) <= l.maxBytes {
			return body, nil
		}
		return nil, errBodyTooLarge
	}
	// Like the adapters, read at most one byte beyond the limit, to keep a huge
	// body out of memory.
	if int64(c.ContentLength()) > l.maxBytes {
		return nil, errBodyTooLarge
	}
	// No +1 on math.MaxInt64: it would wrap around and read nothing.
	body, err := io.ReadAll(io.LimitReader(stream, min(l.maxBytes, math.MaxInt64-1)+1))
	if err != nil {
		return nil, fiber.NewError(fiber.StatusBadRequest, "read request body")
	}
	if int64(len(body)) > l.maxBytes {
		return nil, errBodyTooLarge
	}
	// Only for a streamed body: SetBodyRaw puts the buffer of a buffered one back in
	// the pool, while the body would still point into it.
	c.Request().SetBodyRaw(body)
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

// isClosed reports whether channel is closed; a nil channel never is.
func isClosed(channel <-chan struct{}) bool {
	select {
	case <-channel:
		return true
	default:
		return false
	}
}

// shutdownSignal returns a channel that is closed once a shutdown begins if
// cancelOnShutdown, else nil.
func shutdownSignal(c fiber.Ctx, cancelOnShutdown bool) <-chan struct{} {
	if !cancelOnShutdown {
		return nil
	}
	done := serverDone(c.RequestCtx())
	if isClosed(done) {
		// fasthttp leaves it closed after a shutdown that gave up waiting, also once the app
		// listens again: only the app knows whether a shutdown runs.
		return c.App().ShutdownSignal()
	}
	return done
}

type admission[Deps, In any] struct {
	input    In
	elements int // of the arrays in the body
	deps     Deps
	options  []ai.RunOption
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
	request.elements = arrayElements(body)
	if err = limits.checkElements(request.elements); err != nil {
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

// errPanicked stands for the panic of a run wherever a client could read it: a
// plain 500, which says nothing about the panic.
var errPanicked = fiber.NewError(fiber.StatusInternalServerError)

// errShutdown is why a run was canceled on shutdown. It wraps ai.ErrRunCancelled,
// which stops the agent.
var errShutdown = fmt.Errorf("pydanticai: the server is shutting down: %w", ai.ErrRunCancelled)

const defaultOneShotTimeout = 5 * time.Minute

// oneShotTimeout returns the Timeout of a handler that cannot notice a client that
// left, as Run and MCP: zero is five minutes, negative is none (returned as zero).
func oneShotTimeout(configured time.Duration) time.Duration {
	switch {
	case configured == 0:
		return defaultOneShotTimeout
	case configured < 0:
		return 0
	default:
		return configured
	}
}

// supervision configures how one run of an agent is supervised: the run is bounded
// and canceled on shutdown, a panic reaches neither the process nor a client, and
// the end is reported once. runSupervised serves a handler that answers once,
// supervise a stream.
type supervision[Deps any] struct {
	// Deps are the dependencies of the run, which OnRunEnd receives.
	Deps Deps

	// OnRunEnd is called once with the end of the run, see supervisedRun.End.
	OnRunEnd func(deps Deps, run *ai.RunInfo, err error)

	// Timeout bounds the run with the context error. Zero is unbounded.
	Timeout time.Duration

	// Shutdown cancels the run when it is closed, with a cause that matches
	// ai.ErrRunCancelled.
	Shutdown <-chan struct{}

	// Deferred is the error that runSupervised fails a run with when it ends with
	// deferred tool calls. Nil lets it complete.
	Deferred error
}

// supervisedRun is one run of an agent under supervision: it records the run for
// OnRunEnd, keeps the panic of a tool, owns the context and reports the end once.
type supervisedRun[Deps any] struct {
	deps     Deps
	onRunEnd func(deps Deps, run *ai.RunInfo, err error)

	info     atomic.Pointer[ai.RunInfo]
	panicked atomic.Pointer[error]
	ended    sync.Once

	ctx    context.Context
	cancel context.CancelCauseFunc
	stop   context.CancelFunc
}

// supervise starts to supervise a run and returns it with the options that run the
// agent under it, ahead of the others, in a new slice. The run derives its context
// from parent, cancellation included. End the supervision with Cancel.
func supervise[Deps any](
	parent context.Context, cfg supervision[Deps], options []ai.RunOption,
) (*supervisedRun[Deps], []ai.RunOption) {
	r := &supervisedRun[Deps]{deps: cfg.Deps, onRunEnd: cfg.OnRunEnd}
	// Each context layer costs the agent, which records every context it is given, so
	// make only the layers that the run needs.
	ctx := parent
	if cfg.Shutdown != nil || cfg.Timeout <= 0 {
		ctx, r.cancel = context.WithCancelCause(parent)
	}
	if cfg.Shutdown != nil {
		go awaitShutdown(ctx, r.cancel, cfg.Shutdown)
	}
	if cfg.Timeout > 0 {
		ctx, r.stop = context.WithTimeout(ctx, cfg.Timeout)
	}
	r.ctx = ctx
	return r, append([]ai.RunOption{ai.WithRunCapabilities(supervisor[Deps]{r})}, options...)
}

func awaitShutdown(ctx context.Context, cancel context.CancelCauseFunc, shutdown <-chan struct{}) {
	select {
	case <-shutdown:
		cancel(errShutdown)
	case <-ctx.Done():
	}
}

// Context is the context of the run: canceled, timed out or shut down.
func (r *supervisedRun[Deps]) Context() context.Context { return r.ctx }

// Failure returns the error that a run which failed with err reports, and whether
// a panic of a tool is why: it outranks the error that it caused. A panic that the
// run went on to the model after is forgotten, see BeforeModelRequest.
func (r *supervisedRun[Deps]) Failure(err error) (final error, panicked bool) {
	if panicErr := r.panicked.Load(); panicErr != nil && err != nil {
		return *panicErr, true
	}
	return err, false
}

// Cancel cancels the run and releases what supervises it, any number of times.
func (r *supervisedRun[Deps]) Cancel() {
	if r.cancel != nil {
		r.cancel(nil)
	}
	if r.stop != nil {
		r.stop()
	}
}

// End reports the end of the run to OnRunEnd with err, once however often it is
// called. A panic in OnRunEnd is logged and recovered.
func (r *supervisedRun[Deps]) End(err error) {
	if r.onRunEnd == nil {
		return
	}
	r.ended.Do(func() {
		safely("OnRunEnd", func() { r.onRunEnd(r.deps, r.info.Load(), err) })
	})
}

// runSupervised runs agent once under supervision and returns its result and the final
// error, where the first panic of a tool outranks the error it caused. A panic of
// the model or a callback is reported to cfg.OnRunEnd and goes on.
func runSupervised[Deps, Output any](
	ctx context.Context,
	agent *ai.Agent[Deps, Output],
	prompt string,
	options []ai.RunOption,
	cfg supervision[Deps],
) (result *ai.RunResult[Output], err error) {
	run, options := supervise(ctx, cfg, options)
	defer run.Cancel()
	if cfg.OnRunEnd != nil {
		defer func() {
			if recovered := recover(); recovered != nil {
				run.End(newPanicError(recovered))
				panic(recovered)
			}
		}()
	}

	result, err = agent.Run(run.Context(), prompt, cfg.Deps, options...)
	err, _ = run.Failure(err)
	if err == nil && cfg.Deferred != nil && result.Deferred() != nil {
		err = cfg.Deferred
	}
	if err != nil && errors.Is(context.Cause(run.Context()), errShutdown) &&
		(errors.Is(err, ai.ErrRunCancelled) || errors.Is(err, context.Canceled)) {
		err = errShutdown
	}
	run.End(err)
	return result, err
}

// supervisor is the capability that puts a run of the agent under supervision.
type supervisor[Deps any] struct{ run *supervisedRun[Deps] }

func (supervisor[Deps]) Setup(*ai.CapabilityRegistry) error { return nil }

// WrapRun records the run before any BeforeRun hook can fail it.
func (c supervisor[Deps]) WrapRun(ctx context.Context, run *ai.RunInfo, next ai.RunFunc) (ai.RunOutcome, error) {
	c.run.info.Store(run)
	return next(ctx)
}

// WrapToolCall turns a panic of the tool into an error that fails the run, which
// the run keeps for the handler. It cuts the details of a broken connection out of
// an error, see hideConnection.
func (c supervisor[Deps]) WrapToolCall(
	ctx context.Context, _ *ai.RunInfo, call ai.ToolCallPart, next ai.ToolCallFunc,
) (result any, err error) {
	defer recoverPanic(c.failed(&result, &err))
	result, err = next(ctx, call)
	return result, hideConnection(call.ToolName, err)
}

// connectionError finds the text of a *url.Error or a *net.OpError, or what the MCP SDK
// says about a URL or a session. Such a text names a URL with its query, hosts and
// addresses, or the session, and the cause that follows can do so again. Quotes in a URL
// are escaped, and a text that was cut off can end in one. Without a host, its query
// comes right behind the scheme.
var connectionError = regexp.MustCompile(`(?s)\w+ \\*"[^"\s\\]*:(?://|[?#])(?:[^"\\]|\\.)*\\*(?:":|$)` +
	`|\w*(?:dial|read|write|connect)\w* (?:tcp|udp|unix)[46]?(?:: | \S*[:/@]\S*: )` +
	`|rejected by transport: .*://|\(session ID: |session IDs "`)

const (
	urlScheme = `[a-zA-Z][\w+.-]*://`
	// urlHost is the user of a URL, if it has one, and the host as a group.
	urlHost = `(?:[^"\\/?#\s]*@)?((?:\[[^"\\/?#@\s]*\]|[^"\\/?#@:\s\[]*)(?::\d+)?)`
)

// urlDetails finds the URLs in a text. Its groups are what hostsOnly keeps of them, as
// the user, the path and the query can all be a key. A URL in quotes ends at the next
// quote that is not escaped, which is behind the whole error if that was quoted again.
// A quote right behind the host ends it, unless a name goes on there. Where the host or
// the end cannot be told, nothing of the rest is kept.
var urlDetails = regexp.MustCompile(`(?s)("` + urlScheme + `)` + urlHost + `(?:[/?#](?:[^"\\]|\\.)*(")|(\\*"(?:[\s:,;.)\]}]|$)))` +
	`|(` + urlScheme + `)` + urlHost + `(?:[/?#]\S*)?(:?(?:\s|$))` +
	`|"?` + urlScheme + `.*|"[a-zA-Z][\w+.-]*:[?#].*`)

// hostsOnly returns text with no more of each URL than its scheme and host.
func hostsOnly(text string) string { return urlDetails.ReplaceAllString(text, "$1$2$3$4$5$6$7") }

// hideConnection returns err for the model and the client, who both read the message of
// an error that asks for a retry or reports a failed call. pydantic-ai-go puts the error
// of a connection into such a message, as that to an MCP server: it is logged, with no
// more than the host of a URL, and cut where the error of the connection begins. Any
// other error fails the run.
func hideConnection(tool string, err error) error {
	failed, isFailed := errors.AsType[*ai.ToolFailedError](err)
	retry, isRetry := errors.AsType[*ai.RetryError](err)
	var message string
	switch {
	case isFailed:
		message = failed.Message
	case isRetry:
		message = retry.Message
	}
	begin := connectionError.FindStringIndex(message)
	if begin == nil {
		return err
	}
	log.Errorf("pydanticai: tool %q failed: %.4096q", tool, hostsOnly(message))
	message = hostsOnly(message[:begin[0]]) + "[details in the server log]"
	if isFailed {
		return &ai.ToolFailedError{Message: message}
	}
	return &ai.RetryError{Message: message}
}

// WrapToolValidation does the same for the code that decodes and validates the
// arguments of a tool call, which the agent runs before the call and outside
// WrapToolCall: the UnmarshalJSON of the arguments, their validators and hooks. The
// agent encodes the arguments again once this has returned, where nothing recovers a
// panic of their MarshalJSON: they are encoded here before, to fail the run instead.
func (c supervisor[Deps]) WrapToolValidation(
	ctx context.Context, _ *ai.RunInfo, hook ai.ToolHookContext, rawArgs json.RawMessage, next ai.ToolValidationFunc,
) (validated any, err error) {
	defer recoverPanic(c.failed(&validated, &err))
	if validated, err = next(ctx, rawArgs); err == nil {
		_, _ = json.Marshal(validated) // the agent reports an error itself
	}
	return validated, hideConnection(hook.Call.ToolName, err)
}

// BeforeModelRequest forgets a panic that the run survived. The agent answers a
// tool that outlasted its timeout with a retry whatever its call returned, and a
// capability of the application can turn the error of a tool into a result: the
// run then goes on to the model, and a later failure is not the panic's.
func (c supervisor[Deps]) BeforeModelRequest(
	_ context.Context, _ *ai.RunInfo, request ai.ModelRequestContext,
) (ai.ModelRequestContext, error) {
	if c.run.panicked.Load() != nil {
		c.run.panicked.Store(nil)
	}
	return request, nil
}

// failed returns what recoverPanic reports a panic with: the run keeps the first panic
// for the handler, and the call fails with it.
func (c supervisor[Deps]) failed(result *any, err *error) func(panicErr error) {
	return func(panicErr error) {
		c.run.panicked.CompareAndSwap(nil, &panicErr)
		*result, *err = nil, panicErr
	}
}

// panicError is the error of a run that panicked, for logs and callbacks only.
type panicError struct{ message string }

// newPanicError keeps neither the value nor an error as the cause, which would
// turn the panic into a retry.
func newPanicError(recovered any) error {
	return &panicError{message: fmt.Sprintf("pydanticai: panic in the run: %v", recovered)}
}

func (e *panicError) Error() string { return e.message }

// recoverPanic is deferred on a goroutine that no recover middleware guards: it logs a
// panic with its stack and reports an error that clientText keeps from a client.
func recoverPanic(report func(err error)) {
	if recovered := recover(); recovered != nil {
		if again, ok := recovered.(*panicError); ok { // resumed after it was logged
			report(again)
			return
		}
		err := newPanicError(recovered)
		log.Errorf("%v\n%s", err, debug.Stack())
		report(err)
	}
}

// safely calls the callback fn and logs a panic instead of ending the process.
func safely(name string, fn func()) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Errorf("pydanticai: panic in %s: %v\n%s", name, recovered, debug.Stack())
		}
	}()
	fn()
}

// clientText is the message that a client receives for err: what message returns for
// it. A panic is given to message as a plain 500, and a panic in message is told
// as one.
func clientText(message func(error) string, err error) string {
	if _, panicked := errors.AsType[*panicError](err); panicked {
		err = errPanicked
	}
	text := errPanicked.Error()
	safely("ErrorMessage", func() { text = message(err) })
	return text
}
