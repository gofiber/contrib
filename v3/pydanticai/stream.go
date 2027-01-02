package pydanticai

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	ai "github.com/Kludex/pydantic-ai-go/ai"
	"github.com/Kludex/pydantic-ai-go/ai/ui/agui"
	"github.com/Kludex/pydantic-ai-go/ai/ui/vercel"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/sse"
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
)

const defaultHeartbeatInterval = 5 * time.Second

var errStreamFailed = fmt.Errorf("pydanticai: the stream failed: %w", ai.ErrRunCancelled)

// StreamConfig defines the config of the AGUI and Vercel handlers. A is the type
// of the protocol adapter config, which AGUIConfig and VercelConfig fix.
type StreamConfig[Deps, A any] struct {
	// Next defines a function to skip this handler when it returns true.
	//
	// Optional. Default: nil
	Next func(c fiber.Ctx) bool

	// Deps resolves the dependencies of the agent for one request, for example from
	// c.Locals. It runs before the body is read, and an error aborts the request
	// through the Fiber error handler: set WWW-Authenticate and return
	// fiber.ErrUnauthorized to turn away a caller. c is valid until the run ends; do
	// not keep it for longer. The handler can still turn the request away after Deps,
	// for its body for example: OnClose is not called then.
	//
	// Optional. Default: the zero value of Deps
	Deps func(c fiber.Ctx) (Deps, error)

	// RunOptions returns extra agent run options for one request. The adapter sets
	// the history and conversation ID, so ai.WithConversation fails the run.
	//
	// Optional. Default: nil
	RunOptions func(c fiber.Ctx) ([]ai.RunOption, error)

	// ErrorMessage maps the error that failed a run to the message in the error
	// event of the protocol; it also applies to panics and encoding errors. The
	// default tells the client what kind of failure it was and none of its details,
	// such as those of a provider: return err.Error() to send them.
	//
	// Optional. Default: the reason phrase of StatusCode(err), such as "Bad Gateway"
	ErrorMessage func(err error) string

	// OnClose is called once when the stream is over, with the dependencies of the
	// run. err is nil for a normal end, otherwise the agent error, the context error
	// of Timeout or the write error of a client that left, sse.ErrWriteTimeout for
	// one that stopped reading while the run went on. A run that completed before what
	// it wrote last reached the client reports nil, even if that write is cut later.
	// The end of the response waits for it, so keep it short. A panic in it is logged
	// and recovered.
	//
	// A request that the handler turns away, which it answers with an error status
	// instead of a stream, gets neither OnClose nor OnRunEnd. Every stream that it set
	// up gets both, also one that is never sent because a middleware or the error
	// handler replaces the response: the run is nil then, and the error matches
	// ai.ErrRunCancelled. The exception is a response that is dropped because the
	// timeout middleware answered just as the stream was set up: it may get neither.
	//
	// Optional. Default: nil
	OnClose func(deps Deps, err error)

	// OnRunEnd is called once when the run has ended, before OnClose, with what the
	// run consumed and how it ended: the place to record token usage. run is nil if
	// the agent did not start the run. err is what OnClose receives. The response
	// waits for it. A panic in it is logged and recovered.
	//
	// Optional. Default: nil
	OnRunEnd func(deps Deps, run *ai.RunInfo, err error)

	// Adapter configures the protocol adapter, an agui.Config or a vercel.Config.
	//
	// Optional. Default: the zero value
	Adapter A

	// MaxIDBytes bounds each ID that the client chooses, the threadId and the runId of
	// AG-UI or the id of a Vercel AI chat: a longer one is answered with 400.
	// pydantic-ai-go remembers the last conversations by their ID, for as long as a day,
	// and repeats the runId in the events of a stream.
	//
	// Optional. Default: 256
	MaxIDBytes int

	// MaxArrayElements bounds how many elements the arrays of the body have in total:
	// messages, their parts, and lists in the results of tools. A body with more is
	// answered with 413, as an element takes far more memory than it has bytes.
	//
	// Optional. Default: 100_000
	MaxArrayElements int

	// Timeout bounds the duration of one run: when it elapses the run is canceled
	// and the stream ends. The deadline of the request context does not apply.
	//
	// Optional. Default: 0 (no timeout)
	Timeout time.Duration

	// WriteTimeout bounds a write of the stream to its client. A client that keeps
	// its connection open without reading makes a write block instead of fail: once
	// one has been blocked for this long, the connection is closed, which ends the
	// run as well if it is still going, with sse.ErrWriteTimeout. Waiting for the
	// next event does not count. Once Timeout has cut off the run, or the server shuts
	// down with CancelOnShutdown, the writes of the rest of the stream get this long in
	// total. A negative value turns the cut off: the deadline of
	// fiber.Config.WriteTimeout then applies to the stream as to any response, and the
	// first write after it fails and ends the stream. Without that deadline, a write to
	// a client that stopped reading stays blocked, and neither Timeout nor a shutdown
	// ends the stream. Timeout bounds the run itself.
	//
	// Optional. Default: 5 * time.Second
	WriteTimeout time.Duration

	// HeartbeatInterval is the interval of the comment lines that keep an idle
	// stream open and reveal a client that left. A value <= 0 uses the default.
	//
	// Optional. Default: 5 * time.Second
	HeartbeatInterval time.Duration

	// DisableHeartbeat turns the heartbeat off.
	//
	// Optional. Default: false
	DisableHeartbeat bool

	// CancelOnShutdown cancels the run when the server starts shutting down; the
	// stream then ends like one that timed out. Without it a shutdown waits for the
	// run to end on its own.
	//
	// Optional. Default: false
	CancelOnShutdown bool
}

// AGUIConfig is the StreamConfig of AGUI, with an agui.Config as Adapter.
type AGUIConfig[Deps any] = StreamConfig[Deps, agui.Config]

// AGUI returns a handler that serves agent over the AG-UI protocol: a POST with a
// RunAgentInput body is answered with the events of the run as server-sent
// events. A request whose messages or tools the adapter rejects, such as a tool
// without a name, is answered with 400 and the reason of the adapter. Checking that
// gives deps that implement agui.RunInputReceiver the input a first time, before
// the run gives it to them; the run fails if they refuse it either time. AGUI panics
// when agent is nil or the adapter config is invalid.
func AGUI[Deps, Output any](agent *ai.Agent[Deps, Output], config ...AGUIConfig[Deps]) fiber.Handler {
	var cfg AGUIConfig[Deps]
	if len(config) > 0 {
		cfg = config[0]
	}
	adapter := agui.NewAdapter(agent, cfg.Adapter)
	limits := cfg.limits(cfg.Adapter.AllowedContentTypes, cfg.Adapter.MaxRequestBytes, cfg.Adapter.DisableContentTypeCheck)

	return func(c fiber.Ctx) error {
		if cfg.Next != nil && cfg.Next(c) {
			return c.Next()
		}

		request, err := admit[Deps, agui.RunAgentInput](c, limits, "AG-UI", cfg.Deps, cfg.RunOptions)
		if err != nil {
			return err
		}
		if err = limits.checkIDs(request.input.ThreadID, request.input.RunID); err != nil {
			return err
		}
		return stream(c, &cfg, request, &aguiProtocol, adapter.RunStream)
	}
}

// VercelConfig is the StreamConfig of Vercel, with a vercel.Config as Adapter.
type VercelConfig[Deps any] = StreamConfig[Deps, vercel.Config]

// Vercel returns a handler that serves agent over the Vercel AI SDK UI message
// stream protocol, which the useChat hook consumes. A request whose messages the
// adapter rejects, such as one without a chat id, is answered with 400 and the
// reason of the adapter. Vercel panics when agent is nil or the adapter config is
// invalid.
func Vercel[Deps, Output any](agent *ai.Agent[Deps, Output], config ...VercelConfig[Deps]) fiber.Handler {
	var cfg VercelConfig[Deps]
	if len(config) > 0 {
		cfg = config[0]
	}
	adapter := vercel.NewAdapter(agent, cfg.Adapter)
	limits := cfg.limits(cfg.Adapter.AllowedContentTypes, cfg.Adapter.MaxRequestBytes, cfg.Adapter.DisableContentTypeCheck)

	return func(c fiber.Ctx) error {
		if cfg.Next != nil && cfg.Next(c) {
			return c.Next()
		}

		request, err := admit[Deps, vercel.RequestData](c, limits, "Vercel AI", cfg.Deps, cfg.RunOptions)
		if err != nil {
			return err
		}
		if err = limits.checkIDs(request.input.ID); err != nil {
			return err
		}
		if err = limits.checkPending(request.input.Messages, request.elements); err != nil {
			return err
		}
		return stream(c, &cfg, request, &vercelProtocol, adapter.RunStream)
	}
}

// limits returns the limits of the adapter config together with those of cfg.
func (cfg *StreamConfig[Deps, A]) limits(contentTypes []string, maxBytes int64, skipContentTypeCheck bool) requestLimits {
	limits := newRequestLimits(contentTypes, maxBytes, skipContentTypeCheck)
	limits.maxIDBytes = limitOf(cfg.MaxIDBytes, defaultMaxIDBytes, "ID bytes")
	limits.maxArrayElements = limitOf(cfg.MaxArrayElements, defaultMaxArrayElements, "array elements")
	limits.releaseBody = true
	return limits
}

// checkPending is checkElements for the elements of a body and those in strings of its
// messages, which the agent decodes, too: what an earlier run left pending is JSON in the
// metadata, also in that of an enqueued message, with each group of messages as JSON in a
// string again.
func (l requestLimits) checkPending(messages []vercel.UIMessage, elements int) error {
	all := slices.Clip(messages)
	for _, message := range messages {
		for _, part := range message.Parts {
			if part.Type == string(vercel.ChunkDataEnqueuedMessages) {
				// As the adapter does it: it ignores an error, and what is enqueued in these.
				var data struct {
					Messages []vercel.UIMessage `json:"messages"`
				}
				encoded, _ := json.Marshal(part.Data)
				_ = json.Unmarshal(encoded, &data)
				all = append(all, data.Messages...)
			}
		}
	}
	for _, message := range all {
		pending, isString := message.Metadata[ai.PendingMessagesMetadataKey].(string)
		if !isString {
			continue
		}
		elements += arrayElements(pending)
		if err := l.checkElements(elements); err != nil {
			return err
		}
		var groups []struct {
			Messages string `json:"messages"`
		}
		_ = json.Unmarshal([]byte(pending), &groups) // The run fails with the error.
		for _, group := range groups {
			elements += arrayElements(group.Messages)
		}
	}
	return l.checkElements(elements)
}

func heartbeatInterval(interval time.Duration) time.Duration {
	if interval <= 0 {
		return defaultHeartbeatInterval
	}
	return interval
}

// streamGuard cancels the run once its events are no longer consumed and drops
// the rest, as a stopped iterator resumed from a tool goroutine panics. A panic of
// the consumer is treated the same way: pydantic-ai-go emits the result of a tool
// on the goroutine of the tool call when it runs with others, where nothing else
// recovers it. The panic resumes on the goroutine that ranges once the stream ended,
// as a range function that recovers a loop body panic must not return normally.
type streamGuard struct{ cancel context.CancelCauseFunc }

func (streamGuard) Setup(*ai.CapabilityRegistry) error { return nil }

// CapabilityOrdering puts the guard next to the agent, behind the capabilities of
// the application: one of them that ends the stream would otherwise hide it from
// the guard.
func (streamGuard) CapabilityOrdering() ai.CapabilityOrdering {
	return ai.CapabilityOrdering{Position: ai.CapabilityInnermost}
}

func (g streamGuard) WrapRunEventStream(_ context.Context, _ *ai.RunInfo, stream ai.EventStream) ai.EventStream {
	return func(yield func(ai.StreamEvent, error) bool) {
		var (
			stopped  bool
			panicked atomic.Pointer[error]
		)
		deliver := func(event ai.StreamEvent, err error) bool {
			defer recoverPanic(func(panicErr error) { panicked.CompareAndSwap(nil, &panicErr) })
			return yield(event, err)
		}
		for event, err := range stream {
			if stopped {
				continue
			}
			if !deliver(event, err) {
				stopped = true
				g.cancel(errStreamFailed)
			}
		}
		if panicErr := panicked.Load(); panicErr != nil {
			panic(*panicErr)
		}
	}
}

// protocol describes a streaming protocol for relay: how an event is encoded,
// which events fail or complete a run, and which close the stream after one.
type protocol[E any] struct {
	what string
	// invalid matches the error of a request that the adapter rejects before the run.
	invalid error
	// header announces the stream of the protocol with headerValue, if it has one.
	header      string
	headerValue string
	encode      func(event *E) ([]byte, error)
	failed      func(event E) bool
	withMessage func(event E, message string) E
	completed   func(event E) bool
	failure     E
	closing     []E
}

// emit sends event. Best effort: a stream that fails ends either way.
func (p *protocol[E]) emit(send func(data []byte) error, event *E) {
	if encoded, err := p.encode(event); err == nil {
		_ = send(encoded)
	}
}

func (p *protocol[E]) closeStream(send func(data []byte) error) {
	for i := range p.closing {
		p.emit(send, &p.closing[i])
	}
}

// fail sends the error event for err and closes the stream.
func (p *protocol[E]) fail(send func(data []byte) error, errorMessage func(error) string, err error) {
	event := p.withMessage(p.failure, clientText(errorMessage, err))
	p.emit(send, &event)
	p.closeStream(send)
}

var aguiProtocol = protocol[agui.Event]{
	what:    "AG-UI event",
	invalid: agui.ErrInvalidInput,
	encode:  func(event *agui.Event) ([]byte, error) { return json.Marshal(event) },
	failed:  func(event agui.Event) bool { return event.Type == agui.EventRunError },
	withMessage: func(event agui.Event, message string) agui.Event {
		event.Message = message
		return event
	},
	// A canceled run ends with RUN_FINISHED as well, but without an outcome.
	completed: func(event agui.Event) bool { return event.Type == agui.EventRunFinished && event.Outcome != nil },
	// The RUN_ERROR event closes the stream, so nothing follows it.
	failure: agui.Event{Type: agui.EventRunError},
}

var doneRecord = []byte("[DONE]")

func encodeChunk(chunk *vercel.Chunk) ([]byte, error) {
	if chunk.Type == vercel.ChunkDone {
		return doneRecord, nil
	}
	return json.Marshal(chunk)
}

var vercelProtocol = protocol[vercel.Chunk]{
	what:        "Vercel AI chunk",
	invalid:     vercel.ErrInvalidInput,
	header:      "x-vercel-ai-ui-message-stream",
	headerValue: "v1",
	encode:      encodeChunk,
	failed:      func(chunk vercel.Chunk) bool { return chunk.Type == vercel.ChunkError },
	withMessage: func(chunk vercel.Chunk, message string) vercel.Chunk {
		chunk.ErrorText = message
		return chunk
	},
	// A canceled run ends with an abort chunk instead. Both are followed by [DONE].
	completed: func(chunk vercel.Chunk) bool { return chunk.Type == vercel.ChunkFinish },
	failure:   vercel.Chunk{Type: vercel.ChunkError},
	// The adapter stops after the error chunk it reports itself, so the handler sends
	// the [DONE] record for it.
	closing: []vercel.Chunk{{Type: vercel.ChunkDone}},
}

func stream[Deps, A, In, E any](
	c fiber.Ctx,
	cfg *StreamConfig[Deps, A],
	request *admission[Deps, In],
	p *protocol[E],
	runStream func(ctx context.Context, input In, deps Deps, options ...ai.RunOption) iter.Seq2[E, error],
) error {
	refused, err := rejection(c.Context(), p, request, runStream)
	if err != nil {
		return err
	}
	if refused != nil {
		// The run fails with it. Do not ask the deps again: they may accept the input then.
		runStream = func(context.Context, In, Deps, ...ai.RunOption) iter.Seq2[E, error] {
			return func(yield func(E, error) bool) { yield(p.failure, refused) }
		}
	}
	if p.header != "" {
		c.Set(p.header, p.headerValue)
	}
	err = serveStream(c, cfg, request.deps, request.options,
		func(ctx context.Context, run *supervisedRun[Deps], options []ai.RunOption, send func([]byte) error) error {
			return relay(ctx, p, func(ctx context.Context, options ...ai.RunOption) iter.Seq2[E, error] {
				return runStream(ctx, request.input, request.deps, options...)
			}, options, run, messageFor(cfg.ErrorMessage), send)
		})
	if err != nil && p.header != "" {
		// No stream was started, so the response of the error handler is not one.
		c.Response().Header.Del(p.header)
	}
	return err
}

// rejection returns the 400 for a request whose messages or tools the adapter
// rejects, with its reason. The adapter reports that with the first item of its
// stream, before it runs the agent, and the net/http handlers of pydantic-ai-go
// answer it with 400 too. Taking that item prepares the input and no more, as the
// agent starts with the next one. Another error of that item, such as that of deps
// that refuse the input, or a panic is returned as refused: the run fails with it.
func rejection[Deps, In, E any](
	ctx context.Context,
	p *protocol[E],
	request *admission[Deps, In],
	runStream func(ctx context.Context, input In, deps Deps, options ...ai.RunOption) iter.Seq2[E, error],
) (refused, rejected error) {
	defer recoverPanic(func(panicErr error) { refused = panicErr })
	for _, err := range runStream(ctx, request.input, request.deps, request.options...) {
		if errors.Is(err, p.invalid) {
			return nil, fiber.NewError(fiber.StatusBadRequest, err.Error())
		}
		return err, nil
	}
	return nil, nil
}

// relay sends the events of a run and returns why the stream ended: nil when the
// run completed, else the error of the run or of the stream, or why it was
// canceled. After a failure it stops taking events; streamGuard drops the rest.
func relay[E, Deps any](
	ctx context.Context,
	p *protocol[E],
	start func(ctx context.Context, options ...ai.RunOption) iter.Seq2[E, error],
	options []ai.RunOption,
	run *supervisedRun[Deps],
	errorMessage func(error) string,
	send func(data []byte) error,
) (ended error) {
	defer recoverPanic(func(panicErr error) {
		ended = panicErr
		p.fail(send, errorMessage, panicErr)
	})

	parent := ctx
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	// The guard goes last, next to the agent: capabilities of the application come
	// before it. Clip keeps append from writing into options.
	options = append(slices.Clip(options), ai.WithRunCapabilities(streamGuard{cancel: cancel}))

	var (
		failed    error // why the stream ended before the run
		completed bool
		// scratch is encoded by address: json.Marshal would copy the value per event.
		scratch E
	)
	for event, runErr := range start(ctx, options...) {
		if runErr != nil {
			if panicErr, panicked := run.Failure(runErr); panicked {
				failed = panicErr
				p.fail(send, errorMessage, panicErr)
				break
			}
			// The adapters put the text of the error in its event: replace it with what
			// the client may read.
			if p.failed(event) {
				event = p.withMessage(event, clientText(errorMessage, runErr))
			}
		}
		scratch = event
		if encoded, err := p.encode(&scratch); err != nil {
			failed = fmt.Errorf("pydanticai: encode %s: %w", p.what, err)
			p.fail(send, errorMessage, failed)
		} else if err := send(encoded); err != nil {
			failed = err
		} else if runErr != nil {
			// The adapters end the stream after the event of an error.
			failed = runErr
			p.closeStream(send)
		} else if p.completed(event) {
			completed = true
		}
		if failed != nil {
			break
		}
	}
	switch {
	case completed:
		// A deadline or a shutdown after the run completed does not fail it, nor does a
		// write that fails once the client was told so, as that of what closes the stream.
		return nil
	case failed != nil:
		return failed
	default:
		// A canceled run ends without an error, so report why the server canceled it,
		// if it did: a run that a tool canceled has no such reason. Not the cause of
		// ctx, which streamGuard sets once the adapter stopped, after the cancel too.
		return context.Cause(parent)
	}
}

// defaultStreamWriteTimeout bounds a write of a stream to its client. A client that
// keeps its connection open without reading makes the write block instead of fail,
// which holds the run and the connection until TCP gives up.
const defaultStreamWriteTimeout = 5 * time.Second

// streamWriteTimeout returns the WriteTimeout of a stream: zero is five seconds,
// negative is none (returned as zero, which the sse middleware takes as none).
func streamWriteTimeout(configured time.Duration) time.Duration {
	switch {
	case configured == 0:
		return defaultStreamWriteTimeout
	case configured < 0:
		return 0
	default:
		return configured
	}
}

// serveStream sends what serve writes as a server-sent events response for a run
// it supervises. The context of serve ends when a write fails, the client is gone,
// Timeout elapses, the server shuts down or the stream ends, not with the request.
func serveStream[Deps, A any](
	c fiber.Ctx,
	opts *StreamConfig[Deps, A],
	deps Deps,
	options []ai.RunOption,
	serve func(ctx context.Context, run *supervisedRun[Deps], options []ai.RunOption, send func(data []byte) error) error,
) error {
	// A request that a middleware gave up on is never answered, so run nothing. Whoever
	// still answers it reads the status of the context error, as from Run.
	parent := c.Context()
	if err := context.Cause(parent); err != nil {
		return newError(err)
	}

	// The run outlives the handler: keep the request values, not its cancellation.
	shutdown := shutdownSignal(c, opts.CancelOnShutdown)
	run, options := supervise(context.WithoutCancel(parent), supervision[Deps]{
		Deps:     deps,
		OnRunEnd: opts.OnRunEnd,
		Timeout:  opts.Timeout,
		Shutdown: shutdown,
	}, options)
	end := newStreamEnd(run, func(err error) {
		if opts.OnClose != nil {
			safely("OnClose", func() { opts.OnClose(deps, err) })
		}
	})
	config := sse.Config{
		HeartbeatInterval: heartbeatInterval(opts.HeartbeatInterval),
		DisableHeartbeat:  opts.DisableHeartbeat,
		WriteTimeout:      streamWriteTimeout(opts.WriteTimeout),
		// CancelOnShutdown decides what a shutdown does to the run, which then ends the stream
		// with its last event: without it the shutdown waits for the run.
		KeepOpenOnShutdown: true,
		Handler: func(_ fiber.Ctx, stream *sse.Stream) error {
			err := serve(stream.Context(), run, options, func(data []byte) error {
				// Safe: Event writes the string before it returns.
				if err := stream.Event(sse.Event{Data: utils.UnsafeString(data)}); err != nil {
					// A run that was cut off before its stream ended for that reason.
					return cmp.Or(context.Cause(run.Context()), err)
				}
				return nil
			})
			// The verdict of serve is the end of the stream: the sse middleware would report
			// a heartbeat that failed after the last event of a run that completed.
			end.streamEnded(err)
			return err
		},
		OnClose: func(_ fiber.Ctx, err error) { end.release(err) },
		// A middleware or the error handler replaced the response, so the run never starts.
		OnDiscard: func(fiber.Ctx) { end.release(errStreamFailed) },
	}
	// sse sets Cache-Control: a stream taken back below answers with what a middleware set
	// before, every line of it. Copied, as Set reuses the bytes.
	var cacheControl []string
	for _, value := range c.Response().Header.PeekAll(fiber.HeaderCacheControl) {
		cacheControl = append(cacheControl, string(value))
	}
	// sse derives the context of the stream from that of the request: make it the run's.
	c.SetContext(run.Context())
	err := sse.New(config)(streamCtx{Ctx: c, body: &streamBody{
		request: c.RequestCtx(),
		// A run that ended within Timeout had its context canceled before the deadline.
		overdue: func() bool { return isClosed(shutdown) || errors.Is(run.Context().Err(), context.DeadlineExceeded) },
		left:    config.WriteTimeout,
	}})
	c.SetContext(parent)
	// A middleware gave up on the request while the stream was set up: it is answered as
	// above. The stream is taken back, and as it never started, there is no end of it to report.
	if cause := context.Cause(parent); err == nil && cause != nil {
		end.quiet.Store(true)
		c.Response().ResetBody()
		// Nor is the answer an event stream: the error handler sets the headers of its own.
		c.Response().Header.Del(fiber.HeaderContentType)
		c.Response().Header.Del("X-Accel-Buffering")
		c.Response().Header.Del(fiber.HeaderCacheControl)
		for _, value := range cacheControl {
			c.Response().Header.Add(fiber.HeaderCacheControl, value)
		}
		return newError(cause)
	}
	return err
}

// streamCtx is the request as the sse middleware sees it: body goes around what it sends.
type streamCtx struct {
	fiber.Ctx
	body *streamBody
}

func (c streamCtx) SendStream(stream io.Reader, size ...int) error {
	if inner, ok := stream.(io.ReadCloser); ok && c.body.left > 0 {
		c.body.ReadCloser = inner
		stream = c.body
	}
	return c.Ctx.SendStream(stream, size...)
}

// streamBody cuts the response of an overdue stream once writing the rest has taken left
// in total. The write timeout of sse starts again with every piece that the client takes,
// and a run ends only when its events are written: a client that reads slowly would decide
// how long a run that was cut off, or a shutdown, takes.
type streamBody struct {
	io.ReadCloser
	request *fasthttp.RequestCtx
	overdue func() bool
	left    time.Duration
	// due is when the write of what the last Read returned has used up left.
	due atomic.Pointer[time.Time]
}

func (b *streamBody) Read(p []byte) (int, error) {
	// The server is back for more, so it has written what the last Read returned.
	if due := b.due.Load(); due != nil && b.overdue() {
		if b.left = time.Until(*due); b.left <= 0 {
			return 0, sse.ErrWriteTimeout
		}
	}
	n, err := b.ReadCloser.Read(p)
	due := time.Now().Add(b.left)
	b.due.Store(&due)
	b.setWriteDeadline(due) // sse has just set one a whole timeout away
	return n, err
}

// Close closes the connection at once if the time is up: what follows waits for the end of
// the run, which can take long, and sse does so only once its own timeout has passed.
func (b *streamBody) Close() error {
	if due := b.due.Load(); due != nil && time.Until(*due) <= 0 && b.setWriteDeadline(*due) {
		conn := b.request.Conn()
		go func() { _ = conn.Close() }() // with TLS, it can block for seconds
	}
	return b.ReadCloser.Close()
}

// setWriteDeadline sets deadline on the connection if the stream has one, and reports
// whether it has: behind the adaptor of net/http there is a stand-in, which the next
// request gets, too, and a request that was answered with a timeout has lost it.
func (b *streamBody) setWriteDeadline(deadline time.Time) bool {
	return b.request.ConnRequestNum() > 0 && b.request.SetWriteDeadline(deadline) == nil
}

// supervised is the run whose end a stream reports: a supervisedRun, or the fake of a test.
type supervised interface {
	Cancel()
	End(err error)
}

// streamEnd reports the end of a stream once: to OnRunEnd and then to OnClose, with
// the first verdict of the stream.
type streamEnd struct {
	run      supervised
	onClose  func(err error)
	verdict  chan error
	released sync.Once
	// quiet is set for a stream that the handler takes back, as it answers the request
	// with an error status instead: it reports nothing.
	quiet atomic.Bool
}

func newStreamEnd(run supervised, onClose func(err error)) *streamEnd {
	return &streamEnd{run: run, onClose: onClose, verdict: make(chan error, 1)}
}

// streamEnded records why the stream ended, the first time.
func (e *streamEnd) streamEnded(err error) {
	select {
	case e.verdict <- err:
	default:
	}
}

// release reports the end of the stream once, with the first verdict, err if there is
// none yet, and lets the run go of its timers. sse calls it once Handler has returned,
// or instead of Handler for a stream that is never sent, and the end of the response
// waits for it.
func (e *streamEnd) release(err error) {
	e.streamEnded(err)
	e.released.Do(func() {
		err := <-e.verdict
		if !e.quiet.Load() {
			e.run.End(err)
			e.onClose(err)
		}
		e.run.Cancel()
	})
}
