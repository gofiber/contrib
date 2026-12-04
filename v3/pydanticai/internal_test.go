package pydanticai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"iter"
	"mime"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	ai "github.com/Kludex/pydantic-ai-go/ai"
	"github.com/Kludex/pydantic-ai-go/ai/models/fakes"
	"github.com/Kludex/pydantic-ai-go/ai/ui/agui"
	"github.com/Kludex/pydantic-ai-go/ai/ui/vercel"
	"github.com/gofiber/contrib/v3/pydanticai/internal/agenttest"
	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttputil"
)

func benchContext(b testing.TB, app *fiber.App, body string, headers map[string]string) fiber.Ctx {
	b.Helper()

	ctx := new(fasthttp.RequestCtx)
	ctx.Request.Header.SetMethod(fiber.MethodPost)
	for name, value := range headers {
		ctx.Request.Header.Set(name, value)
	}
	ctx.Request.SetBodyString(body)
	c := app.AcquireCtx(ctx)
	b.Cleanup(func() { app.ReleaseCtx(c) })
	return c
}

func Benchmark_requestLimits_check(b *testing.B) {
	app := fiber.New()
	tests := []struct {
		name    string
		limits  requestLimits
		headers map[string]string
	}{
		{"json", newRequestLimits(nil, 0, false), map[string]string{fiber.HeaderContentType: "application/json"}},
		{"json with charset", newRequestLimits(nil, 0, false), map[string]string{fiber.HeaderContentType: "application/json; charset=utf-8"}},
		{"json in mixed case", newRequestLimits(nil, 0, false), map[string]string{fiber.HeaderContentType: "Application/JSON; Charset=UTF-8"}},
		{"identity encoding", newRequestLimits(nil, 0, false), map[string]string{
			fiber.HeaderContentType: "application/json", fiber.HeaderContentEncoding: "Identity",
		}},
		{"one of several types", newRequestLimits([]string{"application/json", "text/plain"}, 0, false),
			map[string]string{fiber.HeaderContentType: "text/plain"}},
		{"rejected", newRequestLimits(nil, 0, false), map[string]string{fiber.HeaderContentType: "text/plain"}},
	}
	for _, test := range tests {
		b.Run(test.name, func(b *testing.B) {
			c := benchContext(b, app, "", test.headers)
			b.ReportAllocs()
			for b.Loop() {
				_ = test.limits.check(c)
			}
		})
	}
}

// Benchmark_admit shows the share of check in the admission of a request.
func Benchmark_admit(b *testing.B) {
	const body = `{"threadId":"t","runId":"r","messages":[{"id":"u","role":"user","content":"` +
		`Hello, how is the weather in Paris today?"}],"tools":[],"context":[],"state":null,"forwardedProps":null}`
	app := fiber.New()
	for _, contentType := range []string{"application/json", "application/json; charset=utf-8"} {
		b.Run(strings.ReplaceAll(contentType, " ", ""), func(b *testing.B) {
			c := benchContext(b, app, body, map[string]string{fiber.HeaderContentType: contentType})
			limits := newRequestLimits(nil, 0, false) // once per handler, not per request
			b.ReportAllocs()
			for b.Loop() {
				if _, err := admit[struct{}, agui.RunAgentInput](c, limits, "AG-UI", nil, nil); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// parsedContentTypeAllows is the reference verdict: the header is parsed, as pydantic-ai-go does.
func parsedContentTypeAllows(contentTypes []string, header string) bool {
	if contentTypes == nil {
		contentTypes = defaultContentTypes
	}
	mediaType, _, err := mime.ParseMediaType(header)
	return err == nil && slices.ContainsFunc(contentTypes, func(candidate string) bool {
		return strings.EqualFold(strings.TrimSpace(candidate), mediaType)
	})
}

var contentTypeLists = [][]string{
	nil,
	{},
	{"application/json"},
	{" Application/JSON\t"},
	{"application/json", "text/plain"},
	{"APPLICATION/X-NDJSON", "text/event-stream"},
	{"application/*"},
	{"json"},
	{""},
	{"application/json;"},
	{"application/json; charset=utf-8"},
	{"application/json+x", "application/json"},
	// Not valid, and equal to a valid one only for a Unicode-aware comparison: ſ is a case of s, and the Kelvin sign of k.
	{"application/jſon", "text/\u212Aplain"},
}

// contentTypeHeaders returns accepted and nearly accepted headers, with every kind of parameters.
func contentTypeHeaders() []string {
	bases := []string{
		"", "application/json", "Application/JSON", "APPLICATION/JSON", "application/jsoN", "application/js0n",
		" application/json", "application/json ", "\tapplication/json\t", "application/json\x00", "\x00application/json",
		"application/jsonx", "application/jso", "application/json+x", "application/*", "json", "text/plain", "TEXT/PLAIN",
		"application/x-ndjson", "text/event-stream", "application/json;", "application/json; charset=utf-8",
		// Bytes that fold to a letter only for Unicode, or differ from one by the bit of an ASCII fold.
		"application/json\x1b", "application/\x6ason", "application/jſon", "applicatioN/json", "application\x0fjson",
		"text/\u212Aplain", "text/kplain", "text/plain\x0d", "appl\u0131cation/json", "application/JSON\u00a0",
	}
	params := []string{
		"", ";", "; ", ";\t", ";;", "; charset=utf-8", ";charset=utf-8", "; Charset=UTF-8", ";CHARSET=utf-8", "; charset=utf-8 ",
		" ; charset=utf-8", "\t;charset=utf-8", ";  charset=utf-8", "; charset=utf-8;", "; charset=utf-8; ", "; charset=utf-8;;",
		"; charset=UTF-8", "; charset=utf8", "; charset=utf-16", "; charset=", "; charset", "; =utf-8", "; charset = utf-8",
		"; charset=\"utf-8\"", "; charset='utf-8'", "; charset=utf-8 x", "; charset=utf-8; boundary=x", "; boundary=x",
		"; charset=utf-8; charset=utf-8", "; charset=utf-8; charset=utf-16", "; charset*=utf-8", "; charset*0=utf",
		";\x1bcharset=utf-8", "; charset\x1dutf-8", "; charset=utf-\x18", "\x1b charset=utf-8", "; charset=utf-8\x00",
		"; charſet=utf-8", "; charset=utf-8\n", "; charset=utf-8\r\n", "; q=0.5",
	}
	headers := make([]string, 0, len(bases)*len(params))
	for _, base := range bases {
		for _, param := range params {
			headers = append(headers, base+param)
		}
	}
	return headers
}

func Test_requestLimits_allowsContentType(t *testing.T) {
	t.Parallel()

	headers := contentTypeHeaders()
	for _, list := range contentTypeLists {
		limits := newRequestLimits(list, 0, false)
		accepted := 0
		for _, header := range headers {
			want := parsedContentTypeAllows(list, header)
			if want {
				accepted++
			}
			require.Equal(t, want, limits.allowsContentType(header), "%q accepted by %q", header, list)
		}
		// The comparison needs headers on both sides, except for a type with a parameter.
		if slices.ContainsFunc(list, func(contentType string) bool {
			return strings.TrimSpace(contentType) != "" && !strings.Contains(contentType, ";")
		}) {
			require.NotZero(t, accepted, "%q", list)
		}
		require.Less(t, accepted, len(headers), "%q", list)
	}
}

func Test_newRequestLimits_plain(t *testing.T) {
	t.Parallel()

	limits := newRequestLimits([]string{
		" application/json ", "Text/Plain", "application/*", "json", "", "application/json;",
		"application/json; charset=utf-8", "text/event-stream\t",
	}, 0, false)
	// What mime.ParseMediaType takes as written is compared; a type with parameters, or none, is parsed.
	require.Equal(t, []string{"application/json", "Text/Plain", "application/*", "json", "text/event-stream"}, limits.plain)
	require.Equal(t, []string{
		"application/json", "Text/Plain", "application/*", "json", "", "application/json;",
		"application/json; charset=utf-8", "text/event-stream",
	}, limits.contentTypes, "the types are trimmed once, and kept in order")

	require.Equal(t, defaultContentTypes, newRequestLimits(nil, 0, false).plain)
	require.Empty(t, newRequestLimits([]string{}, 0, false).plain)
	require.NotNil(t, newRequestLimits([]string{}, 0, false).contentTypes, "an empty list accepts nothing, unlike nil")
}

// Not parallel: testing.AllocsPerRun panics in a parallel test.
func Test_requestLimits_allowsContentType_DoesNotAllocate(t *testing.T) {
	limits := newRequestLimits(nil, 0, false)
	for _, header := range []string{
		"application/json", "Application/JSON", "application/json; charset=utf-8", "application/json;charset=UTF-8",
	} {
		require.True(t, limits.allowsContentType(header), header)
		require.Zero(t, testing.AllocsPerRun(100, func() { _ = limits.allowsContentType(header) }), header)
	}
}

func Fuzz_requestLimits_allowsContentType(f *testing.F) {
	for _, header := range contentTypeHeaders() {
		f.Add(header)
	}
	limits := make([]requestLimits, len(contentTypeLists))
	for i, list := range contentTypeLists {
		limits[i] = newRequestLimits(list, 0, false)
	}
	f.Fuzz(func(t *testing.T, header string) {
		for i, list := range contentTypeLists {
			if want := parsedContentTypeAllows(list, header); want != limits[i].allowsContentType(header) {
				t.Fatalf("%q with %q: parsing says %v", header, list, want)
			}
		}
	})
}

// Benchmark_contentTypeCheck compares parsing the media type with comparing it.
func Benchmark_contentTypeCheck(b *testing.B) {
	limits := newRequestLimits(nil, 0, false)
	for _, header := range []string{
		"application/json", "application/json; charset=utf-8", "Application/JSON; Charset=UTF-8",
		"application/json; charset=utf-8; boundary=x", "text/plain",
	} {
		b.Run("parse/"+header, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = parsedContentTypeAllows(nil, header)
			}
		})
		b.Run("compare/"+header, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = limits.allowsContentType(header)
			}
		})
	}
}

func resolved[Deps any](
	t *testing.T,
	deps func(fiber.Ctx) (Deps, error),
	options func(fiber.Ctx) ([]ai.RunOption, error),
) (Deps, []ai.RunOption, error) {
	t.Helper()
	return resolve(benchContext(t, fiber.New(), "", nil), deps, options)
}

func Test_resolve(t *testing.T) {
	t.Parallel()

	failure := errors.New("rejected")
	user := func(fiber.Ctx) (string, error) { return "alice", nil }
	metadata := func(fiber.Ctx) ([]ai.RunOption, error) {
		return []ai.RunOption{ai.WithRunMetadata(map[string]any{"k": "v"})}, nil
	}

	t.Run("without callbacks", func(t *testing.T) {
		t.Parallel()

		deps, options, err := resolved[string](t, nil, nil)
		require.NoError(t, err)
		require.Empty(t, deps, "the zero value of Deps")
		require.Nil(t, options)
	})

	t.Run("both callbacks", func(t *testing.T) {
		t.Parallel()

		deps, options, err := resolved(t, user, metadata)
		require.NoError(t, err)
		require.Equal(t, "alice", deps)
		require.Len(t, options, 1)
	})

	t.Run("Deps fails", func(t *testing.T) {
		t.Parallel()

		asked := false
		_, options, err := resolved(t,
			func(fiber.Ctx) (string, error) { return "", failure },
			func(fiber.Ctx) ([]ai.RunOption, error) { asked = true; return nil, nil })
		require.ErrorIs(t, err, failure)
		require.Nil(t, options)
		require.False(t, asked, "an error ends the resolution")
	})

	t.Run("RunOptions fails", func(t *testing.T) {
		t.Parallel()

		_, options, err := resolved(t, user, func(fiber.Ctx) ([]ai.RunOption, error) {
			return []ai.RunOption{ai.WithRunMetadata(nil)}, failure
		})
		require.ErrorIs(t, err, failure)
		require.Nil(t, options, "the options of a failed call are dropped")
	})
}

func Test_serverDone(t *testing.T) {
	t.Parallel()

	t.Run("a RequestCtx that no server serves", func(t *testing.T) {
		t.Parallel()

		require.NotPanics(t, func() { require.Nil(t, serverDone(new(fasthttp.RequestCtx))) })
	})

	t.Run("closed when the server starts to shut down", func(t *testing.T) {
		t.Parallel()

		done := make(chan (<-chan struct{}), 1)
		server := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) { done <- serverDone(ctx) }}
		listener := fasthttputil.NewInmemoryListener()
		served := make(chan error, 1)
		go func() { served <- server.Serve(listener) }()

		conn, err := listener.Dial()
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		_, err = conn.Write([]byte("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n"))
		require.NoError(t, err)

		shutdown := agenttest.Receive(t, done, "the handler")
		require.NotNil(t, shutdown)
		select {
		case <-shutdown:
			t.Fatal("the server is not shutting down")
		default:
		}

		go func() { _ = server.Shutdown() }()
		agenttest.Receive(t, shutdown, "the channel to be closed")
		require.NoError(t, agenttest.Receive(t, served, "the server to stop"))
	})
}

func Test_heartbeatInterval(t *testing.T) {
	t.Parallel()

	require.Equal(t, 5*time.Second, defaultHeartbeatInterval)
	require.Equal(t, defaultHeartbeatInterval, heartbeatInterval(0))
	require.Equal(t, defaultHeartbeatInterval, heartbeatInterval(-time.Second))
	require.Equal(t, 2*time.Second, heartbeatInterval(2*time.Second))
}

// The Vercel AI adapter closes its stream with [DONE] after the chunk that completes the
// run: a client that left in between has read that the run completed.
func Test_relay_AWriteThatFailsAfterTheRunCompletedDoesNotFailIt(t *testing.T) {
	t.Parallel()

	chunks := func(context.Context, ...ai.RunOption) iter.Seq2[vercel.Chunk, error] {
		return func(yield func(vercel.Chunk, error) bool) {
			for _, kind := range []vercel.ChunkType{vercel.ChunkStart, vercel.ChunkFinish, vercel.ChunkDone} {
				if !yield(vercel.Chunk{Type: kind}, nil) {
					return
				}
			}
		}
	}
	gone := errors.New("the client left")
	failing := func(record string) func(data []byte) error {
		return func(data []byte) error {
			if strings.Contains(string(data), record) {
				return gone
			}
			return nil
		}
	}
	relayed := func(send func(data []byte) error) error {
		run, options := supervise(context.Background(), supervision[struct{}]{}, nil)
		defer run.Cancel()
		return relay(context.Background(), &vercelProtocol, chunks, options, run, statusText, send)
	}

	require.NoError(t, relayed(failing("[DONE]")), "the client was told that the run completed")
	require.ErrorIs(t, relayed(failing(`"finish"`)), gone, "the client was not told")
}

func Test_messageFor(t *testing.T) {
	t.Parallel()

	secret := errors.New("provider rejected the key sk-secret")
	byDefault := messageFor(nil)
	require.Equal(t, "Internal Server Error", byDefault(secret))
	require.Equal(t, "Too Many Requests", byDefault(errors.Join(ai.ErrUsageLimitExceeded, secret)))
	require.Equal(t, "Gateway Timeout", byDefault(errors.Join(context.DeadlineExceeded, secret)))
	require.Equal(t, "Forbidden", byDefault(fiber.NewError(fiber.StatusForbidden, secret.Error())),
		"the status of a Fiber error, and not its message")

	configured := messageFor(func(err error) string { return "configured: " + err.Error() })
	require.Equal(t, "configured: "+secret.Error(), configured(secret))
}

type closeRecorder struct {
	net.Conn
	closed atomic.Bool
}

func (c *closeRecorder) Close() error {
	c.closed.Store(true)
	return nil
}

// fakeRun is a supervised run, and the test is the server: expire ends the run.
type fakeRun struct {
	ctx     context.Context
	cancel  context.CancelFunc
	stopped atomic.Bool

	mu     sync.Mutex
	calls  []string
	expiry func() // what the hold asked to be called when the server ends the run
}

func newFakeRun() *fakeRun {
	ctx, cancel := context.WithCancel(context.Background())
	return &fakeRun{ctx: ctx, cancel: cancel}
}

func (f *fakeRun) Context() context.Context { return f.ctx }

func (f *fakeRun) AfterExpiry(fn func()) (stop func() bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.expiry = fn
	return func() bool { return !f.stopped.Swap(true) }
}

func (f *fakeRun) Cancel() {
	f.record("cancel")
	f.cancel()
}

func (f *fakeRun) End(err error) { f.record("end " + text(err)) }

func (f *fakeRun) record(call string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
}

func (f *fakeRun) recorded() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.calls, ", ")
}

func (f *fakeRun) expire(t *testing.T) {
	t.Helper()
	f.mu.Lock()
	expiry := f.expiry
	f.mu.Unlock()
	require.NotNil(t, expiry, "the hold asked to be told when the server ends the run")
	expiry()
}

func text(err error) string {
	if err == nil {
		return "ok"
	}
	return err.Error()
}

// newTestHold returns the hold of a fake run, which records OnClose, on a recorded connection.
func newTestHold(grace time.Duration) (*requestHold, *fakeRun, *closeRecorder) {
	run, conn := newFakeRun(), new(closeRecorder)
	hold := newRequestHold(nil, conn, run, grace, func(err error) { run.record("close " + text(err)) })
	return hold, run, conn
}

// stampWrite records that fasthttp started a write ago, as holdingBody.Read does.
func (h *requestHold) stampWrite(ago time.Duration) {
	h.taken.Store(true)
	h.writing.Store(int64(time.Since(h.base)-ago) + 1)
}

func Test_requestHold_expire(t *testing.T) {
	t.Parallel()

	const grace = time.Hour // no check fires during the test

	t.Run("a check is armed", func(t *testing.T) {
		t.Parallel()

		h, _, _ := newTestHold(grace)
		t.Cleanup(h.finish)
		h.expire()
		require.NotNil(t, h.check)
	})

	t.Run("no check without a connection", func(t *testing.T) {
		t.Parallel()

		// A RequestCtx that no server serves has none.
		h := newRequestHold(nil, nil, newFakeRun(), grace, func(error) {})
		h.expire()
		require.Nil(t, h.check)
	})

	t.Run("no check once fasthttp is done with the body", func(t *testing.T) {
		t.Parallel()

		h, _, _ := newTestHold(grace)
		h.finish()
		h.expire()
		require.Nil(t, h.check)
	})
}

func Test_requestHold_cut(t *testing.T) {
	t.Parallel()

	// armed returns a hold whose check is armed and whose write is blocked for blocked, if not 0.
	armed := func(t *testing.T, grace, blocked time.Duration) (*requestHold, *closeRecorder) {
		t.Helper()
		h, _, conn := newTestHold(grace)
		h.taken.Store(true) // fasthttp read the body
		if blocked > 0 {
			h.stampWrite(blocked)
		}
		h.expire()
		t.Cleanup(h.finish)
		return h, conn
	}

	t.Run("a write that is blocked for the grace", func(t *testing.T) {
		t.Parallel()

		h, conn := armed(t, time.Hour, time.Hour)
		h.cut()
		require.True(t, conn.closed.Load())
	})

	t.Run("no write", func(t *testing.T) {
		t.Parallel()

		h, conn := armed(t, time.Hour, 0)
		h.cut()
		require.False(t, conn.closed.Load(), "the client reads, and the run has nothing to send")
	})

	t.Run("a write that is blocked for part of the grace", func(t *testing.T) {
		t.Parallel()

		const grace = time.Second
		h, conn := armed(t, grace, grace-100*time.Millisecond)
		h.cut()
		require.False(t, conn.closed.Load())
		// The next check comes when the write was blocked for the grace, not a grace later.
		require.Eventually(t, conn.closed.Load, grace/2, time.Millisecond)
	})

	// fasthttp drops the response of a request that the timeout middleware gave up on, also
	// one whose stream was set up a moment before: it neither reads nor closes the body, and
	// never resets the request.
	t.Run("a body that fasthttp neither read nor closed", func(t *testing.T) {
		t.Parallel()

		h, run, conn := newTestHold(10 * time.Millisecond)
		h.expire()
		require.Eventually(t, func() bool { return run.recorded() == "cancel" }, agenttest.ObserveTimeout, time.Millisecond,
			"the run lets go of its timers")
		h.mu.Lock()
		rearmed := h.check.Stop()
		h.mu.Unlock()
		require.False(t, rearmed, "no check follows: nothing will ever be done with the response")
		require.False(t, conn.closed.Load())
		require.Empty(t, h.ended, "no end is reported for a stream that was dropped")
	})

	t.Run("a body that fasthttp reads after the check gave up", func(t *testing.T) {
		t.Parallel()

		h, run, conn := newTestHold(10 * time.Millisecond)
		t.Cleanup(h.finish)
		h.expire()
		require.Eventually(t, func() bool { return run.recorded() == "cancel" }, agenttest.ObserveTimeout, time.Millisecond)

		// The client stops reading what fasthttp then reads of the stream.
		body := &holdingBody{ReadCloser: io.NopCloser(strings.NewReader("events")), hold: h}
		_, err := body.Read(make([]byte, 16))
		require.NoError(t, err)
		require.Eventually(t, conn.closed.Load, agenttest.ObserveTimeout, time.Millisecond,
			"the connection of a client that stopped reading is closed after all")
	})

	t.Run("a body that fasthttp is done with", func(t *testing.T) {
		t.Parallel()

		h, conn := armed(t, time.Hour, time.Hour)
		h.finish()
		require.False(t, h.check.Stop(), "finish stopped the check")
		h.cut() // a check that fired while finish stopped it
		require.False(t, conn.closed.Load(), "the connection serves another request")
	})
}

func Test_requestHold_release(t *testing.T) {
	t.Parallel()

	failure := errors.New("the client went away")

	t.Run("reports how the stream ended, once", func(t *testing.T) {
		t.Parallel()

		hold, run, _ := newTestHold(time.Hour)
		hold.streamEnded(failure)

		var wg sync.WaitGroup
		for range 3 {
			wg.Go(hold.release)
		}
		wg.Wait()
		hold.release()
		require.Equal(t, "end the client went away, close the client went away", run.recorded(),
			"the run is ended, and then OnClose is told, each once")
		require.NoError(t, run.Context().Err(), "a run that is over keeps its context for finish")
	})

	t.Run("waits for the run to return", func(t *testing.T) {
		t.Parallel()

		hold, run, _ := newTestHold(time.Hour)
		released := make(chan struct{})
		go func() {
			hold.release()
			close(released)
		}()

		agenttest.Receive(t, run.Context().Done(), "the run to be canceled") // first, so that it can return
		select {
		case <-released:
			t.Fatal("the hold let go of the request while the run was still running")
		case <-time.After(50 * time.Millisecond):
		}

		hold.streamEnded(nil)
		agenttest.Receive(t, released, "the release to return")
		require.Equal(t, "cancel, end ok, close ok", run.recorded())
	})

	t.Run("the context of the stream is the context of the run", func(t *testing.T) {
		t.Parallel()

		hold, run, _ := newTestHold(time.Hour)
		require.Equal(t, run.Context(), hold.Context())
	})
}

func Test_requestHold_expiry(t *testing.T) {
	t.Parallel()

	hold, run, conn := newTestHold(20 * time.Millisecond)
	t.Cleanup(hold.finish)
	hold.stampWrite(time.Hour) // a write to a client that stopped reading

	run.expire(t) // the server ended the run
	require.Eventually(t, conn.closed.Load, agenttest.ObserveTimeout, time.Millisecond)
}

func Test_holdingBody_Read(t *testing.T) {
	t.Parallel()

	hold, _, _ := newTestHold(time.Hour)
	t.Cleanup(hold.finish)
	body := &holdingBody{ReadCloser: io.NopCloser(strings.NewReader("events")), hold: hold}

	// Blocked time comes from the monotonic clock, which a step of the wall clock does not move.
	require.Contains(t, hold.base.String(), "m=", "the base has a monotonic clock reading")

	p := make([]byte, 16)
	n, err := body.Read(p)
	require.NoError(t, err)
	require.Equal(t, "events", string(p[:n]))
	since := hold.writing.Load()
	require.Positive(t, since, "fasthttp is writing what it read")
	require.Less(t, since, int64(time.Minute), "an offset from the base, not a Unix time")

	_, err = body.Read(p)
	require.ErrorIs(t, err, io.EOF)
	require.Zero(t, hold.writing.Load(), "no write is in flight while fasthttp waits for the next read")
}

func Test_holdingBody_Close(t *testing.T) {
	t.Parallel()

	t.Run("a compressor closes the body while the server writes what it compressed", func(t *testing.T) {
		t.Parallel()

		const grace = 50 * time.Millisecond
		run, conn := newFakeRun(), new(closeRecorder)
		var (
			hold         *requestHold
			inCallback   int64 = -1
			closedDuring bool
		)
		hold = newRequestHold(nil, conn, run, grace, func(err error) {
			inCallback = hold.writing.Load()
			time.Sleep(4 * grace) // a slow OnClose, while the check runs
			closedDuring = conn.closed.Load()
			run.record("close " + text(err))
		})
		hold.started.Store(true) // the handler ran, and reported its end
		hold.streamEnded(nil)
		body := &holdingBody{ReadCloser: io.NopCloser(strings.NewReader("events")), hold: hold}

		// The server ended the run during a blocked write: the check is armed.
		hold.stampWrite(time.Hour)
		hold.expire()

		// A compressor closes the body once it has read the stream, and the check goes on.
		require.NoError(t, body.Close())
		require.Zero(t, inCallback, "the callbacks are not a write to the client")
		require.False(t, closedDuring, "a slow OnClose does not get the connection closed")
		require.Equal(t, "end ok, close ok", run.recorded(), "Close ends the run")
		require.False(t, run.stopped.Load(), "the server can still end the run")
		require.NotZero(t, hold.writing.Load(), "the rest of the response is being written")
		require.Eventually(t, conn.closed.Load, agenttest.ObserveTimeout, time.Millisecond,
			"the connection of a client that stopped reading is closed")
	})

	t.Run("a run that is still going is canceled", func(t *testing.T) {
		t.Parallel()

		hold, run, _ := newTestHold(time.Hour)
		hold.started.Store(true) // the handler runs, and reports its end when the run is canceled
		body := &holdingBody{ReadCloser: io.NopCloser(strings.NewReader("events")), hold: hold}
		closed := make(chan error, 1)
		go func() { closed <- body.Close() }()

		agenttest.Receive(t, run.Context().Done(), "the run to be canceled")
		hold.streamEnded(nil)
		require.NoError(t, agenttest.Receive(t, closed, "Close"))
		require.Equal(t, "cancel, end ok, close ok", run.recorded())
	})

	t.Run("once, however often and from wherever it is called", func(t *testing.T) {
		t.Parallel()

		hold, run, _ := newTestHold(time.Hour)
		hold.started.Store(true)
		hold.streamEnded(nil)
		body := &holdingBody{ReadCloser: io.NopCloser(strings.NewReader("events")), hold: hold}

		var (
			wg   sync.WaitGroup
			errs [3]error
		)
		for i := range errs {
			wg.Go(func() { errs[i] = body.Close() })
		}
		wg.Wait()
		for _, err := range errs {
			require.NoError(t, err)
		}
		require.NoError(t, body.Close())
		require.Equal(t, "end ok, close ok", run.recorded())
	})

	// The sse middleware starts the handler of a stream with the first read of the body.
	t.Run("a body that is closed unread", func(t *testing.T) {
		t.Parallel()

		hold, run, conn := newTestHold(time.Millisecond)
		body := &holdingBody{ReadCloser: io.NopCloser(strings.NewReader("events")), hold: hold}

		// Nothing will report the end of a stream that never starts.
		require.NoError(t, agenttest.Receive(t, func() chan error {
			closed := make(chan error, 1)
			go func() { closed <- body.Close() }()
			return closed
		}(), "Close"))
		// Nor may fasthttp report that it is done with a response that was replaced: it
		// abandons a request that the timeout middleware answered.
		require.Equal(t, "end "+text(errStreamFailed)+", close "+text(errStreamFailed)+", cancel", run.recorded(),
			"the run lets go of its timers")
		require.True(t, run.stopped.Load(), "the server can end the run, and nothing is left to look for")
		hold.expire()
		require.Nil(t, hold.check, "no check of the connection, which serves other requests by now")
		require.False(t, conn.closed.Load())
	})

	t.Run("a body that was read", func(t *testing.T) {
		t.Parallel()

		hold, run, _ := newTestHold(time.Hour)
		hold.started.Store(true) // the handler ran, and OnClose reported its end
		hold.streamEnded(nil)
		body := &holdingBody{ReadCloser: io.NopCloser(strings.NewReader("events")), hold: hold}

		require.NoError(t, body.Close())
		require.Equal(t, "end ok, close ok", run.recorded(), "the end that OnClose reported, not a failure")
	})
}

func Test_requestHold_finish(t *testing.T) {
	t.Parallel()

	const grace = 20 * time.Millisecond
	hold, run, conn := newTestHold(grace)
	hold.stampWrite(time.Hour)
	hold.expire()

	// fasthttp closes the values of a request once the response is done.
	require.NoError(t, responseDone{hold}.Close())
	time.Sleep(4 * grace) // a check that finish did not stop would have fired by now
	require.False(t, conn.closed.Load(), "the connection of the next request is left alone")
	require.True(t, run.stopped.Load(), "the server can end the run, and nothing is left to look for")
	require.Equal(t, "cancel", run.recorded(), "the run lets go of its timers")
}

// lazyStream starts its handler with the first read, as the sse stream does, and Close waits for it.
type lazyStream struct {
	hold    *requestHold
	started bool
	done    chan struct{}
}

func (s *lazyStream) Read([]byte) (int, error) {
	if !s.started {
		s.started = true
		s.done = make(chan struct{})
		s.hold.started.Store(true)
		go func() {
			s.hold.streamEnded(nil)
			close(s.done)
		}()
	}
	return 0, io.EOF
}

func (s *lazyStream) Close() error {
	if s.started {
		<-s.done
	}
	return nil
}

type closedRecorder struct {
	io.Reader
	closed atomic.Bool
}

func (c *closedRecorder) Close() error {
	c.closed.Store(true)
	return nil
}

func Test_requestHold_SendStream(t *testing.T) {
	t.Parallel()

	// newCtx returns a request context and a cancel with a cause, as a timeout middleware has.
	newCtx := func(t *testing.T) (fiber.Ctx, context.CancelCauseFunc) {
		t.Helper()
		app := fiber.New()
		c := app.AcquireCtx(new(fasthttp.RequestCtx))
		t.Cleanup(func() { app.ReleaseCtx(c) })
		ctx, cancel := context.WithCancelCause(context.Background())
		c.SetContext(ctx)
		return c, cancel
	}

	t.Run("wraps the stream of the sse middleware and runs it once", func(t *testing.T) {
		t.Parallel()

		c, _ := newCtx(t)
		run := newFakeRun()
		hold := newRequestHold(c, new(closeRecorder), run, time.Hour, func(err error) { run.record("close " + text(err)) })
		stream := &lazyStream{hold: hold}

		require.NoError(t, hold.SendStream(stream))
		body, ok := c.RequestCtx().Response.BodyStream().(*holdingBody)
		require.True(t, ok, "the response is sent through the hold")
		require.Equal(t, stream, body.ReadCloser)

		_, err := body.Read(make([]byte, 8))
		require.ErrorIs(t, err, io.EOF)
		require.NoError(t, body.Close())
		require.Equal(t, "end ok, close ok", run.recorded())
	})

	t.Run("a stream that cannot be closed", func(t *testing.T) {
		t.Parallel()

		c, _ := newCtx(t)
		run := newFakeRun()
		hold := newRequestHold(c, new(closeRecorder), run, time.Hour, func(err error) { run.record("close " + text(err)) })
		hold.started.Store(true)
		hold.streamEnded(nil)

		require.NoError(t, hold.SendStream(strings.NewReader("events")))
		require.NoError(t, c.RequestCtx().Response.CloseBodyStream())
		require.Equal(t, "end ok, close ok", run.recorded())
	})

	t.Run("a body that is closed unread does not wait for a stream that never starts", func(t *testing.T) {
		t.Parallel()

		c, _ := newCtx(t)
		run := newFakeRun()
		hold := newRequestHold(c, new(closeRecorder), run, time.Hour, func(err error) { run.record("close " + text(err)) })
		require.NoError(t, hold.SendStream(&lazyStream{hold: hold}))

		// fasthttp closes the response as it drops it, with nothing read.
		closed := make(chan error, 1)
		go func() { closed <- c.RequestCtx().Response.CloseBodyStream() }()
		require.NoError(t, agenttest.Receive(t, closed, "the body to be closed"))
		require.Equal(t, "end "+text(errStreamFailed)+", close "+text(errStreamFailed)+", cancel", run.recorded())
	})

	t.Run("a middleware gave up on the request", func(t *testing.T) {
		t.Parallel()

		gaveUp := errors.New("the middleware gave up")
		c, cancel := newCtx(t)
		run := newFakeRun()
		hold := newRequestHold(c, new(closeRecorder), run, time.Hour, func(err error) { run.record("close " + text(err)) })
		cancel(gaveUp)
		stream := &closedRecorder{Reader: strings.NewReader("")}

		err := hold.SendStream(stream)
		require.ErrorIs(t, err, gaveUp)
		_, ok := errors.AsType[*Error](err)
		require.True(t, ok, "whoever still answers the request reads its status, as from Run")
		response := &c.RequestCtx().Response
		require.False(t, response.IsBodyStream(), "nothing is sent")
		require.Empty(t, response.Body())
		require.True(t, stream.closed.Load(), "the stream of the middleware is closed")
		require.Equal(t, "cancel", run.recorded(), "the run lets go of its timers, and neither a run nor a stream ended")
		require.True(t, run.stopped.Load(), "the server can end the run, and nothing is left to look for")
	})
}

// serveTestStream answers c with the stream that serve writes, as AGUI and Vercel do
// with that of a run.
func serveTestStream(
	c fiber.Ctx, cfg *StreamConfig[struct{}, struct{}], serve func(ctx context.Context, send func(data []byte) error) error,
) error {
	return serveStream(c, cfg, struct{}{}, nil,
		func(ctx context.Context, _ *supervisedRun[struct{}], _ []ai.RunOption, send func(data []byte) error) error {
			return serve(ctx, send)
		})
}

// withStreamEndGrace returns cfg with grace as the time that a write to a stalled client may block.
func withStreamEndGrace[Deps, A any](cfg StreamConfig[Deps, A], grace time.Duration) StreamConfig[Deps, A] {
	cfg.grace = grace
	return cfg
}

type end[Deps any] struct {
	deps Deps
	run  *ai.RunInfo
	err  error
}

type ends[Deps any] struct {
	mu    sync.Mutex
	calls []end[Deps]
}

func (e *ends[Deps]) onRunEnd(deps Deps, run *ai.RunInfo, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, end[Deps]{deps: deps, run: run, err: err})
}

// only returns the one call of OnRunEnd, and fails the test unless there was one.
func (e *ends[Deps]) only(t *testing.T) (deps Deps, run *ai.RunInfo, err error) {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	require.Len(t, e.calls, 1, "OnRunEnd is called once")
	return e.calls[0].deps, e.calls[0].run, e.calls[0].err
}

func newRun(t *testing.T, cfg supervision[struct{}]) *supervisedRun[struct{}] {
	t.Helper()
	run, _ := supervise(context.Background(), cfg, nil)
	t.Cleanup(run.Cancel)
	return run
}

func execute[Deps any](agent *ai.Agent[Deps, string], cfg supervision[Deps]) (*ai.RunResult[string], error) {
	return runSupervised(context.Background(), agent, "Hi", nil, cfg)
}

func expiry[Deps any](run *supervisedRun[Deps]) <-chan struct{} {
	expired := make(chan struct{})
	run.AfterExpiry(func() { close(expired) })
	return expired
}

func fired(channel <-chan struct{}) bool {
	select {
	case <-channel:
		return true
	default:
		return false
	}
}

func recovered(value any) (err error) {
	defer recoverPanic(func(panicErr error) { err = panicErr })
	panic(value)
}

// describedValue is a panic value whose description changes.
type describedValue struct{ text string }

func (d *describedValue) String() string { return d.text }

// shortCircuit is a capability of the caller that answers for the run without starting it.
type shortCircuit struct{}

func (shortCircuit) Setup(*ai.CapabilityRegistry) error { return nil }

func (shortCircuit) WrapRun(context.Context, *ai.RunInfo, ai.RunFunc) (ai.RunOutcome, error) {
	return ai.CompletedRunOutcome("answered"), nil
}

func Test_oneShotTimeout(t *testing.T) {
	t.Parallel()

	require.Equal(t, 5*time.Minute, oneShotTimeout(0))
	require.Zero(t, oneShotTimeout(-1), "a negative value turns the bound off")
	require.Zero(t, oneShotTimeout(-time.Hour))
	require.Equal(t, time.Nanosecond, oneShotTimeout(time.Nanosecond))
	require.Equal(t, 2*time.Hour, oneShotTimeout(2*time.Hour), "a longer timeout is used as it is")
}

func Test_errShutdown(t *testing.T) {
	t.Parallel()

	require.ErrorIs(t, errShutdown, ai.ErrRunCancelled, "the agent treats it as a request to stop")
}

func Test_safely(t *testing.T) {
	// Not parallel: CaptureLog replaces the global log.
	logs := agenttest.CaptureLog(t)

	called := false
	safely("Callback", func() { called = true })
	require.True(t, called)
	require.Empty(t, logs.String())

	require.NotPanics(t, func() { safely("Callback", func() { panic("bug in Callback") }) })
	require.Contains(t, logs.String(), "panic in Callback: bug in Callback")
	require.Contains(t, logs.String(), "goroutine ", "the stack of the panic")
}

func Test_recoverPanic(t *testing.T) {
	// Not parallel: CaptureLog replaces the global log.
	logs := agenttest.CaptureLog(t)

	t.Run("a panic", func(t *testing.T) {
		require.EqualError(t, recovered("kaboom"), "pydanticai: panic in the run: kaboom")
		require.Contains(t, logs.String(), "panic in the run: kaboom")
		require.Contains(t, logs.String(), "goroutine ", "the stack of the panic")

		// A panic with an error does not make it the cause, which would turn the panic into a retry.
		cause := errors.New("cause")
		require.NotErrorIs(t, recovered(cause), cause)
	})

	t.Run("the message is made when the panic is recovered", func(t *testing.T) {
		value := &describedValue{text: "before"}
		reported := recovered(value)
		value.text = "after"
		require.EqualError(t, reported, "pydanticai: panic in the run: before",
			"the error keeps what was recovered, and not the value, which may describe itself differently by now")
	})

	t.Run("no panic", func(t *testing.T) {
		called := false
		func() {
			defer recoverPanic(func(error) { called = true })
		}()
		require.False(t, called)
	})
}

func itself(err error) string { return err.Error() }

func Test_clientText(t *testing.T) {
	// Not parallel: CaptureLog replaces the global log.
	logs := agenttest.CaptureLog(t)

	failure := errors.New("provider rejected the key sk-secret")
	require.Equal(t, failure.Error(), clientText(itself, failure), "the client reads what message returns")
	require.Equal(t, "the run failed", clientText(func(error) string { return "the run failed" }, failure))

	// The client is told what it is told for a panic, not what message hides.
	text := clientText(func(error) string { panic("bug in ErrorMessage") }, failure)
	require.Equal(t, errPanicked.Error(), text)
	require.Contains(t, logs.String(), "panic in ErrorMessage: bug in ErrorMessage")

	t.Run("the error of a run that panicked", func(t *testing.T) {
		panicErr := recovered("secret value of the panic")
		require.ErrorContains(t, panicErr, "secret value of the panic", "the logs and OnRunEnd have it")

		require.Equal(t, "Internal Server Error", clientText(itself, panicErr), "a plain 500, also for a message that tells the error")
		require.Equal(t, "Internal Server Error", clientText(itself, errors.Join(failure, panicErr)),
			"also when something else wrapped it")
		var told error
		require.Equal(t, "told", clientText(func(err error) string { told = err; return "told" }, panicErr))
		require.Same(t, errPanicked, told, "ErrorMessage is given errPanicked, and not the panic")
		require.Equal(t, fiber.StatusInternalServerError, errPanicked.Code, "which a message can tell by its status")
	})
}

func Test_supervisedRun(t *testing.T) {
	// Not parallel: the subtests that capture the log must run apart from the parallel ones.
	t.Run("the end of the run is reported once", func(t *testing.T) {
		t.Parallel()

		var recorded ends[string]
		agent := ai.NewAgent[string, string](agenttest.Answering("hello"))
		run, options := supervise(context.Background(), supervision[string]{
			Deps: "alice", OnRunEnd: recorded.onRunEnd,
		}, nil)
		t.Cleanup(run.Cancel)

		result, err := agent.Run(run.Context(), "Hi", "alice", options...)
		require.NoError(t, err)
		failure := errors.New("failed afterwards")
		run.End(failure)
		run.End(nil)

		deps, info, got := recorded.only(t)
		require.Equal(t, "alice", deps)
		require.Same(t, failure, got, "the first end counts")
		require.NotNil(t, info)
		require.Equal(t, result.RunID(), info.RunID, "the run that the agent started")
	})

	t.Run("a run that did not start", func(t *testing.T) {
		t.Parallel()

		var recorded ends[struct{}]
		run := newRun(t, supervision[struct{}]{OnRunEnd: recorded.onRunEnd})

		rejected := errors.New("rejected")
		run.End(rejected)
		_, info, err := recorded.only(t)
		require.Nil(t, info)
		require.Same(t, rejected, err)
	})

	t.Run("without a callback", func(t *testing.T) {
		t.Parallel()

		run := newRun(t, supervision[struct{}]{})
		require.NotPanics(t, func() { run.End(nil) })
	})

	t.Run("the options of the caller are not written to", func(t *testing.T) {
		t.Parallel()

		options := make([]ai.RunOption, 1, 8) // room to spare, which an append would write into
		options[0] = ai.WithRunMetadata(map[string]any{"k": "v"})
		run, supervised := supervise(context.Background(), supervision[struct{}]{}, options)
		t.Cleanup(run.Cancel)

		require.Len(t, supervised, 2, "the options of the caller, and the one that supervises the run")
		require.Nil(t, options[:2][1], "the slice of the caller is not written to")
	})

	t.Run("the supervision is ahead of the capabilities of the caller", func(t *testing.T) {
		t.Parallel()

		// The supervision comes before a wrapper of the caller that answers for the run, or misses the run.
		var recorded ends[struct{}]
		agent := ai.NewAgent[struct{}, string](agenttest.Answering("not asked"))
		run, options := supervise(context.Background(), supervision[struct{}]{OnRunEnd: recorded.onRunEnd},
			[]ai.RunOption{ai.WithRunCapabilities(shortCircuit{})})
		t.Cleanup(run.Cancel)

		result, err := agent.Run(run.Context(), "Hi", struct{}{}, options...)
		require.NoError(t, err)
		require.Equal(t, "answered", result.Output, "the wrapper of the caller answered")

		run.End(nil)
		_, info, _ := recorded.only(t)
		require.NotNil(t, info, "and the supervision saw the run")
	})

	t.Run("a failure that no tool caused", func(t *testing.T) {
		t.Parallel()

		run := newRun(t, supervision[struct{}]{})
		failure := errors.New("failed")
		final, panicked := run.Failure(failure)
		require.Same(t, failure, final)
		require.False(t, panicked)
		final, panicked = run.Failure(nil)
		require.NoError(t, final)
		require.False(t, panicked)
	})

	t.Run("a panic in a tool", func(t *testing.T) {
		// Not parallel: CaptureLog replaces the global log.
		logs := agenttest.CaptureLog(t)

		agent := agenttest.ConcurrentAgent("explode", "waiting")
		run, options := supervise(context.Background(), supervision[struct{}]{}, nil)
		t.Cleanup(run.Cancel)

		// The two tools run on goroutines of their own: unsupervised, the panic would end the process.
		_, err := agent.Run(run.Context(), "Hello", struct{}{}, options...)
		require.Error(t, err)
		require.Contains(t, logs.String(), "panic in the run: kaboom")

		// The panic is reported, not the error of a tool that it canceled.
		final, panicked := run.Failure(err)
		require.True(t, panicked)
		require.ErrorContains(t, final, "panic in the run: kaboom")
		final, panicked = run.Failure(nil)
		require.NoError(t, final, "a run that did not fail has no failure to explain")
		require.False(t, panicked)
	})

	t.Run("the context of the run", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			type key struct{}
			parent, cancelParent := context.WithCancel(context.WithValue(context.Background(), key{}, "value"))
			run, _ := supervise(parent, supervision[struct{}]{Timeout: time.Hour}, nil)
			t.Cleanup(run.Cancel)
			expired := expiry(run)

			require.Equal(t, "value", run.Context().Value(key{}), "the values of the parent are the run's")
			require.NoError(t, run.Context().Err())

			cancelParent()
			synctest.Wait()
			require.Error(t, run.Context().Err(), "the run ends with its parent")
			require.False(t, fired(expired), "its owner canceled it, and the server did not")
		})
	})

	t.Run("a run that its owner canceled", func(t *testing.T) {
		t.Parallel()

		for _, test := range []struct {
			name     string
			timeout  time.Duration
			shutdown bool
		}{
			{"nothing to watch", 0, false},
			{"a timeout", time.Hour, false},
			{"a shutdown", 0, true},
			{"a timeout and a shutdown", time.Hour, true},
		} {
			t.Run(test.name, func(t *testing.T) {
				t.Parallel()

				synctest.Test(t, func(t *testing.T) {
					shutdown := make(chan struct{})
					cfg := supervision[struct{}]{Timeout: test.timeout}
					if test.shutdown {
						cfg.Shutdown = shutdown
					}
					run := newRun(t, cfg)
					expired := expiry(run)
					run.Cancel()
					run.Cancel() // more than once is fine
					synctest.Wait()
					require.Error(t, run.Context().Err())
					require.False(t, fired(expired), "its owner canceled it")

					close(shutdown)
					synctest.Wait()
					require.False(t, fired(expired), "a shutdown that comes later is not why the run ended")
					require.NotErrorIs(t, context.Cause(run.Context()), errShutdown)
				})
			})
		}
	})

	t.Run("a run that timed out", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			run := newRun(t, supervision[struct{}]{Timeout: time.Minute})
			<-expiry(run) // the clock of the test advances to the deadline
			require.ErrorIs(t, run.Context().Err(), context.DeadlineExceeded)
		})
	})

	t.Run("a run that the shutdown canceled", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			shutdown := make(chan struct{})
			run := newRun(t, supervision[struct{}]{Timeout: time.Hour, Shutdown: shutdown})
			expired := expiry(run)
			synctest.Wait()
			require.False(t, fired(expired), "the server is not shutting down")

			close(shutdown)
			<-expired
			require.ErrorIs(t, context.Cause(run.Context()), errShutdown, "with a timeout as well")
		})
	})

	t.Run("a server that is already shutting down", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			shutdown := make(chan struct{})
			close(shutdown)
			run := newRun(t, supervision[struct{}]{Shutdown: shutdown})
			<-expiry(run)
		})
	})

	t.Run("only a run with a timeout or a shutdown to watch can expire", func(t *testing.T) {
		t.Parallel()

		plain := newRun(t, supervision[struct{}]{})
		require.False(t, plain.AfterExpiry(func() {})(), "nothing is waiting for the run to expire")

		watching := newRun(t, supervision[struct{}]{Shutdown: make(chan struct{})})
		require.True(t, watching.AfterExpiry(func() {})(), "a run that watches the shutdown can expire")

		// A call that was stopped is not made, whatever happens to the run.
		synctest.Test(t, func(t *testing.T) {
			bounded := newRun(t, supervision[struct{}]{Timeout: time.Hour})
			called := make(chan struct{})
			require.True(t, bounded.AfterExpiry(func() { close(called) })(), "the call was waiting, and it is stopped")
			time.Sleep(2 * time.Hour) // the deadline passes
			synctest.Wait()
			require.Error(t, bounded.Context().Err())
			require.False(t, fired(called))
		})
	})

	t.Run("the goroutine that waits for the shutdown ends with the run", func(t *testing.T) {
		t.Parallel()

		// synctest.Test fails the test when a goroutine of the bubble is still blocked at the end:
		// a goroutine that outlives its run, waiting for a shutdown, one for each request.
		synctest.Test(t, func(t *testing.T) {
			shutdown := make(chan struct{})
			for range 100 {
				run, _ := supervise(context.Background(), supervision[struct{}]{Shutdown: shutdown}, nil)
				run.Cancel()
			}
		})
	})
}

func Test_runSupervised(t *testing.T) {
	// Not parallel: the subtests that capture the log must run apart from the parallel ones.
	t.Run("a run that completes", func(t *testing.T) {
		t.Parallel()

		var recorded ends[string]
		agent := ai.NewAgent[string, string](agenttest.Answering("hello"))
		result, err := execute(agent, supervision[string]{Deps: "alice", OnRunEnd: recorded.onRunEnd})
		require.NoError(t, err)
		require.Equal(t, "hello", strings.TrimSpace(result.Output))

		deps, info, got := recorded.only(t)
		require.Equal(t, "alice", deps)
		require.NoError(t, got)
		require.NotNil(t, info)
		require.Equal(t, result.RunID(), info.RunID)
	})

	t.Run("without a callback", func(t *testing.T) {
		t.Parallel()

		agent := ai.NewAgent[struct{}, string](agenttest.Answering("hello"))
		result, err := execute(agent, supervision[struct{}]{})
		require.NoError(t, err)
		require.Equal(t, "hello", strings.TrimSpace(result.Output))
	})

	t.Run("a run that fails", func(t *testing.T) {
		t.Parallel()

		var recorded ends[struct{}]
		rejected := errors.New("the provider rejected the key")
		agent := ai.NewAgent[struct{}, string](agenttest.Failing(rejected))
		result, err := execute(agent, supervision[struct{}]{OnRunEnd: recorded.onRunEnd})
		require.ErrorIs(t, err, rejected)
		require.Nil(t, result)

		_, _, got := recorded.only(t)
		require.Equal(t, err, got, "the callback is told what the caller is told")
	})

	t.Run("a panic in a tool outranks the error that it caused", func(t *testing.T) {
		// Not parallel: CaptureLog replaces the global log.
		agenttest.CaptureLog(t)

		var recorded ends[struct{}]
		_, err := execute(agenttest.ConcurrentAgent("explode", "waiting"), supervision[struct{}]{OnRunEnd: recorded.onRunEnd})
		require.ErrorContains(t, err, "panic in the run: kaboom")
		require.Equal(t, errPanicked.Error(), clientText(itself, err), "a client is not told what panicked")

		_, _, got := recorded.only(t)
		require.Equal(t, err, got)
	})

	t.Run("the first panic in a tool is the one that is reported", func(t *testing.T) {
		// Not parallel: CaptureLog replaces the global log.
		logs := agenttest.CaptureLog(t)

		// The failure of the first tool cancels the run, and the second tool panics when it notices.
		_, err := execute(agenttest.ConcurrentAgent("explode", "aftershock"), supervision[struct{}]{})
		require.ErrorContains(t, err, "panic in the run: kaboom in explode")
		require.NotContains(t, err.Error(), "aftershock")
		require.Contains(t, logs.String(), "kaboom in aftershock", "the second panic is logged all the same")
	})

	t.Run("a panic that the run survived does not explain a later failure", func(t *testing.T) {
		// Not parallel: CaptureLog replaces the global log.
		logs := agenttest.CaptureLog(t)

		// The agent retries a tool that outlasted its timeout, so the run goes on after the panic.
		failure := errors.New("the model failed")
		var requests atomic.Int32
		agent := ai.NewAgent[struct{}, string](fakes.NewFunctionModel(func(
			context.Context, []ai.ModelMessage, ai.ModelRequestParams,
		) (*ai.ModelResponse, error) {
			if requests.Add(1) == 1 {
				return &ai.ModelResponse{Parts: []ai.ResponsePart{
					ai.ToolCallPart{ToolName: "late", Args: json.RawMessage(`{}`), ToolCallID: "call-1"},
				}}, nil
			}
			return nil, failure
		}))
		ai.AddSimpleTool(agent, "late", func(ctx context.Context, _ struct{}) (string, error) {
			<-ctx.Done()
			panic("kaboom after the timeout")
		}, ai.WithToolTimeout(10*time.Millisecond))

		var recorded ends[struct{}]
		_, err := execute(agent, supervision[struct{}]{OnRunEnd: recorded.onRunEnd})
		require.ErrorIs(t, err, failure)
		require.NotContains(t, err.Error(), "kaboom")
		require.Contains(t, logs.String(), "kaboom after the timeout", "the panic is logged all the same")

		_, _, got := recorded.only(t)
		require.Equal(t, err, got)
	})

	t.Run("a panic in the model goes on after it was reported", func(t *testing.T) {
		t.Parallel()

		var recorded ends[struct{}]
		agent := ai.NewAgent[struct{}, string](agenttest.Panicking("model bug"))
		require.PanicsWithValue(t, "model bug", func() {
			_, _ = execute(agent, supervision[struct{}]{OnRunEnd: recorded.onRunEnd})
		})

		_, info, err := recorded.only(t)
		require.EqualError(t, err, "pydanticai: panic in the run: model bug")
		require.NotNil(t, info, "the run had started: it consumed what it consumed")
	})

	t.Run("a panic in the model without a callback goes on", func(t *testing.T) {
		t.Parallel()

		agent := ai.NewAgent[struct{}, string](agenttest.Panicking("model bug"))
		require.PanicsWithValue(t, "model bug", func() { _, _ = execute(agent, supervision[struct{}]{}) })
	})

	t.Run("a panic in OnRunEnd is recovered", func(t *testing.T) {
		// Not parallel: CaptureLog replaces the global log.
		logs := agenttest.CaptureLog(t)

		agent := ai.NewAgent[struct{}, string](agenttest.Answering("hello"))
		result, err := execute(agent, supervision[struct{}]{
			OnRunEnd: func(struct{}, *ai.RunInfo, error) { panic("bug in OnRunEnd") },
		})
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Contains(t, logs.String(), "panic in OnRunEnd: bug in OnRunEnd")
	})

	t.Run("the timeout", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			var recorded ends[struct{}]
			model, _, _ := agenttest.Blocking()
			agent := ai.NewAgent[struct{}, string](model)
			_, err := execute(agent, supervision[struct{}]{OnRunEnd: recorded.onRunEnd, Timeout: time.Hour})
			require.ErrorIs(t, err, context.DeadlineExceeded)

			_, _, got := recorded.only(t)
			require.Equal(t, err, got)
		})
	})

	t.Run("the deadline of the run", func(t *testing.T) {
		t.Parallel()

		for _, test := range []struct {
			name    string
			timeout time.Duration
		}{
			{"none by default", 0},
			{"the timeout", 2 * time.Hour},
		} {
			t.Run(test.name, func(t *testing.T) {
				t.Parallel()

				model, deadlines := agenttest.DeadlineProbe()
				_, err := execute(ai.NewAgent[struct{}, string](model), supervision[struct{}]{Timeout: test.timeout})
				require.NoError(t, err)
				agenttest.Receive(t, deadlines, "the model call").Require(t, test.timeout)
			})
		}
	})

	t.Run("the shutdown says why it canceled the run", func(t *testing.T) {
		t.Parallel()

		for _, timeout := range []time.Duration{0, time.Hour} {
			t.Run(timeout.String(), func(t *testing.T) {
				t.Parallel()

				var recorded ends[struct{}]
				model, started, _ := agenttest.Blocking()
				shutdown := make(chan struct{})
				go func() {
					<-started
					close(shutdown)
				}()
				_, err := execute(ai.NewAgent[struct{}, string](model), supervision[struct{}]{
					OnRunEnd: recorded.onRunEnd, Timeout: timeout, Shutdown: shutdown,
				})
				require.Same(t, errShutdown, err, "and not that the context was canceled")

				_, _, got := recorded.only(t)
				require.Same(t, errShutdown, got)
			})
		}
	})

	t.Run("a context that was canceled by someone else", func(t *testing.T) {
		t.Parallel()

		model, started, _ := agenttest.Blocking()
		agent := ai.NewAgent[struct{}, string](model)
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-started
			cancel()
		}()
		_, err := runSupervised(ctx, agent, "Hi", nil, supervision[struct{}]{Shutdown: make(chan struct{})})
		require.ErrorIs(t, err, context.Canceled)
		require.NotErrorIs(t, err, errShutdown, "the server did not cancel it")
	})

	t.Run("what supervises the run ends with it", func(t *testing.T) {
		t.Parallel()

		// As for supervise: synctest.Test fails the test if the goroutine that waits for the shutdown is left.
		synctest.Test(t, func(t *testing.T) {
			agent := ai.NewAgent[struct{}, string](agenttest.Answering("hello"))
			_, err := execute(agent, supervision[struct{}]{Shutdown: make(chan struct{})})
			require.NoError(t, err)
		})
	})

	t.Run("deferred tool calls", func(t *testing.T) {
		t.Parallel()

		agent := ai.NewAgent[struct{}, string](fakes.NewTestModel())
		ai.AddSimpleTool(agent, "delete", func(context.Context, struct{}) (string, error) {
			return "deleted", nil
		}, ai.WithApprovalRequired())

		t.Run("a run that ends deferred completes", func(t *testing.T) {
			t.Parallel()

			var recorded ends[struct{}]
			result, err := execute(agent, supervision[struct{}]{OnRunEnd: recorded.onRunEnd})
			require.NoError(t, err)
			require.NotNil(t, result.Deferred(), "the handler decides what that means")

			_, _, got := recorded.only(t)
			require.NoError(t, got)
		})

		t.Run("or fails with the error of the handler", func(t *testing.T) {
			t.Parallel()

			var recorded ends[struct{}]
			cannotResume := errors.New("cannot resume")
			_, err := execute(agent, supervision[struct{}]{OnRunEnd: recorded.onRunEnd, Deferred: cannotResume})
			require.Same(t, cannotResume, err)

			_, _, got := recorded.only(t)
			require.Same(t, cannotResume, got)
		})
	})

	t.Run("the options of the caller", func(t *testing.T) {
		t.Parallel()

		var recorded ends[struct{}]
		agent := ai.NewAgent[struct{}, string](agenttest.Answering("hello"))
		_, err := runSupervised(context.Background(), agent, "Hi",
			[]ai.RunOption{ai.WithRunMetadata(map[string]any{"k": "v"})},
			supervision[struct{}]{OnRunEnd: recorded.onRunEnd})
		require.NoError(t, err)

		_, info, _ := recorded.only(t)
		require.NotNil(t, info)
		require.Equal(t, "v", info.Metadata()["k"])
	})
}
