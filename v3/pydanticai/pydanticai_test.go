package pydanticai

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"slices"
	"strconv"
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
	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttputil"
)

type weather struct {
	City  string `json:"city"`
	TempC int    `json:"temp_c"`
}

func weatherOutputAgent() *ai.Agent[struct{}, weather] {
	model := fakes.NewTestModel()
	model.CustomOutputArgs = json.RawMessage(`{"city":"Paris","temp_c":21}`)
	return ai.NewAgent[struct{}, weather](model)
}

func decodeObject(t *testing.T, body string) map[string]any {
	t.Helper()
	var object map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &object), body)
	return object
}

func Test_Run_ReturnsOutput(t *testing.T) {
	t.Parallel()

	app := newApp("/ask", Run(ai.NewAgent[struct{}, string](fakes.NewTestModel())))

	resp, body := post(t, app, "/ask", runBody)
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Contains(t, resp.Header.Get(fiber.HeaderContentType), fiber.MIMEApplicationJSON)

	response := decodeObject(t, body)
	require.Equal(t, "success (no tool calls)", response["output"])
	require.NotEmpty(t, response["run_id"])
	require.NotEmpty(t, response["conversation_id"], "the agent generates a conversation ID")
	require.NotContains(t, response, "usage", "usage and cost stay on the server unless Respond sends them")
	require.NotContains(t, response, "messages", "the history stays on the server")
}

func Test_Run_StructuredOutput(t *testing.T) {
	t.Parallel()

	app := newApp("/ask", Run(weatherOutputAgent()))

	_, body := post(t, app, "/ask", runBody)
	output, err := json.Marshal(decodeObject(t, body)["output"])
	require.NoError(t, err)
	require.JSONEq(t, `{"city":"Paris","temp_c":21}`, string(output))
}

func Test_Run_ConversationID(t *testing.T) {
	t.Parallel()

	agent := ai.NewAgent[struct{}, string](fakes.NewTestModel())
	app := newApp("/ask", Run(agent))

	_, body := post(t, app, "/ask", `{"prompt":"Hello","conversation_id":"conversation-1"}`)
	require.Equal(t, "conversation-1", decodeObject(t, body)["conversation_id"])

	// null is no ID, as a missing field is: the agent generates one.
	resp, body := post(t, app, "/ask", `{"prompt":"Hello","conversation_id":null}`)
	require.Equal(t, fiber.StatusOK, resp.StatusCode, body)
	require.NotEmpty(t, decodeObject(t, body)["conversation_id"])

	// Options chosen by the server win over what the client sent.
	app = newApp("/ask", Run(agent, RunConfig[struct{}, string]{
		RunOptions: func(fiber.Ctx) ([]ai.RunOption, error) {
			return []ai.RunOption{ai.WithConversationID("server-chosen")}, nil
		},
	}))
	_, body = post(t, app, "/ask", `{"prompt":"Hello","conversation_id":"conversation-1"}`)
	require.Equal(t, "server-chosen", decodeObject(t, body)["conversation_id"])
}

func Test_Run_DepsOptionsAndContext(t *testing.T) {
	t.Parallel()

	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.SetContext(context.WithValue(c.Context(), ctxKey{}, "trace-1"))
		return c.Next()
	})
	app.Post("/ask", Run(userAgent(), RunConfig[userDeps, string]{
		Deps: func(c fiber.Ctx) (userDeps, error) {
			if c.Query("user") == "" {
				return userDeps{}, fiber.ErrUnauthorized
			}
			return userDeps{User: c.Query("user")}, nil
		},
		RunOptions: func(fiber.Ctx) ([]ai.RunOption, error) {
			return []ai.RunOption{ai.WithRunInstructions("from-options")}, nil
		},
	}))

	_, body := post(t, app, "/ask?user=alice", runBody)
	output, _ := decodeObject(t, body)["output"].(string)
	require.Contains(t, output, "user=alice", "the dependencies of the request")
	require.Contains(t, output, "from-options", "the run options of the request")
	require.True(t, strings.HasSuffix(output, "|trace-1"), "the context of the request: %q", output)

	resp, body := post(t, app, "/ask", runBody)
	require.Equal(t, fiber.StatusUnauthorized, resp.StatusCode)
	require.Equal(t, "Unauthorized", body)

	// A caller that is turned away does not get its payload parsed.
	resp, _ = post(t, app, "/ask", "{")
	require.Equal(t, fiber.StatusUnauthorized, resp.StatusCode)
}

func Test_Run_RunOptionsError(t *testing.T) {
	t.Parallel()

	app := newApp("/ask", Run(ai.NewAgent[struct{}, string](fakes.NewTestModel()), RunConfig[struct{}, string]{
		RunOptions: func(fiber.Ctx) ([]ai.RunOption, error) { return nil, fiber.ErrForbidden },
	}))

	resp, _ := post(t, app, "/ask", runBody)
	require.Equal(t, fiber.StatusForbidden, resp.StatusCode)
}

func Test_Run_RejectsInvalidRequests(t *testing.T) {
	t.Parallel()

	agent := ai.NewAgent[struct{}, string](fakes.NewTestModel())

	tests := []struct {
		name        string
		method      string
		contentType string
		body        string
		status      int
	}{
		{"missing prompt", fiber.MethodPost, fiber.MIMEApplicationJSON, `{}`, fiber.StatusBadRequest},
		{"empty prompt", fiber.MethodPost, fiber.MIMEApplicationJSON, `{"prompt":""}`, fiber.StatusBadRequest},
		{"blank prompt", fiber.MethodPost, fiber.MIMEApplicationJSON, `{"prompt":" \n\t"}`, fiber.StatusBadRequest},
		{"empty conversation id", fiber.MethodPost, fiber.MIMEApplicationJSON, `{"prompt":"Hello","conversation_id":""}`, fiber.StatusBadRequest},
		{"blank conversation id", fiber.MethodPost, fiber.MIMEApplicationJSON, `{"prompt":"Hello","conversation_id":" \t"}`, fiber.StatusBadRequest},
		{"invalid json", fiber.MethodPost, fiber.MIMEApplicationJSON, `{`, fiber.StatusBadRequest},
		{"wrong content type", fiber.MethodPost, fiber.MIMETextPlain, runBody, fiber.StatusUnsupportedMediaType},
		{"missing content type", fiber.MethodPost, "", runBody, fiber.StatusUnsupportedMediaType},
		{"method not allowed", fiber.MethodGet, fiber.MIMEApplicationJSON, "", fiber.StatusMethodNotAllowed},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			app := fiber.New()
			app.All("/ask", Run(agent))

			resp, _ := do(t, app, test.method, "/ask", test.contentType, test.body)
			require.Equal(t, test.status, resp.StatusCode)
			if test.status == fiber.StatusMethodNotAllowed {
				require.Equal(t, fiber.MethodPost, resp.Header.Get(fiber.HeaderAllow))
			}
		})
	}
}

func Test_Run_RejectsEncodedBodiesBeforeResolvingDeps(t *testing.T) {
	t.Parallel()

	var resolved atomic.Int32
	app := newApp("/ask", Run(ai.NewAgent[struct{}, string](fakes.NewTestModel()), RunConfig[struct{}, string]{
		Deps: func(fiber.Ctx) (struct{}, error) {
			resolved.Add(1)
			return struct{}{}, nil
		},
	}))
	checkEncodedBodies(t, app, "/ask", runBody, &resolved)
}

func Test_Run_MaxRequestBytes(t *testing.T) {
	t.Parallel()

	agent := ai.NewAgent[struct{}, string](fakes.NewTestModel())
	app := newApp("/ask", Run(agent, RunConfig[struct{}, string]{
		MaxRequestBytes: int64(len(runBody)),
	}))

	resp, _ := post(t, app, "/ask", runBody)
	require.Equal(t, fiber.StatusOK, resp.StatusCode, "a body at the limit is accepted")

	resp, _ = post(t, app, "/ask", runBody+" ")
	require.Equal(t, fiber.StatusRequestEntityTooLarge, resp.StatusCode, "a body one byte above the limit is not")

	require.Panics(t, func() {
		Run(agent, RunConfig[struct{}, string]{MaxRequestBytes: -1})
	})
}

func Test_Run_CustomPrompt(t *testing.T) {
	t.Parallel()

	app := fiber.New()
	app.Get("/ask", Run(ai.NewAgent[struct{}, string](echoModel()), RunConfig[struct{}, string]{
		Prompt: func(c fiber.Ctx) (string, error) {
			if c.Query("q") == "" {
				return "", fiber.NewError(fiber.StatusBadRequest, "q is required")
			}
			return c.Query("q"), nil
		},
		RunOptions: func(fiber.Ctx) ([]ai.RunOption, error) {
			return []ai.RunOption{ai.WithRunInstructions("custom")}, nil
		},
	}))

	resp, body := do(t, app, fiber.MethodGet, "/ask?q=hello", "", "")
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Equal(t, "custom", decodeObject(t, body)["output"])

	resp, body = do(t, app, fiber.MethodGet, "/ask", "", "")
	require.Equal(t, fiber.StatusBadRequest, resp.StatusCode)
	require.Equal(t, "q is required", body)
}

func Test_Run_CustomPromptResolvesDepsFirst(t *testing.T) {
	t.Parallel()

	model, called := unreachableModel()
	var prompted atomic.Bool
	app := newApp("/ask", Run(ai.NewAgent[struct{}, string](model), RunConfig[struct{}, string]{
		Deps: func(fiber.Ctx) (struct{}, error) { return struct{}{}, fiber.ErrUnauthorized },
		Prompt: func(fiber.Ctx) (string, error) {
			prompted.Store(true)
			return "Hello", nil
		},
	}))

	resp, _ := post(t, app, "/ask", runBody)
	require.Equal(t, fiber.StatusUnauthorized, resp.StatusCode)
	require.False(t, prompted.Load(), "a caller that is turned away does not get its request read")
	require.False(t, called.Load())
}

func Test_Run_CustomPromptOwnsTheRequest(t *testing.T) {
	t.Parallel()

	// A Prompt function replaces every request check of the default path, as documented.
	app := fiber.New()
	app.All("/ask", Run(ai.NewAgent[struct{}, string](fakes.NewTestModel()), RunConfig[struct{}, string]{
		Prompt: func(c fiber.Ctx) (string, error) { return string(c.Body()), nil },
	}))

	for _, method := range []string{fiber.MethodPost, fiber.MethodPut, fiber.MethodDelete} {
		resp, _ := do(t, app, method, "/ask", fiber.MIMETextPlain, "Hello")
		require.Equal(t, fiber.StatusOK, resp.StatusCode, method)
	}
}

// The application can keep the messages of a run, while c.Query is valid for one request only.
func Test_Run_CustomPromptIsCopied(t *testing.T) {
	t.Parallel()

	var kept []string
	handler := newApp("/ask", Run(ai.NewAgent[struct{}, string](fakes.NewTestModel()), RunConfig[struct{}, string]{
		Prompt:   func(c fiber.Ctx) (string, error) { return c.Query("q"), nil },
		OnRunEnd: func(_ struct{}, run *ai.RunInfo, _ error) { kept = append(kept, run.Prompt().Content) },
	})).Handler()

	// The second request is read into the RequestCtx of the first, as the server does with its pool.
	ctx := new(fasthttp.RequestCtx)
	for _, prompt := range []string{"first", "other"} {
		ctx.Request.Reset()
		ctx.Request.Header.SetMethod(fiber.MethodPost)
		ctx.Request.SetRequestURI("/ask?q=" + prompt)
		handler(ctx)
	}
	require.Equal(t, []string{"first", "other"}, kept)
}

func Test_Run_CustomRespond(t *testing.T) {
	t.Parallel()

	app := newApp("/ask", Run(weatherOutputAgent(), RunConfig[struct{}, weather]{
		Respond: func(c fiber.Ctx, result *ai.RunResult[weather]) error {
			return c.JSON(fiber.Map{"city": result.Output.City, "requests": result.Usage().Requests})
		},
	}))

	_, body := post(t, app, "/ask", runBody)
	require.JSONEq(t, `{"city":"Paris","requests":1}`, body)
}

func Test_Run_RespondReadsALargeBody(t *testing.T) {
	t.Parallel()

	request := `{"prompt":"` + strings.Repeat("a", 128<<10) + `"}`
	for name, config := range map[string]fiber.Config{
		"buffered": {},
		// Above the BodyLimit, fasthttp streams the body, and Run reads it.
		"streamed": {StreamRequestBody: true, BodyLimit: 1 << 10},
	} {
		app := newApp("/ask", Run(ai.NewAgent[struct{}, string](fakes.NewTestModel()), RunConfig[struct{}, string]{
			Respond: func(c fiber.Ctx, _ *ai.RunResult[string]) error {
				return c.SendString(strconv.Itoa(len(c.Body())))
			},
		}), config)

		_, body := post(t, app, "/ask", request)
		require.Equal(t, strconv.Itoa(len(request)), body, "%s: Run keeps the body for Respond", name)
	}
}

func Test_Run_AgentErrorsAreMappedAndHidden(t *testing.T) {
	t.Parallel()

	secret := errors.New("provider rejected the key sk-secret")

	var log errorLog
	app := newApp("/ask", Run(ai.NewAgent[struct{}, string](failingModel(secret))), log.config())

	resp, body := post(t, app, "/ask", runBody)
	require.Equal(t, fiber.StatusInternalServerError, resp.StatusCode)
	require.Equal(t, "Internal Server Error", body, "the error of the provider must not reach the client")

	runErr, ok := errors.AsType[*Error](log.err())
	require.True(t, ok)
	require.Equal(t, fiber.StatusInternalServerError, runErr.Code)
	require.Equal(t, StatusCode(runErr.Err), runErr.Code, "Code is what StatusCode derives from Err")
	require.ErrorIs(t, runErr.Err, secret)
	require.ErrorIs(t, log.err(), secret)
	fiberErr, ok := errors.AsType[*fiber.Error](log.err())
	require.True(t, ok)
	require.Equal(t, fiber.StatusInternalServerError, fiberErr.Code)
}

func Test_Run_EncodeErrorsAreHidden(t *testing.T) {
	t.Parallel()

	model := fakes.NewTestModel()
	model.CustomOutputArgs = json.RawMessage(`{}`)

	var log errorLog
	app := newApp("/ask", Run(ai.NewAgent[struct{}, unencodable](model)), log.config())

	resp, body := post(t, app, "/ask", runBody)
	require.Equal(t, fiber.StatusInternalServerError, resp.StatusCode)
	require.Equal(t, "Internal Server Error", body)

	runErr, ok := errors.AsType[*Error](log.err())
	require.True(t, ok)
	require.ErrorContains(t, runErr.Err, "cannot encode the payload")
}

func Test_Run_UsageLimitIsTooManyRequests(t *testing.T) {
	t.Parallel()

	// The tool makes the run need a second model request.
	var log errorLog
	app := newApp("/ask", Run(weatherAgent(), RunConfig[struct{}, string]{
		RunOptions: func(fiber.Ctx) ([]ai.RunOption, error) {
			return []ai.RunOption{ai.WithRunUsageLimits(ai.UsageLimits{RequestLimit: 1})}, nil
		},
	}), log.config())

	resp, body := post(t, app, "/ask", runBody)
	require.Equal(t, fiber.StatusTooManyRequests, resp.StatusCode)
	require.Equal(t, "Too Many Requests", body)
	require.ErrorIs(t, log.err(), fiber.ErrTooManyRequests, "errors.Is matches the status of a Fiber error")
	require.ErrorIs(t, log.err(), ai.ErrUsageLimitExceeded)
}

func Test_Run_Timeout(t *testing.T) {
	t.Parallel()

	model, _, canceled := blockingModel()
	app := newApp("/ask", Run(ai.NewAgent[struct{}, string](model), RunConfig[struct{}, string]{
		Timeout: 100 * time.Millisecond,
	}))

	resp, body := post(t, app, "/ask", runBody)
	require.Equal(t, fiber.StatusGatewayTimeout, resp.StatusCode)
	require.Equal(t, "Gateway Timeout", body)
	require.ErrorIs(t, receive(t, canceled, "the cancellation of the model call"), context.DeadlineExceeded)
}

func Test_Run_Shutdown(t *testing.T) {
	t.Parallel()

	type answer struct {
		status int
		body   string
		err    error
	}
	// ask posts the prompt on a goroutine of its own, as the answer waits for the run.
	ask := func(t *testing.T, app *fiber.App) <-chan answer {
		t.Helper()
		url := listen(t, app) + "/ask"
		answered := make(chan answer, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*observeTimeout)
			defer cancel()
			request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(runBody))
			if err != nil {
				answered <- answer{err: err}
				return
			}
			request.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
			response, err := http.DefaultClient.Do(request)
			if err != nil {
				answered <- answer{err: err}
				return
			}
			defer func() { _ = response.Body.Close() }()
			content, err := io.ReadAll(response.Body)
			answered <- answer{status: response.StatusCode, body: string(content), err: err}
		}()
		return answered
	}

	t.Run("CancelOnShutdown cancels the run", func(t *testing.T) {
		t.Parallel()

		model, started, canceled := blockingModel()
		ends := make(chan error, 1)
		app := newApp("/ask", Run(ai.NewAgent[struct{}, string](model), RunConfig[struct{}, string]{
			CancelOnShutdown: true,
			OnRunEnd:         func(_ struct{}, _ *ai.RunInfo, err error) { ends <- err },
		}))
		answered := ask(t, app)
		receive(t, started, "the model call")

		// The run does not end on its own, so a shutdown that waits for it takes the whole timeout.
		begin := time.Now()
		require.NoError(t, app.ShutdownWithTimeout(10*time.Second))
		require.Less(t, time.Since(begin), 5*time.Second, "the shutdown waited for the run")

		require.ErrorIs(t, receive(t, canceled, "the cancellation of the model call"), ai.ErrRunCancelled)
		require.ErrorIs(t, receive(t, ends, "OnRunEnd"), ai.ErrRunCancelled)
		got := receive(t, answered, "the answer")
		require.NoError(t, got.err, "the client gets an answer, not a broken connection")
		require.Equal(t, fiber.StatusServiceUnavailable, got.status)
		require.Equal(t, "Service Unavailable", got.body)
	})

	t.Run("a shutdown waits for the run by default", func(t *testing.T) {
		t.Parallel()

		started, release := make(chan struct{}, 1), make(chan struct{})
		model := fakes.NewFunctionModel(func(
			ctx context.Context, _ []ai.ModelMessage, _ ai.ModelRequestParams,
		) (*ai.ModelResponse, error) {
			started <- struct{}{}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-release:
				return textResponse("late"), nil
			}
		})
		app := newApp("/ask", Run(ai.NewAgent[struct{}, string](model)))
		answered := ask(t, app)
		receive(t, started, "the model call")

		require.ErrorIs(t, app.ShutdownWithTimeout(200*time.Millisecond), context.DeadlineExceeded)
		close(release) // the run ends on its own
		got := receive(t, answered, "the answer")
		require.NoError(t, got.err)
		require.Equal(t, fiber.StatusOK, got.status)
		require.Contains(t, got.body, `"output":"late"`)
	})
}

// Run cannot tell that its client left, so a run is bounded by default.
func Test_Run_TimeoutDefaults(t *testing.T) {
	t.Parallel()

	for _, tc := range timeoutCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			model, deadlines := deadlineProbe()
			app := newApp("/ask", Run(ai.NewAgent[struct{}, string](model), RunConfig[struct{}, string]{
				Timeout: tc.timeout,
			}))

			resp, _ := post(t, app, "/ask", runBody)
			require.Equal(t, fiber.StatusOK, resp.StatusCode)
			receive(t, deadlines, "the model call").Require(t, tc.want)
		})
	}
}

func Test_Run_DeferredToolCallsAreNotImplemented(t *testing.T) {
	t.Parallel()

	agent := ai.NewAgent[struct{}, string](fakes.NewTestModel())
	ai.AddSimpleTool(agent, "delete", func(context.Context, struct{}) (string, error) {
		return "deleted", nil
	}, ai.WithApprovalRequired())

	t.Run("default response", func(t *testing.T) {
		t.Parallel()

		var log errorLog
		ended := make(chan error, 1)
		app := newApp("/ask", Run(agent, RunConfig[struct{}, string]{
			OnRunEnd: func(_ struct{}, _ *ai.RunInfo, err error) { ended <- err },
		}), log.config())

		resp, body := post(t, app, "/ask", runBody)
		require.Equal(t, fiber.StatusNotImplemented, resp.StatusCode)
		require.Equal(t, "Not Implemented", body)
		require.ErrorContains(t, log.err(), "Not Implemented")
		runErr, ok := errors.AsType[*Error](log.err())
		require.True(t, ok)
		require.ErrorContains(t, runErr.Err, "AGUI or Vercel")
		require.Equal(t, StatusCode(runErr.Err), runErr.Code, "Code is what StatusCode derives from Err")
		require.ErrorIs(t, receive(t, ended, "OnRunEnd"), runErr.Err, "OnRunEnd is told why the run failed")
	})

	t.Run("Respond receives the deferred run", func(t *testing.T) {
		t.Parallel()

		app := newApp("/ask", Run(agent, RunConfig[struct{}, string]{
			Respond: func(c fiber.Ctx, result *ai.RunResult[string]) error {
				deferred := result.Deferred()
				if deferred == nil {
					return errors.New("the run did not defer its tool call")
				}
				return c.Status(fiber.StatusAccepted).JSON(fiber.Map{"approvals": len(deferred.Approvals)})
			},
		}))

		resp, body := post(t, app, "/ask", runBody)
		require.Equal(t, fiber.StatusAccepted, resp.StatusCode)
		require.JSONEq(t, `{"approvals":1}`, body)
	})
}

func Test_Run_Panics(t *testing.T) {
	t.Parallel()

	require.Panics(t, func() { Run[struct{}, string](nil) })
}

func Test_Run_OnRunEnd(t *testing.T) {
	t.Parallel()

	secret := errors.New("provider rejected the key sk-secret")

	t.Run("a completed run", func(t *testing.T) {
		t.Parallel()

		ends := make(chan runEnd, 1)
		app := newApp("/ask", Run(ai.NewAgent[userDeps, string](fakes.NewTestModel()), RunConfig[userDeps, string]{
			Deps:     userFromQuery,
			OnRunEnd: func(deps userDeps, run *ai.RunInfo, err error) { ends <- runEnd{deps: deps, run: run, err: err} },
		}))

		resp, _ := post(t, app, "/ask?user=alice", runBody)
		require.Equal(t, fiber.StatusOK, resp.StatusCode)
		end := receive(t, ends, "OnRunEnd")
		require.NoError(t, end.err)
		require.Equal(t, userDeps{User: "alice"}, end.deps)
		require.NotNil(t, end.run)
		require.Positive(t, end.run.Usage().Requests)
	})

	t.Run("a failed run", func(t *testing.T) {
		t.Parallel()

		ends := make(chan runEnd, 1)
		app := newApp("/ask", Run(ai.NewAgent[struct{}, string](failingModel(secret)), RunConfig[struct{}, string]{
			OnRunEnd: func(_ struct{}, run *ai.RunInfo, err error) { ends <- runEnd{run: run, err: err} },
		}))

		resp, body := post(t, app, "/ask", runBody)
		require.Equal(t, fiber.StatusInternalServerError, resp.StatusCode)
		require.NotContains(t, body, "sk-secret")
		end := receive(t, ends, "OnRunEnd")
		require.ErrorIs(t, end.err, secret)
		require.NotNil(t, end.run)
	})

	t.Run("a run that panics", func(t *testing.T) {
		t.Parallel()

		app, ends, recovered := runBehindRecover(ai.NewAgent[struct{}, string](panickingModel("model kaboom")))

		resp, _ := post(t, app, "/ask", runBody)
		require.Equal(t, fiber.StatusInternalServerError, resp.StatusCode)
		require.Equal(t, "model kaboom", receive(t, recovered, "the recover middleware"), "the panic goes on to the recover middleware")
		end := receive(t, ends, "OnRunEnd")
		require.ErrorContains(t, end.err, "panic in the run: model kaboom")
		require.NotNil(t, end.run)
	})

	t.Run("a request that never reached the agent", func(t *testing.T) {
		t.Parallel()

		var called bool
		app := newApp("/ask", Run(ai.NewAgent[struct{}, string](fakes.NewTestModel()), RunConfig[struct{}, string]{
			OnRunEnd: func(struct{}, *ai.RunInfo, error) { called = true },
		}))

		resp, _ := post(t, app, "/ask", `{}`)
		require.Equal(t, fiber.StatusBadRequest, resp.StatusCode)
		require.False(t, called)
	})
}

// providerError is a provider API failure as ModelAPIError describes it.
type providerError struct{ api bool }

func (providerError) Error() string           { return "provider failed" }
func (e providerError) IsModelAPIError() bool { return e.api }

func Test_StatusCode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		err    error
		status int
	}{
		{"nil", nil, fiber.StatusOK},
		{"unknown error", errors.New("boom"), fiber.StatusInternalServerError},
		{"no model", ai.ErrNoModel, fiber.StatusInternalServerError},
		{"fiber error", fiber.ErrTeapot, fiber.StatusTeapot},
		{"wrapped fiber error", fmt.Errorf("tool: %w", fiber.ErrForbidden), fiber.StatusForbidden},
		{"fiber error beats agent errors", errors.Join(fiber.ErrForbidden, ai.ErrUsageLimitExceeded), fiber.StatusForbidden},
		{"typed nil fiber error", (*fiber.Error)(nil), fiber.StatusInternalServerError},
		{"wrapped typed nil fiber error", fmt.Errorf("tool: %w", (*fiber.Error)(nil)), fiber.StatusInternalServerError},
		{"fiber error without a reason phrase", fiber.NewError(499), fiber.StatusInternalServerError},
		{"fiber error with code zero", fiber.NewError(0), fiber.StatusInternalServerError},
		{"fiber error above 599", fiber.NewError(1000), fiber.StatusInternalServerError},
		{"fiber redirect is no error status", fiber.NewError(fiber.StatusFound), fiber.StatusInternalServerError},
		{"invalid AG-UI input", fmt.Errorf("%w: no user message", agui.ErrInvalidInput), fiber.StatusBadRequest},
		{"invalid Vercel AI input", fmt.Errorf("%w: no chat id", vercel.ErrInvalidInput), fiber.StatusBadRequest},
		{"usage limit", fmt.Errorf("%w: too many requests", ai.ErrUsageLimitExceeded), fiber.StatusTooManyRequests},
		{"deadline", context.DeadlineExceeded, fiber.StatusGatewayTimeout},
		{"canceled", context.Canceled, fiber.StatusServiceUnavailable},
		{"run canceled", fmt.Errorf("%w", ai.ErrRunCancelled), fiber.StatusServiceUnavailable},
		{"content filter", ai.NewContentFilterError("blocked", ai.ModelResponse{}), fiber.StatusUnprocessableEntity},
		{"unexpected model behavior", &ai.UnexpectedModelBehaviorError{Message: "no output"}, fiber.StatusBadGateway},
		{"max retries", fmt.Errorf("%w: output", ai.ErrMaxRetriesExceeded), fiber.StatusBadGateway},
		{"provider error", fmt.Errorf("request: %w", providerError{api: true}), fiber.StatusBadGateway},
		{"not a provider error", providerError{api: false}, fiber.StatusInternalServerError},
		{
			"transport error",
			&ai.ModelTransportError{Operation: "request", Err: errors.New("connection reset")},
			fiber.StatusBadGateway,
		},
		{
			"transport timeout",
			&ai.ModelTransportError{Operation: "request", Err: context.DeadlineExceeded},
			fiber.StatusGatewayTimeout,
		},
		{"usage limit before timeout", errors.Join(ai.ErrUsageLimitExceeded, context.DeadlineExceeded), fiber.StatusTooManyRequests},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, test.status, StatusCode(test.err))
		})
	}
}

func Test_Error(t *testing.T) {
	t.Parallel()

	cause := errors.New("provider rejected the key sk-secret")
	err := error(&Error{Code: fiber.StatusBadGateway, Err: cause})

	require.Equal(t, "Bad Gateway", err.Error(), "the message must not repeat the cause")
	require.ErrorIs(t, err, cause)

	fiberErr, ok := errors.AsType[*fiber.Error](err)
	require.True(t, ok)
	require.Equal(t, fiber.StatusBadGateway, fiberErr.Code)

	runErr, ok := errors.AsType[*Error](fmt.Errorf("handler: %w", err))
	require.True(t, ok)
	require.Equal(t, cause, runErr.Err)

	t.Run("matches the errors of Fiber by status code", func(t *testing.T) {
		t.Parallel()
		require.ErrorIs(t, err, fiber.ErrBadGateway)
		require.NotErrorIs(t, err, fiber.ErrNotFound)
		require.NotErrorIs(t, err, errors.New("other"))
	})

	t.Run("does not encode the cause", func(t *testing.T) {
		t.Parallel()
		encoded, err := json.Marshal(&Error{Code: fiber.StatusBadGateway, Err: cause})
		require.NoError(t, err)
		require.JSONEq(t, `{"code":502}`, string(encoded))
	})

	t.Run("without a cause", func(t *testing.T) {
		t.Parallel()
		err := error(&Error{Code: fiber.StatusNotImplemented})
		require.Equal(t, "Not Implemented", err.Error())
		fiberErr, ok := errors.AsType[*fiber.Error](err)
		require.True(t, ok)
		require.Equal(t, fiber.StatusNotImplemented, fiberErr.Code)
	})
}

func Test_Error_DefaultErrorHandler(t *testing.T) {
	t.Parallel()

	app := fiber.New()
	app.Get("/", func(fiber.Ctx) error {
		return &Error{
			Code: fiber.StatusBadGateway,
			Err:  errors.New("provider rejected the key sk-secret"),
		}
	})

	resp, body := do(t, app, fiber.MethodGet, "/", "", "")
	require.Equal(t, fiber.StatusBadGateway, resp.StatusCode)
	require.Equal(t, "Bad Gateway", body)
}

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

// parsedContentTypeAllows is the reference verdict: the media type is parsed, without its parameters.
func parsedContentTypeAllows(contentTypes []string, header string) bool {
	if contentTypes == nil {
		contentTypes = defaultContentTypes
	}
	essence, _, _ := strings.Cut(header, ";")
	mediaType, _, err := mime.ParseMediaType(essence)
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

// Parameters can be empty (RFC 9110 Section 5.6.6), and none of them changes the media type.
func Test_Run_AcceptsAnyParametersOfTheContentType(t *testing.T) {
	t.Parallel()

	app := newApp("/ask", Run(ai.NewAgent[struct{}, string](fakes.NewTestModel())))
	for _, parameters := range []string{";;", ";;charset=utf-8", "; ; charset=utf-8", ";charset=utf-8;;", "; a=1; a=2"} {
		resp, body := send(t, app, newRequest(fiber.MethodPost, "/ask", fiber.MIMEApplicationJSON+parameters, runBody))
		require.Equal(t, fiber.StatusOK, resp.StatusCode, "%q: %s", parameters, body)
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

		shutdown := receive(t, done, "the handler")
		require.NotNil(t, shutdown)
		select {
		case <-shutdown:
			t.Fatal("the server is not shutting down")
		default:
		}

		go func() { _ = server.Shutdown() }()
		receive(t, shutdown, "the channel to be closed")
		require.NoError(t, receive(t, served, "the server to stop"))
	})
}

// fasthttp leaves the channel of its server closed after a shutdown that gave up waiting.
func Test_shutdownSignal_OfAnAppThatListensAgain(t *testing.T) {
	t.Parallel()

	signals := make(chan (<-chan struct{}), 1)
	held, release := make(chan struct{}), make(chan struct{})
	app := fiber.New()
	app.Get("/", func(c fiber.Ctx) error {
		signals <- shutdownSignal(c, true)
		return nil
	})
	app.Get("/held", func(fiber.Ctx) error {
		close(held)
		<-release
		return nil
	})
	get := func(url string) {
		if response, err := http.Get(url); err == nil {
			_ = response.Body.Close()
		}
	}

	go get(listen(t, app) + "/held")
	receive(t, held, "the request that holds up the shutdown")
	require.ErrorIs(t, app.ShutdownWithTimeout(50*time.Millisecond), context.DeadlineExceeded)
	close(release)

	get(listen(t, app) + "/")
	signal := receive(t, signals, "the handler")
	require.False(t, isClosed(signal), "no shutdown runs")
	require.NoError(t, app.ShutdownWithTimeout(observeTimeout))
	require.True(t, isClosed(signal), "a shutdown ran")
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

// expiry returns a channel that is closed when the server ends run, as a deadline passed
// or it shut down, and not when its owner cancels it.
func expiry[Deps any](run *supervisedRun[Deps]) <-chan struct{} {
	expired := make(chan struct{})
	context.AfterFunc(run.Context(), func() {
		if cause := context.Cause(run.Context()); errors.Is(cause, errShutdown) || errors.Is(cause, context.DeadlineExceeded) {
			close(expired)
		}
	})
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
	// Not parallel: captureLog replaces the global log.
	logs := captureLog(t)

	called := false
	safely("Callback", func() { called = true })
	require.True(t, called)
	require.Empty(t, logs.String())

	require.NotPanics(t, func() { safely("Callback", func() { panic("bug in Callback") }) })
	require.Contains(t, logs.String(), "panic in Callback: bug in Callback")
	require.Contains(t, logs.String(), "goroutine ", "the stack of the panic")
}

func Test_recoverPanic(t *testing.T) {
	// Not parallel: captureLog replaces the global log.
	logs := captureLog(t)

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

func Test_supervisor_HidesConnectionErrors(t *testing.T) {
	// Not parallel: captureLog replaces the global log.
	logs := captureLog(t)

	called := func(err error) error {
		_, err = supervisor[struct{}]{}.WrapToolCall(context.Background(), nil, ai.ToolCallPart{ToolName: "search"},
			func(context.Context, ai.ToolCallPart) (any, error) { return nil, err })
		return err
	}
	validated := func(err error) error {
		_, err = supervisor[struct{}]{}.WrapToolValidation(
			context.Background(), nil, ai.ToolHookContext{Call: ai.ToolCallPart{ToolName: "search"}}, nil,
			func(context.Context, json.RawMessage) (any, error) { return nil, err })
		return err
	}

	const hidden = "[details in the server log]"
	for _, test := range []struct{ message, client, log string }{
		{
			`call: Post "http://secret:***@mcp.internal:80/secret?a=\"b\": \\&key=secret": dial tcp 10.0.0.7:80: refused`,
			"call: " + hidden,
			`call: Post "http://mcp.internal:80": dial tcp 10.0.0.7:80: refused`,
		},
		{
			`{"error":"\"https://mcp.internal\" failed: Get \"https://secret@mcp.internal/?a=\\\"b\\\"&key=secret\": EOF"}`,
			`{"error":"\"https://mcp.internal\" failed: ` + hidden,
			`{"error":"\"https://mcp.internal\" failed: Get \"https://mcp.internal"}`,
		},
		{`Get "https://mcp.internal/?a=\"b\"&key=secr`, hidden, `Get `},
		{`no host: Get "https:?key=secret": http: no Host in request URL`, "no host: " + hidden, `no host: Get `},
		{`parse "https://a\"secret@mcp.internal/": net/url: invalid userinfo`, hidden, `parse `},
		{
			`fetch https://secret@[::1]:80: see https://mcp.internal/secret or Get "https://secret@[::1]:80/?key=secret": EOF`,
			`fetch https://[::1]:80: see https://mcp.internal or ` + hidden,
			`fetch https://[::1]:80: see https://mcp.internal or Get "https://[::1]:80": EOF`,
		},
		{
			`Get "https://mcp.internal": failed to parse Location header "https://a:se/cret@b": parse "https://a:se/cret@b": invalid port ":se" after host`,
			hidden,
			`Get "https://mcp.internal": failed to parse Location header `,
		},
		{
			`sending "tools/call": rejected by transport: got metadata resource "https://a.internal", want "https://mcp.internal/?key=secret"`,
			`sending "tools/call": ` + hidden,
			`sending "tools/call": rejected by transport: got metadata resource "https://a.internal", want "https://mcp.internal"`,
		},
		{message: `read body: read tcp 10.0.0.1:5000->10.0.0.7:80: connection reset by peer`, client: "read body: " + hidden},
		{message: `proxyconnect tcp: lookup proxy.internal on 10.0.0.2:53: no such host`, client: hidden},
		{message: `writeto unix @->/run/mcp.sock: broken pipe`, client: hidden},
		{message: `failed to reconnect (session ID: s-1): Get "http://mcp.internal": EOF`, client: "failed to reconnect " + hidden},
		{message: `mismatching session IDs "s-1" and "s-2"`, client: "mismatching " + hidden},
	} {
		require.Equal(t, ai.Retryf("%s", test.client), called(ai.Retryf("%s", test.message)))
		require.Equal(t, ai.ToolFailedf("%s", test.client), validated(fmt.Errorf("wrapped: %w", ai.ToolFailedf("%s", test.message))))
		line := fmt.Sprintf("tool %q failed: %q\n", "search", cmp.Or(test.log, test.message))
		require.Equal(t, 2, strings.Count(logs.String(), line), "%s in %s", line, logs.String())
	}

	logged := logs.String()
	for _, err := range []error{
		nil,
		errors.New(`Post "http://mcp.internal/?key=secret": EOF`), // fails the run, where ErrorMessage hides it
		ai.Retryf(`No such city. See https://example.com/cities or the "https://example.com" page.`),
		ai.Retryf(`{"hint":"See \"https://example.com/cities\" for the names."}`),
		ai.Retryf(`No such city, see "https://example.com/cities"`),
		ai.Retryf(`calling "tools/call": rejected by transport: sending "tools/call": Service Unavailable`),
		ai.Retryf("Cannot read unix timestamp: 12. Use tcp, udp or unix. The session ID is missing."),
	} {
		require.Equal(t, err, called(err), "what a tool says itself stays")
	}
	require.Equal(t, logged, logs.String())
}

func itself(err error) string { return err.Error() }

func Test_clientText(t *testing.T) {
	// Not parallel: captureLog replaces the global log.
	logs := captureLog(t)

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
		agent := ai.NewAgent[string, string](answeringModel("hello"))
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
		agent := ai.NewAgent[struct{}, string](answeringModel("not asked"))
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
		// Not parallel: captureLog replaces the global log.
		logs := captureLog(t)

		agent := concurrentAgent("explode", "waiting")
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
		agent := ai.NewAgent[string, string](answeringModel("hello"))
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

		agent := ai.NewAgent[struct{}, string](answeringModel("hello"))
		result, err := execute(agent, supervision[struct{}]{})
		require.NoError(t, err)
		require.Equal(t, "hello", strings.TrimSpace(result.Output))
	})

	t.Run("a run that fails", func(t *testing.T) {
		t.Parallel()

		var recorded ends[struct{}]
		rejected := errors.New("the provider rejected the key")
		agent := ai.NewAgent[struct{}, string](failingModel(rejected))
		result, err := execute(agent, supervision[struct{}]{OnRunEnd: recorded.onRunEnd})
		require.ErrorIs(t, err, rejected)
		require.Nil(t, result)

		_, _, got := recorded.only(t)
		require.Equal(t, err, got, "the callback is told what the caller is told")
	})

	t.Run("a panic in a tool outranks the error that it caused", func(t *testing.T) {
		// Not parallel: captureLog replaces the global log.
		captureLog(t)

		var recorded ends[struct{}]
		_, err := execute(concurrentAgent("explode", "waiting"), supervision[struct{}]{OnRunEnd: recorded.onRunEnd})
		require.ErrorContains(t, err, "panic in the run: kaboom")
		require.Equal(t, errPanicked.Error(), clientText(itself, err), "a client is not told what panicked")

		_, _, got := recorded.only(t)
		require.Equal(t, err, got)
	})

	t.Run("the first panic in a tool is the one that is reported", func(t *testing.T) {
		// Not parallel: captureLog replaces the global log.
		logs := captureLog(t)

		// The failure of the first tool cancels the run, and the second tool panics when it notices.
		_, err := execute(concurrentAgent("explode", "aftershock"), supervision[struct{}]{})
		require.ErrorContains(t, err, "panic in the run: kaboom in explode")
		require.NotContains(t, err.Error(), "aftershock")
		require.Contains(t, logs.String(), "kaboom in aftershock", "the second panic is logged all the same")
	})

	t.Run("a panic that the run survived does not explain a later failure", func(t *testing.T) {
		// Not parallel: captureLog replaces the global log.
		logs := captureLog(t)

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
		agent := ai.NewAgent[struct{}, string](panickingModel("model bug"))
		require.PanicsWithValue(t, "model bug", func() {
			_, _ = execute(agent, supervision[struct{}]{OnRunEnd: recorded.onRunEnd})
		})

		_, info, err := recorded.only(t)
		require.EqualError(t, err, "pydanticai: panic in the run: model bug")
		require.NotNil(t, info, "the run had started: it consumed what it consumed")
	})

	t.Run("a panic in the model without a callback goes on", func(t *testing.T) {
		t.Parallel()

		agent := ai.NewAgent[struct{}, string](panickingModel("model bug"))
		require.PanicsWithValue(t, "model bug", func() { _, _ = execute(agent, supervision[struct{}]{}) })
	})

	t.Run("a panic in OnRunEnd is recovered", func(t *testing.T) {
		// Not parallel: captureLog replaces the global log.
		logs := captureLog(t)

		agent := ai.NewAgent[struct{}, string](answeringModel("hello"))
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
			model, _, _ := blockingModel()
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

				model, deadlines := deadlineProbe()
				_, err := execute(ai.NewAgent[struct{}, string](model), supervision[struct{}]{Timeout: test.timeout})
				require.NoError(t, err)
				receive(t, deadlines, "the model call").Require(t, test.timeout)
			})
		}
	})

	t.Run("the shutdown says why it canceled the run", func(t *testing.T) {
		t.Parallel()

		for _, timeout := range []time.Duration{0, time.Hour} {
			t.Run(timeout.String(), func(t *testing.T) {
				t.Parallel()

				var recorded ends[struct{}]
				model, started, _ := blockingModel()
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

		model, started, _ := blockingModel()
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
			agent := ai.NewAgent[struct{}, string](answeringModel("hello"))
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
		agent := ai.NewAgent[struct{}, string](answeringModel("hello"))
		_, err := runSupervised(context.Background(), agent, "Hi",
			[]ai.RunOption{ai.WithRunMetadata(map[string]any{"k": "v"})},
			supervision[struct{}]{OnRunEnd: recorded.onRunEnd})
		require.NoError(t, err)

		_, info, _ := recorded.only(t)
		require.NotNil(t, info)
		require.Equal(t, "v", info.Metadata()["k"])
	})
}

func Benchmark_Run(b *testing.B) {
	app := fiber.New()
	app.Post("/ask", Run(ai.NewAgent[struct{}, string](streamingModel{1}), RunConfig[struct{}, string]{}))
	handler := app.Handler()
	b.ReportAllocs()
	for b.Loop() {
		serve(b, handler, "/ask", runBody)
	}
}
