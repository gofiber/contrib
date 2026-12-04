package pydanticai

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	ai "github.com/Kludex/pydantic-ai-go/ai"
	"github.com/Kludex/pydantic-ai-go/ai/ui/agui"
	"github.com/Kludex/pydantic-ai-go/ai/ui/vercel"
	"github.com/gofiber/contrib/v3/pydanticai/internal/agentrun"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/sse"
	"github.com/gofiber/utils/v2"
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
	// through the Fiber error handler: return fiber.ErrUnauthorized to turn away a
	// caller. c is valid until the run ends; do not keep it for longer. The handler
	// can still turn the request away after Deps, for its body for example: OnClose
	// is not called then.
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
	// of Timeout or the write error of a client that left. The end of the response
	// waits for it, so keep it short. A panic in it is logged and recovered.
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

	// Timeout bounds the duration of one run: when it elapses the run is canceled
	// and the stream ends, and a client that stopped reading has its connection
	// closed 5 seconds later. The deadline of the request context does not apply.
	//
	// Optional. Default: 0 (no timeout)
	Timeout time.Duration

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

	// grace overrides streamEndGrace; tests shorten it.
	grace time.Duration
}

// AGUIConfig is the StreamConfig of AGUI, with an agui.Config as Adapter.
type AGUIConfig[Deps any] = StreamConfig[Deps, agui.Config]

// AGUI returns a handler that serves agent over the AG-UI protocol: a POST with a
// RunAgentInput body is answered with the events of the run as server-sent
// events. A request whose messages or tools the adapter rejects, such as a tool
// without a name, is answered with 400 and the reason of the adapter. Checking that
// gives deps that implement agui.RunInputReceiver the input a first time, before
// the run gives it to them. AGUI panics when agent is nil or the adapter config is
// invalid.
func AGUI[Deps, Output any](agent *ai.Agent[Deps, Output], config ...AGUIConfig[Deps]) fiber.Handler {
	var cfg AGUIConfig[Deps]
	if len(config) > 0 {
		cfg = config[0]
	}
	adapter := agui.NewAdapter(agent, cfg.Adapter)
	limits := newRequestLimits(cfg.Adapter.AllowedContentTypes, cfg.Adapter.MaxRequestBytes, cfg.Adapter.DisableContentTypeCheck)
	limits.releaseBody = true

	return func(c fiber.Ctx) error {
		if cfg.Next != nil && cfg.Next(c) {
			return c.Next()
		}

		request, err := admit[Deps, agui.RunAgentInput](c, limits, "AG-UI", cfg.Deps, cfg.RunOptions)
		if err != nil {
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
	limits := newRequestLimits(cfg.Adapter.AllowedContentTypes, cfg.Adapter.MaxRequestBytes, cfg.Adapter.DisableContentTypeCheck)
	limits.releaseBody = true

	return func(c fiber.Ctx) error {
		if cfg.Next != nil && cfg.Next(c) {
			return c.Next()
		}

		request, err := admit[Deps, vercel.RequestData](c, limits, "Vercel AI", cfg.Deps, cfg.RunOptions)
		if err != nil {
			return err
		}
		return stream(c, &cfg, request, &vercelProtocol, adapter.RunStream)
	}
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
			defer agentrun.Recover(func(panicErr error) { panicked.CompareAndSwap(nil, &panicErr) })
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
	event := p.withMessage(p.failure, agentrun.Text(errorMessage, err))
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
	if err := rejection(c.Context(), p, request, runStream); err != nil {
		return err
	}
	if p.header != "" {
		c.Set(p.header, p.headerValue)
	}
	err := serveStream(c, cfg, request.deps, request.options,
		func(ctx context.Context, run *agentrun.Run[Deps], options []ai.RunOption, send func([]byte) error) error {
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
// agent starts with the next one. The stream then prepares the input again, and
// recovers a panic of that where nothing else would: so one is dropped here.
func rejection[Deps, In, E any](
	ctx context.Context,
	p *protocol[E],
	request *admission[Deps, In],
	runStream func(ctx context.Context, input In, deps Deps, options ...ai.RunOption) iter.Seq2[E, error],
) (rejected error) {
	defer func() { _ = recover() }()
	for _, err := range runStream(ctx, request.input, request.deps, request.options...) {
		if err != nil && errors.Is(err, p.invalid) {
			rejected = fiber.NewError(fiber.StatusBadRequest, err.Error())
		}
		break
	}
	return rejected
}

// relay sends the events of a run and returns why the stream ended: nil when the
// run completed, else the error of the run or of the stream, or why it was
// canceled. After a failure it stops taking events; streamGuard drops the rest.
func relay[E, Deps any](
	ctx context.Context,
	p *protocol[E],
	start func(ctx context.Context, options ...ai.RunOption) iter.Seq2[E, error],
	options []ai.RunOption,
	run *agentrun.Run[Deps],
	errorMessage func(error) string,
	send func(data []byte) error,
) (ended error) {
	defer agentrun.Recover(func(panicErr error) {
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
				event = p.withMessage(event, agentrun.Text(errorMessage, runErr))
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

const streamEndGrace = 5 * time.Second

// serveStream sends what serve writes as a server-sent events response for a run
// it supervises. The context of serve ends when a write fails, the client is gone,
// Timeout elapses, the server shuts down or the stream ends, not with the request.
func serveStream[Deps, A any](
	c fiber.Ctx,
	opts *StreamConfig[Deps, A],
	deps Deps,
	options []ai.RunOption,
	serve func(ctx context.Context, run *agentrun.Run[Deps], options []ai.RunOption, send func(data []byte) error) error,
) error {
	// A request that a middleware gave up on is never answered, so run nothing. Whoever
	// still answers it reads the status of the context error, as from Run.
	if err := context.Cause(c.Context()); err != nil {
		return newError(err)
	}

	// The run outlives the handler: keep the request values, not its cancellation.
	run, options := agentrun.New(context.WithoutCancel(c.Context()), agentrun.Config[Deps]{
		Deps:     deps,
		OnRunEnd: opts.OnRunEnd,
		Timeout:  opts.Timeout,
		Shutdown: shutdownSignal(c, opts.CancelOnShutdown),
	}, options)
	hold := newRequestHold(c, c.RequestCtx().Conn(), run, cmp.Or(opts.grace, streamEndGrace), func(err error) {
		if opts.OnClose != nil {
			agentrun.Safely("OnClose", func() { opts.OnClose(deps, err) })
		}
	})
	// fasthttp closes the user values of a request once it is done with the response,
	// which is later than the Close of the body when a compressor reads it.
	c.RequestCtx().SetUserValue(responseDoneKey{}, responseDone{hold})
	config := sse.Config{
		HeartbeatInterval: heartbeatInterval(opts.HeartbeatInterval),
		DisableHeartbeat:  opts.DisableHeartbeat,
		Handler: func(_ fiber.Ctx, stream *sse.Stream) error {
			hold.started.Store(true)
			err := serve(stream.Context(), run, options, func(data []byte) error {
				// Safe: Event writes the string before it returns.
				return stream.Event(sse.Event{Data: utils.UnsafeString(data)})
			})
			// The verdict of serve is the end of the stream: the sse middleware would report
			// a heartbeat that failed after the last event of a run that completed.
			hold.streamEnded(err)
			return err
		},
		OnClose: func(_ fiber.Ctx, err error) { hold.streamEnded(err) },
	}
	return sse.New(config)(hold)
}

// supervised is the run that a hold serves, as agentrun.Run supervises it.
type supervised interface {
	Context() context.Context
	// AfterExpiry calls fn once when the server ends the run, not when it is canceled.
	AfterExpiry(fn func()) (stop func() bool)
	Cancel()
	End(err error)
}

// requestHold is the fiber.Ctx that sse writes to. It holds the request until the
// run has ended, as fasthttp reuses a request once its connection is done with
// it, and closes the connection of a client that stopped reading.
type requestHold struct {
	fiber.Ctx

	run      supervised
	onClose  func(err error)
	ended    chan error
	released sync.Once
	// started is set when the handler of the stream runs. The sse middleware starts it
	// with the first read of the body, so a body that is closed unread never runs it.
	started atomic.Bool

	// conn is the connection of the request, taken while the handler runs.
	conn net.Conn
	// base is the origin of writing. Its monotonic clock reading keeps a step of the
	// wall clock, as an NTP correction or a restored snapshot, from changing how long
	// a write has been blocked.
	base time.Time
	// writing is when fasthttp started the write it is in, in ns since base plus one;
	// 0 if none.
	writing atomic.Int64
	// taken is set once fasthttp reads or closes the body, which it never does for a
	// response that it drops.
	taken atomic.Bool

	grace time.Duration

	mu sync.Mutex
	// done is set by finish: the connection is left alone.
	done  bool
	check *time.Timer

	// stopExpiry stops the call to expire once fasthttp is done: it would only
	// start a goroutine.
	stopExpiry func() bool
}

func newRequestHold(c fiber.Ctx, conn net.Conn, run supervised, grace time.Duration, onClose func(err error)) *requestHold {
	h := &requestHold{
		Ctx:     c,
		run:     run,
		onClose: onClose,
		ended:   make(chan error, 1),
		conn:    conn,
		base:    time.Now(),
		grace:   grace,
	}
	h.stopExpiry = run.AfterExpiry(h.expire)
	return h
}

// stamp is the value of writing for a write that starts now.
func (h *requestHold) stamp() int64 { return int64(time.Since(h.base)) + 1 }

// streamEnded reports why the stream ended, the first time.
func (h *requestHold) streamEnded(err error) {
	select {
	case h.ended <- err:
	default:
	}
}

// release cancels the run if it is still going, waits for it and reports its end,
// once.
func (h *requestHold) release() {
	h.released.Do(func() {
		var err error
		select {
		case err = <-h.ended:
			// The run is over, but fasthttp may still be writing its end, which Timeout
			// and a shutdown give a grace for: finish cancels the run.
		default:
			h.run.Cancel()
			err = <-h.ended
		}
		h.run.End(err)
		h.onClose(err)
	})
}

// expire looks for a client that stopped reading: its blocked write only fails
// when TCP gives up.
func (h *requestHold) expire() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.done || h.conn == nil {
		return
	}
	h.check = time.AfterFunc(h.grace, h.cut)
}

// cut closes the connection if a write has been blocked for the grace.
func (h *requestHold) cut() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.done {
		return
	}
	if !h.taken.Load() {
		// A grace after the server ended the run, fasthttp has neither read nor closed the
		// body, and may never do: it drops the response of a request that a middleware
		// answered for, as timeout does. Nothing is written, so the run lets go of its
		// timers, and no check follows unless fasthttp reads the body after all: see resume.
		h.run.Cancel()
		return
	}
	next := h.grace
	if since := h.writing.Load(); since != 0 {
		blocked := time.Since(h.base) - time.Duration(since-1)
		if blocked >= h.grace {
			_ = h.conn.Close()
			return
		}
		next -= blocked
	}
	h.check.Reset(next)
}

// finish is called once nothing of the stream is written any more: fasthttp is done
// with the response, or the stream never started. Nothing is left to cut, and the
// run lets go of its timers.
func (h *requestHold) finish() {
	h.stopExpiry()
	h.mu.Lock()
	h.done = true
	if h.check != nil {
		h.check.Stop()
	}
	h.mu.Unlock()
	h.run.Cancel()
}

// resume takes up the check that cut gave up for a body that fasthttp had not taken:
// it reads the body now, so a client that stops reading is cut after all.
func (h *requestHold) resume() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.check != nil {
		h.check.Reset(h.grace)
	}
}

type responseDoneKey struct{}

// responseDone is stored in the request, which fasthttp resets after it wrote the
// response, or could not, and closes the values of that implement io.Closer.
type responseDone struct{ hold *requestHold }

func (d responseDone) Close() error {
	d.hold.finish()
	return nil
}

// Context is the context of the run, which sse derives the stream context from.
func (h *requestHold) Context() context.Context { return h.run.Context() }

// SendStream is how the sse middleware sends its stream, which starts with the
// first read of the body: the response is the hold's from here on.
func (h *requestHold) SendStream(stream io.Reader, size ...int) error {
	inner, ok := stream.(io.ReadCloser)
	if !ok {
		inner = io.NopCloser(stream)
	}
	body := &holdingBody{ReadCloser: inner, hold: h}
	err := h.Ctx.SendStream(body, size...)
	// A middleware gave up on the request while the stream was set up: it is answered as
	// in serveStream. The stream is taken back, and as it never started, there is no end
	// of it to report.
	if cause := context.Cause(h.Ctx.Context()); err == nil && cause != nil {
		body.discard()
		h.Ctx.Response().ResetBody()
		h.finish()
		return newError(cause)
	}
	return err
}

type holdingBody struct {
	io.ReadCloser
	hold *requestHold

	closing  sync.Once
	closeErr error
}

// discard closes the stream of a response that is not sent after all, without an end
// of it to report. Whatever closes the body later finds it closed.
func (b *holdingBody) discard() {
	b.closing.Do(func() { b.closeErr = b.ReadCloser.Close() })
}

func (b *holdingBody) Read(p []byte) (int, error) {
	if !b.hold.taken.Swap(true) {
		b.hold.resume()
	}
	b.hold.writing.Store(0)
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.hold.writing.Store(b.hold.stamp())
	}
	return n, err
}

// Close ends the stream. It does not return before the run has ended.
func (b *holdingBody) Close() error {
	b.closing.Do(func() {
		b.hold.taken.Store(true)
		// The callbacks of release are not a write to the client.
		b.hold.writing.Store(0)
		b.closeErr = b.ReadCloser.Close()
		if !b.hold.started.Load() {
			// Closing waited for a stream that started: this one never will, and nothing of
			// it is written. So nothing is left to look after, and what replaced the response
			// may never be done with it: fasthttp abandons a request that a middleware
			// answered for, as timeout does.
			b.hold.streamEnded(errStreamFailed)
			b.hold.release()
			b.hold.finish()
			return
		}
		b.hold.release()
		// fasthttp calls Close when it has read the stream or cannot write it, and a
		// compressor when it has read it, while the server may still be writing what it
		// compressed. The rest of the response is being written until fasthttp is done.
		b.hold.writing.Store(b.hold.stamp())
	})
	return b.closeErr
}
