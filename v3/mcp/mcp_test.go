package mcp

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
	"github.com/gofiber/utils/v2"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// describe says what a handler finds in its call's Fiber context.
func describe(c fiber.Ctx) string {
	over := "HTTP"
	if c.Context().Value(runKey{}) != nil {
		over = "Run"
	}
	return fmt.Sprintf("%s of %q over %s in %s%s", c.Method(), fiber.Locals[string](c, "user"), over, c.App().Config().AppName, c.Get(requestHeader))
}

// described is what describe says of a call of a client of kind k: a call over Run comes with no request.
func (k clientKind) described() string {
	if k.run {
		return `GET of "" over Run in app`
	}
	return `POST of "caller" over HTTP in app`
}

type greetIn struct {
	Name string `json:"name,omitempty"`
}

type greetOut struct {
	Greeting string `json:"greeting"`
}

// register adds a handler of each kind to srv. Each answers with what describe says, and some fail.
func register(srv *Server) {
	mcp.AddTool(srv.MCP(), &mcp.Tool{Name: "sdk"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ none) (*mcp.CallToolResult, greetOut, error) {
		c, ok := FromContext(ctx)
		if !ok {
			return nil, greetOut{}, ErrNoContext
		}
		return nil, greetOut{Greeting: describe(c)}, nil
	})
	mcp.AddTool(srv.MCP(), &mcp.Tool{Name: "panic"}, func(context.Context, *mcp.CallToolRequest, none) (*mcp.CallToolResult, none, error) {
		panic("secret detail")
	})
	Tool(srv, "typed", "Typed", func(_ context.Context, c fiber.Ctx, in greetIn) (greetOut, error) {
		return greetOut{Greeting: in.Name + describe(c)}, nil
	})
	Tool(srv, "fail", "", func(context.Context, fiber.Ctx, none) (none, error) { return none{}, errors.New("boom") })
	AddTool(srv, &mcp.Tool{Name: "full", Title: "Full"}, func(_ context.Context, c fiber.Ctx, req *mcp.CallToolRequest, _ none) (*mcp.CallToolResult, greetOut, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: req.Params.Name}}}, greetOut{Greeting: describe(c)}, nil
	})
	read := func(_ context.Context, c fiber.Ctx, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		if req.Params.URI == "test://template/panic" {
			panic("secret detail")
		}
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: req.Params.URI, Text: describe(c)}}}, nil
	}
	Resource(srv, &mcp.Resource{URI: "test://resource", Name: "resource"}, read)
	ResourceTemplate(srv, &mcp.ResourceTemplate{URITemplate: "test://template/{name}", Name: "template"}, read)
	Prompt(srv, &mcp.Prompt{Name: "prompt"}, func(_ context.Context, c fiber.Ctx, _ *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		return &mcp.GetPromptResult{Description: describe(c)}, nil
	})
}

// Test_Handlers checks that a handler of any kind, and a middleware the app added to the SDK's server, gets its call's
// Fiber context, with what the request that carried the call held and not what the one that opened the session did.
func Test_Handlers(t *testing.T) {
	t.Parallel()
	eachKind(t, func(t *testing.T, k clientKind) {
		srv := k.server()
		register(srv)
		hooked := make(chan string, 1)
		srv.MCP().AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
			return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
				c, ok := FromContext(ctx)
				result, err := next(ctx, method, req)
				if ok && method == "prompts/get" {
					hooked <- describe(c) // the context stays usable until the middleware returns
				}
				return result, err
			}
		})
		session, _ := k.connect(t, srv, nil)
		require.Equal(t, cmp.Or(k.version, statelessProtocol), session.InitializeResult().ProtocolVersion)
		require.Equal(t, k == oldClient, session.ID() != "", "only an old client of a server with sessions has one")
		ctx := context.Background()

		tools, err := session.ListTools(ctx, nil)
		require.NoError(t, err)
		listed := map[string]string{}
		for _, tool := range tools.Tools {
			listed[tool.Name] = tool.Description + tool.Title
		}
		require.Equal(t, map[string]string{"sdk": "", "panic": "", "typed": "Typed", "fail": "", "full": "Full"}, listed)

		for name, text := range map[string]string{"sdk": `{"greeting":`, "typed": `{"greeting":`, "full": "full"} {
			result, callErr := session.CallTool(ctx, &mcp.CallToolParams{Name: name})
			require.NoError(t, callErr)
			require.Contains(t, textOf(t, result), text)
			require.Equal(t, map[string]any{"greeting": k.described()}, result.StructuredContent, name)
		}
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "typed", Arguments: map[string]any{"name": "fiber: "}})
		require.NoError(t, err)
		require.Equal(t, map[string]any{"greeting": "fiber: " + k.described()}, result.StructuredContent)
		result, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "typed", Arguments: map[string]any{"name": 42}})
		require.NoError(t, err)
		require.True(t, result.IsError)
		text, failed := callTool(t, session, "fail")
		require.True(t, failed)
		require.Equal(t, "boom", text)

		for _, uri := range []string{"test://resource", "test://template/one"} {
			read, readErr := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri})
			require.NoError(t, readErr)
			require.Equal(t, k.described(), read.Contents[0].Text)
		}
		prompt, err := session.GetPrompt(ctx, &mcp.GetPromptParams{Name: "prompt"})
		require.NoError(t, err)
		require.Equal(t, k.described(), prompt.Description)
		require.Equal(t, k.described(), recv(t, hooked, "the middleware was given no Fiber context"))
	})
}

// Test_Handlers_Panic checks that a panic in a handler, or in a middleware the app added to the SDK's server, is
// answered with an error that says only that it happened, and that the server goes on. The SDK runs handlers on
// goroutines of its own, where the panic would end the process.
func Test_Handlers_Panic(t *testing.T) {
	t.Parallel()
	eachKind(t, func(t *testing.T, k clientKind) {
		srv := k.server()
		register(srv)
		srv.MCP().AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
			return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
				if r, ok := req.(*mcp.CallToolRequest); ok && r.Params.Name == "typed" {
					panic("secret detail")
				}
				return next(ctx, method, req)
			}
		})
		session, _ := k.connect(t, srv, nil)
		for _, name := range []string{"panic", "typed"} {
			text, failed := callTool(t, session, name)
			require.True(t, failed)
			require.Equal(t, errToolPanicked.Error(), text)
		}
		_, err := session.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: "test://template/panic"})
		require.ErrorContains(t, err, errHandlerPanicked.Error())
		require.NotContains(t, err.Error(), "secret detail")
		_, failed := callTool(t, session, "sdk")
		require.False(t, failed)
	})
	result, err := panicked("notifications/initialized", &mcp.InitializedRequest{})
	require.NoError(t, err)
	require.Nil(t, result, "a notification has no answer")
}

// Test_Handlers_NoRequest checks calls over a transport connected through Server.MCP, which come with no request:
// FromContext has nothing for them, the handlers of this package answer with ErrNoContext, and a panic is answered too.
func Test_Handlers_NoRequest(t *testing.T) {
	t.Parallel()
	_, ok := FromContext(context.Background())
	require.False(t, ok)
	srv := New()
	register(srv)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	_, err := srv.MCP().Connect(context.Background(), serverTransport, nil)
	require.NoError(t, err)
	session := connect(t, clientTransport, "", nil)
	for name, want := range map[string]error{"typed": ErrNoContext, "sdk": ErrNoContext, "panic": errToolPanicked} {
		text, failed := callTool(t, session, name)
		require.True(t, failed)
		require.Equal(t, want.Error(), text)
	}
	_, err = session.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: "test://resource"})
	require.ErrorContains(t, err, ErrNoContext.Error())
	_, err = session.GetPrompt(context.Background(), &mcp.GetPromptParams{Name: "prompt"})
	require.ErrorContains(t, err, ErrNoContext.Error())
}

// Test_New_SharedServer checks an SDK server served on two mounts: a handler gets the request of the mount its call
// came to.
func Test_New_SharedServer(t *testing.T) {
	t.Parallel()
	shared := mcp.NewServer(&mcp.Implementation{Name: "shared", Version: "1.0.0"}, nil)
	app := fiber.New()
	var srv *Server
	for _, path := range []string{"/one", "/two"} {
		srv = New(Config{Server: shared, Name: "not used"})
		require.Same(t, shared, srv.MCP())
		app.All(path, srv.Handler())
	}
	Tool(srv, "path", "", func(_ context.Context, c fiber.Ctx, _ none) (string, error) { return c.Path(), nil })
	_, client := serve(t, app)
	for _, path := range []string{"/one", "/two", "/one"} {
		for _, version := range []string{oldProtocol, ""} {
			session := connect(t, &mcp.StreamableClientTransport{Endpoint: "http://mcp.test" + path, HTTPClient: client}, version, nil)
			require.Equal(t, "shared", session.InitializeResult().ServerInfo.Name)
			text, _ := callTool(t, session, "path")
			require.Equal(t, path, text)
		}
	}
}

func Test_ConfigDefault(t *testing.T) {
	t.Parallel()
	require.Equal(t, ConfigDefault, configDefault())
	cfg := configDefault(Config{AllowedOrigins: []string{"https://app.test"}})
	require.Equal(t, []any{"fiber-mcp", fiber.Version}, []any{cfg.Name, cfg.Version})
	require.Equal(t, []time.Duration{5 * time.Minute, 30 * time.Second}, []time.Duration{cfg.Transport.SessionTimeout, cfg.Transport.StreamKeepAlive})
	own := Config{Name: "own", Version: "1.2.3", Transport: mcp.StreamableHTTPOptions{SessionTimeout: -1, StreamKeepAlive: -1}}
	require.Equal(t, own, configDefault(own))
}

// Test_New_Invalid checks that New refuses an origin no request would match and options the SDK refuses.
func Test_New_Invalid(t *testing.T) {
	t.Parallel()
	require.Panics(t, func() { New(Config{AllowedOrigins: []string{"https://app.test:443"}}) })
	subscribe := func(context.Context, *mcp.SubscribeRequest) error { return nil }
	require.Panics(t, func() { New(Config{Options: mcp.ServerOptions{SubscribeHandler: subscribe}}) })
}

// Test_New_SessionTimeout checks that a session with no request for SessionTimeout is closed.
func Test_New_SessionTimeout(t *testing.T) {
	t.Parallel()
	_, client := serve(t, newApp(New(Config{Transport: mcp.StreamableHTTPOptions{SessionTimeout: 50 * time.Millisecond}})))
	session := openSession(t, client)
	require.NoError(t, session.Ping(context.Background(), nil), "the session does not answer a ping while it is open")
	// Each ping is a request and restarts the timeout, so the pings are spaced further apart than the timeout.
	require.Eventually(t, func() bool { return session.Ping(context.Background(), nil) != nil }, timeout, 100*time.Millisecond,
		"an idle session was not closed")
}

func Test_IsStateless(t *testing.T) {
	t.Parallel()
	for version, want := range map[string]bool{
		statelessProtocol: true, "2027-01-15": true, oldProtocol: false, "": false, "latest": false, "unreleased": false, statelessProtocol + "-draft": false,
	} {
		require.Equal(t, want, isStateless(version), version)
	}
}

// Test_Tool_CallCtx checks a call that runs after the handlers in front of the MCP handler have returned from the
// request that carried it. The request is a batch, which only the 2025-03-26 protocol allows. Its other call is
// answered first, which starts the response stream and lets the handler return while the SDK continues with the first
// call. That call still has what the request had when it reached the handler, whatever the handlers in front then do
// with the request's context. If the call read the request's context instead, -race would report it.
func Test_Tool_CallCtx(t *testing.T) {
	t.Parallel()
	type traceKey struct{}
	returned := make(chan struct{})
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals("user", "alice")
		c.SetContext(context.WithValue(c.Context(), traceKey{}, "trace-1"))
		err := c.Next()
		c.Locals("user", nil) // like a middleware that takes back what it lent the handler
		if c.Get("X-Batch") != "" {
			close(returned)
		}
		return err
	})
	srv := New()
	Tool(srv, "ping", "", ping)
	Tool(srv, "later", "", func(_ context.Context, c fiber.Ctx, _ none) (string, error) {
		<-returned
		return fmt.Sprint(c.Locals("user"), " ", c.Get("X-Batch"), " ", c.Context().Value(traceKey{}), " ", c.Method()), nil
	})
	app.Use(srv.Handler())
	_, client := serve(t, app)
	const batchProtocol = "2025-03-26"
	session := connect(t, &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: client, DisableStandaloneSSE: true}, batchProtocol, nil)
	batch := "[" + toolCall("later") + "," + strings.Replace(toolCall("ping"), `"id":1`, `"id":2`, 1) + "]"
	body := send(t, client, request(fiber.MethodPost, batch, sessionHeader, session.ID(), protocolHeader, batchProtocol, "X-Batch", "1"), fiber.StatusOK)
	require.Contains(t, body, "alice 1 trace-1 POST")
}

// Test_Tool_CallCtx_Ends checks that a call's context is released once its handler has returned: a context the handler
// kept no longer yields it. The request's context, which the SDK's goroutine that keeps the response's stream alive
// waits for, ends once the request has been answered.
func Test_Tool_CallCtx_Ends(t *testing.T) {
	t.Parallel()
	kept := make(chan [2]context.Context, 1)
	srv := New()
	Tool(srv, "keep", "", func(ctx context.Context, c fiber.Ctx, _ none) (string, error) {
		again, ok := FromContext(ctx)
		if !ok || again != c {
			return "", errors.New("a second lookup returned another context")
		}
		kept <- [2]context.Context{ctx, c.Context()}
		return "", c.Context().Err()
	})
	session, _ := oldClient.connect(t, srv, nil)
	text, failed := callTool(t, session, "keep")
	require.False(t, failed, text)
	contexts := recv(t, kept, "the tool did not run")
	recv(t, contexts[1].Done(), "the request's context did not end once the request was answered")
	_, ok := FromContext(contexts[0])
	require.False(t, ok, "the context of a call that returned still answers")
}

// Test_Tool_SessionContext_Locals checks that a string Local read of the request that opened a session keeps its value
// in the context of the session's calls, which is made of that request's. The string points into memory that fasthttp
// reuses for later requests, so without a copy a call would read there what another user's request sent. A Local under
// a key that cannot be compared is left alone, where replacing it would panic.
func Test_Tool_SessionContext_Locals(t *testing.T) {
	t.Parallel()
	srv := New()
	Tool(srv, "whoami", "", func(ctx context.Context, c fiber.Ctx, _ none) (string, error) {
		return fmt.Sprint(ctx.Value("user"), " ", c.Locals("user")), nil
	})
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals("user", c.Get("A-User")) // not copied; the first header, so that a later request's takes its place
		c.RequestCtx().SetUserValue([]int{1}, "odd")
		return c.Next()
	}, srv.Handler())
	_, client := serve(t, app)
	transport, ok := client.Transport.(*http.Transport)
	require.True(t, ok)
	transport.DisableKeepAlives, transport.MaxConnsPerHost = false, 1 // a connection's next request reuses its memory
	t.Cleanup(transport.CloseIdleConnections)
	user := &withHeader{transport, "A-User", "alice"}
	session := openSession(t, &http.Client{Transport: user})
	for _, name := range []string{"bobby", "carol"} {
		user.value = name
		text, _ := callTool(t, session, "whoami")
		require.Equal(t, "alice "+name, text)
	}
}

// Test_Tool_SessionContext_Locals_RepeatedHeader checks the same for a session opened by a request that names a session
// twice, the first time with an empty value, which the SDK takes for none.
func Test_Tool_SessionContext_Locals_RepeatedHeader(t *testing.T) {
	t.Parallel()
	srv := New()
	Tool(srv, "whoami", "", func(ctx context.Context, _ fiber.Ctx, _ none) (string, error) {
		return fmt.Sprint(ctx.Value("user")), nil
	})
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals("user", c.Get("A-User"))
		return c.Next()
	}, srv.Handler())
	_, client := serve(t, app)
	transport, ok := client.Transport.(*http.Transport)
	require.True(t, ok)
	transport.DisableKeepAlives, transport.MaxConnsPerHost = false, 1 // a connection's next request reuses its memory
	t.Cleanup(transport.CloseIdleConnections)
	open := request(fiber.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"`+oldProtocol+
		`","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`, "A-User", "alice")
	open.Header[sessionHeader] = []string{"", "other"}
	resp, err := client.Do(open)
	require.NoError(t, err)
	_, err = io.Copy(io.Discard, resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	session := resp.Header.Get(sessionHeader)
	require.NotEmpty(t, session)
	call := request(fiber.MethodPost, toolCall("whoami"), "A-User", "bobby", sessionHeader, session, protocolHeader, oldProtocol)
	require.Contains(t, send(t, client, call, fiber.StatusOK), "alice")
}

// Test_Call_Release_Strings checks that a string a handler took of its call's context, and may have put in its result,
// stays as it is once the call is released and other calls get contexts of their own.
func Test_Call_Release_Strings(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	callOfUser := func(user string) *call {
		c := app.AcquireCtx(new(fasthttp.RequestCtx))
		defer app.ReleaseCtx(c)
		c.Request().Header.Set("X-User", user)
		return &call{entry: &requestEntry{ctx: context.Background(), from: fiber.CopyCtx(c)}}
	}
	alice := callOfUser("alice")
	c, ok := alice.ctx()
	require.True(t, ok)
	user := c.Get("X-User")
	alice.release()
	for range 20 {
		bobby := callOfUser("bobby")
		_, ok = bobby.ctx()
		require.True(t, ok)
		bobby.release()
	}
	require.Equal(t, "alice", user)
}

// Test_Tool_RequestName checks that a client cannot name the request of a call: a call finds its own request, and does
// not see the header, when the client sends a name. The same holds in an app that does not normalize header names,
// which treats the header in another case as a different one, but net/http treats it as the same.
func Test_Tool_RequestName(t *testing.T) {
	t.Parallel()
	for _, header := range []string{requestHeader, "x-fiber-mcp-request"} {
		for _, stateless := range []bool{false, true} {
			t.Run(fmt.Sprint(header, " stateless=", stateless), func(t *testing.T) {
				t.Parallel()
				srv := clientKind{stateless: stateless}.server()
				Tool(srv, "name", "", func(_ context.Context, c fiber.Ctx, _ none) (string, error) {
					return "name=" + c.Get(requestHeader), nil
				})
				app := fiber.New(fiber.Config{DisableHeaderNormalizing: header != requestHeader})
				app.Use(srv.Handler())
				_, client := serve(t, app)
				headers := []string{protocolHeader, oldProtocol, header, "1"}
				if !stateless {
					headers = append(headers, inSession(openSession(t, client))...)
				}
				require.Contains(t, send(t, client, request(fiber.MethodPost, toolCall("name"), headers...), fiber.StatusOK), `name=\"`)
			})
		}
	}
}

// Test_Tool_RequestName_OtherHandler checks that a client of another Streamable HTTP handler of the same SDK server,
// where nothing drops the header, cannot name a request of the middleware: a name it could guess would give its call
// the Fiber context of someone else's request. Its call has no request of the app.
func Test_Tool_RequestName_OtherHandler(t *testing.T) {
	t.Parallel()
	srv := New()
	started, running := make(chan struct{}), make(chan struct{})
	Tool(srv, "slow", "", func(context.Context, fiber.Ctx, none) (none, error) {
		close(started)
		<-running
		return none{}, nil
	})
	Tool(srv, "ping", "", ping)
	other := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv.MCP() }, &mcp.StreamableHTTPOptions{Stateless: true})
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		if c.Get(requestHeader) != "" {
			return adaptor.HTTPHandler(other)(c)
		}
		return c.Next()
	}, srv.Handler())
	_, client := serve(t, app)
	called := goCall(context.Background(), openSession(t, client), "slow")
	recv(t, started, "the tool did not start")
	srv.requests.mu.Lock()
	names := slices.Collect(maps.Keys(srv.requests.m))
	srv.requests.mu.Unlock()
	require.NotEmpty(t, names, "the request of the running call is not indexed")
	for _, name := range names {
		require.GreaterOrEqual(t, len(name), 26, "the name %q holds less than 128 random bits", name)
	}
	require.Contains(t, send(t, client, request(fiber.MethodPost, toolCall("ping"), requestHeader, "1"), fiber.StatusOK), ErrNoContext.Error())
	close(running)
	require.NoError(t, recv(t, called, "the call did not return"))
}

// Test_RequestIndex checks that the index knows a request until it ends, and that its end waits for the calls counted
// on it.
func Test_RequestIndex(t *testing.T) {
	t.Parallel()
	index := requestIndex{m: map[string]*requestEntry{}}
	entry := &requestEntry{}
	name := index.begin(entry)
	taken, ok := index.take(name)
	require.True(t, ok)
	require.Same(t, entry, taken)
	require.True(t, index.hold(entry))
	taken.calls.Done()

	ended := make(chan struct{})
	go func() {
		index.end(name, entry)
		close(ended)
	}()
	select {
	case <-ended:
		require.Fail(t, "end returned while a call is running")
	case <-time.After(50 * time.Millisecond):
	}
	entry.calls.Done()
	recv(t, ended, "end did not return once every call had")
	_, ok = index.take(name)
	require.False(t, ok, "take answered a request that ended")
	require.False(t, index.hold(entry), "hold counted a call on a request that ended")
}

// Test_Server_EntryOf_Notification checks that a notification a request carried gets no call, even while the request
// has not ended. The SDK handles it once it has answered the request, and a call would hold that answer back until
// the notification's handler returned. A notification over Run has a call, because Run's connection is there for as
// long as its messages are handled.
func Test_Server_EntryOf_Notification(t *testing.T) {
	t.Parallel()
	srv := New()
	id, err := jsonrpc.MakeID("1")
	require.NoError(t, err)
	for _, k := range []clientKind{oldClient, newClient, {name: "client of Run", run: true}} {
		entry := &requestEntry{index: &srv.requests, lasting: k.run}
		ctx, extra := context.WithValue(context.Background(), entryKey{}, entry), &mcp.RequestExtra{}
		if k == oldClient {
			ctx, extra.Header = context.Background(), http.Header{requestHeader: {srv.requests.begin(entry)}}
		}
		_, ok := srv.entryOf(ctx, &mcp.InitializedRequest{Extra: extra})
		require.Equal(t, k.run, ok, "a notification of an %s", k.name)
		found, ok := srv.entryOf(ctx, &mcp.CallToolRequest{Extra: extra, ID: id})
		require.True(t, ok, k.name)
		require.Same(t, entry, found)
	}
}

// Test_Tool_Canceled checks that a tool's context is canceled when its client abandons the call. A client in a session
// and one of Run send a message. A client on the newest protocol closes the request, which fasthttp notices when a
// write fails, and the comment that keeps the stream alive is such a write.
func Test_Tool_Canceled(t *testing.T) {
	t.Parallel()
	eachKind(t, func(t *testing.T, k clientKind) {
		if !k.listens() {
			t.Skip("an old client has no way to cancel a call outside a session")
		}
		srv := k.server(Config{Transport: mcp.StreamableHTTPOptions{StreamKeepAlive: 20 * time.Millisecond}})
		started, ended := make(chan struct{}), make(chan error, 1)
		Tool(srv, "wait", "", func(ctx context.Context, c fiber.Ctx, _ none) (none, error) {
			close(started)
			<-ctx.Done()
			ended <- c.Context().Err()
			return none{}, ctx.Err()
		})
		session, _ := k.connect(t, srv, nil)
		ctx, cancel := context.WithCancel(context.Background())
		called := goCall(ctx, session, "wait")
		recv(t, started, "the tool did not start")
		cancel()
		require.ErrorIs(t, recv(t, called, "the call did not end"), context.Canceled)
		requestErr := recv(t, ended, "the tool's context was not canceled")
		require.Equal(t, k == newClient, requestErr != nil, "the request's context ends with the request alone")
	})
}

// Test_Handler_Origin checks that a request from a browser page of another site, which its Origin header names, is
// refused unless AllowedOrigins lists that site. Fiber's tests cover how origins are compared.
func Test_Handler_Origin(t *testing.T) {
	t.Parallel()
	srv := New(Config{AllowedOrigins: []string{"https://app.test"}})
	Tool(srv, "ping", "", ping)
	_, client := serve(t, newApp(srv))
	send(t, client, request(fiber.MethodPost, toolCall("ping"), protocolHeader, "2025-06-18"), fiber.StatusOK)
	for origin, status := range map[string]int{
		"http://mcp.test": fiber.StatusOK, "https://app.test": fiber.StatusOK, "https://evil.test": fiber.StatusForbidden, "null": fiber.StatusForbidden,
	} {
		send(t, client, request(fiber.MethodPost, toolCall("ping"), fiber.HeaderOrigin, origin), status)
	}
}

// Test_Handler_SessionOwner checks that a session belongs to the user who opened it, whether SessionOwner names the
// user or the SDK's own bearer authentication, mounted with adaptor.HTTPMiddleware as the docs say, does. A request in
// the session from anyone else is refused, whether it is a call, the stream or the end of the session.
func Test_Handler_SessionOwner(t *testing.T) {
	t.Parallel()
	verify := func(_ context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
		return &auth.TokenInfo{UserID: token, Expiration: time.Now().Add(time.Hour)}, nil
	}
	for _, own := range []bool{true, false} {
		t.Run("SessionOwner="+strconv.FormatBool(own), func(t *testing.T) {
			t.Parallel()
			var config Config
			app := fiber.New()
			if own {
				config.SessionOwner = func(c fiber.Ctx) string {
					c.Locals("owner", c.Get(fiber.HeaderAuthorization)) // a call gets this Local too
					return c.Get(fiber.HeaderAuthorization)
				}
			} else {
				app.Use(adaptor.HTTPMiddleware(auth.RequireBearerToken(verify, nil)))
			}
			srv := New(config)
			Tool(srv, "owner", "", func(_ context.Context, c fiber.Ctx, _ none) (string, error) {
				return fiber.Locals[string](c, "owner"), nil
			})
			app.Use(srv.Handler())
			_, client := serve(t, app)
			alice, mallory := as("alice", client), as("mallory", client)
			session := openSession(t, alice)
			text, _ := callTool(t, session, "owner")
			require.Equal(t, map[bool]string{true: "Bearer alice"}[own], text)
			for _, method := range []string{fiber.MethodPost, fiber.MethodGet, fiber.MethodDelete} {
				send(t, mallory, request(method, toolCall("owner"), inSession(session)...), fiber.StatusForbidden)
			}
			send(t, alice, request(fiber.MethodPost, toolCall("owner"), inSession(session)...), fiber.StatusOK)
			send(t, mallory, request(fiber.MethodPost, toolCall("owner"), protocolHeader, "2025-06-18"), fiber.StatusOK) // in no session
			live := srv.liveSessions()
			require.Equal(t, []bool{true, false}, []bool{live(session.ID()), live("gone")})

			// A session that has ended belongs to no one.
			send(t, alice, request(fiber.MethodDelete, "", inSession(session)...), fiber.StatusNoContent)
			send(t, mallory, request(fiber.MethodPost, toolCall("owner"), inSession(session)...), fiber.StatusNotFound)
			if own {
				require.Empty(t, srv.owners.owner)
			}
		})
	}
}

// Test_Handler_SessionOwner_RepeatedHeader checks that the owner is checked for the session the SDK serves the request
// in. A request that names its protocol version twice, the first time with an empty value, is served in the session it
// names whatever its second version says. The body is a batch, which the SDK does not refuse for a repeated header.
func Test_Handler_SessionOwner_RepeatedHeader(t *testing.T) {
	t.Parallel()
	var ran atomic.Bool
	srv := New(Config{SessionOwner: func(c fiber.Ctx) string { return c.Get(fiber.HeaderAuthorization) }})
	Tool(srv, "run", "", func(context.Context, fiber.Ctx, none) (none, error) {
		ran.Store(true)
		return none{}, nil
	})
	ln, client := serve(t, newApp(srv))
	session := openSession(t, as("alice", client))
	body := "[" + toolCall("run") + "]"
	status := sendRaw(t, ln, "POST / HTTP/1.1\r\nHost: mcp.test\r\nAuthorization: Bearer mallory\r\n"+
		"Content-Type: application/json\r\nAccept: application/json, text/event-stream\r\n"+
		"Mcp-Protocol-Version:\r\nMcp-Protocol-Version: "+statelessProtocol+"\r\nMcp-Session-Id: "+session.ID()+"\r\n"+
		"Content-Length: "+strconv.Itoa(len(body))+"\r\n\r\n"+body)
	require.Equal(t, "403", status)
	require.False(t, ran.Load(), "the tool ran for a request of another than the session's owner")
}

// Test_SessionOwners_Sweep checks that, once the record has grown, sessions the SDK's server no longer has are
// forgotten, so that sessions that timed out or that the server closed do not stay in it.
func Test_SessionOwners_Sweep(t *testing.T) {
	t.Parallel()
	owners := &sessionOwners{owner: map[string]string{}}
	for i := range ownersSweepAt + 1 {
		owners.bind("gone-"+strconv.Itoa(i), "alice", func(string) bool { return false })
	}
	require.Len(t, owners.owner, 1, "the record kept sessions the server no longer has")
	owners.bind("live", "bob", func(id string) bool { return id == "live" })
	require.True(t, owners.owns("live", "bob"))
	require.False(t, owners.owns("live", "alice"))
	require.True(t, owners.owns("unknown", "anyone"), "a session the record does not have is the SDK's to refuse")
}

// Test_Handler_Stream_ClientGone checks that a stream a client opened with a GET, the session's standalone stream or
// that of a call it resumes, ends when the client leaves without a DELETE, so that the client can open it again.
// net/http's server notices such a client while reading the connection. fasthttp notices only on a write, and the
// comment an idle stream carries is that write. A call's own response stays open until the tool returns, also once the
// tool has had the SDK close its stream, because the call reads the Locals of the request.
func Test_Handler_Stream_ClientGone(t *testing.T) {
	t.Parallel()
	srv := New(Config{Transport: mcp.StreamableHTTPOptions{StreamKeepAlive: 10 * time.Millisecond, EventStore: mcp.NewMemoryEventStore(nil)}})
	release := make(chan struct{})
	AddTool(srv, &mcp.Tool{Name: "slow"}, func(_ context.Context, _ fiber.Ctx, req *mcp.CallToolRequest, _ none) (*mcp.CallToolResult, none, error) {
		req.Extra.CloseSSEStream(mcp.CloseSSEStreamArgs{}) // the client is to come back for the result
		<-release
		return nil, none{}, nil
	})
	_, client := serve(t, newApp(srv))
	session := openSession(t, client)
	resp, err := client.Do(request(fiber.MethodPost, toolCall("slow"), inSession(session)...))
	require.NoError(t, err)
	event, answered := make(chan string, 1), make(chan struct{})
	go func() {
		defer close(answered)
		for lines := bufio.NewScanner(resp.Body); lines.Scan(); {
			if id, named := strings.CutPrefix(lines.Text(), "id: "); named && len(event) == 0 {
				event <- id
			}
		}
	}()

	var stream *http.Response
	open := func(after ...string) {
		require.Eventually(t, func() bool {
			var openErr error
			stream, openErr = client.Do(request(fiber.MethodGet, "", append(inSession(session), after...)...))
			if openErr != nil {
				return false
			}
			if stream.StatusCode != fiber.StatusOK { // 409 while the session has the stream the client left
				_ = stream.Body.Close() //nolint:errcheck // asked for again
			}
			return stream.StatusCode == fiber.StatusOK
		}, timeout, 20*time.Millisecond, "the client could not open the stream")
		require.Equal(t, fiber.MIMETextEventStream, stream.Header.Get(fiber.HeaderContentType))
		lines := bufio.NewReader(stream.Body)
		for line := ""; line != ":\n"; { // the comment of an idle stream
			line, err = lines.ReadString('\n')
			require.NoError(t, err)
		}
	}
	resumed := []string{lastEventHeader, recv(t, event, "the call's stream named no event to resume after")}
	for _, after := range [][]string{nil, resumed} {
		for range 2 { // the second time, the client has left the stream it opened first
			open(after...)
			require.NoError(t, stream.Body.Close())
		}
	}
	open(resumed...)
	select {
	case <-answered:
		require.Fail(t, "the response ended while its call was running")
	default:
	}
	close(release)
	recv(t, answered, "the response did not end once the tool had returned")
	rest, err := io.ReadAll(stream.Body)
	require.NoError(t, err)
	require.Contains(t, string(rest), `"id":1`, "the resumed stream did not carry the result")
	send(t, client, request(fiber.MethodGet, "", append(inSession(session), lastEventHeader, "malformed")...), fiber.StatusBadRequest)
}

// streamWriter is a stream's writer that records what is written and when, and fails every write once failing is set.
type streamWriter struct {
	header  http.Header
	writes  []string
	times   []time.Time
	mu      sync.Mutex
	failing bool
}

func (w *streamWriter) Header() http.Header { return w.header }
func (*streamWriter) WriteHeader(int)       {}
func (*streamWriter) Flush()                {}

func (w *streamWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failing {
		return 0, io.ErrClosedPipe
	}
	w.writes, w.times = append(w.writes, string(p)), append(w.times, time.Now())
	return len(p), nil
}

// comment waits for a comment after the given number of writes and returns when it was written.
func (w *streamWriter) comment(t *testing.T, after int) time.Time {
	t.Helper()
	require.Eventually(t, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return len(w.writes) > after
	}, timeout, time.Millisecond, "an idle stream got no comment")
	w.mu.Lock()
	defer w.mu.Unlock()
	require.Equal(t, ":\n\n", w.writes[after])
	return w.times[after]
}

// Test_KeepAliveWriter checks that a comment is written once the stream has carried nothing for the interval, counted
// from the last write, so that a write by the SDK puts the next one off, and that a write that fails, which means the
// client is gone, cancels the stream's context.
func Test_KeepAliveWriter(t *testing.T) {
	t.Parallel()
	const interval = 100 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := &streamWriter{}
	w := newKeepAliveWriter(stream, interval, cancel)
	defer w.finish()
	started := time.Now()
	w.Flush() // starts the comments
	require.GreaterOrEqual(t, stream.comment(t, 0).Sub(started), interval)
	time.Sleep(interval / 2)
	wrote := time.Now() // taken before the write, so it is no later than the time the writer counts from
	_, err := w.Write([]byte("event"))
	require.NoError(t, err)
	require.GreaterOrEqual(t, stream.comment(t, 2).Sub(wrote), interval, "the SDK's write did not put the next comment off")

	stream.mu.Lock()
	stream.failing = true
	stream.mu.Unlock()
	require.NoError(t, ctx.Err())
	_, err = w.Write([]byte("event"))
	require.ErrorIs(t, err, io.ErrClosedPipe)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
}

// Test_KeepAliveWriter_Resume checks what a resumed stream sends as its header: what the SDK set when the SDK writes
// first, and that of a stream of events, which a later status does not change, when a comment does.
func Test_KeepAliveWriter_Resume(t *testing.T) {
	t.Parallel()
	for interval, want := range map[time.Duration]string{time.Hour: fiber.MIMETextPlain, time.Millisecond: fiber.MIMETextEventStream} {
		stream := &streamWriter{header: http.Header{}}
		w := newKeepAliveWriter(stream, interval, func() {})
		w.resume()
		if interval == time.Millisecond {
			stream.comment(t, 0)
		}
		w.Header().Set(fiber.HeaderContentType, fiber.MIMETextPlain)
		w.WriteHeader(fiber.StatusConflict)
		require.Equal(t, want, stream.header.Get(fiber.HeaderContentType))
		_, err := w.Write([]byte("event"))
		require.NoError(t, err)
		w.finish()
		require.True(t, w.mu.TryLock(), "finish kept the lock")
		require.Equal(t, want, stream.header.Get(fiber.HeaderContentType))
	}
}

// Test_Handler_FiberApp checks sessions in an app that net/http serves through adaptor.FiberApp, which builds each
// request on a pooled RequestCtx. The SDK still reads the context of a session's standalone stream after its handler
// returned: if that context read the RequestCtx, -race would report it.
func Test_Handler_FiberApp(t *testing.T) {
	t.Parallel()
	srv := New()
	Tool(srv, "ping", "", ping)
	server := httptest.NewServer(adaptor.FiberApp(newApp(srv)))
	t.Cleanup(server.Close)
	var clients sync.WaitGroup
	for range 8 {
		clients.Go(func() {
			for range 10 { // each session gives back the RequestCtx of its stream, for another client's request to take
				session, err := testClient(nil).Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: server.URL},
					&mcp.ClientSessionOptions{ProtocolVersion: oldProtocol})
				if assert.NoError(t, err) {
					assert.NoError(t, <-goCall(context.Background(), session, "ping"))
					assert.NoError(t, session.Close())
				}
			}
		})
	}
	clients.Wait()
}

// Test_Handler_BodyLimit checks that a body over Transport.MaxRequestBodyBytes, or over the app's BodyLimit when that
// is smaller, is refused in an app that streams request bodies, before the rest of it is read: the adaptor would
// otherwise read it up to the app's BodyLimit, and wait here for what is never sent.
func Test_Handler_BodyLimit(t *testing.T) {
	t.Parallel()
	body := toolCall("ping")
	chunk := fmt.Sprintf("Transfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n", len(body), body)
	for _, tc := range []struct {
		name, request, status string
		limit                 int64
		appLimit              int
	}{
		{"declared over the limit", "Content-Length: 33554432\r\n\r\n" + strings.Repeat(" ", 8<<10), "413", 16, 64 << 20},
		{"chunked over the limit", chunk, "413", int64(len(body)) - 1, 64 << 20},
		{"chunked over the app's limit", chunk + "0\r\n\r\n", "413", 1 << 20, len(body) - 1},
		{"chunked at the limit", chunk + "0\r\n\r\n", "200", int64(len(body)), 64 << 20},
		{"chunked at the app's limit, by default", chunk + "0\r\n\r\n", "200", 0, len(body)},
		{"chunked with no limit", chunk + "0\r\n\r\n", "200", -1, 64 << 20},
		{"not chunked as it says", "Transfer-Encoding: chunked\r\n\r\nnone\r\n", "400", 1 << 20, 64 << 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := New(Config{Transport: mcp.StreamableHTTPOptions{MaxRequestBodyBytes: tc.limit}})
			Tool(srv, "ping", "", ping)
			app := fiber.New(fiber.Config{StreamRequestBody: true, BodyLimit: tc.appLimit})
			app.Use(srv.Handler())
			ln, _ := serve(t, app)
			require.Equal(t, tc.status, sendRaw(t, ln, "POST / HTTP/1.1\r\nHost: mcp.test\r\nContent-Type: application/json\r\n"+
				"Accept: application/json, text/event-stream\r\n"+tc.request))
		})
	}
}

// Test_limitBody checks that a body that fails with a status keeps it, that what is left of a refused body cannot be
// read for the body, and that a body the server has read or whose length is within the limit is left alone.
func Test_limitBody(t *testing.T) {
	t.Parallel()
	const limit = int64(len("at the limit"))
	teapot := fiber.NewError(fiber.StatusTeapot, "no body here")
	var req fasthttp.Request
	req.SetBodyStream(iotest.ErrReader(fmt.Errorf("decode: %w", teapot)), -1)
	require.ErrorIs(t, limitBody(&req, limit), teapot)
	req.SetBodyStream(strings.NewReader("a body over the limit"), -1)
	require.ErrorIs(t, limitBody(&req, limit), fiber.ErrRequestEntityTooLarge)
	_, err := req.BodyStream().Read(make([]byte, 1))
	require.ErrorIs(t, err, fiber.ErrRequestEntityTooLarge)

	req.SetBodyStream(strings.NewReader("at the limit"), int(limit))
	require.NoError(t, limitBody(&req, limit))
	require.True(t, req.IsBodyStream())
	req.SetBodyString("read by the server")
	req.Header.SetContentLength(-1)
	require.NoError(t, limitBody(&req, limit))
	require.Equal(t, "read by the server", string(req.Body()))
}

// benchmarkApp serves one tool on a stateless server that answers with JSON.
func benchmarkApp() *fiber.App {
	srv := New(Config{Transport: mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}})
	Tool(srv, "ping", "", func(context.Context, fiber.Ctx, none) (none, error) { return none{}, nil })
	app := fiber.New()
	app.Use(srv.Handler())
	return app
}

// benchmarkCall sends a request through app that calls its tool. A request's body can be read only once.
func benchmarkCall(b *testing.B, app *fiber.App) {
	b.Helper()
	resp, err := app.Test(request(fiber.MethodPost, toolCall("ping")))
	require.NoError(b, err)
	require.Equal(b, fiber.StatusOK, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(b, err)
	require.Contains(b, utils.UnsafeString(body), `"result"`)
}

func Benchmark_MCP_ToolCall(b *testing.B) {
	app := benchmarkApp()
	b.ReportAllocs()
	for b.Loop() {
		benchmarkCall(b, app)
	}
}

func Benchmark_MCP_ToolCall_Parallel(b *testing.B) {
	app := benchmarkApp()
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			benchmarkCall(b, app)
		}
	})
}
