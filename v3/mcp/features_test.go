package mcp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp/fasthttputil"
)

// clientKind is one of the three ways the handler serves a client. It decides what the server can send the client
// besides the answer to a call.
type clientKind struct {
	name      string
	version   string // the protocol revision the client asks for, or empty for the newest
	stateless bool   // whether the server has sessions turned off
}

var clientKinds = []clientKind{
	{name: "old client in a session", version: oldProtocol},
	{name: "old client on a stateless server", version: oldProtocol, stateless: true},
	{name: "new client"},
}

// listens reports whether the server can reach a client of this kind outside a call: an old client holds a stream
// open only in a session, and a new client asks for what it wants to hear of in a request of its own.
func (k clientKind) listens() bool { return k.version == "" || !k.stateless }

// serveKind serves a server with the given config to a client of kind k with the given options, and returns both.
// register adds the server's tools and resources before the client connects.
func serveKind(t *testing.T, k clientKind, config *Config, register func(srv *Server), opts *mcp.ClientOptions) (*Server, *mcp.ClientSession) {
	t.Helper()
	cfg := *config
	cfg.Transport.Stateless = k.stateless
	srv := New(cfg)
	if register != nil {
		register(srv)
	}
	app := fiber.New()
	app.All("/", srv.Handler())
	_, client := serve(t, app)
	return srv, connectWith(t, client, k.version, k.version != "" && !k.stateless, opts)
}

// Test_AddTool checks that a tool registered with the SDK's definition lists what the definition says, and that its
// handler gets the call's Fiber context and the SDK's request and returns the SDK's result.
func Test_AddTool(t *testing.T) {
	t.Parallel()
	for _, k := range clientKinds {
		t.Run(k.name, func(t *testing.T) {
			t.Parallel()
			_, session := serveKind(t, k, &Config{}, func(srv *Server) {
				AddTool(srv, &mcp.Tool{Name: "whoami", Title: "Who am I", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
					func(_ context.Context, c fiber.Ctx, req *mcp.CallToolRequest, in greetIn) (*mcp.CallToolResult, greetOut, error) {
						text := &mcp.TextContent{Text: req.Params.Name + " over " + c.Method()}
						return &mcp.CallToolResult{Content: []mcp.Content{text}}, greetOut{Greeting: "hi " + in.Name}, nil
					})
			}, nil)
			ctx := context.Background()
			tools, err := session.ListTools(ctx, nil)
			require.NoError(t, err)
			require.Len(t, tools.Tools, 1)
			require.Equal(t, "Who am I", tools.Tools[0].Title)
			require.True(t, tools.Tools[0].Annotations.ReadOnlyHint)

			result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "whoami", Arguments: map[string]any{"name": "fiber"}})
			require.NoError(t, err)
			require.False(t, result.IsError)
			require.Equal(t, "whoami over POST", resultText(t, result))
			require.Equal(t, map[string]any{"greeting": "hi fiber"}, result.StructuredContent)
		})
	}
}

// Test_AddTool_Progress checks that a tool can report its progress to every kind of client: the notification goes
// out on the stream of the call's own response.
func Test_AddTool_Progress(t *testing.T) {
	t.Parallel()
	for _, k := range clientKinds {
		t.Run(k.name, func(t *testing.T) {
			t.Parallel()
			var reported atomic.Value
			_, session := serveKind(t, k, &Config{}, func(srv *Server) {
				AddTool(srv, &mcp.Tool{Name: "work"}, func(ctx context.Context, _ fiber.Ctx, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, struct{}, error) {
					err := req.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{ProgressToken: req.Params.GetProgressToken(), Progress: 1, Total: 2})
					if err != nil {
						return nil, struct{}{}, fmt.Errorf("progress: %w", err)
					}
					return nil, struct{}{}, nil
				})
			}, &mcp.ClientOptions{ProgressNotificationHandler: func(_ context.Context, req *mcp.ProgressNotificationClientRequest) {
				reported.Store(req.Params.Progress / req.Params.Total)
			}})
			params := &mcp.CallToolParams{Name: "work"}
			params.SetProgressToken("work-1")
			result, err := session.CallTool(context.Background(), params)
			require.NoError(t, err)
			require.False(t, result.IsError)
			require.Eventually(t, func() bool { return reported.Load() == 0.5 }, time.Second, time.Millisecond, "the client was not told of the progress")
		})
	}
}

// Test_AddTool_Progress_JSONResponse checks that a tool is told when its progress cannot be sent: a response sent in
// one piece has no stream for it, and outside a session there is no other.
func Test_AddTool_Progress_JSONResponse(t *testing.T) {
	t.Parallel()
	for _, k := range clientKinds {
		t.Run(k.name, func(t *testing.T) {
			t.Parallel()
			inSession := k.version != "" && !k.stateless
			_, session := serveKind(t, k, &Config{Transport: mcp.StreamableHTTPOptions{JSONResponse: true}}, func(srv *Server) {
				AddTool(srv, &mcp.Tool{Name: "work"}, func(ctx context.Context, _ fiber.Ctx, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, struct{}, error) {
					err := req.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{ProgressToken: req.Params.GetProgressToken(), Progress: 1})
					switch {
					case inSession && err != nil:
						return nil, struct{}{}, fmt.Errorf("progress: %w", err)
					case !inSession && err == nil:
						return nil, struct{}{}, errors.New("the progress was taken")
					default:
						return nil, struct{}{}, nil
					}
				})
			}, nil)
			result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "work"})
			require.NoError(t, err)
			require.False(t, result.IsError, "%v", result.Content)
		})
	}
}

// Test_AddTool_Elicit_NewClient checks that the SDK refuses a request from the server to a client that has no
// session to answer in, which is why a tool returns input requests instead.
func Test_AddTool_Elicit_NewClient(t *testing.T) {
	t.Parallel()
	_, session := serveKind(t, clientKind{name: "new client"}, &Config{}, func(srv *Server) {
		AddTool(srv, &mcp.Tool{Name: "ask"}, func(ctx context.Context, _ fiber.Ctx, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, struct{}, error) {
			if _, err := req.Session.Elicit(ctx, &mcp.ElicitParams{Message: "Who are you?"}); err != nil {
				return nil, struct{}{}, fmt.Errorf("elicit: %w", err)
			}
			return nil, struct{}{}, nil
		})
	}, &mcp.ClientOptions{ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		return &mcp.ElicitResult{Action: "accept"}, nil
	}})
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "ask"})
	require.NoError(t, err)
	require.True(t, result.IsError)
	require.Contains(t, resultText(t, result), "InputRequests")
}

// Test_AddTool_InputRequests checks that a tool can ask the client for input by returning input requests. The SDK
// sends them to a new client in the result and asks an old client itself, which takes a session.
func Test_AddTool_InputRequests(t *testing.T) {
	t.Parallel()
	for _, k := range clientKinds {
		t.Run(k.name, func(t *testing.T) {
			t.Parallel()
			var rounds atomic.Int32
			_, session := serveKind(t, k, &Config{}, func(srv *Server) {
				AddTool(srv, &mcp.Tool{Name: "greet"}, func(_ context.Context, c fiber.Ctx, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
					rounds.Add(1)
					answer, answered := req.Params.InputResponses["name"].(*mcp.ElicitResult)
					if !answered {
						return &mcp.CallToolResult{InputRequests: mcp.InputRequestMap{"name": &mcp.ElicitParams{Message: "Who are you?"}}}, nil, nil
					}
					text := &mcp.TextContent{Text: "hi " + answer.Action + " over " + c.Method()}
					return &mcp.CallToolResult{Content: []mcp.Content{text}}, nil, nil
				})
			}, &mcp.ClientOptions{ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
				return &mcp.ElicitResult{Action: "accept"}, nil
			}})
			result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "greet"})
			if !k.listens() {
				require.Error(t, err, "a stateless server has no way to ask an old client")
				return
			}
			require.NoError(t, err)
			require.Equal(t, "hi accept over POST", resultText(t, result))
			require.Equal(t, int32(2), rounds.Load(), "the tool runs once to ask and once with the answer")
		})
	}
}

// Test_New_Options checks that the server New builds takes the SDK's server options: its instructions reach the
// client, its lists come in pages of PageSize, and its completion handler runs with the call's Fiber context.
func Test_New_Options(t *testing.T) {
	t.Parallel()
	for _, k := range clientKinds {
		t.Run(k.name, func(t *testing.T) {
			t.Parallel()
			options := mcp.ServerOptions{
				Instructions: "be kind",
				PageSize:     1,
				CompletionHandler: func(ctx context.Context, _ *mcp.CompleteRequest) (*mcp.CompleteResult, error) {
					c, ok := FromContext(ctx)
					if !ok {
						return nil, ErrNoContext
					}
					return &mcp.CompleteResult{Completion: mcp.CompletionResultDetails{Values: []string{c.Method()}}}, nil
				},
			}
			_, session := serveKind(t, k, &Config{Name: "optioned", Options: options}, func(srv *Server) {
				Tool(srv, "one", "", func(context.Context, fiber.Ctx, struct{}) (struct{}, error) { return struct{}{}, nil })
				Tool(srv, "two", "", func(context.Context, fiber.Ctx, struct{}) (struct{}, error) { return struct{}{}, nil })
			}, nil)
			ctx := context.Background()
			require.Equal(t, "optioned", session.InitializeResult().ServerInfo.Name)
			require.Equal(t, "be kind", session.InitializeResult().Instructions)

			page, err := session.ListTools(ctx, nil)
			require.NoError(t, err)
			require.Len(t, page.Tools, 1)
			require.NotEmpty(t, page.NextCursor)
			listed := 0
			for _, err := range session.Tools(ctx, nil) {
				require.NoError(t, err)
				listed++
			}
			require.Equal(t, 2, listed)

			completion, err := session.Complete(ctx, &mcp.CompleteParams{
				Ref:      &mcp.CompleteReference{Type: "ref/prompt", Name: "greeting"},
				Argument: mcp.CompleteParamsArgument{Name: "name", Value: "f"},
			})
			require.NoError(t, err)
			require.Equal(t, []string{"POST"}, completion.Completion.Values)
		})
	}
}

// Test_New_Options_Server checks that the options are not used for a server the app built, which has its own.
func Test_New_Options_Server(t *testing.T) {
	t.Parallel()
	own := mcp.NewServer(&mcp.Implementation{Name: "own", Version: "9.9.9"}, &mcp.ServerOptions{Instructions: "its own"})
	_, session := serveKind(t, clientKinds[0], &Config{Server: own, Options: mcp.ServerOptions{Instructions: "not used"}}, func(srv *Server) {
		Tool(srv, "ping", "", func(context.Context, fiber.Ctx, struct{}) (struct{}, error) { return struct{}{}, nil })
	}, nil)
	require.Equal(t, "its own", session.InitializeResult().Instructions)
}

// Test_New_Options_Invalid checks that New refuses the options the SDK refuses.
func Test_New_Options_Invalid(t *testing.T) {
	t.Parallel()
	subscribe := func(context.Context, *mcp.SubscribeRequest) error { return nil }
	require.Panics(t, func() { New(Config{Options: mcp.ServerOptions{SubscribeHandler: subscribe}}) })
}

// Test_Server_Subscriptions checks that a client that subscribed to a resource hears of its updates, and that the
// handler of the subscription runs with the Fiber context of the request that carried it. An old client of a
// stateless server holds no stream open, so nothing can reach it.
func Test_Server_Subscriptions(t *testing.T) {
	t.Parallel()
	for _, k := range clientKinds {
		t.Run(k.name, func(t *testing.T) {
			t.Parallel()
			var subscribedOver atomic.Value
			var updates atomic.Int32
			options := mcp.ServerOptions{
				SubscribeHandler: func(ctx context.Context, _ *mcp.SubscribeRequest) error {
					if c, ok := FromContext(ctx); ok {
						subscribedOver.Store(c.Method())
					}
					return nil
				},
				UnsubscribeHandler: func(context.Context, *mcp.UnsubscribeRequest) error { return nil },
			}
			srv, session := serveKind(t, k, &Config{Options: options}, func(srv *Server) {
				Resource(srv, &mcp.Resource{URI: "config://app", Name: "config"}, func(_ context.Context, _ fiber.Ctx, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
					return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: req.Params.URI, Text: "on"}}}, nil
				})
			}, &mcp.ClientOptions{ResourceUpdatedHandler: func(_ context.Context, req *mcp.ResourceUpdatedNotificationRequest) {
				if req.Params.URI == "config://app" {
					updates.Add(1)
				}
			}})
			ctx := context.Background()
			require.NoError(t, session.Subscribe(ctx, &mcp.SubscribeParams{URI: "config://app"}))
			// A new client subscribes in a request it does not wait for, so the handler may run after Subscribe returns.
			require.Eventually(t, func() bool { return subscribedOver.Load() == fiber.MethodPost }, time.Second, time.Millisecond,
				"the subscription's handler had no Fiber context")
			updated := func() bool {
				err := srv.MCP().ResourceUpdated(ctx, &mcp.ResourceUpdatedNotificationParams{URI: "config://app"})
				return assert.NoError(t, err) && updates.Load() > 0
			}
			if !k.listens() {
				require.Never(t, updated, 100*time.Millisecond, 10*time.Millisecond)
				return
			}
			require.Eventually(t, updated, time.Second, 5*time.Millisecond, "the client was not told of the update")
		})
	}
}

// Test_Server_ListChanged checks that a client hears of a tool added after it connected, unless it is an old client
// of a stateless server, which holds no stream open.
func Test_Server_ListChanged(t *testing.T) {
	t.Parallel()
	for _, k := range clientKinds {
		t.Run(k.name, func(t *testing.T) {
			t.Parallel()
			var changes atomic.Int32
			srv, _ := serveKind(t, k, &Config{}, func(srv *Server) {
				Tool(srv, "first", "", func(context.Context, fiber.Ctx, struct{}) (struct{}, error) { return struct{}{}, nil })
			}, &mcp.ClientOptions{ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) { changes.Add(1) }})
			// The client starts to listen without waiting for the server, so the list is changed until it has heard.
			// The SDK sends the notification once the list has been still for 10 ms, so the changes are further apart.
			changed := func() bool {
				srv.MCP().RemoveTools("late")
				Tool(srv, "late", "", func(context.Context, fiber.Ctx, struct{}) (struct{}, error) { return struct{}{}, nil })
				return changes.Load() > 0
			}
			if !k.listens() {
				require.Never(t, changed, 200*time.Millisecond, 50*time.Millisecond)
				return
			}
			require.Eventually(t, changed, 2*time.Second, 50*time.Millisecond, "the client was not told of the new tool")
		})
	}
}

// Test_Handler_CloseSSEStream_HoldsResponse checks that the response to a call in a session stays open until the
// tool returns, also once the tool has had the SDK close the response's stream so that the client may come back for
// the result. The call's Fiber context reads the Locals of the request, which are closed when the request ends, so
// the handler does not let the request end under a running call.
func Test_Handler_CloseSSEStream_HoldsResponse(t *testing.T) {
	t.Parallel()
	srv := New(Config{Transport: mcp.StreamableHTTPOptions{EventStore: mcp.NewMemoryEventStore(nil)}})
	closed, release := make(chan bool, 1), make(chan struct{})
	AddTool(srv, &mcp.Tool{Name: "slow"}, func(_ context.Context, _ fiber.Ctx, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, struct{}, error) {
		if req.Extra.CloseSSEStream != nil {
			req.Extra.CloseSSEStream(mcp.CloseSSEStreamArgs{RetryAfter: time.Millisecond})
		}
		closed <- req.Extra.CloseSSEStream != nil
		<-release
		return nil, struct{}{}, nil
	})
	app := fiber.New()
	app.All("/", srv.Handler())
	_, client := serve(t, app)
	post := func(session, body string) *http.Response {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, endpoint, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
		req.Header.Set(fiber.HeaderAccept, fiber.MIMEApplicationJSON+", "+fiber.MIMETextEventStream)
		if session != "" {
			req.Header.Set(sessionHeader, session)
			req.Header.Set(protocolHeader, oldProtocol)
		}
		resp, err := client.Do(req)
		require.NoError(t, err)
		return resp
	}
	opened := post("", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"`+oldProtocol+
		`","capabilities":{},"clientInfo":{"name":"test","version":"1.0.0"}}}`)
	require.Equal(t, fiber.StatusOK, opened.StatusCode, bodyOf(t, opened))
	session := opened.Header.Get(sessionHeader)
	require.NotEmpty(t, session)
	bodyOf(t, opened)
	require.Equal(t, fiber.StatusAccepted, post(session, `{"jsonrpc":"2.0","method":"notifications/initialized"}`).StatusCode)

	resp := post(session, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"slow","arguments":{}}}`)
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	ended := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, resp.Body)
		ended <- err
	}()
	require.True(t, recv(t, closed, 5*time.Second, "the tool did not run"), "the SDK gave the tool no way to close its stream")
	require.Never(t, func() bool { return len(ended) > 0 }, 200*time.Millisecond, 10*time.Millisecond, "the response ended while its call was running")
	close(release)
	require.NoError(t, recv(t, ended, 5*time.Second, "the response did not end once the tool had returned"))
	require.NoError(t, resp.Body.Close())
}

// Test_Handler_FiberApp checks sessions in an app that net/http serves through adaptor.FiberApp, which builds each
// request on a pooled RequestCtx. The SDK still reads the context of a session's standalone stream after its handler
// returned: if that context asked the RequestCtx whether it is done, rather than answer for itself (see steadyContext),
// -race would report it.
func Test_Handler_FiberApp(t *testing.T) {
	t.Parallel()
	srv := New()
	Tool(srv, "ping", "", func(context.Context, fiber.Ctx, struct{}) (greetOut, error) { return greetOut{Greeting: "pong"}, nil })
	app := fiber.New()
	app.Use(srv.Handler())
	server := httptest.NewServer(adaptor.FiberApp(app))
	t.Cleanup(server.Close)
	var clients sync.WaitGroup
	for range 8 {
		clients.Go(func() {
			for range 10 { // each session gives back the RequestCtx of its stream, for another client's request to take
				transport := &mcp.StreamableClientTransport{Endpoint: server.URL}
				client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1.0.0"}, nil)
				session, err := client.Connect(context.Background(), transport, &mcp.ClientSessionOptions{ProtocolVersion: oldProtocol})
				if !assert.NoError(t, err) { //nolint:testifylint // require must not be used off the test's goroutine
					return
				}
				result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "ping"})
				if assert.NoError(t, err) {
					assert.Equal(t, map[string]any{"greeting": "pong"}, result.StructuredContent)
				}
				assert.NoError(t, session.Close())
			}
		})
	}
	clients.Wait()
}

// shutdownApp serves srv to a client of kind k with the given options, over a listener the test shuts down itself. It
// returns the client's session and a function that shuts the app down and checks that this finished in time.
//
//nolint:nonamedreturns // the names tell the two apart
func shutdownApp(t *testing.T, srv *Server, k clientKind, opts *mcp.ClientOptions) (session *mcp.ClientSession, shutdown func()) {
	t.Helper()
	app := fiber.New()
	app.Use(srv.Handler())
	ln := fasthttputil.NewInmemoryListener()
	served := make(chan error, 1)
	go func() { served <- app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true}) }()
	dial := func(context.Context, string, string) (net.Conn, error) { return ln.Dial() }
	client := &http.Client{Transport: &http.Transport{DialContext: dial, DisableKeepAlives: true}}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1.0.0"}, opts).
		Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: client},
			&mcp.ClientSessionOptions{ProtocolVersion: k.version})
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() }) //nolint:errcheck // the server is gone by then
	return session, func() {
		t.Helper()
		require.NoError(t, app.ShutdownWithTimeout(5*time.Second))
		require.NoError(t, recv(t, served, 5*time.Second, "the server did not stop"))
	}
}

// Test_Server_Listen_Shutdown checks that a client that listens for changes does not hold up a graceful shutdown: an
// old client listens on its session's standalone stream, and a new one with a request that has no other end.
func Test_Server_Listen_Shutdown(t *testing.T) {
	t.Parallel()
	for _, k := range clientKinds {
		if !k.listens() {
			continue
		}
		t.Run(k.name, func(t *testing.T) {
			t.Parallel()
			// With no comments on the streams, only the shutdown can end them.
			srv := New(Config{Transport: mcp.StreamableHTTPOptions{StreamKeepAlive: time.Hour}})
			add := func(name string) {
				Tool(srv, name, "", func(context.Context, fiber.Ctx, struct{}) (struct{}, error) { return struct{}{}, nil })
			}
			add("first")
			var changes atomic.Int32
			_, shutdown := shutdownApp(t, srv, k, &mcp.ClientOptions{
				ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) { changes.Add(1) },
			})
			require.Eventually(t, func() bool {
				srv.MCP().RemoveTools("late")
				add("late")
				return changes.Load() > 0
			}, 5*time.Second, 50*time.Millisecond, "the client does not listen")
			shutdown()
		})
	}
}

// Test_Tool_Shutdown checks that a graceful shutdown of the app lets a running call finish and its client get the
// result. The shutdown does not cancel the tool's context, and a tool that waits learns of it from the app's
// ShutdownSignal.
func Test_Tool_Shutdown(t *testing.T) {
	t.Parallel()
	for _, k := range clientKinds {
		t.Run(k.name, func(t *testing.T) {
			t.Parallel()
			srv := New(Config{Transport: mcp.StreamableHTTPOptions{Stateless: k.stateless}})
			started := make(chan struct{})
			Tool(srv, "wait", "", func(ctx context.Context, c fiber.Ctx, _ struct{}) (greetOut, error) {
				close(started)
				<-c.App().ShutdownSignal()
				select {
				case <-ctx.Done():
					return greetOut{}, errors.New("the shutdown canceled the call")
				case <-time.After(100 * time.Millisecond):
					return greetOut{Greeting: "finished"}, nil
				}
			})
			session, shutdown := shutdownApp(t, srv, k, nil)
			called := make(chan error, 1)
			var result *mcp.CallToolResult
			go func() {
				var err error
				result, err = session.CallTool(context.Background(), &mcp.CallToolParams{Name: "wait"})
				called <- err
			}()
			recv(t, started, 5*time.Second, "the tool did not start")
			shutdown()
			require.NoError(t, recv(t, called, 5*time.Second, "the call did not end"), "the client did not get the result")
			require.False(t, result.IsError, "%v", result.Content)
			require.Equal(t, map[string]any{"greeting": "finished"}, result.StructuredContent)
		})
	}
}
