package pydanticai_test

import (
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptrace"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ai "github.com/Kludex/pydantic-ai-go/ai"
	"github.com/Kludex/pydantic-ai-go/ai/models/fakes"
	"github.com/Kludex/pydantic-ai-go/ai/ui/agui"
	"github.com/gofiber/contrib/v3/pydanticai"
	"github.com/gofiber/contrib/v3/pydanticai/internal/agenttest"
	"github.com/gofiber/contrib/v3/pydanticai/pydanticaitest"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/compress"
	recoverer "github.com/gofiber/fiber/v3/middleware/recover"
	"github.com/gofiber/fiber/v3/middleware/requestid"
	"github.com/gofiber/fiber/v3/middleware/timeout"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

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
	app.Post("/agui", pydanticai.AGUI(agent, pydanticai.AGUIConfig[userDeps]{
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
	_, ok := pydanticaitest.NewReader(conn).NextData()
	require.True(t, ok)
	agenttest.Receive(t, started, "the tool call")
	require.NoError(t, conn.Close())
	agenttest.Receive(t, canceled, "the cancellation of the run") // the heartbeats fail and fasthttp gives up on the response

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
	got := agenttest.Receive(t, late, "the tool")
	require.Equal(t, "AAAAAAAAAAAA", got.user, "the dependencies of the run")
	require.Equal(t, "request-A-0000000001", got.requestID, "the value of the middleware in the context of the run")
	require.Equal(t, "tenant-A", got.tenant, "the Locals of the request")
}

func Test_AGUI_APanicInOnCloseIsRecovered(t *testing.T) {
	// Not parallel: CaptureLog replaces the global log.
	logs := agenttest.CaptureLog(t)

	called := make(chan struct{}, 2)
	handler := pydanticai.AGUI(ai.NewAgent[struct{}, string](fakes.NewTestModel()), pydanticai.AGUIConfig[struct{}]{
		OnClose: func(struct{}, error) {
			called <- struct{}{}
			panic("bug in OnClose")
		},
	})
	app := newApp("/agui", handler)

	for range 2 {
		resp, _ := post(t, app, "/agui", aguiBody)
		require.Equal(t, fiber.StatusOK, resp.StatusCode)
		agenttest.Receive(t, called, "OnClose")
	}
	require.Eventually(t, func() bool {
		return strings.Count(logs.String(), "panic in OnClose: bug in OnClose") == 2
	}, observeTimeout, 10*time.Millisecond, logs.String())
}

func Test_ARequestWithoutCallbacksLogsNothing(t *testing.T) {
	// Not parallel: CaptureLog replaces the global log.
	logs := agenttest.CaptureLog(t)

	// A nil callback that was called would panic, which the handlers log.
	agent := ai.NewAgent[struct{}, string](agenttest.Answering("hello"))
	for _, test := range []struct {
		name    string
		handler fiber.Handler
		body    string
	}{
		{"AGUI", pydanticai.AGUI(agent), aguiBody},
		{"Vercel", pydanticai.Vercel(agent), vercelBody},
		{"Run", pydanticai.Run(agent), runBody},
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
	app.Post("/ask", pydanticai.Run(agent, pydanticai.RunConfig[struct{}, string]{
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
	require.ErrorContains(t, agenttest.Receive(t, closed, "OnClose"), "panic in the run: "+value)
	end := agenttest.Receive(t, ends, "OnRunEnd")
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
	// Not parallel, nor are the subtests: CaptureLog replaces the global log.
	logs := agenttest.CaptureLog(t)

	for name, test := range map[string]struct {
		agent *ai.Agent[struct{}, string]
		value string
	}{
		"a tool":    {panicAgent(), "kaboom"},
		"the model": {ai.NewAgent[struct{}, string](agenttest.Panicking("model kaboom")), "model kaboom"},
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
			register(app, pydanticai.AGUI(agent, pydanticai.AGUIConfig[struct{}]{
				OnClose: func(_ struct{}, err error) { closed <- err },
			}))

			resp, body := do(t, app, fiber.MethodPost, "/agui", fiber.MIMEApplicationJSON, aguiBody, fiber.TestConfig{Timeout: 3 * time.Second, FailOnTimeout: true})
			require.Equal(t, fiber.StatusOK, resp.StatusCode)
			events := aguiEvents(t, body)
			last := events[len(events)-1]
			require.Equal(t, agui.EventRunFinished, last.Type, body)
			require.NotNil(t, last.Outcome)
			require.Equal(t, "success", last.Outcome.Type)
			require.Equal(t, "done", pydanticaitest.AGUIText(events))
			require.NoError(t, agenttest.Receive(t, closed, "OnClose"))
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
				return pydanticai.AGUI(agent, pydanticai.AGUIConfig[struct{}]{Deps: slowDeps})
			},
		},
		{
			name: "Vercel", path: "/chat", body: vercelBody,
			handle: func(agent *ai.Agent[struct{}, string]) fiber.Handler {
				return pydanticai.Vercel(agent, pydanticai.VercelConfig[struct{}]{Deps: slowDeps})
			},
		},
		{
			name: "Run", path: "/run", body: runBody,
			handle: func(agent *ai.Agent[struct{}, string]) fiber.Handler {
				return pydanticai.Run(agent, pydanticai.RunConfig[struct{}, string]{Deps: slowDeps})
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
				return pydanticai.MCP(agent, pydanticai.MCPConfig[struct{}]{Deps: slowDeps})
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
			require.ErrorIs(t, agenttest.Receive(t, returned, "the handler"), context.DeadlineExceeded)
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
			return pydanticai.AGUI(agent, pydanticai.AGUIConfig[struct{}]{
				OnRunEnd: end, OnClose: func(struct{}, error) { end(struct{}{}, nil, nil) },
			})
		}},
		"Vercel": {vercelBody, func(agent *ai.Agent[struct{}, string], end onRunEnd) fiber.Handler {
			return pydanticai.Vercel(agent, pydanticai.VercelConfig[struct{}]{
				OnRunEnd: end, OnClose: func(struct{}, error) { end(struct{}{}, nil, nil) },
			})
		}},
		"Run": {runBody, func(agent *ai.Agent[struct{}, string], end onRunEnd) fiber.Handler {
			return pydanticai.Run(agent, pydanticai.RunConfig[struct{}, string]{OnRunEnd: end})
		}},
		"MCP": {callMessage, func(agent *ai.Agent[struct{}, string], end onRunEnd) fiber.Handler {
			return pydanticai.MCP(agent, pydanticai.MCPConfig[struct{}]{OnRunEnd: end})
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

// The sse middleware reports a write that failed when the handler of the stream returns
// no error: for a run that completed, a heartbeat that its client no longer took.
func Test_AWriteThatFailsAfterTheRunCompletedDoesNotFailTheStream(t *testing.T) {
	t.Parallel()

	closed := make(chan error, 1)
	cfg := &pydanticai.StreamConfig[struct{}, struct{}]{
		HeartbeatInterval: 20 * time.Millisecond,
		OnClose:           func(_ struct{}, err error) { closed <- err },
	}
	app := newApp("/", func(c fiber.Ctx) error {
		return pydanticai.ServeStream(c, cfg, func(ctx context.Context, send func(data []byte) error) error {
			if err := send([]byte("the run completed")); err != nil {
				return err
			}
			<-ctx.Done() // a heartbeat failed: the client left
			return nil
		})
	})

	response, closeConnection := openStream(t, listen(t, app)+"/", "")
	_, ok := pydanticaitest.NewReader(response.Body).NextData()
	require.True(t, ok)
	closeConnection()
	require.NoError(t, agenttest.Receive(t, closed, "OnClose"))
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
			require.ErrorIs(t, agenttest.Receive(t, closed, "OnClose"), ai.ErrUsageLimitExceeded)
		})
	}
	t.Run("MCP", func(t *testing.T) {
		t.Parallel()
		ends := make(chan error, 1)
		app := mcpApp(pydanticai.MCP(weatherAgent(), pydanticai.MCPConfig[struct{}]{
			RunOptions: limited,
			OnRunEnd:   func(_ struct{}, _ *ai.RunInfo, err error) { ends <- err },
		}))

		result := mcpAsk(t, mcpConnect(t, mcpServe(t, app), ""), "Hello")
		require.True(t, result.IsError)
		require.Equal(t, "Too Many Requests", mcpResultText(t, result))
		require.ErrorIs(t, agenttest.Receive(t, ends, "OnRunEnd"), ai.ErrUsageLimitExceeded)
	})
}

func Test_APanicInErrorMessageEndsTheStreamWithAnError(t *testing.T) {
	// Not parallel, nor are the subtests: CaptureLog replaces the global log.
	logs := agenttest.CaptureLog(t)

	secret := errors.New("provider rejected the key sk-secret")
	errorMessage := func(error) string { panic("bug in ErrorMessage") }
	tests := map[string]struct {
		agent  func() *ai.Agent[struct{}, string]
		closed func(t *testing.T, err error)
	}{
		"a failed run": {
			agent:  func() *ai.Agent[struct{}, string] { return ai.NewAgent[struct{}, string](agenttest.Failing(secret)) },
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
				test.closed(t, agenttest.Receive(t, closed, "OnClose"))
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
				return agenttest.Receive(t, ends, "OnRunEnd")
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
				end := run(t, ai.NewAgent[userDeps, string](agenttest.Failing(secret)), protocol.body)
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
				require.Equal(t, "OnRunEnd", agenttest.Receive(t, order, "the first callback"))
				require.Equal(t, "OnClose", agenttest.Receive(t, order, "the second callback"))
			})
		})
	}
}

func Test_Run_OnRunEnd(t *testing.T) {
	t.Parallel()

	secret := errors.New("provider rejected the key sk-secret")

	t.Run("a completed run", func(t *testing.T) {
		t.Parallel()

		ends := make(chan runEnd, 1)
		app := newApp("/ask", pydanticai.Run(ai.NewAgent[userDeps, string](fakes.NewTestModel()), pydanticai.RunConfig[userDeps, string]{
			Deps:     userFromQuery,
			OnRunEnd: func(deps userDeps, run *ai.RunInfo, err error) { ends <- runEnd{deps: deps, run: run, err: err} },
		}))

		resp, _ := post(t, app, "/ask?user=alice", runBody)
		require.Equal(t, fiber.StatusOK, resp.StatusCode)
		end := agenttest.Receive(t, ends, "OnRunEnd")
		require.NoError(t, end.err)
		require.Equal(t, userDeps{User: "alice"}, end.deps)
		require.NotNil(t, end.run)
		require.Positive(t, end.run.Usage().Requests)
	})

	t.Run("a failed run", func(t *testing.T) {
		t.Parallel()

		ends := make(chan runEnd, 1)
		app := newApp("/ask", pydanticai.Run(ai.NewAgent[struct{}, string](agenttest.Failing(secret)), pydanticai.RunConfig[struct{}, string]{
			OnRunEnd: func(_ struct{}, run *ai.RunInfo, err error) { ends <- runEnd{run: run, err: err} },
		}))

		resp, body := post(t, app, "/ask", runBody)
		require.Equal(t, fiber.StatusInternalServerError, resp.StatusCode)
		require.NotContains(t, body, "sk-secret")
		end := agenttest.Receive(t, ends, "OnRunEnd")
		require.ErrorIs(t, end.err, secret)
		require.NotNil(t, end.run)
	})

	t.Run("a run that panics", func(t *testing.T) {
		t.Parallel()

		app, ends, recovered := runBehindRecover(ai.NewAgent[struct{}, string](agenttest.Panicking("model kaboom")))

		resp, _ := post(t, app, "/ask", runBody)
		require.Equal(t, fiber.StatusInternalServerError, resp.StatusCode)
		require.Equal(t, "model kaboom", agenttest.Receive(t, recovered, "the recover middleware"), "the panic goes on to the recover middleware")
		end := agenttest.Receive(t, ends, "OnRunEnd")
		require.ErrorContains(t, end.err, "panic in the run: model kaboom")
		require.NotNil(t, end.run)
	})

	t.Run("a request that never reached the agent", func(t *testing.T) {
		t.Parallel()

		var called bool
		app := newApp("/ask", pydanticai.Run(ai.NewAgent[struct{}, string](fakes.NewTestModel()), pydanticai.RunConfig[struct{}, string]{
			OnRunEnd: func(struct{}, *ai.RunInfo, error) { called = true },
		}))

		resp, _ := post(t, app, "/ask", `{}`)
		require.Equal(t, fiber.StatusBadRequest, resp.StatusCode)
		require.False(t, called)
	})
}

func Test_OnRunEnd_APanicIsRecovered(t *testing.T) {
	// Not parallel: CaptureLog replaces the global log.
	logs := agenttest.CaptureLog(t)

	closed := make(chan error, 1)
	handler := pydanticai.AGUI(ai.NewAgent[struct{}, string](fakes.NewTestModel()), pydanticai.AGUIConfig[struct{}]{
		OnRunEnd: func(struct{}, *ai.RunInfo, error) { panic("bug in OnRunEnd") },
		OnClose:  func(_ struct{}, err error) { closed <- err },
	})

	resp, _ := post(t, newApp("/agui", handler), "/agui", aguiBody)
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.NoError(t, agenttest.Receive(t, closed, "OnClose"), "the panic in OnRunEnd does not take OnClose with it")
	require.Contains(t, logs.String(), "panic in OnRunEnd: bug in OnRunEnd")

	app := newApp("/ask", pydanticai.Run(ai.NewAgent[struct{}, string](fakes.NewTestModel()), pydanticai.RunConfig[struct{}, string]{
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

			end := agenttest.Receive(t, ends, "OnRunEnd")
			require.ErrorIs(t, end.err, blocked)
			require.NotNil(t, end.run, "the run was started")
			require.Equal(t, seen.Load(), end.run.RunID)
		})
	}

	t.Run("Run", func(t *testing.T) {
		t.Parallel()

		var seen atomic.Value
		ends := make(chan runEnd, 1)
		app := newApp("/ask", pydanticai.Run(guarded(&seen), pydanticai.RunConfig[userDeps, string]{
			OnRunEnd: func(deps userDeps, run *ai.RunInfo, err error) { ends <- runEnd{deps: deps, run: run, err: err} },
		}))
		post(t, app, "/ask", runBody)

		end := agenttest.Receive(t, ends, "OnRunEnd")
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
	return lingeringModel{FunctionModel: agenttest.Answering("done"), closing: make(chan struct{}, 1)}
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
			require.NoError(t, agenttest.Receive(t, ends, "OnRunEnd"))
			require.NoError(t, agenttest.Receive(t, closed, "OnClose"))
		})
	}
}

// pydantic-ai-go runs the tool calls of one response on goroutines that nothing guards.

func Test_APanicInAConcurrentToolCallEndsTheRunWithAnError(t *testing.T) {
	// Not parallel, nor are the subtests: CaptureLog replaces the global log.
	logs := agenttest.CaptureLog(t)

	// The panic cancels "waiting", whose error comes first, and still outranks it.
	for _, calls := range [][]string{{"explode", "fine"}, {"fine", "explode"}, {"waiting", "explode"}} {
		agent := agenttest.ConcurrentAgent(calls...)
		name := strings.Join(calls, ", ")

		for _, protocol := range streamProtocols[struct{}]() {
			t.Run(protocol.name+": "+name, func(t *testing.T) { requirePanicFails(t, protocol, agent, "kaboom") })
		}

		t.Run("Run: "+name, func(t *testing.T) {
			app, ends, recovered := runBehindRecover(agent)

			resp, body := post(t, app, "/ask", runBody)
			require.Equal(t, fiber.StatusInternalServerError, resp.StatusCode)
			require.NotContains(t, body, "kaboom", "the value of the panic stays on the server")
			end := agenttest.Receive(t, ends, "OnRunEnd")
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

			agent := ai.NewAgent[struct{}, string](agenttest.ToolCalls("first", "second"))
			started := make(chan struct{}, 2)
			slowTools(agent, started)
			closed := make(chan error, 1)
			app := newApp(protocol.path, protocol.handler(agent, streamConfig[struct{}]{
				HeartbeatInterval: 20 * time.Millisecond,
				OnClose:           func(_ struct{}, err error) { closed <- err },
			}))

			response, closeConnection := openStream(t, listen(t, app)+protocol.path, protocol.body)
			_, ok := pydanticaitest.NewReader(response.Body).NextData()
			require.True(t, ok)
			agenttest.Receive(t, started, "the first tool call")
			agenttest.Receive(t, started, "the second tool call")
			closeConnection()

			// The tools emit their results after the stream failed, which once ended the process.
			require.Error(t, agenttest.Receive(t, closed, "OnClose"))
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
	progress := ai.NewAgent[struct{}, string](agenttest.ToolCalls("progress", "slow"))
	ai.AddTool(progress, "progress", func(_ context.Context, rc *ai.RunContext[struct{}], _ struct{}) (string, error) {
		return "ok", rc.Emit(ai.NewCustomEvent("progress", unencodable{}))
	})
	slow(progress)
	// nan returns a result that neither the AG-UI adapter nor the Vercel handler can encode.
	nan := ai.NewAgent[struct{}, string](agenttest.ToolCalls("nan", "slow"))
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
				require.Error(t, agenttest.Receive(t, closed, "OnClose"))
			})
		}
	}
}

// The AG-UI adapter stops when it cannot convert a tool result, and a tool emits later: the
// stream guard keeps that event from the loop that the adapter left.
func Test_AnAdapterThatStopsEarlyWhileAToolEmitsLater(t *testing.T) {
	t.Parallel()

	agent := ai.NewAgent[struct{}, string](agenttest.ToolCalls("nan", "late"))
	ai.AddSimpleTool(agent, "nan", func(context.Context, struct{}) (unencodableToolResult, error) {
		return unencodableToolResult{Value: math.NaN()}, nil
	})
	ai.AddTool(agent, "late", func(_ context.Context, rc *ai.RunContext[struct{}], _ struct{}) (string, error) {
		time.Sleep(300 * time.Millisecond)
		return "ok", rc.Emit(ai.NewCustomEvent("late", "x"))
	})
	closed := make(chan error, 1)
	handler := pydanticai.AGUI(agent, pydanticai.AGUIConfig[struct{}]{
		ErrorMessage: tellError,
		OnClose:      func(_ struct{}, err error) { closed <- err },
	})

	_, body := post(t, newApp("/agui", handler), "/agui", aguiBody)
	require.Contains(t, aguiFailure(t, body), "encode tool result", "the failure of the adapter, not a panic")
	require.NotContains(t, agenttest.Receive(t, closed, "OnClose").Error(), "panic")
}

// Each event that reaches the loop that the adapter left would panic, not only the first.
func Test_AnAdapterThatStopsEarlyWhileToolsEmitManyEventsLater(t *testing.T) {
	t.Parallel()

	agent := ai.NewAgent[struct{}, string](agenttest.ToolCalls("nan", "late1", "late2"))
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
	handler := pydanticai.AGUI(agent, pydanticai.AGUIConfig[struct{}]{
		ErrorMessage: tellError,
		OnClose:      func(_ struct{}, err error) { closed <- err },
	})

	_, body := post(t, newApp("/agui", handler), "/agui", aguiBody)
	require.Contains(t, aguiFailure(t, body), "encode tool result", "the failure of the adapter, not a panic")
	require.NotContains(t, agenttest.Receive(t, closed, "OnClose").Error(), "panic")
	// A panic after the test returned would be lost: wait for the tools.
	agenttest.Receive(t, finished, "the first late tool")
	agenttest.Receive(t, finished, "the second late tool")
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
	handler := pydanticai.AGUI(agent, pydanticai.AGUIConfig[struct{}]{
		ErrorMessage: tellError,
		OnClose:      func(_ struct{}, err error) { closed <- err },
	})

	_, body := post(t, newApp("/agui", handler), "/agui", aguiBody)
	require.Contains(t, aguiFailure(t, body), "encode")
	require.Error(t, agenttest.Receive(t, closed, "OnClose"))
	require.Never(t, func() bool { return modelCalls.Load() > 1 }, 300*time.Millisecond, 10*time.Millisecond,
		"the run went on after its stream failed")
}

type panickingResult struct{}

func (panickingResult) MarshalJSON() ([]byte, error) { panic("bug in MarshalJSON") }

// With more than one call, the result of a tool is emitted on the goroutine of its call,
// where the adapter and the encoding of the handler run.
func Test_APanicWhileHandlingAToolResultEndsTheRunWithAnError(t *testing.T) {
	// Not parallel, nor are the subtests: CaptureLog replaces the global log.
	logs := agenttest.CaptureLog(t)

	// A single call runs on the goroutine of the stream, two on goroutines of their own.
	for _, calls := range [][]string{{"report"}, {"report", "fine"}, {"fine", "report"}} {
		agent := ai.NewAgent[struct{}, string](agenttest.ToolCalls(calls...))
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
	// Not parallel, nor are the subtests: CaptureLog replaces the global log.
	logs := agenttest.CaptureLog(t)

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
			agent := ai.NewAgent[struct{}, string](agenttest.ToolCalls(calls...))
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
				require.ErrorContains(t, agenttest.Receive(t, ends, "OnRunEnd").err, "panic in the run: "+test.cause)
				require.Empty(t, recovered, "Run recovered the panic, not the recover middleware")
			})

			t.Run("MCP: "+name, func(t *testing.T) {
				ends := make(chan runEnd, 1)
				app := mcpApp(pydanticai.MCP(agent, pydanticai.MCPConfig[struct{}]{
					OnRunEnd: func(_ struct{}, run *ai.RunInfo, err error) { ends <- runEnd{run: run, err: err} },
				}))

				result := mcpAsk(t, mcpConnect(t, mcpServe(t, app), ""), "Hello")
				require.True(t, result.IsError)
				require.Equal(t, "Internal Server Error", mcpResultText(t, result))
				require.ErrorContains(t, agenttest.Receive(t, ends, "OnRunEnd").err, "panic in the run: "+test.cause)
			})
		}
	}
	require.Contains(t, logs.String(), "panic in the run: bug in the validator")
	require.Contains(t, logs.String(), "goroutine ", "the stack of the panic")
}

func Test_ARunThatAToolCanceledEndsWithoutAnError(t *testing.T) {
	t.Parallel()

	for _, protocol := range streamProtocols[userDeps]() {
		t.Run(protocol.name, func(t *testing.T) {
			t.Parallel()

			agent := ai.NewAgent[userDeps, string](agenttest.ToolCalls("stop"))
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
			require.NoError(t, agenttest.Receive(t, closed, "OnClose").err, "a run that a tool canceled ended normally")
			end := agenttest.Receive(t, ends, "OnRunEnd")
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
	// Not parallel: a panic would go to the log, which CaptureLog replaces.
	logs := agenttest.CaptureLog(t)

	stopped, finished := make(chan struct{}), make(chan struct{})
	agent := ai.NewAgent[struct{}, string](agenttest.ToolCalls("fast", "late"))
	ai.AddSimpleTool(agent, "fast", func(context.Context, struct{}) (string, error) { return "ok", nil })
	ai.AddTool(agent, "late", func(_ context.Context, rc *ai.RunContext[struct{}], _ struct{}) (string, error) {
		defer close(finished)
		<-stopped
		time.Sleep(100 * time.Millisecond) // the stream is over by now
		return "ok", rc.Emit(ai.NewCustomEvent("progress", "late"))
	})
	closed := make(chan error, 1)
	handler := pydanticai.AGUI(agent, pydanticai.AGUIConfig[struct{}]{
		RunOptions: func(fiber.Ctx) ([]ai.RunOption, error) {
			return []ai.RunOption{ai.WithRunCapabilities(&rejectingProcessor{stopped: stopped})}, nil
		},
		ErrorMessage: tellError,
		OnClose:      func(_ struct{}, err error) { closed <- err },
	})

	_, body := post(t, newApp("/agui", handler), "/agui", aguiBody)
	require.Equal(t, "rejected by the application", aguiFailure(t, body))
	require.Equal(t, 1, strings.Count(body, `"RUN_ERROR"`), "the failure is told once")
	require.ErrorIs(t, agenttest.Receive(t, closed, "OnClose"), errRejected)
	agenttest.Receive(t, finished, "the late tool") // a panic after the test returned would be lost
	require.NotContains(t, logs.String(), "panic")
}

func Test_CancelOnShutdown(t *testing.T) {
	t.Parallel()

	for _, protocol := range streamProtocols[struct{}]() {
		t.Run(protocol.name, func(t *testing.T) {
			t.Parallel()

			model, started, canceled := agenttest.Blocking()
			closed := make(chan error, 1)
			app := newApp(protocol.path, protocol.handler(ai.NewAgent[struct{}, string](model), streamConfig[struct{}]{
				CancelOnShutdown: true,
				OnClose:          func(_ struct{}, err error) { closed <- err },
			}))
			response, _ := openStream(t, listen(t, app)+protocol.path, protocol.body)
			scanner := pydanticaitest.NewReader(response.Body)
			_, ok := scanner.NextData()
			require.True(t, ok)
			agenttest.Receive(t, started, "the model call")

			// The run does not end on its own, so a shutdown that waits for it takes the whole timeout.
			begin := time.Now()
			require.NoError(t, app.ShutdownWithTimeout(10*time.Second))
			require.Less(t, time.Since(begin), 5*time.Second, "the shutdown waited for the run")

			require.ErrorIs(t, agenttest.Receive(t, canceled, "the cancellation of the model call"), ai.ErrRunCancelled)
			require.ErrorIs(t, agenttest.Receive(t, closed, "OnClose"), ai.ErrRunCancelled)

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
	app := newApp("/agui", pydanticai.AGUI(ai.NewAgent[struct{}, string](fakes.NewTestModel()), pydanticai.AGUIConfig[struct{}]{
		CancelOnShutdown: true,
		OnClose:          func(_ struct{}, err error) { closed <- err },
	}))

	// A server that is not shutting down leaves the run alone.
	response, _ := openStream(t, listen(t, app)+"/agui", aguiBody)
	events := pydanticaitest.AGUIEvents(t, response.Body)
	require.Equal(t, agui.EventRunFinished, events[len(events)-1].Type)
	require.NoError(t, agenttest.Receive(t, closed, "OnClose"))
}

func Test_ShutdownWaitsForARunByDefault(t *testing.T) {
	t.Parallel()

	model, started, canceled := agenttest.Blocking()
	app := newApp("/agui", pydanticai.AGUI(ai.NewAgent[struct{}, string](model), pydanticai.AGUIConfig[struct{}]{
		HeartbeatInterval: 20 * time.Millisecond, // notices the client that leaves at the end
	}))
	response, closeConnection := openStream(t, listen(t, app)+"/agui", aguiBody)
	_, ok := pydanticaitest.NewReader(response.Body).NextData()
	require.True(t, ok)
	agenttest.Receive(t, started, "the model call")

	require.ErrorIs(t, app.ShutdownWithTimeout(200*time.Millisecond), context.DeadlineExceeded)
	select {
	case <-canceled:
		t.Fatal("the shutdown canceled the run without CancelOnShutdown")
	default:
	}

	closeConnection()
	require.ErrorIs(t, agenttest.Receive(t, canceled, "the cancellation of the model call"), context.Canceled)
}

func Test_CancelOnShutdownDoesNotWaitForAClientThatStoppedReading(t *testing.T) {
	t.Parallel()

	closed := make(chan error, 1)
	app := fiber.New()
	app.Post("/agui", pydanticai.AGUI(talkativeAgent(), pydanticai.WithStreamEndGrace(pydanticai.AGUIConfig[struct{}]{
		CancelOnShutdown: true,
		OnClose:          func(_ struct{}, err error) { closed <- err },
	}, 100*time.Millisecond)))

	postAndStopReading(t, app, "/agui", aguiBody)
	time.Sleep(300 * time.Millisecond) // the writes to the client block

	begin := time.Now()
	require.NoError(t, app.ShutdownWithTimeout(10*time.Second))
	require.Less(t, time.Since(begin), 5*time.Second, "the shutdown waited for the client")
	require.Error(t, agenttest.Receive(t, closed, "OnClose"))
}

func Test_AShutdownAfterTheRunCompletedDoesNotFailIt(t *testing.T) {
	t.Parallel()

	model := newLingeringModel()
	closed := make(chan error, 1)
	app := newApp("/agui", pydanticai.AGUI(ai.NewAgent[struct{}, string](model), pydanticai.AGUIConfig[struct{}]{
		CancelOnShutdown: true,
		OnClose:          func(_ struct{}, err error) { closed <- err },
	}))
	response, _ := openStream(t, listen(t, app)+"/agui", aguiBody)
	agenttest.Receive(t, model.closing, "the close of the model")
	require.NoError(t, app.ShutdownWithTimeout(observeTimeout))

	events := pydanticaitest.AGUIEvents(t, response.Body)
	last := events[len(events)-1]
	require.Equal(t, agui.EventRunFinished, last.Type)
	require.NotNil(t, last.Outcome, "the client was told that the run completed")
	require.NoError(t, agenttest.Receive(t, closed, "OnClose"))
}

// A RequestCtx that no fasthttp.Server serves, as tests build one, gets the whole stream.
func Test_ARequestCtxWithoutAServer(t *testing.T) {
	t.Parallel()

	for _, cancelOnShutdown := range []bool{false, true} {
		t.Run(fmt.Sprintf("AG-UI, CancelOnShutdown: %v", cancelOnShutdown), func(t *testing.T) {
			t.Parallel()

			closed := make(chan error, 1)
			app := newApp("/agui", pydanticai.AGUI(ai.NewAgent[struct{}, string](fakes.NewTestModel()), pydanticai.AGUIConfig[struct{}]{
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
			require.NoError(t, agenttest.Receive(t, closed, "OnClose"))
		})

		t.Run(fmt.Sprintf("Vercel, CancelOnShutdown: %v", cancelOnShutdown), func(t *testing.T) {
			t.Parallel()

			handler := pydanticai.Vercel(ai.NewAgent[struct{}, string](fakes.NewTestModel()), pydanticai.VercelConfig[struct{}]{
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

// app.Test hands the body over once the handler is done, so these tests use a real socket.

func listen(t *testing.T, app *fiber.App) string {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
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
	url := listen(t, newApp("/agui", pydanticai.AGUI(ai.NewAgent[struct{}, string](model)))) + "/agui"

	response, _ := openStream(t, url, aguiBody)
	require.Equal(t, fiber.StatusOK, response.StatusCode)
	require.Contains(t, response.TransferEncoding, "chunked")
	scanner := pydanticaitest.NewReader(response.Body)

	record, ok := scanner.NextData()
	require.True(t, ok)
	require.Contains(t, record, `"type":"RUN_STARTED"`)

	close(release)
	rest := strings.Join(drain(scanner), "")
	require.Contains(t, rest, "late answer")
	require.Contains(t, rest, `"type":"RUN_FINISHED"`)
}

func Test_AGUI_StreamsThroughCompress(t *testing.T) {
	t.Parallel()

	model, release := gatedModel("late answer")
	closed := make(chan error, 1)
	app := fiber.New()
	app.Use(compress.New())
	app.Post("/agui", pydanticai.AGUI(ai.NewAgent[struct{}, string](model), pydanticai.AGUIConfig[struct{}]{
		OnClose: func(_ struct{}, err error) { closed <- err },
	}))

	response, _ := openStream(t, listen(t, app)+"/agui", aguiBody, func(request *http.Request) {
		request.Header.Set(fiber.HeaderAcceptEncoding, "gzip") // set by hand, so net/http leaves the body encoded
	})
	require.Equal(t, "gzip", response.Header.Get(fiber.HeaderContentEncoding))
	reader, err := gzip.NewReader(response.Body)
	require.NoError(t, err)
	scanner := pydanticaitest.NewReader(reader)

	record, ok := scanner.NextData()
	require.True(t, ok)
	require.Contains(t, record, `"type":"RUN_STARTED"`)

	close(release)
	require.Contains(t, strings.Join(drain(scanner), ""), `"type":"RUN_FINISHED"`)
	// Closing the compressed body closes the body of the handler, which ends the hold.
	require.NoError(t, agenttest.Receive(t, closed, "OnClose"))
}

func Test_ClosedSocketCancelsRun(t *testing.T) {
	t.Parallel()

	for _, protocol := range streamProtocols[userDeps]() {
		t.Run(protocol.name, func(t *testing.T) {
			t.Parallel()

			model, started, canceled := agenttest.Blocking()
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
			record, ok := pydanticaitest.NewReader(response.Body).NextData()
			require.True(t, ok)
			require.Contains(t, record, protocol.startRecord)
			agenttest.Receive(t, started, "the model call")

			closeConnection()

			require.ErrorIs(t, agenttest.Receive(t, canceled, "the cancellation of the model call"), context.Canceled)
			require.Error(t, agenttest.Receive(t, closed, "OnClose"))
			// The run was canceled, and what it used so far is still reported.
			end := agenttest.Receive(t, ends, "OnRunEnd")
			require.Error(t, end.err)
			require.Equal(t, userDeps{User: "alice"}, end.deps)
			require.NotNil(t, end.run)
			require.NotEmpty(t, end.run.Messages(), "the prompt of the run")
		})
	}
}

func Test_AGUI_ClosedSocketCancelsRunBehindCompress(t *testing.T) {
	t.Parallel()

	model, started, canceled := agenttest.Blocking()
	closed := make(chan error, 1)
	app := fiber.New()
	app.Use(compress.New())
	app.Post("/agui", pydanticai.AGUI(ai.NewAgent[struct{}, string](model), pydanticai.AGUIConfig[struct{}]{
		HeartbeatInterval: 20 * time.Millisecond,
		OnClose:           func(_ struct{}, err error) { closed <- err },
	}))

	response, closeConnection := openStream(t, listen(t, app)+"/agui", aguiBody, func(request *http.Request) {
		request.Header.Set(fiber.HeaderAcceptEncoding, "gzip")
	})
	reader, err := gzip.NewReader(response.Body)
	require.NoError(t, err)
	record, ok := pydanticaitest.NewReader(reader).NextData()
	require.True(t, ok)
	require.Contains(t, record, `"type":"RUN_STARTED"`)
	agenttest.Receive(t, started, "the model call")

	closeConnection()

	require.ErrorIs(t, agenttest.Receive(t, canceled, "the cancellation of the model call"), context.Canceled)
	require.Error(t, agenttest.Receive(t, closed, "OnClose"))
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

	const timeout, grace = 100 * time.Millisecond, 20 * time.Millisecond
	model, called := unreachableModel()
	closed := make(chan error, 1)
	stream := pydanticai.AGUI(ai.NewAgent[struct{}, string](model), pydanticai.WithStreamEndGrace(pydanticai.AGUIConfig[struct{}]{
		Timeout: timeout,
		OnClose: func(_ struct{}, err error) { closed <- err },
	}, grace))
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
	status := func(request string) int {
		t.Helper()
		_, err := io.WriteString(conn, request)
		require.NoError(t, err)
		response, err := http.ReadResponse(responses, nil)
		require.NoError(t, err, "the connection was closed")
		_, err = io.Copy(io.Discard, response.Body)
		require.NoError(t, err)
		return response.StatusCode
	}

	require.Equal(t, fiber.StatusServiceUnavailable, status(fmt.Sprintf(
		"POST /agui HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s",
		len(aguiBody), aguiBody)))
	require.ErrorIs(t, agenttest.Receive(t, closed, "OnClose"), ai.ErrRunCancelled)

	// Timeout ends the run now, and nothing of its stream is written to a client that could have stopped reading.
	time.Sleep(timeout + 10*grace)
	require.Equal(t, fiber.StatusOK, status("GET /ping HTTP/1.1\r\nHost: x\r\n\r\n"), "the connection serves the next request")
	require.False(t, called.Load(), "the agent ran for a response that was rewritten")
}

func Test_TimeoutEndsAStreamWhoseClientStoppedReading(t *testing.T) {
	t.Parallel()

	ends, closed := make(chan error, 1), make(chan error, 1)
	app := fiber.New()
	app.Post("/agui", pydanticai.AGUI(talkativeAgent(), pydanticai.WithStreamEndGrace(pydanticai.AGUIConfig[struct{}]{
		Timeout:  200 * time.Millisecond,
		OnRunEnd: func(_ struct{}, _ *ai.RunInfo, err error) { ends <- err },
		OnClose:  func(_ struct{}, err error) { closed <- err },
	}, 100*time.Millisecond)))

	// The run is stuck in a write that its context does not reach, until the grace closes the connection.
	postAndStopReading(t, app, "/agui", aguiBody)
	require.Error(t, agenttest.Receive(t, ends, "OnRunEnd"))
	require.Error(t, agenttest.Receive(t, closed, "OnClose"))
}

// stallingListener blocks every write after the first until the connection is closed.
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
	writes atomic.Int32
	closed chan struct{}
	once   sync.Once
}

func (c *stallingConn) Write(p []byte) (int, error) {
	if c.writes.Add(1) == 1 {
		return c.Conn.Write(p)
	}
	<-c.closed
	return 0, net.ErrClosed
}

func (c *stallingConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// The compressor closes the stream once it has read it, while the server still writes to the client.
func Test_CompressKeepsTheCutOfAClientThatStoppedReading(t *testing.T) {
	t.Parallel()

	for _, shutdown := range []bool{false, true} {
		t.Run(fmt.Sprintf("shutdown: %v", shutdown), func(t *testing.T) {
			t.Parallel()

			closed := make(chan error, 1)
			config := pydanticai.AGUIConfig[struct{}]{
				CancelOnShutdown: shutdown,
				OnClose:          func(_ struct{}, err error) { closed <- err },
			}
			if !shutdown {
				config.Timeout = 200 * time.Millisecond
			}
			app := fiber.New()
			app.Use(compress.New())
			app.Post("/agui", pydanticai.AGUI(ai.NewAgent[struct{}, string](fakes.NewTestModel()),
				pydanticai.WithStreamEndGrace(config, 50*time.Millisecond)))

			ln, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			go func() { _ = app.Listener(stallingListener{ln}, fiber.ListenConfig{DisableStartupMessage: true}) }()
			t.Cleanup(func() { _ = app.ShutdownWithTimeout(observeTimeout) })

			conn, err := net.Dial("tcp", ln.Addr().String())
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			_, err = fmt.Fprintf(conn, "POST /agui HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\n"+
				"Accept-Encoding: gzip\r\nContent-Length: %d\r\n\r\n%s", len(aguiBody), aguiBody)
			require.NoError(t, err)

			// The run is over, and the server is stuck writing the end of the stream.
			require.NoError(t, agenttest.Receive(t, closed, "OnClose"), "the run completed")
			if shutdown {
				require.NoError(t, app.ShutdownWithTimeout(observeTimeout), "the shutdown waited for the client")
			}

			// The connection is closed once the write was blocked for the grace.
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(observeTimeout)))
			_, err = io.Copy(io.Discard, conn)
			require.NoError(t, err, "the connection of the client was not closed")
		})
	}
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
	app := newApp("/agui", pydanticai.AGUI(agent, pydanticai.WithStreamEndGrace(pydanticai.AGUIConfig[struct{}]{
		Timeout: 200 * time.Millisecond,
		OnClose: func(_ struct{}, err error) { closed <- err },
	}, 100*time.Millisecond)))

	// The client reads, so nothing blocks: the stream is not cut.
	response, _ := openStream(t, listen(t, app)+"/agui", aguiBody)
	events := pydanticaitest.AGUIEvents(t, response.Body)
	last := events[len(events)-1]
	require.Equal(t, agui.EventRunFinished, last.Type)
	require.Nil(t, last.Outcome, "the run timed out")
	require.ErrorIs(t, agenttest.Receive(t, closed, "OnClose"), context.DeadlineExceeded)
}

func Test_AConnectionServesTheNextRequestAfterAStreamThatTimedOut(t *testing.T) {
	t.Parallel()

	for _, compressed := range []bool{false, true} {
		t.Run(fmt.Sprintf("compress: %v", compressed), func(t *testing.T) {
			t.Parallel()

			app := fiber.New()
			if compressed {
				app.Use(compress.New())
			}
			app.Post("/agui", pydanticai.AGUI(slowAgent(), pydanticai.WithStreamEndGrace(
				pydanticai.AGUIConfig[struct{}]{Timeout: 50 * time.Millisecond}, 100*time.Millisecond)))
			url := listen(t, app) + "/agui"
			client := &http.Client{Transport: &http.Transport{}} // asks for gzip, and decodes it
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
				require.Equal(t, compressed, response.Uncompressed, "the transport decoded the stream if it was compressed")
				events := pydanticaitest.AGUIEvents(t, response.Body)
				require.Equal(t, agui.EventRunFinished, events[len(events)-1].Type)
				return reused
			}

			stream()
			time.Sleep(300 * time.Millisecond) // past the grace
			require.True(t, stream(), "the connection was closed")
		})
	}
}
