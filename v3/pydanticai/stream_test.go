package pydanticai

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	ai "github.com/Kludex/pydantic-ai-go/ai"
	"github.com/Kludex/pydantic-ai-go/ai/models/fakes"
	"github.com/Kludex/pydantic-ai-go/ai/ui/agui"
	"github.com/Kludex/pydantic-ai-go/ai/ui/vercel"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/log"
	"github.com/gofiber/fiber/v3/middleware/compress"
	recoverer "github.com/gofiber/fiber/v3/middleware/recover"
	"github.com/gofiber/fiber/v3/middleware/requestid"
	"github.com/gofiber/fiber/v3/middleware/sse"
	"github.com/gofiber/fiber/v3/middleware/timeout"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

const (
	aguiBody   = `{"threadId":"thread-1","runId":"run-1","messages":[{"id":"user-1","role":"user","content":"Hello"}]}`
	vercelBody = `{"trigger":"submit-message","id":"chat-1","messages":[{"id":"user-1","role":"user","parts":[{"type":"text","text":"Hello"}]}]}`
	runBody    = `{"prompt":"Hello"}`
)

// testConfig gives app.Test more than its default second, short for a runner under the race detector.
var testConfig = fiber.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true}

type userDeps struct {
	User string
}

func userFromQuery(c fiber.Ctx) (userDeps, error) {
	return userDeps{User: c.Query("user")}, nil
}

type ctxKey struct{}

type closeEvent struct {
	deps userDeps
	err  error
}

type unencodable struct{}

func (unencodable) MarshalJSON() ([]byte, error) { return nil, errors.New("cannot encode the payload") }

// progressAgent has a tool that emits a custom event no protocol can encode.
func progressAgent() *ai.Agent[struct{}, string] {
	agent := ai.NewAgent[struct{}, string](fakes.NewTestModel())
	ai.AddTool(agent, "progress", func(_ context.Context, rc *ai.RunContext[struct{}], _ struct{}) (string, error) {
		return "ok", rc.Emit(ai.NewCustomEvent("progress", unencodable{}))
	})
	return agent
}

func panicAgent() *ai.Agent[struct{}, string] {
	agent := ai.NewAgent[struct{}, string](fakes.NewTestModel())
	ai.AddSimpleTool(agent, "explode", func(context.Context, struct{}) (string, error) {
		panic("kaboom")
	})
	return agent
}

func weatherAgent() *ai.Agent[struct{}, string] {
	agent := ai.NewAgent[struct{}, string](fakes.NewTestModel())
	ai.AddSimpleTool(agent, "weather", func(context.Context, struct{}) (map[string]int, error) {
		return map[string]int{"temperature": 20}, nil
	})
	return agent
}

func textResponse(text string) *ai.ModelResponse {
	return &ai.ModelResponse{Parts: []ai.ResponsePart{ai.TextPart{Content: text}}}
}

// echoModel answers with the instructions of the request and the value under ctxKey in its context.
func echoModel() *fakes.FunctionModel {
	return fakes.NewFunctionModel(func(
		ctx context.Context, messages []ai.ModelMessage, _ ai.ModelRequestParams,
	) (*ai.ModelResponse, error) {
		var text string
		for _, message := range slices.Backward(messages) {
			if request, ok := message.(ai.ModelRequest); ok {
				text = request.Instructions
				break
			}
		}
		if value, ok := ctx.Value(ctxKey{}).(string); ok {
			text += "|" + value
		}
		return textResponse(text), nil
	})
}

// userAgent is an agent whose instructions name the user in its dependencies.
func userAgent() *ai.Agent[userDeps, string] {
	agent := ai.NewAgent[userDeps, string](echoModel())
	agent.AddInstructionsFunc(func(_ context.Context, rc *ai.RunContext[userDeps]) (string, error) {
		return "user=" + rc.Deps.User, nil
	})
	return agent
}

func unreachableModel() (model *fakes.FunctionModel, called *atomic.Bool) {
	called = new(atomic.Bool)
	model = fakes.NewFunctionModel(func(
		context.Context, []ai.ModelMessage, ai.ModelRequestParams,
	) (*ai.ModelResponse, error) {
		called.Store(true)
		return textResponse("unreachable"), nil
	})
	return model, called
}

// gatedModel answers once release is closed, or when its context is canceled.
func gatedModel(answer string) (model *fakes.FunctionModel, release chan<- struct{}) {
	gate := make(chan struct{})
	model = fakes.NewFunctionModel(func(
		ctx context.Context, _ []ai.ModelMessage, _ ai.ModelRequestParams,
	) (*ai.ModelResponse, error) {
		select {
		case <-gate:
		case <-ctx.Done():
		}
		return textResponse(answer), nil
	})
	return model, gate
}

// slowAgent needs longer to answer than the heartbeat intervals of the tests.
func slowAgent() *ai.Agent[struct{}, string] {
	return ai.NewAgent[struct{}, string](fakes.NewFunctionModel(func(
		ctx context.Context, _ []ai.ModelMessage, _ ai.ModelRequestParams,
	) (*ai.ModelResponse, error) {
		select {
		case <-time.After(250 * time.Millisecond):
		case <-ctx.Done():
		}
		return textResponse("done"), nil
	}))
}

type errorLog struct {
	mu   sync.Mutex
	last error
}

func (l *errorLog) config() fiber.Config {
	return fiber.Config{ErrorHandler: func(c fiber.Ctx, err error) error {
		l.mu.Lock()
		l.last = err
		l.mu.Unlock()
		return fiber.DefaultErrorHandler(c, err)
	}}
}

func (l *errorLog) err() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.last
}

func newApp(path string, handler fiber.Handler, config ...fiber.Config) *fiber.App {
	app := fiber.New(config...)
	app.Post(path, handler)
	return app
}

func send(t *testing.T, app *fiber.App, request *http.Request, config ...fiber.TestConfig) (*http.Response, string) {
	t.Helper()
	if len(config) == 0 {
		config = []fiber.TestConfig{testConfig}
	}
	response, err := app.Test(request, config...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = response.Body.Close() })
	content, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return response, string(content)
}

// newRequest builds a request, without a content type when contentType is empty.
func newRequest(method, target, contentType, body string) *http.Request {
	request := httptest.NewRequest(method, target, strings.NewReader(body))
	if contentType != "" {
		request.Header.Set(fiber.HeaderContentType, contentType)
	}
	return request
}

func do(
	t *testing.T, app *fiber.App, method, target, contentType, body string, config ...fiber.TestConfig,
) (*http.Response, string) {
	t.Helper()
	return send(t, app, newRequest(method, target, contentType, body), config...)
}

func post(t *testing.T, app *fiber.App, target, body string) (*http.Response, string) {
	t.Helper()
	return do(t, app, fiber.MethodPost, target, fiber.MIMEApplicationJSON, body)
}

// concurrently posts as user-N from 16 goroutines and returns the bodies by N, without touching t there.
func concurrently(t *testing.T, app *fiber.App, target, body string) []string {
	t.Helper()
	const requests = 16
	var (
		group  sync.WaitGroup
		bodies = make([]string, requests)
		errs   = make([]error, requests)
	)
	for i := range requests {
		group.Go(func() {
			request := newRequest(fiber.MethodPost, fmt.Sprintf("%s?user=user-%d", target, i), fiber.MIMEApplicationJSON, body)
			response, err := app.Test(request, testConfig)
			if err != nil {
				errs[i] = err
				return
			}
			defer func() { _ = response.Body.Close() }()
			content, err := io.ReadAll(response.Body)
			bodies[i], errs[i] = string(content), err
		})
	}
	group.Wait()
	for i := range requests {
		require.NoError(t, errs[i])
	}
	return bodies
}

// sseRecord is one record of a server-sent events stream.
type sseRecord struct {
	// Data is the data lines of the record, joined by a newline.
	Data string

	// Heartbeat is true for a record without data lines, such as a comment line.
	Heartbeat bool
}

// sseReader reads the records of a server-sent events stream one at a time.
type sseReader struct{ scanner *bufio.Scanner }

func newSSEReader(stream io.Reader) *sseReader {
	scanner := bufio.NewScanner(stream)
	scanner.Buffer(make([]byte, 0, 64<<10), math.MaxInt)
	return &sseReader{scanner: scanner}
}

// Next returns the next record, or false at the end or on an error (see Err).
func (r *sseReader) Next() (sseRecord, bool) {
	var (
		data  []string
		lines int
	)
	for r.scanner.Scan() {
		line := r.scanner.Text()
		if line == "" {
			if lines == 0 {
				continue
			}
			return sseRecord{Data: strings.Join(data, "\n"), Heartbeat: len(data) == 0}, true
		}
		lines++
		// Field parsing follows the server-sent events format.
		if name, value, _ := strings.Cut(line, ":"); name == "data" {
			data = append(data, strings.TrimPrefix(value, " "))
		}
	}
	return sseRecord{}, false
}

// NextData is Next for the data of the records that have any, skipping heartbeats.
func (r *sseReader) NextData() (string, bool) {
	for {
		record, ok := r.Next()
		if !ok {
			return "", false
		}
		if !record.Heartbeat {
			return record.Data, true
		}
	}
}

// Err returns the error that ended the stream, if any.
func (r *sseReader) Err() error { return r.scanner.Err() }

// readAGUIEvents decodes the events in the body of an AG-UI response, and fails the
// test on an error.
func readAGUIEvents(t testing.TB, body io.Reader) []agui.Event {
	t.Helper()

	reader := newSSEReader(body)
	var events []agui.Event
	for data, ok := reader.NextData(); ok; data, ok = reader.NextData() {
		var event agui.Event
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			t.Fatalf("decode AG-UI event %q: %v", data, err)
		}
		events = append(events, event)
	}
	if err := reader.Err(); err != nil {
		t.Fatalf("read the stream: %v", err)
	}
	return events
}

// aguiText joins the text of the messages in events.
func aguiText(events []agui.Event) string {
	var text strings.Builder
	for _, event := range events {
		if event.Type == agui.EventTextMessageContent {
			delta, _ := event.Delta.(string)
			text.WriteString(delta)
		}
	}
	return text.String()
}

// readVercelChunks decodes the chunks in the body of a Vercel AI response; done
// reports whether [DONE] ended it. It fails the test on an error.
func readVercelChunks(t testing.TB, body io.Reader) (chunks []vercel.Chunk, done bool) {
	t.Helper()

	reader := newSSEReader(body)
	for data, ok := reader.NextData(); ok; data, ok = reader.NextData() {
		if done {
			t.Fatalf("chunk after [DONE]: %s", data)
		}
		if data == "[DONE]" {
			done = true
			continue
		}
		var chunk vercel.Chunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			t.Fatalf("decode Vercel AI chunk %q: %v", data, err)
		}
		chunks = append(chunks, chunk)
	}
	if err := reader.Err(); err != nil {
		t.Fatalf("read the stream: %v", err)
	}
	return chunks, done
}

// vercelText joins the text of the chunks.
func vercelText(chunks []vercel.Chunk) string {
	var text strings.Builder
	for _, chunk := range chunks {
		if chunk.Type == vercel.ChunkTextDelta {
			text.WriteString(chunk.Delta)
		}
	}
	return text.String()
}

func parseSSE(body string) (data []string, heartbeats int) {
	reader := newSSEReader(strings.NewReader(body))
	for record, ok := reader.Next(); ok; record, ok = reader.Next() {
		if record.Heartbeat {
			heartbeats++
			continue
		}
		data = append(data, record.Data)
	}
	return data, heartbeats
}

func aguiEvents(t *testing.T, body string) []agui.Event {
	t.Helper()
	return readAGUIEvents(t, strings.NewReader(body))
}

// vercelChunks decodes the chunks of a body, and reports whether [DONE] ended it.
func vercelChunks(t *testing.T, body string) ([]vercel.Chunk, bool) {
	t.Helper()
	return readVercelChunks(t, strings.NewReader(body))
}

// aguiFailure returns the message of the RUN_ERROR event that ends the stream.
func aguiFailure(t *testing.T, body string) string {
	t.Helper()
	events := aguiEvents(t, body)
	require.NotEmpty(t, events)
	last := events[len(events)-1]
	require.Equal(t, agui.EventRunError, last.Type)
	return last.Message
}

// vercelFailure returns the message of the error chunk that ends the stream before [DONE].
func vercelFailure(t *testing.T, body string) string {
	t.Helper()
	chunks, done := vercelChunks(t, body)
	require.True(t, done, "the error chunk is followed by [DONE]")
	require.NotEmpty(t, chunks)
	last := chunks[len(chunks)-1]
	require.Equal(t, vercel.ChunkError, last.Type)
	return last.ErrorText
}

// tellError sends the client the error itself, so that tests can tell failures apart.
func tellError(err error) string { return err.Error() }

func drain(reader *sseReader) []string {
	var rest []string
	for data, ok := reader.NextData(); ok; data, ok = reader.NextData() {
		rest = append(rest, data)
	}
	return rest
}

// timeoutCases are Timeout values of Run and MCP, and the deadline of the run, 0 for none.
var timeoutCases = []struct {
	name          string
	timeout, want time.Duration
}{
	{name: "unset is five minutes", want: 5 * time.Minute},
	{name: "a negative value turns it off", timeout: -time.Second},
	{name: "a positive value is used as it is", timeout: 30 * time.Second, want: 30 * time.Second},
}

// adapterLimits are the request limits that the adapter configs of both protocols have.
type adapterLimits struct {
	MaxRequestBytes         int64
	AllowedContentTypes     []string
	DisableContentTypeCheck bool
}

func (l adapterLimits) agui() agui.Config {
	return agui.Config{
		MaxRequestBytes: l.MaxRequestBytes, AllowedContentTypes: l.AllowedContentTypes,
		DisableContentTypeCheck: l.DisableContentTypeCheck,
	}
}

func (l adapterLimits) vercel() vercel.Config {
	return vercel.Config{
		MaxRequestBytes: l.MaxRequestBytes, AllowedContentTypes: l.AllowedContentTypes,
		DisableContentTypeCheck: l.DisableContentTypeCheck,
	}
}

// streamConfig is the config of a streaming handler of either protocol.
type streamConfig[Deps any] = StreamConfig[Deps, adapterLimits]

// withAdapter turns a streamConfig into the config of a protocol.
func withAdapter[Deps, A any](c streamConfig[Deps], adapter A) StreamConfig[Deps, A] {
	return StreamConfig[Deps, A]{
		Next: c.Next, Deps: c.Deps, RunOptions: c.RunOptions, ErrorMessage: c.ErrorMessage,
		OnClose: c.OnClose, OnRunEnd: c.OnRunEnd, Adapter: adapter, Timeout: c.Timeout,
		HeartbeatInterval: c.HeartbeatInterval, DisableHeartbeat: c.DisableHeartbeat,
		CancelOnShutdown: c.CancelOnShutdown,
	}
}

// streamProtocol is the streaming handler of one protocol, and how its stream reads.
type streamProtocol[Deps any] struct {
	name, path, body string
	rejected         map[string]string // requests that the adapter rejects, by what is wrong with them
	encodeError      string
	startRecord      string
	endRecord        string
	errorRecord      string
	uiMessageStream  string // the x-vercel-ai-ui-message-stream header
	timeoutReason    string
	records          int // the data records of a run that answers with text
	handler          func(*ai.Agent[Deps, string], streamConfig[Deps]) fiber.Handler
	reference        func(*ai.Agent[Deps, string], adapterLimits) http.Handler // the net/http handler of pydantic-ai-go
	text, failure    func(t *testing.T, body string) string
	completed        func(t *testing.T, body string)
	canceled         func(t *testing.T, body string) (reason string)
}

func streamProtocols[Deps any]() []streamProtocol[Deps] {
	var deps Deps
	return []streamProtocol[Deps]{
		{
			name: "AG-UI", path: "/agui", body: aguiBody,
			rejected: map[string]string{
				"no user message":       `{"threadId":"thread-1","runId":"run-1","messages":[]}`,
				"a tool without a name": `{"threadId":"thread-1","runId":"run-1","messages":[{"id":"user-1","role":"user","content":"Hello"}],"tools":[{"name":""}]}`,
			},
			encodeError: "encode AG-UI event", startRecord: `"type":"RUN_STARTED"`,
			endRecord: `"type":"RUN_FINISHED"`, errorRecord: `"type":"RUN_ERROR"`, records: 5,
			handler: func(agent *ai.Agent[Deps, string], c streamConfig[Deps]) fiber.Handler {
				return AGUI(agent, withAdapter(c, c.Adapter.agui()))
			},
			reference: func(agent *ai.Agent[Deps, string], l adapterLimits) http.Handler {
				return agui.NewAdapter(agent, l.agui()).Handler(deps)
			},
			text:    func(t *testing.T, body string) string { return aguiText(aguiEvents(t, body)) },
			failure: aguiFailure,
			completed: func(t *testing.T, body string) {
				outcome := aguiFinish(t, body).Outcome
				require.NotNil(t, outcome, "the client was told that the run completed")
				require.Equal(t, "success", outcome.Type)
			},
			canceled: func(t *testing.T, body string) string {
				require.Nil(t, aguiFinish(t, body).Outcome, "a canceled run has no outcome")
				return ""
			},
		},
		{
			name: "Vercel", path: "/chat", body: vercelBody,
			rejected: map[string]string{
				"no user message":       `{"trigger":"submit-message","id":"chat-1","messages":[]}`,
				"no chat id":            `{"trigger":"submit-message","messages":[{"id":"user-1","role":"user","parts":[{"type":"text","text":"Hello"}]}]}`,
				"an empty chat id":      `{"trigger":"submit-message","id":"","messages":[{"id":"user-1","role":"user","parts":[{"type":"text","text":"Hello"}]}]}`,
				"a chat id of a number": `{"trigger":"submit-message","id":7,"messages":[{"id":"user-1","role":"user","parts":[{"type":"text","text":"Hello"}]}]}`,
				"a file without a URL":  `{"trigger":"submit-message","id":"chat-1","messages":[{"id":"user-1","role":"user","parts":[{"type":"file","mediaType":"image/png","url":""}]}]}`,
			},
			encodeError: "encode Vercel AI chunk", startRecord: `"type":"start"`,
			endRecord: "[DONE]", errorRecord: `"type":"error"`, records: 8,
			uiMessageStream: "v1", timeoutReason: "The agent run timed out.",
			handler: func(agent *ai.Agent[Deps, string], c streamConfig[Deps]) fiber.Handler {
				return Vercel(agent, withAdapter(c, c.Adapter.vercel()))
			},
			reference: func(agent *ai.Agent[Deps, string], l adapterLimits) http.Handler {
				return vercel.NewAdapter(agent, l.vercel()).Handler(deps)
			},
			text: func(t *testing.T, body string) string {
				chunks, done := vercelChunks(t, body)
				require.True(t, done, "the stream ends with [DONE]")
				return vercelText(chunks)
			},
			failure: vercelFailure,
			completed: func(t *testing.T, body string) {
				require.Equal(t, vercel.ChunkFinish, vercelEnd(t, body).Type, "the client was told that the run completed")
			},
			canceled: func(t *testing.T, body string) string {
				end := vercelEnd(t, body)
				require.Equal(t, vercel.ChunkAbort, end.Type)
				return end.Reason
			},
		},
	}
}

// aguiFinish returns the RUN_FINISHED event that ends the stream.
func aguiFinish(t *testing.T, body string) agui.Event {
	t.Helper()
	events := aguiEvents(t, body)
	require.NotEmpty(t, events)
	last := events[len(events)-1]
	require.Equal(t, agui.EventRunFinished, last.Type, body)
	return last
}

// vercelEnd returns the chunk that ends the stream, which [DONE] follows.
func vercelEnd(t *testing.T, body string) vercel.Chunk {
	t.Helper()
	chunks, done := vercelChunks(t, body)
	require.True(t, done, "the stream ends with [DONE]")
	require.NotEmpty(t, chunks)
	return chunks[len(chunks)-1]
}

// streamingModel streams a text of deltas chunks, one event each, as a provider does.
type streamingModel struct{ deltas int }

func (streamingModel) Name() string { return "streaming-benchmark" }

func (m streamingModel) Request(context.Context, []ai.ModelMessage, ai.ModelRequestParams) (*ai.ModelResponse, error) {
	return textResponse(strings.Repeat("token ", m.deltas)), nil
}

func (m streamingModel) StreamRequest(
	context.Context, []ai.ModelMessage, ai.ModelRequestParams,
) (iter.Seq2[ai.ModelStreamEvent, error], error) {
	return func(yield func(ai.ModelStreamEvent, error) bool) {
		for range m.deltas {
			if !yield(ai.TextDeltaEvent{Delta: "token "}, nil) {
				return
			}
		}
		yield(ai.FinishEvent{Usage: ai.Usage{Requests: 1}}, nil)
	}, nil
}

// serve runs one request through handler without a server, and reads the response.
func serve(b *testing.B, handler fasthttp.RequestHandler, path, body string) {
	b.Helper()

	ctx := new(fasthttp.RequestCtx)
	ctx.Request.Header.SetMethod(fiber.MethodPost)
	ctx.Request.SetRequestURI(path)
	ctx.Request.Header.SetContentType(fiber.MIMEApplicationJSON)
	ctx.Request.SetBodyString(body)
	handler(ctx)
	if len(ctx.Response.Body()) == 0 { // reads the stream
		b.Fatal("empty response")
	}
}

// observeTimeout is how long a test waits for something in the background.
const observeTimeout = 5 * time.Second

// receive waits for a value from channel or fails the test.
func receive[T any](t testing.TB, channel <-chan T, what string) T {
	t.Helper()
	return receiveWithin(t, channel, what, observeTimeout)
}

func receiveWithin[T any](t testing.TB, channel <-chan T, what string, timeout time.Duration) T {
	t.Helper()
	select {
	case value := <-channel:
		return value
	case <-time.After(timeout):
	}
	t.Fatalf("timed out waiting for %s", what)
	var zero T
	return zero
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureLog sends the log to the returned buffer; the test must not be parallel.
func captureLog(t testing.TB) *syncBuffer {
	t.Helper()

	logs := new(syncBuffer)
	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return logs
}

func answeringModel(text string) *fakes.FunctionModel {
	return fakes.NewFunctionModel(func(context.Context, []ai.ModelMessage, ai.ModelRequestParams) (*ai.ModelResponse, error) {
		return &ai.ModelResponse{Parts: []ai.ResponsePart{ai.TextPart{Content: text}}}, nil
	})
}

func failingModel(err error) *fakes.FunctionModel {
	return fakes.NewFunctionModel(func(context.Context, []ai.ModelMessage, ai.ModelRequestParams) (*ai.ModelResponse, error) {
		return nil, err
	})
}

func panickingModel(value any) *fakes.FunctionModel {
	return fakes.NewFunctionModel(func(context.Context, []ai.ModelMessage, ai.ModelRequestParams) (*ai.ModelResponse, error) {
		panic(value)
	})
}

// blockingModel waits for its context: started is closed when it is called, and canceled gets the cause.
func blockingModel() (model *fakes.FunctionModel, started <-chan struct{}, canceled <-chan error) {
	startedCh := make(chan struct{})
	canceledCh := make(chan error, 1)
	var once sync.Once
	model = fakes.NewFunctionModel(func(
		ctx context.Context, _ []ai.ModelMessage, _ ai.ModelRequestParams,
	) (*ai.ModelResponse, error) {
		once.Do(func() { close(startedCh) })
		<-ctx.Done()
		select {
		case canceledCh <- context.Cause(ctx):
		default:
		}
		return nil, ctx.Err()
	})
	return model, startedCh, canceledCh
}

// runDeadline is the time left to the deadline of a model call, or Set false.
type runDeadline struct {
	Left time.Duration
	Set  bool
}

// Require fails the test unless the deadline is want away; zero means none.
func (d runDeadline) Require(t testing.TB, want time.Duration) {
	t.Helper()
	switch {
	case want == 0 && d.Set:
		t.Fatalf("the context has a deadline in %v, want none", d.Left)
	case want != 0 && !d.Set:
		t.Fatalf("the context has no deadline, want one in %v", want)
	case want != 0 && (d.Left > want || d.Left <= want-observeTimeout):
		t.Fatalf("the deadline is in %v, want about %v", d.Left, want)
	}
}

// deadlineProbe answers "ok" and sends the deadline of its context.
func deadlineProbe() (model *fakes.FunctionModel, deadlines <-chan runDeadline) {
	seen := make(chan runDeadline, 1)
	model = fakes.NewFunctionModel(func(
		ctx context.Context, _ []ai.ModelMessage, _ ai.ModelRequestParams,
	) (*ai.ModelResponse, error) {
		deadline, set := ctx.Deadline()
		seen <- runDeadline{Left: time.Until(deadline), Set: set}
		return &ai.ModelResponse{Parts: []ai.ResponsePart{ai.TextPart{Content: "ok"}}}, nil
	})
	return model, seen
}

// toolCallsModel asks for one call of each named tool at once, then answers "done".
func toolCallsModel(names ...string) *fakes.FunctionModel {
	return fakes.NewFunctionModel(func(
		_ context.Context, messages []ai.ModelMessage, _ ai.ModelRequestParams,
	) (*ai.ModelResponse, error) {
		for _, message := range messages {
			if _, ok := message.(ai.ModelResponse); ok {
				return &ai.ModelResponse{Parts: []ai.ResponsePart{ai.TextPart{Content: "done"}}}, nil
			}
		}
		parts := make([]ai.ResponsePart, len(names))
		for i, name := range names {
			parts[i] = ai.ToolCallPart{ToolName: name, Args: json.RawMessage(`{}`), ToolCallID: fmt.Sprintf("call-%d", i)}
		}
		return &ai.ModelResponse{Parts: parts}, nil
	})
}

// concurrentAgent calls the named tools together: "explode" and "aftershock"
// (after a cancel) panic, "waiting" waits for its context, "fine" returns.
func concurrentAgent(names ...string) *ai.Agent[struct{}, string] {
	agent := ai.NewAgent[struct{}, string](toolCallsModel(names...))
	ai.AddSimpleTool(agent, "explode", func(context.Context, struct{}) (string, error) {
		time.Sleep(20 * time.Millisecond) // lets "waiting" start first
		panic("kaboom in explode")
	})
	ai.AddSimpleTool(agent, "aftershock", func(ctx context.Context, _ struct{}) (string, error) {
		<-ctx.Done()
		panic("kaboom in aftershock")
	})
	ai.AddSimpleTool(agent, "waiting", func(ctx context.Context, _ struct{}) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	})
	ai.AddSimpleTool(agent, "fine", func(context.Context, struct{}) (string, error) {
		return "ok", nil
	})
	return agent
}

func withoutTimestamps(events []agui.Event) []agui.Event {
	for i := range events {
		events[i].Timestamp = 0
	}
	return events
}

func Test_AGUI_StreamsRun(t *testing.T) {
	t.Parallel()

	app := newApp("/agui", AGUI(ai.NewAgent[struct{}, string](fakes.NewTestModel())))

	resp, body := post(t, app, "/agui", aguiBody)
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Equal(t, fiber.MIMETextEventStream, resp.Header.Get(fiber.HeaderContentType))
	require.Equal(t, "no-cache", resp.Header.Get(fiber.HeaderCacheControl))
	require.Equal(t, "no", resp.Header.Get("X-Accel-Buffering"))
	require.Empty(t, resp.Header.Get("x-vercel-ai-ui-message-stream"))

	events := aguiEvents(t, body)
	types := make([]agui.EventType, len(events))
	for i, event := range events {
		types[i] = event.Type
	}
	require.Equal(t, []agui.EventType{
		agui.EventRunStarted,
		agui.EventTextMessageStart,
		agui.EventTextMessageContent,
		agui.EventTextMessageEnd,
		agui.EventRunFinished,
	}, types)
	require.Equal(t, "thread-1", events[0].ThreadID)
	require.Equal(t, "run-1", events[0].RunID)
	require.Equal(t, "success (no tool calls)", aguiText(events))
}

func Test_AGUI_MatchesNetHTTPHandler(t *testing.T) {
	t.Parallel()

	agent := weatherAgent()

	// The handler of pydantic-ai-go is the reference for the wire format.
	recorder := httptest.NewRecorder()
	request := newRequest(fiber.MethodPost, "/", fiber.MIMEApplicationJSON, aguiBody)
	agui.NewAdapter(agent, agui.Config{}).Handler(struct{}{}).ServeHTTP(recorder, request)
	want := withoutTimestamps(aguiEvents(t, recorder.Body.String()))
	require.Greater(t, len(want), 5)

	_, body := post(t, newApp("/agui", AGUI(agent)), "/agui", aguiBody)
	got := withoutTimestamps(aguiEvents(t, body))

	require.Equal(t, want, got)
	var tools int
	for _, event := range got {
		if event.Type == agui.EventToolCallResult {
			tools++
		}
	}
	require.Equal(t, 1, tools, "the tool call should have run")
}

func Test_Stream_Deps(t *testing.T) {
	t.Parallel()

	for _, protocol := range streamProtocols[userDeps]() {
		t.Run(protocol.name, func(t *testing.T) {
			t.Parallel()

			app := newApp(protocol.path, protocol.handler(userAgent(), streamConfig[userDeps]{Deps: userFromQuery}))
			for _, user := range []string{"alice", "bob"} {
				_, body := post(t, app, protocol.path+"?user="+user, protocol.body)
				require.Equal(t, "user="+user, protocol.text(t, body))
			}
			for i, body := range concurrently(t, app, protocol.path, protocol.body) {
				require.Equal(t, fmt.Sprintf("user=user-%d", i), protocol.text(t, body))
			}

			t.Run("zero value without Deps", func(t *testing.T) {
				t.Parallel()
				app := newApp(protocol.path, protocol.handler(userAgent(), streamConfig[userDeps]{}))
				_, body := post(t, app, protocol.path, protocol.body)
				require.Equal(t, "user=", protocol.text(t, body))
			})
		})
	}
}

func Test_Stream_DepsError(t *testing.T) {
	t.Parallel()

	for _, protocol := range streamProtocols[struct{}]() {
		t.Run(protocol.name, func(t *testing.T) {
			t.Parallel()

			model, called := unreachableModel()
			app := newApp(protocol.path, protocol.handler(ai.NewAgent[struct{}, string](model), streamConfig[struct{}]{
				Deps: func(fiber.Ctx) (struct{}, error) { return struct{}{}, fiber.ErrUnauthorized },
			}))

			resp, body := post(t, app, protocol.path, protocol.body)
			require.Equal(t, fiber.StatusUnauthorized, resp.StatusCode)
			require.NotContains(t, resp.Header.Get(fiber.HeaderContentType), "event-stream")
			require.Empty(t, resp.Header.Get("x-vercel-ai-ui-message-stream"))
			require.Equal(t, "Unauthorized", body)
			require.False(t, called.Load(), "the agent must not run for a rejected request")

			// A caller that is turned away does not get its payload parsed.
			resp, _ = post(t, app, protocol.path, "{")
			require.Equal(t, fiber.StatusUnauthorized, resp.StatusCode)
		})
	}
}

// The handlers answer a request that they or the adapter reject as the net/http handler
// of pydantic-ai-go does: with 400 and what is wrong. Deps ran for it, and nothing else.
func Test_Stream_ARejectedRequestStartsNothing(t *testing.T) {
	t.Parallel()

	for _, protocol := range streamProtocols[struct{}]() {
		bodies := maps.Clone(protocol.rejected)
		bodies["a body that does not decode"] = "{"
		for name, body := range bodies {
			t.Run(protocol.name+": "+name, func(t *testing.T) {
				t.Parallel()

				model, called := unreachableModel()
				var resolved, started, callbacks atomic.Int32
				agent := ai.NewAgent[struct{}, string](model, ai.WithCapabilities(ai.BeforeRunFunc(
					func(context.Context, *ai.RunInfo) error {
						started.Add(1)
						return nil
					},
				)))
				recorder := httptest.NewRecorder()
				request := newRequest(fiber.MethodPost, "/", fiber.MIMEApplicationJSON, body)
				protocol.reference(agent, adapterLimits{}).ServeHTTP(recorder, request)
				require.Equal(t, fiber.StatusBadRequest, recorder.Code, "the net/http handler of pydantic-ai-go")

				app := newApp(protocol.path, protocol.handler(agent, streamConfig[struct{}]{
					Deps: func(fiber.Ctx) (struct{}, error) {
						resolved.Add(1)
						return struct{}{}, nil
					},
					OnRunEnd: func(struct{}, *ai.RunInfo, error) { callbacks.Add(1) },
					OnClose:  func(struct{}, error) { callbacks.Add(1) },
				}))
				resp, reason := post(t, app, protocol.path, body)
				require.Equal(t, fiber.StatusBadRequest, resp.StatusCode)
				require.Equal(t, strings.TrimSpace(recorder.Body.String()), reason, "what is wrong with the request")
				require.NotContains(t, resp.Header.Get(fiber.HeaderContentType), "event-stream")
				require.Empty(t, resp.Header.Get("x-vercel-ai-ui-message-stream"), "no stream was started")
				require.EqualValues(t, 1, resolved.Load(), "Deps ran")
				require.Zero(t, callbacks.Load(), "neither OnRunEnd nor OnClose")
				require.Zero(t, started.Load(), "no run was started")
				require.False(t, called.Load(), "the agent must not run for a rejected request")
			})
		}
	}
}

// Checking a request takes the first item of a stream of the adapter and drops the
// stream, which must not start a run of its own.
func Test_Stream_ARequestStartsOneRun(t *testing.T) {
	t.Parallel()

	for _, protocol := range streamProtocols[struct{}]() {
		t.Run(protocol.name, func(t *testing.T) {
			t.Parallel()

			var started, requests atomic.Int32
			model := fakes.NewFunctionModel(func(
				context.Context, []ai.ModelMessage, ai.ModelRequestParams,
			) (*ai.ModelResponse, error) {
				requests.Add(1)
				return textResponse("done"), nil
			})
			agent := ai.NewAgent[struct{}, string](model, ai.WithCapabilities(ai.BeforeRunFunc(
				func(context.Context, *ai.RunInfo) error {
					started.Add(1)
					return nil
				},
			)))
			app := newApp(protocol.path, protocol.handler(agent, streamConfig[struct{}]{}))

			_, body := post(t, app, protocol.path, protocol.body)
			require.Equal(t, "done", protocol.text(t, body))
			require.EqualValues(t, 1, started.Load(), "runs")
			require.EqualValues(t, 1, requests.Load(), "model requests")
		})
	}
}

// endsLate is a request whose context ends as its stream is set up, as when the timeout
// middleware gives up on the request at that moment.
type endsLate struct {
	fiber.Ctx
	end context.CancelCauseFunc
}

func (c endsLate) SendStream(stream io.Reader, size ...int) error {
	err := c.Ctx.SendStream(stream, size...)
	c.end(context.DeadlineExceeded)
	return err
}

// The handler answers with an error status, so no stream ended, as for a context that ended before.
func Test_Stream_ARequestThatIsGivenUpOnWhileItsStreamIsSetUpGetsNeitherCallback(t *testing.T) {
	t.Parallel()

	for _, protocol := range streamProtocols[struct{}]() {
		t.Run(protocol.name, func(t *testing.T) {
			t.Parallel()

			model, called := unreachableModel()
			var callbacks atomic.Int32
			handler := protocol.handler(ai.NewAgent[struct{}, string](model), streamConfig[struct{}]{
				OnRunEnd: func(struct{}, *ai.RunInfo, error) { callbacks.Add(1) },
				OnClose:  func(struct{}, error) { callbacks.Add(1) },
			})
			app := newApp(protocol.path, func(c fiber.Ctx) error {
				ctx, end := context.WithCancelCause(c.Context())
				defer end(nil)
				c.SetContext(ctx)
				return handler(endsLate{Ctx: c, end: end})
			})

			resp, body := post(t, app, protocol.path, protocol.body)
			require.Equal(t, fiber.StatusGatewayTimeout, resp.StatusCode)
			require.Equal(t, "Gateway Timeout", body, "the kind of failure, and nothing of a stream")
			require.NotContains(t, resp.Header.Get(fiber.HeaderContentType), "event-stream")
			require.Empty(t, resp.Header.Get("x-vercel-ai-ui-message-stream"), "no stream was started")
			require.False(t, called.Load(), "the agent ran for a request that was given up on")
			require.Zero(t, callbacks.Load(), "no run and no stream, so none ended")
		})
	}
}

func Test_Stream_AReplacedResponseGetsBothCallbacks(t *testing.T) {
	t.Parallel()

	// What runs after the handler replaces its response before the stream starts.
	replacements := map[string]struct {
		after  func(c fiber.Ctx) error
		status int
	}{
		"a middleware":      {func(c fiber.Ctx) error { return c.SendString("replaced") }, fiber.StatusOK},
		"the error handler": {func(fiber.Ctx) error { return fiber.ErrForbidden }, fiber.StatusForbidden},
	}
	for name, replacement := range replacements {
		for _, protocol := range streamProtocols[struct{}]() {
			t.Run(protocol.name+": "+name, func(t *testing.T) {
				t.Parallel()

				model, called := unreachableModel()
				ends, closed := make(chan runEnd, 1), make(chan error, 1)
				app := fiber.New()
				app.Use(func(c fiber.Ctx) error {
					if err := c.Next(); err != nil {
						return err
					}
					return replacement.after(c)
				})
				app.Post(protocol.path, protocol.handler(ai.NewAgent[struct{}, string](model), streamConfig[struct{}]{
					OnRunEnd: func(_ struct{}, run *ai.RunInfo, err error) { ends <- runEnd{run: run, err: err} },
					OnClose:  func(_ struct{}, err error) { closed <- err },
				}))

				resp, body := post(t, app, protocol.path, protocol.body)
				require.Equal(t, replacement.status, resp.StatusCode)
				require.NotContains(t, body, "data:", "the stream was not sent")
				end := receive(t, ends, "OnRunEnd")
				require.Nil(t, end.run, "the run never started")
				require.ErrorIs(t, end.err, ai.ErrRunCancelled)
				require.ErrorIs(t, receive(t, closed, "OnClose"), ai.ErrRunCancelled)
				require.False(t, called.Load(), "the agent ran for a response that was replaced")
			})
		}
	}
}

func Test_Stream_RunOptionsAndContext(t *testing.T) {
	t.Parallel()

	for _, protocol := range streamProtocols[struct{}]() {
		t.Run(protocol.name, func(t *testing.T) {
			t.Parallel()

			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				c.SetContext(context.WithValue(c.Context(), ctxKey{}, "trace-1"))
				return c.Next()
			})
			app.Post(protocol.path, protocol.handler(ai.NewAgent[struct{}, string](echoModel()), streamConfig[struct{}]{
				RunOptions: func(c fiber.Ctx) ([]ai.RunOption, error) {
					if c.Query("deny") != "" {
						return nil, fiber.ErrForbidden
					}
					return []ai.RunOption{ai.WithRunInstructions("from-options")}, nil
				},
			}))

			_, body := post(t, app, protocol.path, protocol.body)
			require.Equal(t, "from-options|trace-1", protocol.text(t, body))

			resp, _ := post(t, app, protocol.path+"?deny=1", protocol.body)
			require.Equal(t, fiber.StatusForbidden, resp.StatusCode)
		})
	}
}

// The README shows how RunOptions choose the model of a run per request.
func Test_RunOptions_ChooseTheModelPerRequest(t *testing.T) {
	t.Parallel()

	agent := ai.NewAgent[struct{}, string](answeringModel("the model of the agent"))
	pro := ai.WithRunModel(answeringModel("the model of the plan"))
	choose := func(c fiber.Ctx) ([]ai.RunOption, error) {
		if c.Get("X-Plan") == "pro" {
			return []ai.RunOption{pro}, nil
		}
		return nil, nil
	}

	app := fiber.New()
	app.Post("/agui", AGUI(agent, AGUIConfig[struct{}]{RunOptions: choose}))
	app.Post("/chat", Vercel(agent, VercelConfig[struct{}]{RunOptions: choose}))
	app.Post("/ask", Run(agent, RunConfig[struct{}, string]{RunOptions: choose}))

	for _, plan := range []struct{ header, answer string }{
		{"", "the model of the agent"},
		{"pro", "the model of the plan"},
	} {
		body := func(path, content string) string {
			request := newRequest(fiber.MethodPost, path, fiber.MIMEApplicationJSON, content)
			request.Header.Set("X-Plan", plan.header)
			_, text := send(t, app, request)
			return text
		}

		require.Equal(t, plan.answer, aguiText(aguiEvents(t, body("/agui", aguiBody))), "AG-UI")
		chunks, _ := vercelChunks(t, body("/chat", vercelBody))
		require.Equal(t, plan.answer, vercelText(chunks), "Vercel")
		require.Contains(t, body("/ask", runBody), plan.answer, "Run")
	}
}

func Test_Stream_AgentError(t *testing.T) {
	t.Parallel()

	secret := errors.New("provider rejected the key sk-secret")
	agent := ai.NewAgent[struct{}, string](failingModel(secret))

	for _, protocol := range streamProtocols[struct{}]() {
		t.Run(protocol.name, func(t *testing.T) {
			t.Parallel()

			t.Run("tells the client the kind of failure, and OnClose the error", func(t *testing.T) {
				t.Parallel()
				closed := make(chan error, 1)
				handler := protocol.handler(agent, streamConfig[struct{}]{OnClose: func(_ struct{}, err error) { closed <- err }})

				resp, body := post(t, newApp(protocol.path, handler), protocol.path, protocol.body)
				require.Equal(t, fiber.StatusOK, resp.StatusCode, "the status is sent before the run starts")
				require.Equal(t, "Internal Server Error", protocol.failure(t, body))
				require.NotContains(t, body, "sk-secret", "the error of the provider must not reach the client")
				require.ErrorIs(t, receive(t, closed, "OnClose"), secret)
			})

			t.Run("ErrorMessage replaces the message", func(t *testing.T) {
				t.Parallel()
				closed := make(chan error, 1)
				handler := protocol.handler(agent, streamConfig[struct{}]{
					ErrorMessage: func(error) string { return "the model failed" },
					OnClose:      func(_ struct{}, err error) { closed <- err },
				})

				_, body := post(t, newApp(protocol.path, handler), protocol.path, protocol.body)
				require.Equal(t, "the model failed", protocol.failure(t, body))
				require.NotContains(t, body, "sk-secret")
				require.ErrorIs(t, receive(t, closed, "OnClose"), secret, "OnClose still receives the original error")
			})

			t.Run("ErrorMessage can send the error itself", func(t *testing.T) {
				t.Parallel()
				handler := protocol.handler(agent, streamConfig[struct{}]{ErrorMessage: tellError})

				_, body := post(t, newApp(protocol.path, handler), protocol.path, protocol.body)
				require.Contains(t, protocol.failure(t, body), "sk-secret")
			})
		})
	}
}

func Test_Stream_EventThatCannotBeEncoded(t *testing.T) {
	t.Parallel()

	for _, protocol := range streamProtocols[struct{}]() {
		t.Run(protocol.name, func(t *testing.T) {
			t.Parallel()

			t.Run("ends the stream with an error", func(t *testing.T) {
				t.Parallel()
				closed := make(chan error, 1)
				handler := protocol.handler(progressAgent(), streamConfig[struct{}]{OnClose: func(_ struct{}, err error) { closed <- err }})

				resp, body := post(t, newApp(protocol.path, handler), protocol.path, protocol.body)
				require.Equal(t, fiber.StatusOK, resp.StatusCode)
				require.Equal(t, "Internal Server Error", protocol.failure(t, body))
				err := receive(t, closed, "OnClose")
				require.ErrorContains(t, err, protocol.encodeError)
				require.ErrorContains(t, err, "cannot encode the payload")
			})

			t.Run("ErrorMessage replaces the message", func(t *testing.T) {
				t.Parallel()
				handler := protocol.handler(progressAgent(), streamConfig[struct{}]{
					ErrorMessage: func(error) string { return "the run failed" },
				})

				_, body := post(t, newApp(protocol.path, handler), protocol.path, protocol.body)
				require.Equal(t, "the run failed", protocol.failure(t, body))
			})
		})
	}
}

func Test_Stream_OnCloseReceivesTheDeps(t *testing.T) {
	t.Parallel()

	for _, protocol := range streamProtocols[userDeps]() {
		t.Run(protocol.name, func(t *testing.T) {
			t.Parallel()

			closed := make(chan closeEvent, 1)
			handler := protocol.handler(userAgent(), streamConfig[userDeps]{
				Deps:    userFromQuery,
				OnClose: func(deps userDeps, err error) { closed <- closeEvent{deps: deps, err: err} },
			})

			post(t, newApp(protocol.path, handler), protocol.path+"?user=alice", protocol.body)
			event := receive(t, closed, "OnClose")
			require.NoError(t, event.err)
			require.Equal(t, userDeps{User: "alice"}, event.deps)
		})
	}
}

func Test_Stream_Timeout(t *testing.T) {
	t.Parallel()

	for _, protocol := range streamProtocols[struct{}]() {
		t.Run(protocol.name, func(t *testing.T) {
			t.Parallel()

			model, _, canceled := blockingModel()
			closed := make(chan error, 1)
			handler := protocol.handler(ai.NewAgent[struct{}, string](model), streamConfig[struct{}]{
				Timeout: 100 * time.Millisecond,
				OnClose: func(_ struct{}, err error) { closed <- err },
			})

			resp, body := post(t, newApp(protocol.path, handler), protocol.path, protocol.body)
			require.Equal(t, fiber.StatusOK, resp.StatusCode)
			require.Equal(t, protocol.timeoutReason, protocol.canceled(t, body), "the adapter tells a timeout from a cancellation")
			require.ErrorIs(t, receive(t, canceled, "the cancellation of the model call"), context.DeadlineExceeded)
			require.ErrorIs(t, receive(t, closed, "OnClose"), context.DeadlineExceeded)
		})
	}
}

func Test_Stream_Heartbeat(t *testing.T) {
	t.Parallel()

	for _, protocol := range streamProtocols[struct{}]() {
		t.Run(protocol.name, func(t *testing.T) {
			t.Parallel()

			config := streamConfig[struct{}]{HeartbeatInterval: 30 * time.Millisecond}

			_, body := post(t, newApp(protocol.path, protocol.handler(slowAgent(), config)), protocol.path, protocol.body)
			data, heartbeats := parseSSE(body)
			// sse opens every stream with an empty comment, which reads as one heartbeat.
			require.Greater(t, heartbeats, 1, "an idle stream should carry heartbeat comments")
			require.Equal(t, "done", protocol.text(t, body))
			require.Len(t, data, protocol.records)

			config.DisableHeartbeat = true
			_, body = post(t, newApp(protocol.path, protocol.handler(slowAgent(), config)), protocol.path, protocol.body)
			_, heartbeats = parseSSE(body)
			require.Equal(t, 1, heartbeats, "only the comment that opens the stream")
		})
	}
}

func Test_Stream_Panics(t *testing.T) {
	t.Parallel()

	agent := ai.NewAgent[struct{}, string](fakes.NewTestModel())
	for _, protocol := range streamProtocols[struct{}]() {
		require.Panics(t, func() { protocol.handler(nil, streamConfig[struct{}]{}) }, protocol.name)
		require.Panics(t, func() {
			protocol.handler(agent, streamConfig[struct{}]{Adapter: adapterLimits{MaxRequestBytes: -1}})
		}, protocol.name)
	}
	require.Panics(t, func() {
		AGUI(agent, AGUIConfig[struct{}]{Adapter: agui.Config{Version: "not-a-version"}})
	})
	require.Panics(t, func() {
		Vercel(agent, VercelConfig[struct{}]{Adapter: vercel.Config{SDKVersion: 4}})
	})
	// An invalid sanitization fails here, and no longer every request.
	sanitization := ai.MessageSanitizationOptions{AllowedFileURLSchemes: []string{"not a scheme"}}
	require.Panics(t, func() {
		AGUI(agent, AGUIConfig[struct{}]{Adapter: agui.Config{Sanitization: sanitization}})
	})
	require.Panics(t, func() {
		Vercel(agent, VercelConfig[struct{}]{Adapter: vercel.Config{Sanitization: sanitization}})
	})
}

func Test_AGUI_ToolsSeeTheRequestContextAndItsCancellation(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	seen := make(chan any, 1)
	canceled := make(chan error, 1)
	agent := ai.NewAgent[struct{}, string](fakes.NewTestModel())
	ai.AddSimpleTool(agent, "slow", func(ctx context.Context, _ struct{}) (string, error) {
		seen <- ctx.Value(ctxKey{})
		close(started)
		<-ctx.Done()
		canceled <- context.Cause(ctx)
		return "", ctx.Err()
	})

	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.SetContext(context.WithValue(c.Context(), ctxKey{}, "trace-1"))
		return c.Next()
	})
	app.Post("/agui", AGUI(agent, AGUIConfig[struct{}]{
		HeartbeatInterval: 20 * time.Millisecond,
	}))

	response, closeConnection := openStream(t, listen(t, app)+"/agui", aguiBody)
	_, ok := newSSEReader(response.Body).NextData()
	require.True(t, ok)
	receive(t, started, "the tool call")
	closeConnection()

	require.Equal(t, "trace-1", receive(t, seen, "the context value in the tool"))
	require.ErrorIs(t, receive(t, canceled, "the cancellation of the tool call"), context.Canceled)
}

// receiverDeps are given the state of an AG-UI request, as agui.RunInputReceiver has it.
type receiverDeps struct {
	inputs *[]agui.ForwardedInput
	err    error
}

func (d receiverDeps) SetAGUIRunInput(input agui.ForwardedInput) error {
	*d.inputs = append(*d.inputs, input)
	return d.err
}

// refusesOnce refuses the first input that it is given, as deps do that check a request once.
type refusesOnce struct{ once *sync.Once }

func (d refusesOnce) SetAGUIRunInput(agui.ForwardedInput) (err error) {
	d.once.Do(func() { err = fiber.ErrForbidden })
	return err
}

func Test_AGUI_DepsThatReceiveTheInput(t *testing.T) {
	t.Parallel()

	const body = `{"threadId":"thread-1","runId":"run-1","state":{"count":1},"messages":[{"id":"user-1","role":"user","content":"Hello"}]}`

	t.Run("receive it when the request is checked, and again for the run", func(t *testing.T) {
		t.Parallel()

		var inputs []agui.ForwardedInput
		agent := ai.NewAgent[receiverDeps, string](toolCallsModel("report"))
		ai.AddTool(agent, "report", func(_ context.Context, rc *ai.RunContext[receiverDeps], _ struct{}) (string, error) {
			last := (*rc.Deps.inputs)[len(*rc.Deps.inputs)-1]
			return "ok", last.Events.EmitCustom("state", last.State)
		})
		app := newApp("/agui", AGUI(agent, AGUIConfig[receiverDeps]{
			Deps: func(fiber.Ctx) (receiverDeps, error) { return receiverDeps{inputs: &inputs}, nil },
		}))

		_, stream := post(t, app, "/agui", body)
		require.Len(t, inputs, 2)
		// The run sends the events of the input that it was given last.
		var state any
		for _, event := range aguiEvents(t, stream) {
			if event.Type == agui.EventCustom && event.Name == "state" {
				state = event.Value
			}
		}
		require.Equal(t, map[string]any{"count": float64(1)}, state, stream)
	})

	t.Run("fail the run with their error, not the request", func(t *testing.T) {
		t.Parallel()

		var inputs []agui.ForwardedInput
		refused := errors.New("no state for this user")
		model, called := unreachableModel()
		ends := make(chan runEnd, 1)
		app := newApp("/agui", AGUI(ai.NewAgent[receiverDeps, string](model), AGUIConfig[receiverDeps]{
			Deps:     func(fiber.Ctx) (receiverDeps, error) { return receiverDeps{inputs: &inputs, err: refused}, nil },
			OnRunEnd: func(_ receiverDeps, run *ai.RunInfo, err error) { ends <- runEnd{run: run, err: err} },
		}))

		resp, stream := post(t, app, "/agui", body)
		require.Equal(t, fiber.StatusOK, resp.StatusCode)
		require.Equal(t, "Internal Server Error", aguiFailure(t, stream))
		end := receive(t, ends, "OnRunEnd")
		require.ErrorIs(t, end.err, refused)
		require.Nil(t, end.run, "the agent did not start the run")
		require.False(t, called.Load())
	})

	t.Run("are not given it again once they refused it", func(t *testing.T) {
		t.Parallel()

		model, called := unreachableModel()
		app := newApp("/agui", AGUI(ai.NewAgent[refusesOnce, string](model), AGUIConfig[refusesOnce]{
			Deps: func(fiber.Ctx) (refusesOnce, error) { return refusesOnce{once: new(sync.Once)}, nil },
		}))

		_, stream := post(t, app, "/agui", body)
		require.Equal(t, "Forbidden", aguiFailure(t, stream))
		require.False(t, called.Load(), "the agent ran for an input that its deps refused")
	})
}

func Test_AGUI_APanicWhileTheRequestIsCheckedEndsTheStreamWithAnError(t *testing.T) {
	// Not parallel: captureLog replaces the global log.
	logs := captureLog(t)

	var calls atomic.Int32
	model, called := unreachableModel()
	closed := make(chan error, 1)
	app := newApp("/agui", AGUI(ai.NewAgent[panickingReceiver, string](model), AGUIConfig[panickingReceiver]{
		Deps:    func(fiber.Ctx) (panickingReceiver, error) { return panickingReceiver{calls: &calls}, nil },
		OnClose: func(_ panickingReceiver, err error) { closed <- err },
	}))

	// The request is checked on the goroutine of the handler, where the panic would go on
	// to the app, and end the process of one without the recover middleware.
	resp, body := post(t, app, "/agui", aguiBody)
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Equal(t, "Internal Server Error", aguiFailure(t, body))
	require.ErrorContains(t, receive(t, closed, "OnClose"), "panic in the run: bug in SetAGUIRunInput")
	require.EqualValues(t, 1, calls.Load(), "the run fails with the panic of the check")
	require.Equal(t, 1, strings.Count(logs.String(), "panic in the run: bug in SetAGUIRunInput"), "logged once")
	require.False(t, called.Load())
}

// panickingReceiver panics when it is given the input of an AG-UI request.
type panickingReceiver struct{ calls *atomic.Int32 }

func (d panickingReceiver) SetAGUIRunInput(agui.ForwardedInput) error {
	d.calls.Add(1)
	panic("bug in SetAGUIRunInput")
}

func Test_AGUI_UsesTheAppErrorHandler(t *testing.T) {
	t.Parallel()

	app := fiber.New(fiber.Config{
		ErrorHandler: func(c fiber.Ctx, err error) error {
			if fiberErr, ok := errors.AsType[*fiber.Error](err); ok {
				return c.Status(fiberErr.Code).JSON(fiber.Map{"error": fiberErr.Message})
			}
			return c.SendStatus(fiber.StatusInternalServerError)
		},
	})
	app.Post("/agui", AGUI(ai.NewAgent[struct{}, string](fakes.NewTestModel())))

	resp, body := do(t, app, fiber.MethodPost, "/agui", fiber.MIMETextPlain, aguiBody)
	require.Equal(t, fiber.StatusUnsupportedMediaType, resp.StatusCode)
	require.JSONEq(t, `{"error":"unsupported content type"}`, body)
}

func chunkTypes(chunks []vercel.Chunk) []vercel.ChunkType {
	types := make([]vercel.ChunkType, len(chunks))
	for i, chunk := range chunks {
		types[i] = chunk.Type
	}
	return types
}

func Test_Vercel_StreamsRun(t *testing.T) {
	t.Parallel()

	app := newApp("/chat", Vercel(ai.NewAgent[struct{}, string](fakes.NewTestModel())))

	resp, body := post(t, app, "/chat", vercelBody)
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Equal(t, fiber.MIMETextEventStream, resp.Header.Get(fiber.HeaderContentType))
	require.Equal(t, "no-cache", resp.Header.Get(fiber.HeaderCacheControl))
	require.Equal(t, "v1", resp.Header.Get("x-vercel-ai-ui-message-stream"))

	chunks, done := vercelChunks(t, body)
	require.True(t, done, "the stream must end with [DONE]")
	require.Equal(t, []vercel.ChunkType{
		vercel.ChunkStart,
		vercel.ChunkStartStep,
		vercel.ChunkTextStart,
		vercel.ChunkTextDelta,
		vercel.ChunkTextEnd,
		vercel.ChunkFinishStep,
		vercel.ChunkFinish,
	}, chunkTypes(chunks))
	require.Equal(t, "success (no tool calls)", vercelText(chunks))
	require.True(t, strings.HasSuffix(body, "data: [DONE]\n\n"))
}

func Test_Vercel_MatchesNetHTTPHandler(t *testing.T) {
	t.Parallel()

	agent := weatherAgent()
	config := vercel.Config{ServerMessageID: "message-1", SDKVersion: 6}

	recorder := httptest.NewRecorder()
	request := newRequest(fiber.MethodPost, "/", fiber.MIMEApplicationJSON, vercelBody)
	vercel.NewAdapter(agent, config).Handler(struct{}{}).ServeHTTP(recorder, request)
	want, wantDone := vercelChunks(t, recorder.Body.String())
	require.True(t, wantDone)
	require.Greater(t, len(want), 7)

	app := newApp("/chat", Vercel(agent, VercelConfig[struct{}]{Adapter: config}))
	_, body := post(t, app, "/chat", vercelBody)
	got, gotDone := vercelChunks(t, body)

	require.True(t, gotDone)
	require.Equal(t, want, got)
	require.Contains(t, chunkTypes(got), vercel.ChunkToolOutputAvailable, "the tool call should have run")
}

// requestCase is a request, and the status that both the net/http and the Fiber handlers answer.
type requestCase struct {
	name        string
	method      string
	contentType string
	body        string
	limits      adapterLimits
	status      int
}

func (c requestCase) request() *http.Request {
	return newRequest(c.method, "/", c.contentType, c.body)
}

// requestCases are the requests that the checks tell apart; valid is a complete request.
func requestCases(valid string) []requestCase {
	const (
		post = fiber.MethodPost
		json = fiber.MIMEApplicationJSON
	)
	return []requestCase{
		{name: "valid", method: post, contentType: json, body: valid, status: fiber.StatusOK},
		{name: "charset parameter", method: post, contentType: json + "; charset=utf-8", body: valid, status: fiber.StatusOK},
		{name: "upper case media type", method: post, contentType: "APPLICATION/JSON", body: valid, status: fiber.StatusOK},
		{name: "plain text", method: post, contentType: fiber.MIMETextPlain, body: valid, status: fiber.StatusUnsupportedMediaType},
		{name: "missing content type", method: post, body: valid, status: fiber.StatusUnsupportedMediaType},
		{name: "longer media type", method: post, contentType: "application/jsonp", body: valid, status: fiber.StatusUnsupportedMediaType},
		{name: "json patch", method: post, contentType: "application/json-patch+json", body: valid, status: fiber.StatusUnsupportedMediaType},
		{name: "form", method: post, contentType: fiber.MIMEApplicationForm, body: valid, status: fiber.StatusUnsupportedMediaType},
		{name: "malformed media type", method: post, contentType: "application/json x", body: valid, status: fiber.StatusUnsupportedMediaType},
		{name: "get", method: fiber.MethodGet, contentType: json, body: valid, status: fiber.StatusMethodNotAllowed},
		{name: "put", method: fiber.MethodPut, contentType: json, body: valid, status: fiber.StatusMethodNotAllowed},
		{name: "delete", method: fiber.MethodDelete, contentType: json, body: valid, status: fiber.StatusMethodNotAllowed},
		{name: "patch", method: fiber.MethodPatch, contentType: json, body: valid, status: fiber.StatusMethodNotAllowed},
		{name: "invalid json", method: post, contentType: json, body: "{", status: fiber.StatusBadRequest},
		{name: "empty body", method: post, contentType: json, status: fiber.StatusBadRequest},
		{name: "array", method: post, contentType: json, body: "[]", status: fiber.StatusBadRequest},
		{name: "string", method: post, contentType: json, body: `"text"`, status: fiber.StatusBadRequest},
		{
			name: "body at the limit", method: post, contentType: json,
			body: valid, limits: adapterLimits{MaxRequestBytes: int64(len(valid))}, status: fiber.StatusOK,
		},
		{
			name: "body above the limit", method: post, contentType: json,
			body: valid + " ", limits: adapterLimits{MaxRequestBytes: int64(len(valid))}, status: fiber.StatusRequestEntityTooLarge,
		},
		{
			name: "allowed content type", method: post, contentType: "application/x-json",
			body: valid, limits: adapterLimits{AllowedContentTypes: []string{"application/x-json"}}, status: fiber.StatusOK,
		},
		{
			name: "json missing from the allowed content types", method: post, contentType: json,
			body: valid, limits: adapterLimits{AllowedContentTypes: []string{"application/x-json"}}, status: fiber.StatusUnsupportedMediaType,
		},
		{
			name: "one of several allowed content types", method: post, contentType: "text/plain; charset=utf-8",
			body: valid, limits: adapterLimits{AllowedContentTypes: []string{"application/x-json", "text/plain"}}, status: fiber.StatusOK,
		},
		{
			name: "no content type is allowed", method: post, contentType: json,
			body: valid, limits: adapterLimits{AllowedContentTypes: []string{}}, status: fiber.StatusUnsupportedMediaType,
		},
		{
			name: "content type check disabled", method: post, contentType: fiber.MIMETextPlain,
			body: valid, limits: adapterLimits{DisableContentTypeCheck: true}, status: fiber.StatusOK,
		},
		{
			name: "content type check disabled without a content type", method: post,
			body: valid, limits: adapterLimits{DisableContentTypeCheck: true}, status: fiber.StatusOK,
		},
		{
			name: "content type check disabled keeps the method check", method: fiber.MethodGet,
			body: valid, limits: adapterLimits{DisableContentTypeCheck: true}, status: fiber.StatusMethodNotAllowed,
		},
	}
}

// checkRequests expects the same status from the net/http handler of pydantic-ai-go and the Fiber one.
func checkRequests(
	t *testing.T, valid string, reference func(requestCase) http.Handler, handler func(requestCase) fiber.Handler,
) {
	t.Helper()
	for _, test := range requestCases(valid) {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			recorder := httptest.NewRecorder()
			reference(test).ServeHTTP(recorder, test.request())
			require.Equal(t, test.status, recorder.Code, "the net/http handler of pydantic-ai-go")

			app := fiber.New()
			app.All("/", handler(test))
			resp, _ := send(t, app, test.request())
			require.Equal(t, test.status, resp.StatusCode, "the Fiber handler")

			if test.status == fiber.StatusMethodNotAllowed {
				require.Equal(t, fiber.MethodPost, recorder.Header().Get(fiber.HeaderAllow))
				require.Equal(t, fiber.MethodPost, resp.Header.Get(fiber.HeaderAllow))
			}
		})
	}
}

func Test_Stream_RequestChecksMatchTheNetHTTPHandler(t *testing.T) {
	t.Parallel()

	agent := ai.NewAgent[struct{}, string](fakes.NewTestModel())
	for _, protocol := range streamProtocols[struct{}]() {
		t.Run(protocol.name, func(t *testing.T) {
			t.Parallel()
			checkRequests(t, protocol.body,
				func(c requestCase) http.Handler { return protocol.reference(agent, c.limits) },
				func(c requestCase) fiber.Handler {
					return protocol.handler(agent, streamConfig[struct{}]{Adapter: c.limits})
				},
			)
		})
	}
}

// checkEncodedBodies expects encoded bodies to be turned away before Deps runs.
func checkEncodedBodies(t *testing.T, app *fiber.App, path, body string, resolved *atomic.Int32) {
	t.Helper()

	status := func(encoding string) int {
		request := newRequest(fiber.MethodPost, path, fiber.MIMEApplicationJSON, body)
		request.Header.Set(fiber.HeaderContentEncoding, encoding)
		resp, _ := send(t, app, request)
		return resp.StatusCode
	}
	for _, encoding := range []string{"gzip", "br", "deflate", "zstd", "unknown", "identity, gzip", "identity,,gzip", "identitz", "identit"} {
		require.Equal(t, fiber.StatusUnsupportedMediaType, status(encoding), encoding)
	}
	// The encodings can be listed over several lines of the header.
	request := newRequest(fiber.MethodPost, path, fiber.MIMEApplicationJSON, body)
	request.Header[fiber.HeaderContentEncoding] = []string{fiber.StrIdentity, "gzip"}
	resp, _ := send(t, app, request)
	require.Equal(t, fiber.StatusUnsupportedMediaType, resp.StatusCode, "identity and gzip on two lines")
	require.Zero(t, resolved.Load(), "Deps must not run for a body that is not read")

	// The header is a list, whose empty elements are ignored (RFC 9110 Section 5.6.1.2).
	accepted := []string{"identity", "Identity", "IDENTITY", "idENTITy", "identity, identity", "identity,", ", ,identity", ","}
	for _, encoding := range accepted {
		require.Equal(t, fiber.StatusOK, status(encoding), encoding)
	}
	require.EqualValues(t, len(accepted), resolved.Load())
}

func Test_Stream_RejectsEncodedBodiesBeforeResolvingDeps(t *testing.T) {
	t.Parallel()

	for _, protocol := range streamProtocols[struct{}]() {
		t.Run(protocol.name, func(t *testing.T) {
			t.Parallel()

			var resolved atomic.Int32
			app := newApp(protocol.path, protocol.handler(ai.NewAgent[struct{}, string](fakes.NewTestModel()), streamConfig[struct{}]{
				Deps: func(fiber.Ctx) (struct{}, error) {
					resolved.Add(1)
					return struct{}{}, nil
				},
			}))
			checkEncodedBodies(t, app, protocol.path, protocol.body, &resolved)
		})
	}
}

// A peer can write a header name in lower case, as HTTP/2 does, and an app can keep it.
func Test_RejectsEncodedBodiesWhateverTheSpellingOfTheHeader(t *testing.T) {
	t.Parallel()

	agent := ai.NewAgent[struct{}, string](fakes.NewTestModel())
	tests := []struct {
		name    string
		path    string
		body    string
		handler fiber.Handler
	}{
		{"AG-UI", "/agui", aguiBody, AGUI(agent)},
		{"Vercel", "/chat", vercelBody, Vercel(agent)},
		{"Run", "/ask", runBody, Run(agent)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			app := newApp(test.path, test.handler, fiber.Config{DisableHeaderNormalizing: true})
			status := func(header http.Header) int {
				request := newRequest(fiber.MethodPost, test.path, fiber.MIMEApplicationJSON, test.body)
				maps.Copy(request.Header, header) // not Set, which writes the canonical spelling
				resp, _ := send(t, app, request)
				return resp.StatusCode
			}

			for _, name := range []string{"Content-Encoding", "content-encoding", "CONTENT-ENCODING"} {
				require.Equal(t, fiber.StatusUnsupportedMediaType, status(http.Header{name: {"gzip"}}), name)
			}
			require.Equal(t, fiber.StatusUnsupportedMediaType,
				status(http.Header{"Content-Encoding": {"identity"}, "content-encoding": {"gzip"}}))
			require.Equal(t, fiber.StatusUnsupportedMediaType,
				status(http.Header{"content-encoding": {"identity"}, "Content-Encoding": {"gzip"}}))

			require.Equal(t, fiber.StatusOK, status(http.Header{"content-encoding": {"identity"}}))
			require.Equal(t, fiber.StatusOK, status(http.Header{"content-encoding": {""}}))
		})
	}
}

func Test_RejectsLongIDs(t *testing.T) {
	t.Parallel()

	agent := ai.NewAgent[struct{}, string](fakes.NewTestModel())
	aguiLimit := func(limit int) fiber.Handler { return AGUI(agent, AGUIConfig[struct{}]{MaxIDBytes: limit}) }
	for name, test := range map[string]struct {
		body    string
		handler func(limit int) fiber.Handler
	}{
		"AG-UI threadId": {strings.Replace(aguiBody, "thread-1", "%s", 1), aguiLimit},
		"AG-UI runId":    {strings.Replace(aguiBody, "run-1", "%s", 1), aguiLimit},
		"Vercel id": {strings.Replace(vercelBody, "chat-1", "%s", 1), func(limit int) fiber.Handler {
			return Vercel(agent, VercelConfig[struct{}]{MaxIDBytes: limit})
		}},
		"Run conversation_id": {`{"prompt":"Hello","conversation_id":"%s"}`, func(limit int) fiber.Handler {
			return Run(agent, RunConfig[struct{}, string]{MaxIDBytes: limit})
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			status := func(limit int, id string) int {
				resp, _ := post(t, newApp("/", test.handler(limit)), "/", fmt.Sprintf(test.body, id))
				return resp.StatusCode
			}
			require.Equal(t, fiber.StatusOK, status(0, strings.Repeat("a", 256)))
			require.Equal(t, fiber.StatusBadRequest, status(0, strings.Repeat("a", 257)))
			// The decoded ID counts, which has three bytes for each invalid one.
			require.Equal(t, fiber.StatusBadRequest, status(0, strings.Repeat("\xff", 86)))
			require.Equal(t, fiber.StatusOK, status(300, strings.Repeat("a", 300)))
			require.Panics(t, func() { test.handler(-1) })
		})
	}
}

func Test_RejectsTooManyArrayElements(t *testing.T) {
	t.Parallel()

	const (
		// The arrays of this request have three elements without those of the first message.
		vercelWith = `{"trigger":"submit-message","id":"chat-1","messages":[{"id":"1","role":"assistant",%s},` +
			`{"id":"2","role":"user","parts":[{"type":"text","text":"Hello, you, there"}]}]}`
		// What an earlier run left pending is JSON in a string of the metadata, with JSON in a string again.
		// The list of entries has one element, and that of the messages in the entry %s.
		pending  = `"metadata":{"pydantic_ai_go_pending_messages":"[{\"enqueue_id\":\"1\",\"priority\":\"asap\",\"messages\":\"%s\"}]"}`
		enqueued = `"parts":[{"type":"data-enqueued-messages","data":{"messages":[{"id":"3","role":"assistant",%s}]}}]`
		message  = `[{\\\"kind\\\":\\\"request\\\",\\\"parts\\\":[{\\\"part_kind\\\":\\\"user-prompt\\\",\\\"content\\\":\\\"a, b, c, d, e, f, g\\\"}]}]`
	)
	agent := ai.NewAgent[struct{}, string](fakes.NewTestModel())
	handlers := map[string]fiber.Handler{
		"/agui": AGUI(agent, AGUIConfig[struct{}]{MaxArrayElements: 8}),
		"/chat": Vercel(agent, VercelConfig[struct{}]{MaxArrayElements: 8}),
		"/mcp":  MCP(agent),
	}
	for name, test := range map[string]struct {
		path, body string
		status     int
	}{
		"AG-UI, at the limit": {"/agui", strings.Replace(aguiBody, "{", `{"state":["[,,,,]",{},0,1,2,3],`, 1), fiber.StatusOK},
		"AG-UI, above it":     {"/agui", strings.Replace(aguiBody, "{", `{"state":[0,1,2,3,4,5,6,7],`, 1), fiber.StatusRequestEntityTooLarge},
		"Vercel, at the limit": {"/chat", fmt.Sprintf(vercelWith,
			`"parts":[{"type":"text"},{"type":"text"},{"type":"text"},{"type":"text"},{"type":"text"}]`), fiber.StatusOK},
		"Vercel, above it": {"/chat", fmt.Sprintf(vercelWith,
			`"parts":[{"type":"text"},{"type":"text"},{"type":"text"},{"type":"text"},{"type":"text"},{"type":"text"}]`), fiber.StatusRequestEntityTooLarge},
		"Vercel, pending, with commas in the text":    {"/chat", fmt.Sprintf(vercelWith, fmt.Sprintf(pending, message)), fiber.StatusOK},
		"Vercel, pending, at the limit with the body": {"/chat", fmt.Sprintf(vercelWith, fmt.Sprintf(pending, `[0,1,2,3]`)), fiber.StatusOK},
		"Vercel, pending, above it with the body":     {"/chat", fmt.Sprintf(vercelWith, fmt.Sprintf(pending, `[0,1,2,3,4]`)), fiber.StatusRequestEntityTooLarge},
		"Vercel, pending, with escaped commas":        {"/chat", fmt.Sprintf(vercelWith, fmt.Sprintf(pending, `[0\\u002c1\\u002c2\\u002c3\\u002c4]`)), fiber.StatusRequestEntityTooLarge},
		"Vercel, enqueued, with commas in the text": {"/chat", fmt.Sprintf(vercelWith, fmt.Sprintf(enqueued,
			`"parts":[{"type":"text","text":"a, b, c, d, e, f, g, h, i, j"}]`)), fiber.StatusOK},
		"Vercel, enqueued, above it with the body": {"/chat", fmt.Sprintf(vercelWith, fmt.Sprintf(enqueued, fmt.Sprintf(pending, `[0,1,2]`))), fiber.StatusRequestEntityTooLarge},
		"MCP, above the default": {"/mcp", strings.Replace(callMessage, `"arguments"`,
			`"x":[0`+strings.Repeat(",0", 100_000)+`],"arguments"`, 1), fiber.StatusRequestEntityTooLarge},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// Above the BodyLimit, fasthttp streams the body, and the handler reads it.
			for _, config := range []fiber.Config{{}, {StreamRequestBody: true, BodyLimit: 1}} {
				resp, body := post(t, newApp(test.path, handlers[test.path], config), test.path, test.body)
				require.Equal(t, test.status, resp.StatusCode, body)
			}
		})
	}
	require.Panics(t, func() { Vercel(agent, VercelConfig[struct{}]{MaxArrayElements: -1}) })
}

func Test_arrayElements(t *testing.T) {
	t.Parallel()

	for body, want := range map[string]int{
		`{"a":1,"b":{"c":2,"d":3}}`:               0,
		` [1, 2, 3] `:                             3,
		`[[1,2],[{"a":3,"b":[4]}]]`:               6,
		`{"a":["[1,2]","\"[,","\\",{"b":",:,"}]}`: 4,
		`[{},[]]`: 4, // an empty object or array counts as one
		`"[1,2`:   0,
	} {
		require.Equal(t, want, arrayElements([]byte(body)), body)
	}
}

func Test_Next(t *testing.T) {
	t.Parallel()

	skip := func(c fiber.Ctx) bool { return c.Query("skip") == "1" }
	agent := ai.NewAgent[struct{}, string](fakes.NewTestModel())
	tests := []struct {
		name    string
		handler fiber.Handler
		body    string
		served  string // what the handler writes when it does not skip
	}{
		{"AGUI", AGUI(agent, AGUIConfig[struct{}]{Next: skip}), aguiBody, "RUN_FINISHED"},
		{"Vercel", Vercel(agent, VercelConfig[struct{}]{Next: skip}), vercelBody, "[DONE]"},
		{"Run", Run(agent, RunConfig[struct{}, string]{Next: skip}), runBody, `"output"`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			app := fiber.New()
			app.Post("/", test.handler, func(c fiber.Ctx) error { return c.SendString("skipped") })

			_, body := post(t, app, "/?skip=1", test.body)
			require.Equal(t, "skipped", body)

			_, body = post(t, app, "/", test.body)
			require.Contains(t, body, test.served)
		})
	}
}

// statusLine sends an incomplete request to addr and returns the status line of the answer.
func statusLine(t *testing.T, addr, request string) string {
	t.Helper()

	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	require.NoError(t, conn.SetDeadline(time.Now().Add(observeTimeout)))
	_, err = io.WriteString(conn, request)
	require.NoError(t, err)
	line, err := bufio.NewReader(conn).ReadString('\n')
	require.NoError(t, err, "the handler did not answer before the body was complete")
	return strings.TrimSpace(line)
}

// partialBody is more than the buffer after which fasthttp runs the handler of a streamed body.
const partialBody = 8000

// streamingApp serves handler with StreamRequestBody: a body above the BodyLimit is unread when it runs.
func streamingApp(handler fiber.Handler) *fiber.App {
	return newApp("/agui", handler, fiber.Config{StreamRequestBody: true, BodyLimit: 1 << 10})
}

func Test_AGUI_StreamedBodiesAreReadUpToTheLimitOnly(t *testing.T) {
	t.Parallel()

	handler := AGUI(ai.NewAgent[struct{}, string](fakes.NewTestModel()), AGUIConfig[struct{}]{
		Adapter: agui.Config{MaxRequestBytes: 1 << 10},
	})
	addr := strings.TrimPrefix(listen(t, streamingApp(handler)), "http://")
	const headers = "POST /agui HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\n"

	t.Run("declared length above the limit", func(t *testing.T) {
		t.Parallel()
		// Most of the body is announced and never sent: the answer must not wait for it.
		line := statusLine(t, addr, headers+"Content-Length: 1000000\r\n\r\n"+strings.Repeat("a", partialBody))
		require.Contains(t, line, "413")
	})

	t.Run("declared length above a limit that the body has not reached", func(t *testing.T) {
		t.Parallel()
		// Only the announced length is above the limit: the answer must not wait for the rest.
		large := AGUI(ai.NewAgent[struct{}, string](fakes.NewTestModel()), AGUIConfig[struct{}]{
			Adapter: agui.Config{MaxRequestBytes: 1 << 20},
		})
		line := statusLine(t, strings.TrimPrefix(listen(t, streamingApp(large)), "http://"),
			headers+"Content-Length: 5000000\r\n\r\n"+strings.Repeat("a", partialBody))
		require.Contains(t, line, "413")
	})

	t.Run("chunked above the limit", func(t *testing.T) {
		t.Parallel()
		// One chunk above the limit, and no end of the body.
		chunk := strings.Repeat("a", 4096)
		line := statusLine(t, addr, headers+"Transfer-Encoding: chunked\r\n\r\n"+strconv.FormatInt(int64(len(chunk)), 16)+"\r\n"+chunk+"\r\n")
		require.Contains(t, line, "413")
	})

	t.Run("a complete body above the limit", func(t *testing.T) {
		t.Parallel()
		// Larger than the limit of the handler, and than the BodyLimit of the app, so fasthttp streams it.
		padding := strings.Repeat(" ", 2<<10-len(aguiBody))
		body := aguiBody[:len(aguiBody)-1] + padding + "}"
		response, _ := openStream(t, "http://"+addr+"/agui", body)
		require.Equal(t, fiber.StatusRequestEntityTooLarge, response.StatusCode)
	})

	t.Run("a streamed body that fits", func(t *testing.T) {
		t.Parallel()
		app := newApp("/agui", AGUI(ai.NewAgent[struct{}, string](fakes.NewTestModel())),
			fiber.Config{StreamRequestBody: true, BodyLimit: 64})
		response, _ := openStream(t, listen(t, app)+"/agui", aguiBody)
		require.Equal(t, fiber.StatusOK, response.StatusCode)
		record, ok := newSSEReader(response.Body).NextData()
		require.True(t, ok)
		require.Contains(t, record, `"type":"RUN_STARTED"`)
	})
}

func Test_AGUI_StreamedBodiesWaitForDeps(t *testing.T) {
	t.Parallel()

	handler := AGUI(ai.NewAgent[struct{}, string](fakes.NewTestModel()), AGUIConfig[struct{}]{
		Deps: func(fiber.Ctx) (struct{}, error) { return struct{}{}, fiber.ErrUnauthorized },
	})
	addr := strings.TrimPrefix(listen(t, streamingApp(handler)), "http://")

	// The body is too large as well, but the caller is turned away first.
	line := statusLine(t, addr,
		"POST /agui HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: 1000000\r\n\r\n"+
			strings.Repeat("a", partialBody))
	require.Contains(t, line, "401")
}

func Test_AGUI_AStreamedBodyThatDoesNotArriveIsABadRequest(t *testing.T) {
	t.Parallel()

	failed := make(chan error, 1)
	app := newApp("/agui", AGUI(ai.NewAgent[struct{}, string](fakes.NewTestModel())), fiber.Config{
		StreamRequestBody: true,
		BodyLimit:         1 << 10,
		ReadTimeout:       300 * time.Millisecond,
		ErrorHandler: func(c fiber.Ctx, err error) error {
			failed <- err
			return fiber.DefaultErrorHandler(c, err)
		},
	})
	addr := strings.TrimPrefix(listen(t, app), "http://")
	const request = "POST /agui HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: 100000\r\n\r\n"

	tests := []struct {
		name    string
		leave   bool
		message string
	}{
		// Since fasthttp v1.85.0, a request stream that ends before its
		// Content-Length reports io.ErrUnexpectedEOF instead of io.EOF.
		{"the client leaves", true, "read request body"},
		{"the client stalls", false, "read request body"},
	}
	for _, test := range tests {
		// Not parallel: both requests report to the same error handler.
		t.Run(test.name, func(t *testing.T) {
			conn, err := net.Dial("tcp", addr)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			_, err = io.WriteString(conn, request+strings.Repeat("a", partialBody))
			require.NoError(t, err)
			if test.leave {
				require.NoError(t, conn.Close())
			}

			var failure *fiber.Error
			require.ErrorAs(t, receive(t, failed, "the error handler"), &failure)
			require.Equal(t, fiber.StatusBadRequest, failure.Code)
			require.Equal(t, test.message, failure.Message)
		})
	}
}

func Test_AGUI_ReleasesTheBufferOfLargeBodies(t *testing.T) {
	t.Parallel()

	bodyLength := func(body string, config fiber.Config) int {
		var length atomic.Int64
		app := fiber.New(config)
		app.Use(func(c fiber.Ctx) error {
			err := c.Next()
			length.Store(int64(len(c.Body())))
			return err
		})
		app.Post("/agui", AGUI(ai.NewAgent[struct{}, string](fakes.NewTestModel())))
		resp, _ := post(t, app, "/agui", body)
		require.Equal(t, fiber.StatusOK, resp.StatusCode)
		return int(length.Load())
	}

	large := aguiBody[:len(aguiBody)-len(`"Hello"}]}`)] + `"` + strings.Repeat("x", 100<<10) + `"}]}`
	require.Greater(t, len(large), 100<<10)
	for name, config := range map[string]fiber.Config{
		"buffered": {},
		// Above the BodyLimit, fasthttp streams the body, and the handler reads it.
		"streamed": {StreamRequestBody: true, BodyLimit: 64},
	} {
		// A small body stays where it is for the middleware that runs after the handler.
		require.Equal(t, len(aguiBody), bodyLength(aguiBody, config), name)
		// A large one is not kept for as long as the run takes.
		require.Zero(t, bodyLength(large, config), name)
	}
}

// The limit is checked against the body plus one byte, which must not overflow.
func Test_MaxRequestBytesOfMaxInt64(t *testing.T) {
	t.Parallel()

	agent := ai.NewAgent[struct{}, string](fakes.NewTestModel())
	for _, streamed := range []bool{false, true} {
		config := fiber.Config{StreamRequestBody: streamed}

		app := newApp("/agui", AGUI(agent, AGUIConfig[struct{}]{
			Adapter: agui.Config{MaxRequestBytes: math.MaxInt64},
		}), config)
		resp, _ := post(t, app, "/agui", aguiBody)
		require.Equal(t, fiber.StatusOK, resp.StatusCode, "AGUI, StreamRequestBody: %v", streamed)

		app = newApp("/ask", Run(agent, RunConfig[struct{}, string]{
			MaxRequestBytes: math.MaxInt64,
		}), config)
		resp, _ = post(t, app, "/ask", runBody)
		require.Equal(t, fiber.StatusOK, resp.StatusCode, "Run, StreamRequestBody: %v", streamed)
	}
}

func Test_AGUI_StringsFromTheRequestSurviveAClientThatLeft(t *testing.T) {
	// Not parallel: with one P, fasthttp hands the request of a client that left to the next.
	previous := runtime.GOMAXPROCS(1)
	t.Cleanup(func() { runtime.GOMAXPROCS(previous) })

	type observed struct{ user, requestID, tenant string }
	started := make(chan struct{}, 1)
	canceled := make(chan struct{})
	release := make(chan struct{})
	late := make(chan observed, 1)
	var request fiber.Ctx // kept by the dependencies, as a tool may keep it

	agent := ai.NewAgent[userDeps, string](fakes.NewTestModel())
	ai.AddTool(agent, "slow", func(ctx context.Context, rc *ai.RunContext[userDeps], _ struct{}) (string, error) {
		started <- struct{}{}
		go func() { // like many tools, this one does not stop when its context is canceled
			<-ctx.Done()
			close(canceled)
		}()
		<-release
		tenant, _ := request.Locals("tenant").(string)
		late <- observed{user: rc.Deps.User, requestID: requestid.FromContext(ctx), tenant: tenant}
		return "done", nil
	})

	app := fiber.New(fiber.Config{PassLocalsToContext: true})
	app.Use(requestid.New())
	app.Use(func(c fiber.Ctx) error {
		c.Locals("tenant", "tenant-A")
		return c.Next()
	})
	app.Post("/agui", AGUI(agent, AGUIConfig[userDeps]{
		HeartbeatInterval: 20 * time.Millisecond,
		Deps: func(c fiber.Ctx) (userDeps, error) {
			request = c
			// The string points into the request, and is not copied.
			return userDeps{User: c.Query("user")}, nil
		},
	}))
	app.Get("/other", func(c fiber.Ctx) error { return c.SendString(c.Query("user")) })
	base := listen(t, app)

	conn, err := net.Dial("tcp", strings.TrimPrefix(base, "http://"))
	require.NoError(t, err)
	_, err = fmt.Fprintf(conn, "POST /agui?user=AAAAAAAAAAAA HTTP/1.1\r\nHost: x\r\n"+
		"Content-Type: application/json\r\nX-Request-ID: request-A-0000000001\r\nContent-Length: %d\r\n\r\n%s",
		len(aguiBody), aguiBody)
	require.NoError(t, err)
	_, ok := newSSEReader(conn).NextData()
	require.True(t, ok)
	receive(t, started, "the tool call")
	require.NoError(t, conn.Close())
	receive(t, canceled, "the cancellation of the run") // the heartbeats fail and fasthttp gives up on the response

	// Other clients make fasthttp reuse what it can.
	for range 8 {
		request, err := http.NewRequest(http.MethodGet, base+"/other?user=BBBBBBBBBBBB", http.NoBody)
		require.NoError(t, err)
		request.Header.Set("X-Request-ID", "request-B-0000000001")
		response, err := http.DefaultClient.Do(request)
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, response.Body)
		require.NoError(t, response.Body.Close())
	}

	close(release)
	got := receive(t, late, "the tool")
	require.Equal(t, "AAAAAAAAAAAA", got.user, "the dependencies of the run")
	require.Equal(t, "request-A-0000000001", got.requestID, "the value of the middleware in the context of the run")
	require.Equal(t, "tenant-A", got.tenant, "the Locals of the request")
}

func Test_AGUI_APanicInOnCloseIsRecovered(t *testing.T) {
	// Not parallel: captureLog replaces the global log.
	logs := captureLog(t)

	called := make(chan struct{}, 2)
	handler := AGUI(ai.NewAgent[struct{}, string](fakes.NewTestModel()), AGUIConfig[struct{}]{
		OnClose: func(struct{}, error) {
			called <- struct{}{}
			panic("bug in OnClose")
		},
	})
	app := newApp("/agui", handler)

	for range 2 {
		resp, _ := post(t, app, "/agui", aguiBody)
		require.Equal(t, fiber.StatusOK, resp.StatusCode)
		receive(t, called, "OnClose")
	}
	require.Eventually(t, func() bool {
		return strings.Count(logs.String(), "panic in OnClose: bug in OnClose") == 2
	}, observeTimeout, 10*time.Millisecond, logs.String())
}

func Test_ARequestWithoutCallbacksLogsNothing(t *testing.T) {
	// Not parallel: captureLog replaces the global log.
	logs := captureLog(t)

	// A nil callback that was called would panic, which the handlers log.
	agent := ai.NewAgent[struct{}, string](answeringModel("hello"))
	for _, test := range []struct {
		name    string
		handler fiber.Handler
		body    string
	}{
		{"AGUI", AGUI(agent), aguiBody},
		{"Vercel", Vercel(agent), vercelBody},
		{"Run", Run(agent), runBody},
	} {
		t.Run(test.name, func(t *testing.T) {
			resp, _ := post(t, newApp("/", test.handler), "/", test.body)
			require.Equal(t, fiber.StatusOK, resp.StatusCode)
		})
	}
	require.Empty(t, logs.String())
}

// runBehindRecover serves agent with Run at /ask behind the recover middleware.
func runBehindRecover(agent *ai.Agent[struct{}, string]) (app *fiber.App, ends chan runEnd, recovered chan any) {
	ends, recovered = make(chan runEnd, 1), make(chan any, 1)
	app = fiber.New()
	app.Use(recoverer.New(recoverer.Config{PanicHandler: func(_ fiber.Ctx, r any) error {
		recovered <- r
		return fiber.ErrInternalServerError
	}}))
	app.Post("/ask", Run(agent, RunConfig[struct{}, string]{
		OnRunEnd: func(_ struct{}, run *ai.RunInfo, err error) { ends <- runEnd{run: run, err: err} },
	}))
	return app, ends, recovered
}

// requirePanicFails runs agent, which panics with value, and expects a failure that hides the value.
func requirePanicFails(t *testing.T, protocol streamProtocol[struct{}], agent *ai.Agent[struct{}, string], value string) {
	t.Helper()

	closed, ends := make(chan error, 1), make(chan runEnd, 1)
	handler := protocol.handler(agent, streamConfig[struct{}]{
		OnClose:  func(_ struct{}, err error) { closed <- err },
		OnRunEnd: func(_ struct{}, run *ai.RunInfo, err error) { ends <- runEnd{run: run, err: err} },
	})
	resp, body := post(t, newApp(protocol.path, handler), protocol.path, protocol.body)
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Equal(t, "Internal Server Error", protocol.failure(t, body))
	require.NotContains(t, body, value, "the value of the panic stays on the server")
	require.ErrorContains(t, receive(t, closed, "OnClose"), "panic in the run: "+value)
	end := receive(t, ends, "OnRunEnd")
	require.ErrorContains(t, end.err, "panic in the run: "+value)
	require.NotNil(t, end.run)

	var seen atomic.Value
	handler = protocol.handler(agent, streamConfig[struct{}]{ErrorMessage: func(err error) string {
		seen.Store(err.Error())
		return "the run failed"
	}})
	_, body = post(t, newApp(protocol.path, handler), protocol.path, protocol.body)
	require.Equal(t, "the run failed", protocol.failure(t, body))
	require.Equal(t, "Internal Server Error", seen.Load(), "ErrorMessage is not given the value of the panic")
}

// The run recovers a panic in a tool, and the handler one in the model.
func Test_APanicInTheRunEndsTheStreamWithAnError(t *testing.T) {
	// Not parallel, nor are the subtests: captureLog replaces the global log.
	logs := captureLog(t)

	for name, test := range map[string]struct {
		agent *ai.Agent[struct{}, string]
		value string
	}{
		"a tool":    {panicAgent(), "kaboom"},
		"the model": {ai.NewAgent[struct{}, string](panickingModel("model kaboom")), "model kaboom"},
	} {
		for _, protocol := range streamProtocols[struct{}]() {
			t.Run(protocol.name+": "+name, func(t *testing.T) { requirePanicFails(t, protocol, test.agent, test.value) })
		}
	}
	require.Contains(t, logs.String(), "panic in the run: kaboom")
	require.Contains(t, logs.String(), "panic in the run: model kaboom")
	require.Contains(t, logs.String(), "goroutine ", "the stack of the panic")
}

func Test_AGUI_RunOutlivesAMiddlewareThatCancelsTheRequestContext(t *testing.T) {
	t.Parallel()

	tests := map[string]func(app *fiber.App, handler fiber.Handler){
		"cancel when the handler returns": func(app *fiber.App, handler fiber.Handler) {
			app.Use(func(c fiber.Ctx) error {
				ctx, cancel := context.WithTimeout(context.WithValue(c.Context(), ctxKey{}, "trace-1"), time.Minute)
				defer cancel()
				c.SetContext(ctx)
				return c.Next()
			})
			app.Post("/agui", handler)
		},
		"timeout middleware": func(app *fiber.App, handler fiber.Handler) {
			app.Post("/agui", timeout.New(handler, timeout.Config{Timeout: time.Minute}))
		},
	}
	for name, register := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// The model answers once the handler and its middleware have returned.
			returned := make(chan struct{})
			agent := ai.NewAgent[struct{}, string](fakes.NewFunctionModel(func(
				ctx context.Context, _ []ai.ModelMessage, _ ai.ModelRequestParams,
			) (*ai.ModelResponse, error) {
				select {
				case <-returned:
				case <-ctx.Done():
				}
				return textResponse("done"), nil
			}))
			closed := make(chan error, 1)
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				defer close(returned)
				return c.Next()
			})
			register(app, AGUI(agent, AGUIConfig[struct{}]{
				OnClose: func(_ struct{}, err error) { closed <- err },
			}))

			resp, body := do(t, app, fiber.MethodPost, "/agui", fiber.MIMEApplicationJSON, aguiBody, fiber.TestConfig{Timeout: 3 * time.Second, FailOnTimeout: true})
			require.Equal(t, fiber.StatusOK, resp.StatusCode)
			events := aguiEvents(t, body)
			last := events[len(events)-1]
			require.Equal(t, agui.EventRunFinished, last.Type, body)
			require.NotNil(t, last.Outcome)
			require.Equal(t, "success", last.Outcome.Type)
			require.Equal(t, "done", aguiText(events))
			require.NoError(t, receive(t, closed, "OnClose"))
		})
	}
}

func Test_ARequestThatATimeoutMiddlewareGaveUpOnStartsNoRun(t *testing.T) {
	t.Parallel()

	slowDeps := func(c fiber.Ctx) (struct{}, error) {
		<-c.Context().Done()
		return struct{}{}, nil
	}
	tests := []struct {
		name    string
		path    string
		body    string
		headers map[string]string
		handle  func(agent *ai.Agent[struct{}, string]) fiber.Handler
	}{
		{
			name: "AG-UI", path: "/agui", body: aguiBody,
			handle: func(agent *ai.Agent[struct{}, string]) fiber.Handler {
				return AGUI(agent, AGUIConfig[struct{}]{Deps: slowDeps})
			},
		},
		{
			name: "Vercel", path: "/chat", body: vercelBody,
			handle: func(agent *ai.Agent[struct{}, string]) fiber.Handler {
				return Vercel(agent, VercelConfig[struct{}]{Deps: slowDeps})
			},
		},
		{
			name: "Run", path: "/run", body: runBody,
			handle: func(agent *ai.Agent[struct{}, string]) fiber.Handler {
				return Run(agent, RunConfig[struct{}, string]{Deps: slowDeps})
			},
		},
		{
			// A tool call does not see the cancellation of the request: only the check before the run stops it.
			name: "MCP", path: "/mcp", body: callMessage,
			headers: map[string]string{
				"Accept": "application/json, text/event-stream", "Mcp-Protocol-Version": "2026-07-28",
				"Mcp-Method": "tools/call", "Mcp-Name": "ask",
			},
			handle: func(agent *ai.Agent[struct{}, string]) fiber.Handler {
				return MCP(agent, MCPConfig[struct{}]{Deps: slowDeps})
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			model, called := unreachableModel()
			handler := test.handle(ai.NewAgent[struct{}, string](model))
			returned := make(chan error, 1)
			app := newApp(test.path, timeout.New(func(c fiber.Ctx) error {
				err := handler(c)
				returned <- err
				return err
			}, timeout.Config{Timeout: 10 * time.Millisecond}))

			// The middleware answered for the handler, so nobody would receive what a run produces.
			request := newRequest(fiber.MethodPost, test.path, fiber.MIMEApplicationJSON, test.body)
			for name, value := range test.headers {
				request.Header.Set(name, value)
			}
			resp, _ := send(t, app, request)
			require.Equal(t, fiber.StatusServiceUnavailable, resp.StatusCode)
			require.ErrorIs(t, receive(t, returned, "the handler"), context.DeadlineExceeded)
			require.False(t, called.Load(), "the agent ran for a request nobody waits for")
		})
	}
}

// A request whose context has ended is not run. Whoever still answers it, as a middleware
// that set a deadline of its own, tells the client the kind of failure, as Run does.
func Test_ARequestWhoseContextEndedIsAnsweredWithItsStatus(t *testing.T) {
	t.Parallel()

	ended := map[string]struct {
		end    func(ctx context.Context) (context.Context, context.CancelFunc)
		status int
		reason string
	}{
		"canceled": {
			end: func(ctx context.Context) (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(ctx)
				cancel()
				return ctx, cancel
			},
			status: fiber.StatusServiceUnavailable, reason: "Service Unavailable",
		},
		"past its deadline": {
			end: func(ctx context.Context) (context.Context, context.CancelFunc) {
				return context.WithDeadline(ctx, time.Now().Add(-time.Second))
			},
			status: fiber.StatusGatewayTimeout, reason: "Gateway Timeout",
		},
	}
	type onRunEnd = func(struct{}, *ai.RunInfo, error)
	handlers := map[string]struct {
		body   string
		handle func(agent *ai.Agent[struct{}, string], end onRunEnd) fiber.Handler
	}{
		"AG-UI": {aguiBody, func(agent *ai.Agent[struct{}, string], end onRunEnd) fiber.Handler {
			return AGUI(agent, AGUIConfig[struct{}]{
				OnRunEnd: end, OnClose: func(struct{}, error) { end(struct{}{}, nil, nil) },
			})
		}},
		"Vercel": {vercelBody, func(agent *ai.Agent[struct{}, string], end onRunEnd) fiber.Handler {
			return Vercel(agent, VercelConfig[struct{}]{
				OnRunEnd: end, OnClose: func(struct{}, error) { end(struct{}{}, nil, nil) },
			})
		}},
		"Run": {runBody, func(agent *ai.Agent[struct{}, string], end onRunEnd) fiber.Handler {
			return Run(agent, RunConfig[struct{}, string]{OnRunEnd: end})
		}},
		"MCP": {callMessage, func(agent *ai.Agent[struct{}, string], end onRunEnd) fiber.Handler {
			return MCP(agent, MCPConfig[struct{}]{OnRunEnd: end})
		}},
	}
	for name, handler := range handlers {
		for how, test := range ended {
			t.Run(name+": "+how, func(t *testing.T) {
				t.Parallel()

				model, called := unreachableModel()
				var callbacks atomic.Int32
				app := fiber.New()
				app.Use(func(c fiber.Ctx) error {
					ctx, cancel := test.end(c.Context())
					defer cancel()
					c.SetContext(ctx)
					return c.Next()
				})
				app.Post("/", handler.handle(ai.NewAgent[struct{}, string](model), func(struct{}, *ai.RunInfo, error) {
					callbacks.Add(1)
				}))

				resp, body := post(t, app, "/", handler.body)
				require.Equal(t, test.status, resp.StatusCode)
				require.Equal(t, test.reason, body, "the kind of failure, not the error of the context")
				require.NotContains(t, resp.Header.Get(fiber.HeaderContentType), "event-stream")
				require.Empty(t, resp.Header.Get("x-vercel-ai-ui-message-stream"), "no stream was started")
				require.False(t, called.Load(), "the agent ran for a request whose context had ended")
				require.Zero(t, callbacks.Load(), "no run and no stream, so none ended")
			})
		}
	}
}

// A request whose context ends while its body arrives starts no run either: every handler
// checks the context once it has read the body.
func Test_ARequestWhoseContextEndsWhileItsBodyArrivesStartsNoRun(t *testing.T) {
	t.Parallel()

	type handle = func(agent *ai.Agent[struct{}, string]) fiber.Handler
	handlers := map[string]struct {
		body    string
		headers map[string]string
		handle  handle
	}{
		"AG-UI":  {body: aguiBody, handle: func(agent *ai.Agent[struct{}, string]) fiber.Handler { return AGUI(agent) }},
		"Vercel": {body: vercelBody, handle: func(agent *ai.Agent[struct{}, string]) fiber.Handler { return Vercel(agent) }},
		"Run":    {body: runBody, handle: func(agent *ai.Agent[struct{}, string]) fiber.Handler { return Run(agent) }},
		"MCP": {
			body: callMessage,
			headers: map[string]string{
				"Accept": "application/json, text/event-stream", "Mcp-Protocol-Version": "2026-07-28",
				"Mcp-Method": "tools/call", "Mcp-Name": "ask",
			},
			handle: func(agent *ai.Agent[struct{}, string]) fiber.Handler { return MCP(agent) },
		},
	}
	for name, handler := range handlers {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			model, called := unreachableModel()
			var cancel context.CancelFunc
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				var ctx context.Context
				ctx, cancel = context.WithCancel(c.Context())
				defer cancel()
				c.SetContext(ctx)
				return c.Next()
			})
			app.Post("/", handler.handle(ai.NewAgent[struct{}, string](model)))

			// The body is streamed, and the middleware gives up on the request as the handler reads it.
			ctx := new(fasthttp.RequestCtx)
			ctx.Request.Header.SetMethod(fiber.MethodPost)
			ctx.Request.SetRequestURI("/")
			ctx.Request.Header.SetContentType(fiber.MIMEApplicationJSON)
			for name, value := range handler.headers {
				ctx.Request.Header.Set(name, value)
			}
			body := strings.NewReader(handler.body)
			ctx.Request.SetBodyStream(readFunc(func(p []byte) (int, error) {
				cancel()
				return body.Read(p)
			}), body.Len())
			app.Handler()(ctx)

			require.Equal(t, fiber.StatusServiceUnavailable, ctx.Response.StatusCode(), "%s", ctx.Response.Body())
			require.False(t, called.Load(), "the agent ran for a request whose context had ended")
		})
	}
}

// readFunc is an io.Reader that calls itself.
type readFunc func(p []byte) (int, error)

func (f readFunc) Read(p []byte) (int, error) { return f(p) }

// The sse middleware reports a write that failed when the handler of the stream returns
// no error: for a run that completed, a heartbeat that its client no longer took.
func Test_AWriteThatFailsAfterTheRunCompletedDoesNotFailTheStream(t *testing.T) {
	t.Parallel()

	closed := make(chan error, 1)
	cfg := &StreamConfig[struct{}, struct{}]{
		HeartbeatInterval: 20 * time.Millisecond,
		OnClose:           func(_ struct{}, err error) { closed <- err },
	}
	app := newApp("/", func(c fiber.Ctx) error {
		return serveTestStream(c, cfg, func(ctx context.Context, send func(data []byte) error) error {
			if err := send([]byte("the run completed")); err != nil {
				return err
			}
			<-ctx.Done() // a heartbeat failed: the client left
			return nil
		})
	})

	response, closeConnection := openStream(t, listen(t, app)+"/", "")
	_, ok := newSSEReader(response.Body).NextData()
	require.True(t, ok)
	closeConnection()
	require.NoError(t, receive(t, closed, "OnClose"))
}

func Test_AFailedRunTellsTheClientItsKind(t *testing.T) {
	t.Parallel()

	// The tool of the agent makes the run need a second model request.
	limited := func(fiber.Ctx) ([]ai.RunOption, error) {
		return []ai.RunOption{ai.WithRunUsageLimits(ai.UsageLimits{RequestLimit: 1})}, nil
	}

	for _, protocol := range streamProtocols[struct{}]() {
		t.Run(protocol.name, func(t *testing.T) {
			t.Parallel()
			closed := make(chan error, 1)
			handler := protocol.handler(weatherAgent(), streamConfig[struct{}]{
				RunOptions: limited,
				OnClose:    func(_ struct{}, err error) { closed <- err },
			})

			_, body := post(t, newApp(protocol.path, handler), protocol.path, protocol.body)
			require.Equal(t, "Too Many Requests", protocol.failure(t, body))
			require.ErrorIs(t, receive(t, closed, "OnClose"), ai.ErrUsageLimitExceeded)
		})
	}
	t.Run("MCP", func(t *testing.T) {
		t.Parallel()
		ends := make(chan error, 1)
		app := mcpApp(MCP(weatherAgent(), MCPConfig[struct{}]{
			RunOptions: limited,
			OnRunEnd:   func(_ struct{}, _ *ai.RunInfo, err error) { ends <- err },
		}))

		result := mcpAsk(t, mcpConnect(t, mcpServe(t, app), ""), "Hello")
		require.True(t, result.IsError)
		require.Equal(t, "Too Many Requests", mcpResultText(t, result))
		require.ErrorIs(t, receive(t, ends, "OnRunEnd"), ai.ErrUsageLimitExceeded)
	})
}

func Test_APanicInErrorMessageEndsTheStreamWithAnError(t *testing.T) {
	// Not parallel, nor are the subtests: captureLog replaces the global log.
	logs := captureLog(t)

	secret := errors.New("provider rejected the key sk-secret")
	errorMessage := func(error) string { panic("bug in ErrorMessage") }
	tests := map[string]struct {
		agent  func() *ai.Agent[struct{}, string]
		closed func(t *testing.T, err error)
	}{
		"a failed run": {
			agent:  func() *ai.Agent[struct{}, string] { return ai.NewAgent[struct{}, string](failingModel(secret)) },
			closed: func(t *testing.T, err error) { require.ErrorIs(t, err, secret) },
		},
		"a panic in the run": {
			agent:  panicAgent,
			closed: func(t *testing.T, err error) { require.ErrorContains(t, err, "panic in the run: kaboom") },
		},
		"an event that cannot be encoded": {
			agent:  progressAgent,
			closed: func(t *testing.T, err error) { require.ErrorContains(t, err, "cannot encode the payload") },
		},
	}
	for name, test := range tests {
		for _, protocol := range streamProtocols[struct{}]() {
			t.Run(protocol.name+": "+name, func(t *testing.T) {
				closed := make(chan error, 1)
				handler := protocol.handler(test.agent(), streamConfig[struct{}]{
					ErrorMessage: errorMessage,
					OnClose:      func(_ struct{}, err error) { closed <- err },
				})

				_, body := post(t, newApp(protocol.path, handler), protocol.path, protocol.body)
				require.Equal(t, "Internal Server Error", protocol.failure(t, body))
				require.NotContains(t, body, "sk-secret", "the client is not told what ErrorMessage hides")
				test.closed(t, receive(t, closed, "OnClose"))
			})
		}
	}
	require.Contains(t, logs.String(), "panic in ErrorMessage: bug in ErrorMessage")
}

type runEnd struct {
	deps userDeps
	run  *ai.RunInfo
	err  error
}

func Test_OnRunEnd_StreamingHandlers(t *testing.T) {
	t.Parallel()

	secret := errors.New("provider rejected the key sk-secret")

	for _, protocol := range streamProtocols[userDeps]() {
		t.Run(protocol.name, func(t *testing.T) {
			t.Parallel()

			run := func(t *testing.T, agent *ai.Agent[userDeps, string], body string) runEnd {
				t.Helper()
				ends := make(chan runEnd, 1)
				handler := protocol.handler(agent, streamConfig[userDeps]{
					Deps:     userFromQuery,
					OnRunEnd: func(deps userDeps, run *ai.RunInfo, err error) { ends <- runEnd{deps: deps, run: run, err: err} },
				})
				post(t, newApp(protocol.path, handler), protocol.path+"?user=alice", body)
				return receive(t, ends, "OnRunEnd")
			}

			t.Run("a completed run", func(t *testing.T) {
				t.Parallel()
				end := run(t, ai.NewAgent[userDeps, string](fakes.NewTestModel()), protocol.body)
				require.NoError(t, end.err)
				require.Equal(t, userDeps{User: "alice"}, end.deps)
				require.NotNil(t, end.run)
				require.NotEmpty(t, end.run.RunID)
				require.Positive(t, end.run.Usage().Requests, "the usage of the run")
				require.NotEmpty(t, end.run.Messages(), "the conversation of the run")
			})

			t.Run("a failed run", func(t *testing.T) {
				t.Parallel()
				end := run(t, ai.NewAgent[userDeps, string](failingModel(secret)), protocol.body)
				require.ErrorIs(t, end.err, secret)
				require.NotNil(t, end.run, "a run that failed was still started")
			})

			t.Run("before OnClose", func(t *testing.T) {
				t.Parallel()
				order := make(chan string, 2)
				handler := protocol.handler(ai.NewAgent[userDeps, string](fakes.NewTestModel()), streamConfig[userDeps]{
					OnRunEnd: func(userDeps, *ai.RunInfo, error) { order <- "OnRunEnd" },
					OnClose:  func(userDeps, error) { order <- "OnClose" },
				})
				post(t, newApp(protocol.path, handler), protocol.path, protocol.body)
				require.Equal(t, "OnRunEnd", receive(t, order, "the first callback"))
				require.Equal(t, "OnClose", receive(t, order, "the second callback"))
			})
		})
	}
}

func Test_OnRunEnd_APanicIsRecovered(t *testing.T) {
	// Not parallel: captureLog replaces the global log.
	logs := captureLog(t)

	closed := make(chan error, 1)
	handler := AGUI(ai.NewAgent[struct{}, string](fakes.NewTestModel()), AGUIConfig[struct{}]{
		OnRunEnd: func(struct{}, *ai.RunInfo, error) { panic("bug in OnRunEnd") },
		OnClose:  func(_ struct{}, err error) { closed <- err },
	})

	resp, _ := post(t, newApp("/agui", handler), "/agui", aguiBody)
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.NoError(t, receive(t, closed, "OnClose"), "the panic in OnRunEnd does not take OnClose with it")
	require.Contains(t, logs.String(), "panic in OnRunEnd: bug in OnRunEnd")

	app := newApp("/ask", Run(ai.NewAgent[struct{}, string](fakes.NewTestModel()), RunConfig[struct{}, string]{
		OnRunEnd: func(struct{}, *ai.RunInfo, error) { panic("bug in OnRunEnd of Run") },
	}))
	resp, body := post(t, app, "/ask", runBody)
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.True(t, strings.Contains(body, `"output"`))
	require.Contains(t, logs.String(), "panic in OnRunEnd: bug in OnRunEnd of Run")
}

// A capability of the agent fails these runs after they started, before the model is called.
func Test_OnRunEnd_ARunThatACapabilityOfTheAgentFailed(t *testing.T) {
	t.Parallel()

	blocked := errors.New("blocked by a capability")
	guarded := func(seen *atomic.Value) *ai.Agent[userDeps, string] {
		return ai.NewAgent[userDeps, string](fakes.NewTestModel(), ai.WithCapabilities(ai.BeforeRunFunc(
			func(_ context.Context, run *ai.RunInfo) error {
				seen.Store(run.RunID)
				return blocked
			},
		)))
	}

	for _, protocol := range streamProtocols[userDeps]() {
		t.Run(protocol.name, func(t *testing.T) {
			t.Parallel()

			var seen atomic.Value
			ends := make(chan runEnd, 1)
			handler := protocol.handler(guarded(&seen), streamConfig[userDeps]{
				OnRunEnd: func(deps userDeps, run *ai.RunInfo, err error) { ends <- runEnd{deps: deps, run: run, err: err} },
			})
			post(t, newApp(protocol.path, handler), protocol.path, protocol.body)

			end := receive(t, ends, "OnRunEnd")
			require.ErrorIs(t, end.err, blocked)
			require.NotNil(t, end.run, "the run was started")
			require.Equal(t, seen.Load(), end.run.RunID)
		})
	}

	t.Run("Run", func(t *testing.T) {
		t.Parallel()

		var seen atomic.Value
		ends := make(chan runEnd, 1)
		app := newApp("/ask", Run(guarded(&seen), RunConfig[userDeps, string]{
			OnRunEnd: func(deps userDeps, run *ai.RunInfo, err error) { ends <- runEnd{deps: deps, run: run, err: err} },
		}))
		post(t, app, "/ask", runBody)

		end := receive(t, ends, "OnRunEnd")
		require.ErrorIs(t, end.err, blocked)
		require.NotNil(t, end.run, "the run was started")
		require.Equal(t, seen.Load(), end.run.RunID)
	})
}

// lingeringModel answers at once and holds the run open until its context is done, which
// only Timeout or a shutdown can end, once the result of the run is final.
type lingeringModel struct {
	*fakes.FunctionModel
	closing chan struct{}
}

func newLingeringModel() lingeringModel {
	return lingeringModel{FunctionModel: answeringModel("done"), closing: make(chan struct{}, 1)}
}

func (m lingeringModel) OpenModel(ctx context.Context) (ai.ModelCloseFunc, error) {
	return func(context.Context) error {
		select {
		case m.closing <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return nil
	}, nil
}

func Test_ATimeoutAfterTheRunCompletedDoesNotFailIt(t *testing.T) {
	t.Parallel()

	for _, protocol := range streamProtocols[struct{}]() {
		t.Run(protocol.name, func(t *testing.T) {
			t.Parallel()

			ends, closed := make(chan error, 1), make(chan error, 1)
			handler := protocol.handler(ai.NewAgent[struct{}, string](newLingeringModel()), streamConfig[struct{}]{
				Timeout:  100 * time.Millisecond,
				OnRunEnd: func(_ struct{}, _ *ai.RunInfo, err error) { ends <- err },
				OnClose:  func(_ struct{}, err error) { closed <- err },
			})
			_, body := post(t, newApp(protocol.path, handler), protocol.path, protocol.body)
			protocol.completed(t, body)
			require.NoError(t, receive(t, ends, "OnRunEnd"))
			require.NoError(t, receive(t, closed, "OnClose"))
		})
	}
}

// pydantic-ai-go runs the tool calls of one response on goroutines that nothing guards.

func Test_APanicInAConcurrentToolCallEndsTheRunWithAnError(t *testing.T) {
	// Not parallel, nor are the subtests: captureLog replaces the global log.
	logs := captureLog(t)

	// The panic cancels "waiting", whose error comes first, and still outranks it.
	for _, calls := range [][]string{{"explode", "fine"}, {"fine", "explode"}, {"waiting", "explode"}} {
		agent := concurrentAgent(calls...)
		name := strings.Join(calls, ", ")

		for _, protocol := range streamProtocols[struct{}]() {
			t.Run(protocol.name+": "+name, func(t *testing.T) { requirePanicFails(t, protocol, agent, "kaboom") })
		}

		t.Run("Run: "+name, func(t *testing.T) {
			app, ends, recovered := runBehindRecover(agent)

			resp, body := post(t, app, "/ask", runBody)
			require.Equal(t, fiber.StatusInternalServerError, resp.StatusCode)
			require.NotContains(t, body, "kaboom", "the value of the panic stays on the server")
			end := receive(t, ends, "OnRunEnd")
			require.ErrorContains(t, end.err, "panic in the run: kaboom")
			require.NotNil(t, end.run)
			// The tool ran on a goroutine that no middleware reaches, and Run recovered the panic.
			require.Empty(t, recovered)
		})
	}
	require.Contains(t, logs.String(), "panic in the run: kaboom")
	require.Contains(t, logs.String(), "goroutine ", "the stack of the panic")
}

// slowTools adds two tools that ignore their context and take 300 and 600 milliseconds.
func slowTools(agent *ai.Agent[struct{}, string], started chan<- struct{}) {
	for name, duration := range map[string]time.Duration{"first": 300 * time.Millisecond, "second": 600 * time.Millisecond} {
		ai.AddSimpleTool(agent, name, func(context.Context, struct{}) (string, error) {
			started <- struct{}{}
			time.Sleep(duration)
			return "ok", nil
		})
	}
}

func Test_AClientThatLeavesWhileToolsRunConcurrently(t *testing.T) {
	t.Parallel()

	for _, protocol := range streamProtocols[struct{}]() {
		t.Run(protocol.name, func(t *testing.T) {
			t.Parallel()

			agent := ai.NewAgent[struct{}, string](toolCallsModel("first", "second"))
			started := make(chan struct{}, 2)
			slowTools(agent, started)
			closed := make(chan error, 1)
			app := newApp(protocol.path, protocol.handler(agent, streamConfig[struct{}]{
				HeartbeatInterval: 20 * time.Millisecond,
				OnClose:           func(_ struct{}, err error) { closed <- err },
			}))

			response, closeConnection := openStream(t, listen(t, app)+protocol.path, protocol.body)
			_, ok := newSSEReader(response.Body).NextData()
			require.True(t, ok)
			receive(t, started, "the first tool call")
			receive(t, started, "the second tool call")
			closeConnection()

			// The tools emit their results after the stream failed, which once ended the process.
			require.Error(t, receive(t, closed, "OnClose"))
		})
	}
}

type unencodableToolResult struct {
	Value float64 `json:"value"`
}

func Test_AnEventThatCannotBeSentWhileToolsRunConcurrently(t *testing.T) {
	t.Parallel()

	slow := func(agent *ai.Agent[struct{}, string]) {
		ai.AddSimpleTool(agent, "slow", func(context.Context, struct{}) (string, error) {
			time.Sleep(300 * time.Millisecond)
			return "ok", nil
		})
	}
	// progress emits an event that no protocol can encode.
	progress := ai.NewAgent[struct{}, string](toolCallsModel("progress", "slow"))
	ai.AddTool(progress, "progress", func(_ context.Context, rc *ai.RunContext[struct{}], _ struct{}) (string, error) {
		return "ok", rc.Emit(ai.NewCustomEvent("progress", unencodable{}))
	})
	slow(progress)
	// nan returns a result that neither the AG-UI adapter nor the Vercel handler can encode.
	nan := ai.NewAgent[struct{}, string](toolCallsModel("nan", "slow"))
	ai.AddSimpleTool(nan, "nan", func(context.Context, struct{}) (unencodableToolResult, error) {
		return unencodableToolResult{Value: math.NaN()}, nil
	})
	slow(nan)

	for name, agent := range map[string]*ai.Agent[struct{}, string]{"an unencodable event": progress, "an unencodable tool result": nan} {
		for _, protocol := range streamProtocols[struct{}]() {
			t.Run(protocol.name+": "+name, func(t *testing.T) {
				t.Parallel()
				closed := make(chan error, 1)
				handler := protocol.handler(agent, streamConfig[struct{}]{
					ErrorMessage: tellError,
					OnClose:      func(_ struct{}, err error) { closed <- err },
				})

				resp, body := post(t, newApp(protocol.path, handler), protocol.path, protocol.body)
				require.Equal(t, fiber.StatusOK, resp.StatusCode)
				require.Contains(t, protocol.failure(t, body), "encode")
				require.Equal(t, 1, strings.Count(body, protocol.errorRecord), body)
				require.Error(t, receive(t, closed, "OnClose"))
			})
		}
	}
}

// The AG-UI adapter stops when it cannot convert a tool result, and a tool emits later: the
// stream guard keeps that event from the loop that the adapter left.
func Test_AnAdapterThatStopsEarlyWhileAToolEmitsLater(t *testing.T) {
	t.Parallel()

	agent := ai.NewAgent[struct{}, string](toolCallsModel("nan", "late"))
	ai.AddSimpleTool(agent, "nan", func(context.Context, struct{}) (unencodableToolResult, error) {
		return unencodableToolResult{Value: math.NaN()}, nil
	})
	ai.AddTool(agent, "late", func(_ context.Context, rc *ai.RunContext[struct{}], _ struct{}) (string, error) {
		time.Sleep(300 * time.Millisecond)
		return "ok", rc.Emit(ai.NewCustomEvent("late", "x"))
	})
	closed := make(chan error, 1)
	handler := AGUI(agent, AGUIConfig[struct{}]{
		ErrorMessage: tellError,
		OnClose:      func(_ struct{}, err error) { closed <- err },
	})

	_, body := post(t, newApp("/agui", handler), "/agui", aguiBody)
	require.Contains(t, aguiFailure(t, body), "encode tool result", "the failure of the adapter, not a panic")
	require.NotContains(t, receive(t, closed, "OnClose").Error(), "panic")
}

// Each event that reaches the loop that the adapter left would panic, not only the first.
func Test_AnAdapterThatStopsEarlyWhileToolsEmitManyEventsLater(t *testing.T) {
	t.Parallel()

	agent := ai.NewAgent[struct{}, string](toolCallsModel("nan", "late1", "late2"))
	ai.AddSimpleTool(agent, "nan", func(context.Context, struct{}) (unencodableToolResult, error) {
		return unencodableToolResult{Value: math.NaN()}, nil
	})
	finished := make(chan struct{}, 2)
	for _, name := range []string{"late1", "late2"} {
		ai.AddTool(agent, name, func(_ context.Context, rc *ai.RunContext[struct{}], _ struct{}) (string, error) {
			defer func() { finished <- struct{}{} }()
			time.Sleep(300 * time.Millisecond)
			for range 3 {
				_ = rc.Emit(ai.NewCustomEvent("late", "x"))
			}
			return "ok", nil
		})
	}
	closed := make(chan error, 1)
	handler := AGUI(agent, AGUIConfig[struct{}]{
		ErrorMessage: tellError,
		OnClose:      func(_ struct{}, err error) { closed <- err },
	})

	_, body := post(t, newApp("/agui", handler), "/agui", aguiBody)
	require.Contains(t, aguiFailure(t, body), "encode tool result", "the failure of the adapter, not a panic")
	require.NotContains(t, receive(t, closed, "OnClose").Error(), "panic")
	// A panic after the test returned would be lost: wait for the tools.
	receive(t, finished, "the first late tool")
	receive(t, finished, "the second late tool")
}

// A run that outlives its stream spends tokens, and repeats the side effects of its tools.
func Test_ARunStopsWhenItsStreamFailed(t *testing.T) {
	t.Parallel()

	var modelCalls atomic.Int32
	model := fakes.NewFunctionModel(func(
		_ context.Context, messages []ai.ModelMessage, _ ai.ModelRequestParams,
	) (*ai.ModelResponse, error) {
		modelCalls.Add(1)
		for _, message := range messages {
			if _, ok := message.(ai.ModelResponse); ok {
				return textResponse("done"), nil
			}
		}
		return &ai.ModelResponse{Parts: []ai.ResponsePart{
			ai.ToolCallPart{ToolName: "progress", Args: []byte(`{}`), ToolCallID: "call-0"},
		}}, nil
	})
	agent := ai.NewAgent[struct{}, string](model)
	ai.AddTool(agent, "progress", func(_ context.Context, rc *ai.RunContext[struct{}], _ struct{}) (string, error) {
		return "ok", rc.Emit(ai.NewCustomEvent("progress", unencodable{}))
	})
	closed := make(chan error, 1)
	handler := AGUI(agent, AGUIConfig[struct{}]{
		ErrorMessage: tellError,
		OnClose:      func(_ struct{}, err error) { closed <- err },
	})

	_, body := post(t, newApp("/agui", handler), "/agui", aguiBody)
	require.Contains(t, aguiFailure(t, body), "encode")
	require.Error(t, receive(t, closed, "OnClose"))
	require.Never(t, func() bool { return modelCalls.Load() > 1 }, 300*time.Millisecond, 10*time.Millisecond,
		"the run went on after its stream failed")
}

type panickingResult struct{}

func (panickingResult) MarshalJSON() ([]byte, error) { panic("bug in MarshalJSON") }

// With more than one call, the result of a tool is emitted on the goroutine of its call,
// where the adapter and the encoding of the handler run.
func Test_APanicWhileHandlingAToolResultEndsTheRunWithAnError(t *testing.T) {
	// Not parallel, nor are the subtests: captureLog replaces the global log.
	logs := captureLog(t)

	// A single call runs on the goroutine of the stream, two on goroutines of their own.
	for _, calls := range [][]string{{"report"}, {"report", "fine"}, {"fine", "report"}} {
		agent := ai.NewAgent[struct{}, string](toolCallsModel(calls...))
		ai.AddSimpleTool(agent, "report", func(context.Context, struct{}) (panickingResult, error) {
			return panickingResult{}, nil
		})
		ai.AddSimpleTool(agent, "fine", func(context.Context, struct{}) (string, error) { return "ok", nil })

		for _, protocol := range streamProtocols[struct{}]() {
			t.Run(protocol.name+": "+strings.Join(calls, ", "), func(t *testing.T) {
				requirePanicFails(t, protocol, agent, "bug in MarshalJSON")
			})
		}
	}
	require.Contains(t, logs.String(), "panic in the run: bug in MarshalJSON")
	require.Contains(t, logs.String(), "goroutine ", "the stack of the panic")
}

type emptyArgs struct{}

type panickingArgs struct{}

func (*panickingArgs) UnmarshalJSON([]byte) error { panic("bug in UnmarshalJSON") }

// The arguments of a tool call, which the model chooses, are decoded and validated outside
// the wrapper of the call, on its goroutine when the response has more than one call.
func Test_APanicWhileValidatingTheArgumentsOfAToolCallEndsTheRunWithAnError(t *testing.T) {
	// Not parallel, nor are the subtests: captureLog replaces the global log.
	logs := captureLog(t)

	kinds := map[string]struct {
		cause string
		add   func(agent *ai.Agent[struct{}, string])
	}{
		"a validator": {"bug in the validator", func(agent *ai.Agent[struct{}, string]) {
			ai.AddToolWithArgsValidator(agent, "checked",
				func(context.Context, *ai.RunContext[struct{}], emptyArgs) (string, error) { return "ok", nil },
				func(context.Context, *ai.RunContext[struct{}], emptyArgs) error { panic("bug in the validator") })
		}},
		"UnmarshalJSON": {"bug in UnmarshalJSON", func(agent *ai.Agent[struct{}, string]) {
			ai.AddSimpleTool(agent, "checked", func(context.Context, panickingArgs) (string, error) { return "ok", nil })
		}},
	}
	for kind, test := range kinds {
		for _, calls := range [][]string{{"checked"}, {"checked", "fine"}} {
			agent := ai.NewAgent[struct{}, string](toolCallsModel(calls...))
			test.add(agent)
			ai.AddSimpleTool(agent, "fine", func(context.Context, struct{}) (string, error) { return "ok", nil })
			name := kind + ": " + strings.Join(calls, ", ")

			for _, protocol := range streamProtocols[struct{}]() {
				t.Run(protocol.name+": "+name, func(t *testing.T) { requirePanicFails(t, protocol, agent, test.cause) })
			}

			t.Run("Run: "+name, func(t *testing.T) {
				app, ends, recovered := runBehindRecover(agent)

				resp, body := post(t, app, "/ask", runBody)
				require.Equal(t, fiber.StatusInternalServerError, resp.StatusCode)
				require.Equal(t, "Internal Server Error", body, "the value of the panic stays on the server")
				require.ErrorContains(t, receive(t, ends, "OnRunEnd").err, "panic in the run: "+test.cause)
				require.Empty(t, recovered, "Run recovered the panic, not the recover middleware")
			})

			t.Run("MCP: "+name, func(t *testing.T) {
				ends := make(chan runEnd, 1)
				app := mcpApp(MCP(agent, MCPConfig[struct{}]{
					OnRunEnd: func(_ struct{}, run *ai.RunInfo, err error) { ends <- runEnd{run: run, err: err} },
				}))

				result := mcpAsk(t, mcpConnect(t, mcpServe(t, app), ""), "Hello")
				require.True(t, result.IsError)
				require.Equal(t, "Internal Server Error", mcpResultText(t, result))
				require.ErrorContains(t, receive(t, ends, "OnRunEnd").err, "panic in the run: "+test.cause)
			})
		}
	}
	require.Contains(t, logs.String(), "panic in the run: bug in the validator")
	require.Contains(t, logs.String(), "goroutine ", "the stack of the panic")
}

type unencodableArgs struct{}

func (unencodableArgs) MarshalJSON() ([]byte, error) { panic("bug in MarshalJSON of the arguments") }

// The agent encodes valid arguments again. One call is enough to see who recovers a panic of that:
// with more calls, a panic that nothing recovers would end the test binary.
func Test_Run_APanicWhileEncodingTheArgumentsOfAToolCallFailsTheRun(t *testing.T) {
	// Not parallel: captureLog replaces the global log.
	captureLog(t)

	agent := ai.NewAgent[struct{}, string](toolCallsModel("checked"))
	ai.AddSimpleTool(agent, "checked", func(context.Context, unencodableArgs) (string, error) { return "ok", nil })
	app, ends, recovered := runBehindRecover(agent)

	resp, body := post(t, app, "/ask", runBody)
	require.Empty(t, recovered, "Run recovered the panic, not the recover middleware")
	require.Equal(t, fiber.StatusInternalServerError, resp.StatusCode)
	require.Equal(t, "Internal Server Error", body)
	require.ErrorContains(t, receive(t, ends, "OnRunEnd").err, "panic in the run: bug in MarshalJSON of the arguments")
}

func Test_ARunThatAToolCanceledEndsWithoutAnError(t *testing.T) {
	t.Parallel()

	for _, protocol := range streamProtocols[userDeps]() {
		t.Run(protocol.name, func(t *testing.T) {
			t.Parallel()

			agent := ai.NewAgent[userDeps, string](toolCallsModel("stop"))
			ai.AddTool(agent, "stop", func(_ context.Context, rc *ai.RunContext[userDeps], _ struct{}) (string, error) {
				rc.Cancel()
				return "", nil
			})
			ends, closed := make(chan runEnd, 1), make(chan closeEvent, 1)
			handler := protocol.handler(agent, streamConfig[userDeps]{
				OnRunEnd: func(deps userDeps, run *ai.RunInfo, err error) { ends <- runEnd{deps: deps, run: run, err: err} },
				OnClose:  func(deps userDeps, err error) { closed <- closeEvent{deps: deps, err: err} },
			})

			resp, body := post(t, newApp(protocol.path, handler), protocol.path, protocol.body)
			require.Equal(t, fiber.StatusOK, resp.StatusCode)
			// The client gets the end of a canceled run, which is not a failure.
			protocol.canceled(t, body)

			// So do the callbacks: the guard cancels the relay when the adapter stops, which is not why the run ended.
			require.NoError(t, receive(t, closed, "OnClose").err, "a run that a tool canceled ended normally")
			end := receive(t, ends, "OnRunEnd")
			require.NoError(t, end.err)
			require.NotNil(t, end.run)
		})
	}
}

var errRejected = errors.New("rejected by the application")

// rejectingProcessor fails the stream at the first tool result, as a content filter would.
type rejectingProcessor struct {
	stopped chan struct{}
	once    sync.Once
}

func (*rejectingProcessor) Setup(*ai.CapabilityRegistry) error { return nil }

func (p *rejectingProcessor) ProcessStreamEvent(_ context.Context, _ *ai.RunInfo, event ai.StreamEvent) (ai.StreamEvent, error) {
	if _, ok := event.(ai.FunctionToolResultEvent); ok {
		p.once.Do(func() { close(p.stopped) })
		return nil, errRejected
	}
	return event, nil
}

// The guard sits next to the agent, so its loop never sees a consumer that stopped.
func Test_ACapabilityOfTheApplicationThatEndsTheStreamWhileAToolEmitsLater(t *testing.T) {
	// Not parallel: a panic would go to the log, which captureLog replaces.
	logs := captureLog(t)

	stopped, finished := make(chan struct{}), make(chan struct{})
	agent := ai.NewAgent[struct{}, string](toolCallsModel("fast", "late"))
	ai.AddSimpleTool(agent, "fast", func(context.Context, struct{}) (string, error) { return "ok", nil })
	ai.AddTool(agent, "late", func(_ context.Context, rc *ai.RunContext[struct{}], _ struct{}) (string, error) {
		defer close(finished)
		<-stopped
		time.Sleep(100 * time.Millisecond) // the stream is over by now
		return "ok", rc.Emit(ai.NewCustomEvent("progress", "late"))
	})
	closed := make(chan error, 1)
	handler := AGUI(agent, AGUIConfig[struct{}]{
		RunOptions: func(fiber.Ctx) ([]ai.RunOption, error) {
			return []ai.RunOption{ai.WithRunCapabilities(&rejectingProcessor{stopped: stopped})}, nil
		},
		ErrorMessage: tellError,
		OnClose:      func(_ struct{}, err error) { closed <- err },
	})

	_, body := post(t, newApp("/agui", handler), "/agui", aguiBody)
	require.Equal(t, "rejected by the application", aguiFailure(t, body))
	require.Equal(t, 1, strings.Count(body, `"RUN_ERROR"`), "the failure is told once")
	require.ErrorIs(t, receive(t, closed, "OnClose"), errRejected)
	receive(t, finished, "the late tool") // a panic after the test returned would be lost
	require.NotContains(t, logs.String(), "panic")
}

func Test_CancelOnShutdown(t *testing.T) {
	t.Parallel()

	for _, protocol := range streamProtocols[struct{}]() {
		t.Run(protocol.name, func(t *testing.T) {
			t.Parallel()

			model, started, canceled := blockingModel()
			closed := make(chan error, 1)
			app := newApp(protocol.path, protocol.handler(ai.NewAgent[struct{}, string](model), streamConfig[struct{}]{
				CancelOnShutdown: true,
				OnClose:          func(_ struct{}, err error) { closed <- err },
			}))
			response, _ := openStream(t, listen(t, app)+protocol.path, protocol.body)
			scanner := newSSEReader(response.Body)
			_, ok := scanner.NextData()
			require.True(t, ok)
			receive(t, started, "the model call")

			// The run does not end on its own, so a shutdown that waits for it takes the whole timeout.
			begin := time.Now()
			require.NoError(t, app.ShutdownWithTimeout(10*time.Second))
			require.Less(t, time.Since(begin), 5*time.Second, "the shutdown waited for the run")

			require.ErrorIs(t, receive(t, canceled, "the cancellation of the model call"), ai.ErrRunCancelled)
			require.ErrorIs(t, receive(t, closed, "OnClose"), ai.ErrRunCancelled)

			// The client gets the end of the stream, not a broken connection.
			records := drain(scanner)
			require.NotEmpty(t, records)
			require.Contains(t, records[len(records)-1], protocol.endRecord)
		})
	}
}

func Test_CancelOnShutdown_ARunThatEndsFirst(t *testing.T) {
	t.Parallel()

	closed := make(chan error, 1)
	app := newApp("/agui", AGUI(ai.NewAgent[struct{}, string](fakes.NewTestModel()), AGUIConfig[struct{}]{
		CancelOnShutdown: true,
		OnClose:          func(_ struct{}, err error) { closed <- err },
	}))

	// A server that is not shutting down leaves the run alone.
	response, _ := openStream(t, listen(t, app)+"/agui", aguiBody)
	events := readAGUIEvents(t, response.Body)
	require.Equal(t, agui.EventRunFinished, events[len(events)-1].Type)
	require.NoError(t, receive(t, closed, "OnClose"))
}

func Test_ShutdownWaitsForARunByDefault(t *testing.T) {
	t.Parallel()

	model, started, canceled := blockingModel()
	app := newApp("/agui", AGUI(ai.NewAgent[struct{}, string](model), AGUIConfig[struct{}]{
		HeartbeatInterval: 20 * time.Millisecond, // notices the client that leaves at the end
	}))
	response, closeConnection := openStream(t, listen(t, app)+"/agui", aguiBody)
	_, ok := newSSEReader(response.Body).NextData()
	require.True(t, ok)
	receive(t, started, "the model call")

	require.ErrorIs(t, app.ShutdownWithTimeout(200*time.Millisecond), context.DeadlineExceeded)
	select {
	case <-canceled:
		t.Fatal("the shutdown canceled the run without CancelOnShutdown")
	default:
	}

	closeConnection()
	require.ErrorIs(t, receive(t, canceled, "the cancellation of the model call"), context.Canceled)
}

func Test_CancelOnShutdownDoesNotWaitForAClientThatStoppedReading(t *testing.T) {
	t.Parallel()

	closed := make(chan error, 1)
	app := fiber.New()
	app.Post("/agui", AGUI(talkativeAgent(), AGUIConfig[struct{}]{
		CancelOnShutdown: true,
		WriteTimeout:     time.Second,
		OnClose:          func(_ struct{}, err error) { closed <- err },
	}))

	postAndStopReading(t, app, "/agui", aguiBody)
	time.Sleep(300 * time.Millisecond) // the writes to the client block, for less than the write timeout

	begin := time.Now()
	require.NoError(t, app.ShutdownWithTimeout(10*time.Second))
	require.Less(t, time.Since(begin), 5*time.Second, "the shutdown waited for the client")
	require.Error(t, receive(t, closed, "OnClose"))
}

func Test_AShutdownAfterTheRunCompletedDoesNotFailIt(t *testing.T) {
	t.Parallel()

	model := newLingeringModel()
	closed := make(chan error, 1)
	app := newApp("/agui", AGUI(ai.NewAgent[struct{}, string](model), AGUIConfig[struct{}]{
		CancelOnShutdown: true,
		OnClose:          func(_ struct{}, err error) { closed <- err },
	}))
	response, _ := openStream(t, listen(t, app)+"/agui", aguiBody)
	receive(t, model.closing, "the close of the model")
	require.NoError(t, app.ShutdownWithTimeout(observeTimeout))

	events := readAGUIEvents(t, response.Body)
	last := events[len(events)-1]
	require.Equal(t, agui.EventRunFinished, last.Type)
	require.NotNil(t, last.Outcome, "the client was told that the run completed")
	require.NoError(t, receive(t, closed, "OnClose"))
}

// A RequestCtx that no fasthttp.Server serves, as tests build one, gets the whole stream.
func Test_ARequestCtxWithoutAServer(t *testing.T) {
	t.Parallel()

	for _, cancelOnShutdown := range []bool{false, true} {
		t.Run(fmt.Sprintf("AG-UI, CancelOnShutdown: %v", cancelOnShutdown), func(t *testing.T) {
			t.Parallel()

			closed := make(chan error, 1)
			app := newApp("/agui", AGUI(ai.NewAgent[struct{}, string](fakes.NewTestModel()), AGUIConfig[struct{}]{
				CancelOnShutdown: cancelOnShutdown,
				OnClose:          func(_ struct{}, err error) { closed <- err },
			}))
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(fiber.MethodPost)
			ctx.Request.SetRequestURI("/agui")
			ctx.Request.Header.SetContentType(fiber.MIMEApplicationJSON)
			ctx.Request.SetBodyString(aguiBody)

			require.NotPanics(t, func() { app.Handler()(ctx) })
			require.Equal(t, fiber.StatusOK, ctx.Response.StatusCode())
			events := aguiEvents(t, string(ctx.Response.Body()))
			require.Equal(t, agui.EventRunFinished, events[len(events)-1].Type)
			require.NoError(t, receive(t, closed, "OnClose"))
		})

		t.Run(fmt.Sprintf("Vercel, CancelOnShutdown: %v", cancelOnShutdown), func(t *testing.T) {
			t.Parallel()

			handler := Vercel(ai.NewAgent[struct{}, string](fakes.NewTestModel()), VercelConfig[struct{}]{
				CancelOnShutdown: cancelOnShutdown,
			})
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(fiber.MethodPost)
			ctx.Request.Header.SetContentType(fiber.MIMEApplicationJSON)
			ctx.Request.SetBodyString(vercelBody)
			c := fiber.New().AcquireCtx(ctx) // the handler called without the router

			require.NotPanics(t, func() { require.NoError(t, handler(c)) })
			_, done := vercelChunks(t, string(ctx.Response.Body()))
			require.True(t, done)
		})
	}
}

// A RequestCtx built with Init, as an adaptor of net/http builds one, has a connection whose
// write deadline cannot be set: the stream is served without the cut.
func Test_ARequestCtxBuiltWithInit(t *testing.T) {
	t.Parallel()

	closed := make(chan error, 1)
	app := newApp("/agui", AGUI(ai.NewAgent[struct{}, string](fakes.NewTestModel()), AGUIConfig[struct{}]{
		OnClose: func(_ struct{}, err error) { closed <- err },
	}))
	var request fasthttp.Request
	request.Header.SetMethod(fiber.MethodPost)
	request.SetRequestURI("/agui")
	request.Header.SetContentType(fiber.MIMEApplicationJSON)
	request.SetBodyString(aguiBody)
	ctx := &fasthttp.RequestCtx{}
	ctx.Init(&request, nil, nil)

	require.NotPanics(t, func() { app.Handler()(ctx) })
	require.Equal(t, fiber.StatusOK, ctx.Response.StatusCode())
	var body string
	require.NotPanics(t, func() { body = string(ctx.Response.Body()) }, "the stream set a write deadline")
	events := aguiEvents(t, body)
	require.Equal(t, agui.EventRunFinished, events[len(events)-1].Type)
	require.NoError(t, receive(t, closed, "OnClose"))
}

// The adaptor of net/http gives a request a stand-in for its connection, which the next one gets,
// too: the stream leaves it alone, and is cut all the same. This one panics.
func Test_AnOverdueStreamWithoutItsConnectionIsCut(t *testing.T) {
	t.Parallel()

	app := newApp("/agui", AGUI(ai.NewAgent[struct{}, string](fakes.NewTestModel()), AGUIConfig[struct{}]{
		Timeout: time.Nanosecond, WriteTimeout: time.Nanosecond,
	}))
	ctx := &fasthttp.RequestCtx{}
	ctx.Init2(struct{ net.Conn }{}, nil, true)
	ctx.Request.Header.SetMethod(fiber.MethodPost)
	ctx.Request.SetRequestURI("/agui")
	ctx.Request.Header.SetContentType(fiber.MIMEApplicationJSON)
	ctx.Request.SetBodyString(aguiBody)

	require.NotPanics(t, func() {
		app.Handler()(ctx)
		require.Equal(t, sse.ErrWriteTimeout.Error(), string(ctx.Response.Body()))
	})
}

// app.Test hands the body over once the handler is done, so these tests use a real socket.

func listen(t *testing.T, app *fiber.App, wrap ...func(net.Listener) net.Listener) string {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	for _, wrapped := range wrap {
		ln = wrapped(ln)
	}
	served := make(chan error, 1)
	go func() {
		served <- app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true})
	}()
	t.Cleanup(func() {
		require.NoError(t, app.ShutdownWithTimeout(observeTimeout))
		require.NoError(t, <-served)
	})
	return "http://" + ln.Addr().String()
}

// openStream posts body to url and returns the response while the server works, and a
// function that closes the connection. prepare changes the request before it is sent.
func openStream(t *testing.T, url, body string, prepare ...func(*http.Request)) (*http.Response, context.CancelFunc) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 2*observeTimeout)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
	require.NoError(t, err)
	request.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
	for _, change := range prepare {
		change(request)
	}
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	t.Cleanup(func() {
		cancel()
		_ = response.Body.Close()
	})
	return response, cancel
}

func Test_AGUI_FlushesEventsWhileTheRunIsStillWorking(t *testing.T) {
	t.Parallel()

	model, release := gatedModel("late answer")
	url := listen(t, newApp("/agui", AGUI(ai.NewAgent[struct{}, string](model)))) + "/agui"

	response, _ := openStream(t, url, aguiBody)
	require.Equal(t, fiber.StatusOK, response.StatusCode)
	require.Contains(t, response.TransferEncoding, "chunked")
	scanner := newSSEReader(response.Body)

	record, ok := scanner.NextData()
	require.True(t, ok)
	require.Contains(t, record, `"type":"RUN_STARTED"`)

	close(release)
	rest := strings.Join(drain(scanner), "")
	require.Contains(t, rest, "late answer")
	require.Contains(t, rest, `"type":"RUN_FINISHED"`)
}

// compress leaves an event stream alone, so each event reaches the client as it is written.
func Test_AGUI_StreamsThroughCompress(t *testing.T) {
	t.Parallel()

	model, release := gatedModel("late answer")
	closed := make(chan error, 1)
	app := fiber.New()
	app.Use(compress.New())
	app.Post("/agui", AGUI(ai.NewAgent[struct{}, string](model), AGUIConfig[struct{}]{
		OnClose: func(_ struct{}, err error) { closed <- err },
	}))

	response, _ := openStream(t, listen(t, app)+"/agui", aguiBody, func(request *http.Request) {
		request.Header.Set(fiber.HeaderAcceptEncoding, "gzip") // set by hand, so net/http would leave an encoded body
	})
	require.Empty(t, response.Header.Get(fiber.HeaderContentEncoding))
	scanner := newSSEReader(response.Body)

	record, ok := scanner.NextData()
	require.True(t, ok)
	require.Contains(t, record, `"type":"RUN_STARTED"`)

	close(release)
	require.Contains(t, strings.Join(drain(scanner), ""), `"type":"RUN_FINISHED"`)
	require.NoError(t, receive(t, closed, "OnClose"))
}

func Test_ClosedSocketCancelsRun(t *testing.T) {
	t.Parallel()

	for _, protocol := range streamProtocols[userDeps]() {
		t.Run(protocol.name, func(t *testing.T) {
			t.Parallel()

			model, started, canceled := blockingModel()
			closed, ends := make(chan error, 1), make(chan runEnd, 1)
			handler := protocol.handler(ai.NewAgent[userDeps, string](model), streamConfig[userDeps]{
				Deps:              userFromQuery,
				HeartbeatInterval: 20 * time.Millisecond,
				OnClose:           func(_ userDeps, err error) { closed <- err },
				OnRunEnd:          func(deps userDeps, run *ai.RunInfo, err error) { ends <- runEnd{deps: deps, run: run, err: err} },
			})
			url := listen(t, newApp(protocol.path, handler)) + protocol.path + "?user=alice"

			response, closeConnection := openStream(t, url, protocol.body)
			require.Equal(t, protocol.uiMessageStream, response.Header.Get("x-vercel-ai-ui-message-stream"))
			record, ok := newSSEReader(response.Body).NextData()
			require.True(t, ok)
			require.Contains(t, record, protocol.startRecord)
			receive(t, started, "the model call")

			closeConnection()

			require.ErrorIs(t, receive(t, canceled, "the cancellation of the model call"), context.Canceled)
			require.Error(t, receive(t, closed, "OnClose"))
			// The run was canceled, and what it used so far is still reported.
			end := receive(t, ends, "OnRunEnd")
			require.Error(t, end.err)
			require.Equal(t, userDeps{User: "alice"}, end.deps)
			require.NotNil(t, end.run)
			require.NotEmpty(t, end.run.Messages(), "the prompt of the run")
		})
	}
}

func Test_AGUI_ClosedSocketCancelsRunBehindCompress(t *testing.T) {
	t.Parallel()

	model, started, canceled := blockingModel()
	closed := make(chan error, 1)
	app := fiber.New()
	app.Use(compress.New())
	app.Post("/agui", AGUI(ai.NewAgent[struct{}, string](model), AGUIConfig[struct{}]{
		HeartbeatInterval: 20 * time.Millisecond,
		OnClose:           func(_ struct{}, err error) { closed <- err },
	}))

	response, closeConnection := openStream(t, listen(t, app)+"/agui", aguiBody, func(request *http.Request) {
		request.Header.Set(fiber.HeaderAcceptEncoding, "gzip")
	})
	record, ok := newSSEReader(response.Body).NextData()
	require.True(t, ok)
	require.Contains(t, record, `"type":"RUN_STARTED"`)
	receive(t, started, "the model call")

	closeConnection()

	require.ErrorIs(t, receive(t, canceled, "the cancellation of the model call"), context.Canceled)
	require.Error(t, receive(t, closed, "OnClose"))
}

// smallBuffers makes the writes to a client that does not read block soon.
type smallBuffers struct{ net.Listener }

func (l smallBuffers) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetWriteBuffer(4 << 10)
	}
	return conn, err
}

// postAndStopReading posts body to path on a connection that never reads the response.
func postAndStopReading(t *testing.T, app *fiber.App, path, body string) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = app.Listener(smallBuffers{ln}, fiber.ListenConfig{DisableStartupMessage: true}) }()
	t.Cleanup(func() { _ = app.ShutdownWithTimeout(observeTimeout) })

	conn, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.(*net.TCPConn).SetReadBuffer(4<<10))
	_, err = fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s",
		path, len(body), body)
	require.NoError(t, err)
}

// talkativeAgent answers with more than the socket buffers of a client can hold.
func talkativeAgent() *ai.Agent[struct{}, string] {
	parts := make([]ai.ResponsePart, 400)
	for i := range parts {
		parts[i] = ai.TextPart{Content: strings.Repeat("y", 2000)}
	}
	return ai.NewAgent[struct{}, string](fakes.NewFunctionModel(func(
		context.Context, []ai.ModelMessage, ai.ModelRequestParams,
	) (*ai.ModelResponse, error) {
		return &ai.ModelResponse{Parts: parts}, nil
	}))
}

// fasthttp abandons a request that a middleware answers for with TimeoutErrorWithResponse, as
// the timeout middleware does at its deadline, and so never reports that it is done with it.
func Test_ARewrittenResponseOfAnAbandonedRequestLeavesItsConnectionAlone(t *testing.T) {
	t.Parallel()

	const timeout, writeTimeout = 100 * time.Millisecond, 20 * time.Millisecond
	model, called := unreachableModel()
	closed := make(chan error, 1)
	stream := AGUI(ai.NewAgent[struct{}, string](model), AGUIConfig[struct{}]{
		Timeout:      timeout,
		WriteTimeout: writeTimeout,
		OnClose:      func(_ struct{}, err error) { closed <- err },
	})
	app := fiber.New()
	// What maps errors to responses rewrites that of the request, which closes its stream unread.
	app.Use(func(c fiber.Ctx) error {
		if err := c.Next(); err != nil {
			return c.Status(fiber.StatusBadGateway).SendString(err.Error())
		}
		return nil
	})
	app.Get("/ping", func(c fiber.Ctx) error { return c.SendString("pong") })
	app.Post("/agui", func(c fiber.Ctx) error {
		if err := stream(c); err != nil {
			return err
		}
		var answer fasthttp.Response
		answer.SetStatusCode(fiber.StatusServiceUnavailable)
		c.RequestCtx().TimeoutErrorWithResponse(&answer)
		return fiber.ErrServiceUnavailable
	})

	conn, err := net.Dial("tcp", strings.TrimPrefix(listen(t, app), "http://"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(observeTimeout)))
	responses := bufio.NewReader(conn)
	send := func(request string) *http.Response {
		t.Helper()
		_, err := io.WriteString(conn, request)
		require.NoError(t, err)
		response, err := http.ReadResponse(responses, nil)
		require.NoError(t, err, "the connection was closed")
		_, err = io.Copy(io.Discard, response.Body)
		require.NoError(t, err)
		return response
	}

	answered := send(fmt.Sprintf(
		"POST /agui HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s",
		len(aguiBody), aguiBody))
	require.Equal(t, fiber.StatusServiceUnavailable, answered.StatusCode)
	require.ErrorIs(t, receive(t, closed, "OnClose"), ai.ErrRunCancelled)

	// Timeout would have ended the run by now, and nothing of its stream is written to the connection.
	time.Sleep(timeout + 10*writeTimeout)
	if answered.Close { // as from Fiber v3.9 on
		rest, err := io.ReadAll(responses)
		require.NoError(t, err)
		require.Empty(t, rest)
	} else {
		require.Equal(t, fiber.StatusOK, send("GET /ping HTTP/1.1\r\nHost: x\r\n\r\n").StatusCode, "the connection serves the next request")
	}
	require.False(t, called.Load(), "the agent ran for a response that was rewritten")
}

func Test_AStreamWhoseClientStoppedReadingIsCut(t *testing.T) {
	t.Parallel()

	ends, closed := make(chan error, 1), make(chan error, 1)
	app := fiber.New()
	app.Post("/agui", AGUI(talkativeAgent(), AGUIConfig[struct{}]{
		WriteTimeout: 100 * time.Millisecond,
		OnRunEnd:     func(_ struct{}, _ *ai.RunInfo, err error) { ends <- err },
		OnClose:      func(_ struct{}, err error) { closed <- err },
	}))

	// The run is stuck in a write that its context does not reach, until the write timeout closes the connection.
	postAndStopReading(t, app, "/agui", aguiBody)
	require.ErrorIs(t, receive(t, ends, "OnRunEnd"), sse.ErrWriteTimeout)
	require.ErrorIs(t, receive(t, closed, "OnClose"), sse.ErrWriteTimeout)
}

// stallingListener blocks every write after the first until the connection is closed or
// the write deadline passes, as a client that stopped reading does.
type stallingListener struct{ net.Listener }

func (l stallingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &stallingConn{Conn: conn, closed: make(chan struct{})}, nil
}

type stallingConn struct {
	net.Conn
	deadline atomic.Pointer[time.Time]
	writes   atomic.Int32
	closed   chan struct{}
	once     sync.Once
}

func (c *stallingConn) SetWriteDeadline(deadline time.Time) error {
	c.deadline.Store(&deadline)
	return c.Conn.SetWriteDeadline(deadline)
}

func (c *stallingConn) Write(p []byte) (int, error) {
	if c.writes.Add(1) == 1 {
		return c.Conn.Write(p)
	}
	var expired <-chan time.Time
	if deadline := c.deadline.Load(); deadline != nil && !deadline.IsZero() {
		timer := time.NewTimer(time.Until(*deadline))
		defer timer.Stop()
		expired = timer.C
	}
	select {
	case <-c.closed:
		return 0, net.ErrClosed
	case <-expired:
		return 0, os.ErrDeadlineExceeded
	}
}

func (c *stallingConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// The run is over, and what it wrote last is still on its way to a client that stopped reading.
func Test_TheEndOfAStreamToAClientThatStoppedReadingIsCut(t *testing.T) {
	t.Parallel()

	for _, shutdown := range []bool{false, true} {
		t.Run(fmt.Sprintf("shutdown: %v", shutdown), func(t *testing.T) {
			t.Parallel()

			closed := make(chan error, 1)
			app := fiber.New()
			app.Post("/agui", AGUI(ai.NewAgent[struct{}, string](fakes.NewTestModel()), AGUIConfig[struct{}]{
				CancelOnShutdown: shutdown,
				WriteTimeout:     50 * time.Millisecond,
				OnClose:          func(_ struct{}, err error) { closed <- err },
			}))

			ln, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			go func() { _ = app.Listener(stallingListener{ln}, fiber.ListenConfig{DisableStartupMessage: true}) }()
			t.Cleanup(func() { _ = app.ShutdownWithTimeout(observeTimeout) })

			conn, err := net.Dial("tcp", ln.Addr().String())
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			_, err = fmt.Fprintf(conn, "POST /agui HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\n"+
				"Content-Length: %d\r\n\r\n%s", len(aguiBody), aguiBody)
			require.NoError(t, err)

			// The run is over, and the server is stuck writing the end of the stream.
			require.NoError(t, receive(t, closed, "OnClose"), "the run completed")
			if shutdown {
				require.NoError(t, app.ShutdownWithTimeout(observeTimeout), "the shutdown waited for the client")
			}

			// The connection is closed once the write was blocked for the write timeout.
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(observeTimeout)))
			_, err = io.Copy(io.Discard, conn)
			require.NoError(t, err, "the connection of the client was not closed")
		})
	}
}

// slowConn delays every write, as a client that reads slowly but steadily does.
type slowConn struct {
	net.Conn
	deadline time.Time
	last     *atomic.Pointer[time.Time] // the deadline of the last write
}

func (c *slowConn) SetWriteDeadline(deadline time.Time) error {
	c.deadline = deadline
	return c.Conn.SetWriteDeadline(deadline)
}

func (c *slowConn) Write(p []byte) (int, error) {
	deadline := c.deadline
	c.last.Store(&deadline)
	time.Sleep(10 * time.Millisecond)
	return c.Conn.Write(p)
}

type slowListener struct {
	net.Listener
	last atomic.Pointer[time.Time]
}

func (l *slowListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	return &slowConn{Conn: conn, last: &l.last}, err
}

// No write takes as long as the write timeout, but all of them together take longer.
func Test_AnOverdueStreamToASlowClientIsCut(t *testing.T) {
	t.Parallel()

	// The answer is one event, which the server still writes when the run has completed.
	oneEvent := ai.NewAgent[struct{}, string](answeringModel(strings.Repeat("y", 512<<10)))
	for _, test := range []struct {
		name         string
		agent        *ai.Agent[struct{}, string]
		timeout      time.Duration
		writeTimeout time.Duration
		shutdown     bool
		ended        error
		cut          bool
	}{
		{name: "Timeout during the run", agent: talkativeAgent(), timeout: 500 * time.Millisecond, ended: context.DeadlineExceeded, cut: true},
		{name: "Timeout after the run", agent: oneEvent, timeout: 500 * time.Millisecond},
		{name: "shutdown during the run", agent: talkativeAgent(), shutdown: true, ended: ai.ErrRunCancelled, cut: true},
		{name: "shutdown after the run", agent: oneEvent, shutdown: true, cut: true},
		{name: "WriteTimeout turned off", agent: slowAgent(), timeout: 100 * time.Millisecond, writeTimeout: -1, ended: context.DeadlineExceeded},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			ends := make(chan error, 1)
			app := newApp("/agui", AGUI(test.agent, AGUIConfig[struct{}]{
				Timeout: test.timeout, WriteTimeout: cmp.Or(test.writeTimeout, 500*time.Millisecond), CancelOnShutdown: test.shutdown,
				OnRunEnd: func(_ struct{}, _ *ai.RunInfo, err error) { ends <- err },
			}))
			var listener slowListener
			url := listen(t, app, func(ln net.Listener) net.Listener {
				listener.Listener = ln
				return &listener
			})
			response, _ := openStream(t, url+"/agui", aguiBody)
			_, _ = io.CopyN(io.Discard, response.Body, 4<<10) // The model has answered.
			read := make(chan error, 1)
			go func() {
				_, err := io.Copy(io.Discard, response.Body)
				read <- err
			}()

			if test.ended == nil {
				require.NoError(t, receive(t, ends, "OnRunEnd"))
			}
			if test.shutdown {
				require.NoError(t, app.ShutdownWithTimeout(observeTimeout))
			}
			if test.ended != nil {
				require.ErrorIs(t, receive(t, ends, "OnRunEnd"), test.ended)
			}
			err := receive(t, read, "the end of the response")
			if test.cut {
				require.ErrorIs(t, err, io.ErrUnexpectedEOF, "the client decided how long the stream went on")
				require.LessOrEqual(t, time.Until(*listener.last.Load()), time.Duration(0), "the last write had more than the rest of the time")
			} else {
				require.NoError(t, err, "the stream was cut")
			}
		})
	}
}

func Test_AnOverdueStreamIsCutBeforeItsRunEnds(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	agent := ai.NewAgent[struct{}, string](fakes.NewFunctionModel(func(
		context.Context, []ai.ModelMessage, ai.ModelRequestParams,
	) (*ai.ModelResponse, error) {
		<-release // ignores its context
		return textResponse("late"), nil
	}))
	app := newApp("/agui", AGUI(agent, AGUIConfig[struct{}]{
		Timeout: 500 * time.Millisecond, WriteTimeout: 500 * time.Millisecond, HeartbeatInterval: time.Millisecond,
	}))
	url := listen(t, app, func(ln net.Listener) net.Listener { return &slowListener{Listener: ln} })
	response, _ := openStream(t, url+"/agui", aguiBody)

	_, err := io.Copy(io.Discard, response.Body)
	close(release)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF, "the connection stayed open until the run ended")
}

func Test_TimeoutLeavesTheClientOfARunThatIsSlowToEnd(t *testing.T) {
	t.Parallel()

	agent := ai.NewAgent[struct{}, string](fakes.NewFunctionModel(func(
		context.Context, []ai.ModelMessage, ai.ModelRequestParams,
	) (*ai.ModelResponse, error) {
		time.Sleep(time.Second) // ignores its context
		return textResponse("late"), nil
	}))
	closed := make(chan error, 1)
	app := newApp("/agui", AGUI(agent, AGUIConfig[struct{}]{
		Timeout:      200 * time.Millisecond,
		WriteTimeout: 100 * time.Millisecond,
		OnClose:      func(_ struct{}, err error) { closed <- err },
	}))

	// The client reads, so nothing blocks: the stream is not cut.
	response, _ := openStream(t, listen(t, app)+"/agui", aguiBody)
	events := readAGUIEvents(t, response.Body)
	last := events[len(events)-1]
	require.Equal(t, agui.EventRunFinished, last.Type)
	require.Nil(t, last.Outcome, "the run timed out")
	require.ErrorIs(t, receive(t, closed, "OnClose"), context.DeadlineExceeded)
}

// The write deadline of the stream is lifted once the response is done.
func Test_AConnectionServesTheNextRequestAfterAStreamThatTimedOut(t *testing.T) {
	t.Parallel()

	app := fiber.New()
	app.Post("/agui", AGUI(slowAgent(), AGUIConfig[struct{}]{Timeout: 50 * time.Millisecond, WriteTimeout: 100 * time.Millisecond}))
	url := listen(t, app) + "/agui"
	client := &http.Client{Transport: &http.Transport{}}
	t.Cleanup(client.CloseIdleConnections)

	stream := func() bool {
		var reused bool
		trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused }}
		ctx, cancel := context.WithTimeout(httptrace.WithClientTrace(context.Background(), trace), 2*observeTimeout)
		defer cancel()
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(aguiBody))
		require.NoError(t, err)
		request.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
		response, err := client.Do(request)
		require.NoError(t, err)
		defer func() { _ = response.Body.Close() }()
		events := readAGUIEvents(t, response.Body)
		require.Equal(t, agui.EventRunFinished, events[len(events)-1].Type)
		return reused
	}

	stream()
	time.Sleep(300 * time.Millisecond) // past the write deadline of the last write of the stream
	require.True(t, stream(), "the connection was closed")
}

func Test_streamWriteTimeout(t *testing.T) {
	t.Parallel()

	require.Equal(t, 5*time.Second, streamWriteTimeout(0))
	require.Zero(t, streamWriteTimeout(-1), "a negative value turns the cut off")
	require.Zero(t, streamWriteTimeout(-time.Hour))
	require.Equal(t, time.Nanosecond, streamWriteTimeout(time.Nanosecond))
	require.Equal(t, time.Minute, streamWriteTimeout(time.Minute), "a longer timeout is used as it is")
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

// fakeRun is a supervised run that records what the end of its stream does with it.
type fakeRun struct {
	mu    sync.Mutex
	calls []string
}

func (f *fakeRun) Cancel() { f.record("cancel") }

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

func text(err error) string {
	if err == nil {
		return "ok"
	}
	return err.Error()
}

func Test_streamEnd(t *testing.T) {
	t.Parallel()

	failure := errors.New("the client went away")
	newEnd := func() (*streamEnd, *fakeRun) {
		run := new(fakeRun)
		return newStreamEnd(run, func(err error) { run.record("close " + text(err)) }), run
	}

	t.Run("reports the verdict of the stream, once", func(t *testing.T) {
		t.Parallel()

		end, run := newEnd()
		end.streamEnded(failure)
		var wg sync.WaitGroup
		for range 3 {
			wg.Go(func() { end.release(nil) })
		}
		wg.Wait()
		end.release(nil)
		require.Equal(t, "end the client went away, close the client went away, cancel", run.recorded(),
			"the run is ended, OnClose is told and the run lets go of its timers, each once")
	})

	t.Run("without a verdict, what ended the stream", func(t *testing.T) {
		t.Parallel()

		end, run := newEnd()
		end.release(errStreamFailed)
		require.Equal(t, "end "+text(errStreamFailed)+", close "+text(errStreamFailed)+", cancel", run.recorded())
	})

	t.Run("a stream that the handler took back reports nothing", func(t *testing.T) {
		t.Parallel()

		end, run := newEnd()
		end.quiet.Store(true)
		end.release(errStreamFailed)
		require.Equal(t, "cancel", run.recorded(), "the run lets go of its timers, and neither a run nor a stream ended")
	})
}

// gaveUpWhileSetUp is the context of a request that a middleware gives up on while the
// stream is set up: the first check finds it alive, the next ones do not.
type gaveUpWhileSetUp struct {
	context.Context
	checks atomic.Int32
}

func (c *gaveUpWhileSetUp) Err() error {
	if c.checks.Add(1) == 1 {
		return nil
	}
	return context.DeadlineExceeded
}

func Test_serveStream_ARequestThatAMiddlewareGaveUpOnWhileTheStreamWasSetUp(t *testing.T) {
	t.Parallel()

	// The Cache-Control that a middleware set before goes out with the error, every line of it, and
	// none if none did.
	for name, cacheControl := range map[string][]string{
		"no Cache-Control":                    nil,
		"the Cache-Control of a middleware":   {"no-store"},
		"Cache-Control on more than one line": {"private", "no-store"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			app := fiber.New()
			c := app.AcquireCtx(new(fasthttp.RequestCtx))
			t.Cleanup(func() { app.ReleaseCtx(c) })
			c.SetContext(&gaveUpWhileSetUp{Context: context.Background()})
			for _, value := range cacheControl {
				c.Response().Header.Add(fiber.HeaderCacheControl, value)
			}
			cfg := StreamConfig[struct{}, struct{}]{
				OnRunEnd: func(struct{}, *ai.RunInfo, error) { t.Error("OnRunEnd was called for a stream that was taken back") },
				OnClose:  func(struct{}, error) { t.Error("OnClose was called for a stream that was taken back") },
			}

			err := serveTestStream(c, &cfg, func(context.Context, func(data []byte) error) error {
				t.Error("the stream started")
				return nil
			})
			require.ErrorIs(t, err, context.DeadlineExceeded)
			_, ok := errors.AsType[*Error](err)
			require.True(t, ok, "whoever still answers the request reads its status, as from Run")
			response := &c.RequestCtx().Response
			require.False(t, response.IsBodyStream(), "nothing is sent")
			require.Empty(t, response.Body())
			require.NotEqual(t, fiber.MIMETextEventStream, string(response.Header.ContentType()), "the answer is not an event stream")
			var sent []string
			for _, value := range response.Header.PeekAll(fiber.HeaderCacheControl) {
				sent = append(sent, string(value))
			}
			require.Equal(t, cacheControl, sent)
			require.Empty(t, response.Header.Peek("X-Accel-Buffering"))
		})
	}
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

// fatalRecorder is a testing.TB that records how a test failed, instead of failing.
type fatalRecorder struct {
	testing.TB
	failure string
}

func (r *fatalRecorder) Helper() {}

func (r *fatalRecorder) Fatalf(format string, args ...any) {
	r.failure = fmt.Sprintf(format, args...)
	runtime.Goexit()
}

func fatalMessage(fn func(t testing.TB)) string {
	r := new(fatalRecorder)
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn(r)
	}()
	<-done
	return r.failure
}

func Test_sseReader(t *testing.T) {
	t.Parallel()

	stream := ": heartbeat\n\n" +
		"\n\n" + // empty lines between records are not records
		"data: a\n\n" +
		"event: custom\ndata: b1\ndata: b2\n\n" +
		"retry: 100\n\n" +
		"data:c1\ndata\ndata:  c2\nData: ignored\n\n" + // the space after the colon is optional
		"data: d\r\n\r\n" +
		"data: cut off"
	reader := newSSEReader(strings.NewReader(stream))

	record, ok := reader.Next()
	require.True(t, ok)
	require.Equal(t, sseRecord{Heartbeat: true}, record)

	record, ok = reader.Next()
	require.True(t, ok)
	require.Equal(t, sseRecord{Data: "a"}, record)

	record, ok = reader.Next()
	require.True(t, ok)
	require.Equal(t, sseRecord{Data: "b1\nb2"}, record, "the data lines of a record are joined")

	data, ok := reader.NextData()
	require.True(t, ok)
	require.Equal(t, "c1\n\n c2", data, "a field without a value, and one space after the colon, are as in the format")

	data, ok = reader.NextData()
	require.True(t, ok)
	require.Equal(t, "d", data, "lines can end with CRLF")

	data, ok = reader.NextData()
	require.False(t, ok, "heartbeats are skipped, and the record that was cut off is dropped")
	require.Empty(t, data)
	require.NoError(t, reader.Err())
}

func Test_sseReader_LongRecords(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("x", 5<<20) // one event is one line, however large it is
	reader := newSSEReader(strings.NewReader("data: " + long + "\n\n"))

	data, ok := reader.NextData()
	require.True(t, ok)
	require.Equal(t, long, data)
}

func Test_sseReader_Err(t *testing.T) {
	t.Parallel()

	boom := errors.New("connection reset")
	reader := newSSEReader(iotest.ErrReader(boom))

	_, ok := reader.Next()
	require.False(t, ok)
	require.ErrorIs(t, reader.Err(), boom)
}

func Test_readAGUIEvents(t *testing.T) {
	t.Parallel()

	body := `: heartbeat

data: {"type":"RUN_STARTED","threadId":"t","runId":"r"}

data: {"type":"TEXT_MESSAGE_CONTENT","messageId":"m","delta":"Hel"}

data: {"type":"TEXT_MESSAGE_CONTENT","messageId":"m","delta":"lo"}

data: {"type":"RUN_FINISHED"}

`
	events := readAGUIEvents(t, strings.NewReader(body))
	require.Len(t, events, 4, "the heartbeat is not an event")
	require.Equal(t, agui.EventRunStarted, events[0].Type)
	require.Equal(t, agui.EventRunFinished, events[3].Type)
	require.Equal(t, "Hello", aguiText(events))

	require.Empty(t, readAGUIEvents(t, strings.NewReader("")))
	require.Empty(t, aguiText(nil))
}

func Test_readAGUIEvents_Fails(t *testing.T) {
	t.Parallel()

	message := fatalMessage(func(t testing.TB) {
		readAGUIEvents(t, strings.NewReader("data: {not json\n\n"))
	})
	require.Contains(t, message, "decode AG-UI event")
	require.Contains(t, message, "{not json")

	message = fatalMessage(func(t testing.TB) {
		readAGUIEvents(t, iotest.ErrReader(errors.New("connection reset")))
	})
	require.Contains(t, message, "read the stream: connection reset")
}

func Test_readVercelChunks(t *testing.T) {
	t.Parallel()

	body := `data: {"type":"start"}

data: {"type":"text-delta","id":"t","delta":"Hel"}

: heartbeat

data: {"type":"text-delta","id":"t","delta":"lo"}

data: {"type":"finish"}

data: [DONE]

`
	chunks, done := readVercelChunks(t, strings.NewReader(body))
	require.True(t, done)
	require.Len(t, chunks, 4)
	require.Equal(t, vercel.ChunkStart, chunks[0].Type)
	require.Equal(t, "Hello", vercelText(chunks))

	chunks, done = readVercelChunks(t, strings.NewReader("data:"+`{"type":"start"}`+"\n\ndata:[DONE]\n\n"))
	require.True(t, done, "the space after the colon is optional")
	require.Len(t, chunks, 1)

	chunks, done = readVercelChunks(t, strings.NewReader(`data: {"type":"abort"}`+"\n\n"))
	require.False(t, done, "a stream without [DONE] is reported")
	require.Len(t, chunks, 1)

	require.Empty(t, vercelText(nil))
}

func Test_readVercelChunks_Fails(t *testing.T) {
	t.Parallel()

	message := fatalMessage(func(t testing.TB) {
		readVercelChunks(t, strings.NewReader("data: {not json\n\n"))
	})
	require.Contains(t, message, "decode Vercel AI chunk")

	message = fatalMessage(func(t testing.TB) {
		readVercelChunks(t, strings.NewReader("data: [DONE]\n\ndata: {\"type\":\"start\"}\n\n"))
	})
	require.Contains(t, message, "chunk after [DONE]")

	message = fatalMessage(func(t testing.TB) {
		readVercelChunks(t, strings.NewReader("data: {\"type\":\"start\"}\n\ndata: [DONE]\n\ndata: [DONE]\n\n"))
	})
	require.Contains(t, message, "chunk after [DONE]", "a stream ends once")

	message = fatalMessage(func(t testing.TB) {
		readVercelChunks(t, iotest.ErrReader(errors.New("connection reset")))
	})
	require.Contains(t, message, "read the stream: connection reset")
}

// benchmarkStream runs whole requests: the admission, a run that streams deltas chunks, the events.
func benchmarkStream[Config any](
	b *testing.B, path, body string, handler func(*ai.Agent[struct{}, string], ...Config) fiber.Handler,
) {
	for _, deltas := range []int{1, 100} {
		b.Run(fmt.Sprintf("%d deltas", deltas), func(b *testing.B) {
			app := fiber.New()
			app.Post(path, handler(ai.NewAgent[struct{}, string](streamingModel{deltas})))
			serveRequest := app.Handler()
			b.ReportAllocs()
			for b.Loop() {
				serve(b, serveRequest, path, body)
			}
		})
	}
}

func Benchmark_AGUI(b *testing.B) {
	benchmarkStream(b, "/agui", aguiBody, AGUI[struct{}, string])
}

func Benchmark_Vercel(b *testing.B) {
	benchmarkStream(b, "/chat", vercelBody, Vercel[struct{}, string])
}

func Test_InvalidPendingMessagesDoNotRaiseTheElementLimit(t *testing.T) {
	t.Parallel()

	limits := requestLimits{maxArrayElements: 10}
	pending := func(text string) vercel.UIMessage {
		return vercel.UIMessage{Metadata: map[string]any{ai.PendingMessagesMetadataKey: text}}
	}
	messages := []vercel.UIMessage{pending(strings.Repeat(":", 100)), pending("[" + strings.Repeat("0,", 50) + "0]")}
	require.ErrorIs(t, limits.checkPending(messages, 0), errTooManyElements)
}
