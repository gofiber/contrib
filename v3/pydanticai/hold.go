package pydanticai

import (
	"cmp"
	"context"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	ai "github.com/Kludex/pydantic-ai-go/ai"
	"github.com/gofiber/contrib/v3/pydanticai/internal/agentrun"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/sse"
	"github.com/gofiber/utils/v2"
)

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
