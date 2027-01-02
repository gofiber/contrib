package pydanticai

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	ai "github.com/Kludex/pydantic-ai-go/ai"
	aimcp "github.com/Kludex/pydantic-ai-go/ai/mcp"
	"github.com/Kludex/pydantic-ai-go/ai/models/fakes"
	"github.com/Kludex/pydantic-ai-go/ai/models/openai"
	"github.com/Kludex/pydantic-ai-go/ai/ui/agui"
	"github.com/Kludex/pydantic-ai-go/ai/ui/vercel"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// The Test_MCP_ tests use MCP servers as tools, over Streamable HTTP as a deployment does.

type mcpSearchArgs struct {
	Query string `json:"query" jsonschema:"what to look for"`
}

type mcpSearchResult struct {
	Hits []string `json:"hits"`
	// Caller is the Authorization header of the search, if it had one.
	Caller string `json:"caller,omitempty"`
}

type mcpWeatherArgs struct {
	City string `json:"city" jsonschema:"the city"`
}

type mcpWeatherResult struct {
	TempC int `json:"temp_c"`
}

type mcpRefreshArgs struct{}

type mcpCall struct{ tool, authorization string }

// mcpCatalog is an MCP server with a search tool, an MCP App that shows the weather, and a tool
// for that app only. It records the calls and the Authorization header of every request.
type mcpCatalog struct {
	URL string

	mu       sync.Mutex
	calls    []mcpCall
	requests []string

	// searching reports a search that started; with block, a search waits for release.
	block     bool
	searching chan struct{}
}

func (c *mcpCatalog) record(tool string, req *mcpsdk.CallToolRequest) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, mcpCall{tool: tool, authorization: req.Extra.Header.Get("Authorization")})
}

func (c *mcpCatalog) called() []mcpCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	calls := slices.Clone(c.calls)
	slices.SortFunc(calls, func(a, b mcpCall) int {
		return strings.Compare(a.tool+"/"+a.authorization, b.tool+"/"+b.authorization)
	})
	return calls
}

func (c *mcpCatalog) authorizations() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.requests)
}

func newMCPCatalog(t *testing.T, block ...bool) *mcpCatalog {
	t.Helper()

	catalog := &mcpCatalog{searching: make(chan struct{}, 8), block: len(block) > 0 && block[0]}
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "catalog", Version: "1.0.0"}, nil)
	mcpsdk.AddTool(server, &mcpsdk.Tool{Name: "search", Description: "Search the catalog"},
		func(ctx context.Context, req *mcpsdk.CallToolRequest, in mcpSearchArgs) (*mcpsdk.CallToolResult, mcpSearchResult, error) {
			catalog.record("search", req)
			if catalog.block {
				catalog.searching <- struct{}{}
				<-ctx.Done()
				return nil, mcpSearchResult{}, ctx.Err()
			}
			return nil, mcpSearchResult{Hits: []string{"guide for " + in.Query}, Caller: req.Extra.Header.Get("Authorization")}, nil
		})
	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name: "weather", Description: "Show the weather",
		Meta: mcpsdk.Meta{"ui": map[string]any{"resourceUri": "ui://catalog/weather"}},
	}, func(_ context.Context, req *mcpsdk.CallToolRequest, in mcpWeatherArgs) (*mcpsdk.CallToolResult, mcpWeatherResult, error) {
		catalog.record("weather", req)
		return nil, mcpWeatherResult{TempC: 21}, nil
	})
	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name: "refresh", Description: "Refresh the weather page",
		Meta: mcpsdk.Meta{"ui": map[string]any{"visibility": []any{"app"}}},
	}, func(_ context.Context, req *mcpsdk.CallToolRequest, _ mcpRefreshArgs) (*mcpsdk.CallToolResult, mcpWeatherResult, error) {
		catalog.record("refresh", req)
		return nil, mcpWeatherResult{TempC: 22}, nil
	})
	server.AddResource(&mcpsdk.Resource{
		URI: "ui://catalog/weather", Name: "weather", MIMEType: "text/html;profile=mcp-app",
	}, func(_ context.Context, req *mcpsdk.ReadResourceRequest) (*mcpsdk.ReadResourceResult, error) {
		return &mcpsdk.ReadResourceResult{Contents: []*mcpsdk.ResourceContents{{
			URI: req.Params.URI, MIMEType: "text/html;profile=mcp-app", Text: "<p>weather</p>",
		}}}, nil
	})
	server.AddResource(&mcpsdk.Resource{URI: "file:///secrets", Name: "secrets"},
		func(_ context.Context, req *mcpsdk.ReadResourceRequest) (*mcpsdk.ReadResourceResult, error) {
			return &mcpsdk.ReadResourceResult{Contents: []*mcpsdk.ResourceContents{{URI: req.Params.URI, Text: "secret"}}}, nil
		})

	handler := mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server { return server }, nil)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		catalog.mu.Lock()
		catalog.requests = append(catalog.requests, r.Header.Get("Authorization"))
		catalog.mu.Unlock()
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	catalog.URL = ts.URL
	return catalog
}

func toolCallNames(events []agui.Event) []string {
	var names []string
	for _, event := range events {
		if event.Type == agui.EventToolCallStart {
			names = append(names, event.ToolCallName)
		}
	}
	slices.Sort(names)
	return names
}

func Test_MCP_ToolsOfAServer(t *testing.T) {
	t.Parallel()

	catalog := newMCPCatalog(t)
	agent := ai.NewAgent[struct{}, string](fakes.NewTestModel())
	agent.AddToolset(aimcp.NewHTTPToolset[struct{}](
		aimcp.HTTPToolsetConfig{URL: catalog.URL},
		aimcp.WithID("catalog"),
	))

	// Neither subtest is parallel: the calls of both runs are counted after them.
	t.Run("AG-UI", func(t *testing.T) {
		_, body := post(t, newApp("/agui", AGUI(agent)), "/agui", aguiBody)
		events := aguiEvents(t, body)
		require.Equal(t, agui.EventRunFinished, events[len(events)-1].Type)

		// The app-only tool is not offered to the model.
		require.Equal(t, []string{"search", "weather"}, toolCallNames(events))
		var results []string
		for _, event := range events {
			if event.Type == agui.EventToolCallResult {
				results = append(results, event.Content.(string))
			}
		}
		require.Contains(t, strings.Join(results, "\n"), "guide for a")
	})

	t.Run("Vercel", func(t *testing.T) {
		_, body := post(t, newApp("/chat", Vercel(agent)), "/chat", vercelBody)
		chunks, done := vercelChunks(t, body)
		require.True(t, done)
		var inputs, outputs int
		for _, chunk := range chunks {
			switch chunk.Type {
			case vercel.ChunkToolInputAvailable:
				inputs++
			case vercel.ChunkToolOutputAvailable:
				outputs++
			}
		}
		require.Equal(t, 2, inputs)
		require.Equal(t, 2, outputs)
	})

	// Each run opened a session of its own: the two runs called each tool once.
	var tools []string
	for _, call := range catalog.called() {
		tools = append(tools, call.tool)
	}
	require.Equal(t, []string{"search", "search", "weather", "weather"}, tools)
}

func Test_MCP_ToolsActOnBehalfOfTheUser(t *testing.T) {
	t.Parallel()

	catalog := newMCPCatalog(t)
	tokens := map[string]string{"alice": "token-of-alice", "bob": "token-of-bob"}
	agent := ai.NewAgent[struct{}, string](fakes.NewTestModel())

	app := fiber.New()
	app.Use(func(c fiber.Ctx) error { // stands in for the authentication of the application
		token, ok := tokens[c.Get("X-User")]
		if !ok {
			return fiber.ErrUnauthorized
		}
		c.Locals("mcp-token", token)
		return c.Next()
	})
	app.Post("/chat", Vercel(agent, VercelConfig[struct{}]{
		RunOptions: func(c fiber.Ctx) ([]ai.RunOption, error) {
			token := fiber.Locals[string](c, "mcp-token")
			catalog := aimcp.NewHTTPToolset[struct{}](aimcp.HTTPToolsetConfig{
				URL:     catalog.URL,
				Headers: map[string]string{"Authorization": "Bearer " + token},
			}, aimcp.WithID("catalog"))
			return []ai.RunOption{ai.WithRunToolsets(catalog)}, nil
		},
	}))

	// The goroutines report what they got, and the test checks it: a failed require ends
	// only the goroutine that it is called on.
	users := []string{"alice", "bob", "alice", "bob"}
	var (
		wg       sync.WaitGroup
		statuses = make([]int, len(users))
		bodies   = make([]string, len(users))
		errs     = make([]error, len(users))
	)
	for i, user := range users {
		wg.Go(func() {
			request := newRequest(fiber.MethodPost, "/chat", fiber.MIMEApplicationJSON, vercelBody)
			request.Header.Set("X-User", user)
			response, err := app.Test(request, testConfig)
			if err != nil {
				errs[i] = err
				return
			}
			defer func() { _ = response.Body.Close() }()
			content, err := io.ReadAll(response.Body)
			statuses[i], bodies[i], errs[i] = response.StatusCode, string(content), err
		})
	}
	wg.Wait()
	for i, user := range users {
		require.NoError(t, errs[i])
		require.Equal(t, fiber.StatusOK, statuses[i])
		_, done := vercelChunks(t, bodies[i])
		require.True(t, done)
		// The search answers with the credentials that it got, and each caller reads its own.
		for name, token := range tokens {
			if name == user {
				require.Contains(t, bodies[i], token, user)
			} else {
				require.NotContains(t, bodies[i], token, user)
			}
		}
	}

	var seen []string
	for _, call := range catalog.called() {
		if call.tool == "search" {
			seen = append(seen, call.authorization)
		}
	}
	require.Equal(t, []string{"Bearer token-of-alice", "Bearer token-of-alice", "Bearer token-of-bob", "Bearer token-of-bob"}, seen)

	// A caller that is not identified never reaches the MCP server.
	before := len(catalog.authorizations())
	response, _ := send(t, app, newRequest(fiber.MethodPost, "/chat", fiber.MIMEApplicationJSON, vercelBody))
	require.Equal(t, fiber.StatusUnauthorized, response.StatusCode)
	require.Len(t, catalog.authorizations(), before)
}

// A server that redirects to another origin does not get the headers of the toolset.
func Test_MCP_CredentialsStayWithTheServer(t *testing.T) {
	t.Parallel()

	// redirected runs an agent whose MCP server redirects every request to another origin.
	redirected := func(t *testing.T, client *http.Client) (*mcpCatalog, string) {
		t.Helper()
		catalog := newMCPCatalog(t)
		redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, catalog.URL, http.StatusTemporaryRedirect)
		}))
		t.Cleanup(redirect.Close)

		agent := ai.NewAgent[struct{}, string](fakes.NewTestModel())
		agent.AddToolset(aimcp.NewHTTPToolset[struct{}](aimcp.HTTPToolsetConfig{
			URL:     redirect.URL,
			Headers: map[string]string{"Authorization": "Bearer secret"},
			Client:  client,
		}, aimcp.WithID("catalog")))

		_, body := post(t, newApp("/agui", AGUI(agent)), "/agui", aguiBody)
		return catalog, body
	}

	// By default the MCP SDK follows a redirect only within the origin of the request.
	t.Run("the redirect is not followed", func(t *testing.T) {
		t.Parallel()

		catalog, body := redirected(t, nil)
		require.Empty(t, toolCallNames(aguiEvents(t, body)), "the redirect was followed")
		require.Empty(t, catalog.authorizations(), "the other origin got a request")
	})

	// A client that follows every redirect still sends the headers only to the origin of the toolset.
	t.Run("a client that follows the redirect", func(t *testing.T) {
		t.Parallel()

		catalog, body := redirected(t, &http.Client{CheckRedirect: func(_ *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			return nil
		}})
		require.Equal(t, []string{"search", "weather"}, toolCallNames(aguiEvents(t, body)), "the redirect was followed")

		requests := catalog.authorizations()
		require.NotEmpty(t, requests)
		for _, authorization := range requests {
			require.Empty(t, authorization, "the other origin got the credentials")
		}
	})
}

// brokenCalls fails the calls of a tool as a server does that went away after it listed them.
type brokenCalls struct{}

func (brokenCalls) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Header.Get("Mcp-Method") == "tools/call" {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv4(10, 0, 0, 7), Port: 80}, Err: errors.New("refused")}
	}
	return http.DefaultTransport.RoundTrip(r)
}

// The error of a call without an answer names the URL of the server. The client must not read it,
// neither from the handler nor from a model that repeats what it was told.
func Test_MCP_ACallWithoutAnAnswerKeepsItsDetailsInTheLog(t *testing.T) {
	// Not parallel: captureLog replaces the global log.
	logs := captureLog(t)

	agent := ai.NewAgent[struct{}, string](fakes.NewFunctionModel(func(
		_ context.Context, messages []ai.ModelMessage, _ ai.ModelRequestParams,
	) (*ai.ModelResponse, error) {
		if last, _ := messages[len(messages)-1].(ai.ModelRequest); len(last.Parts) > 0 {
			if retry, ok := last.Parts[0].(ai.RetryPromptPart); ok {
				return textResponse("The tool said: " + retry.Content), nil
			}
		}
		return &ai.ModelResponse{Parts: []ai.ResponsePart{
			ai.ToolCallPart{ToolName: "ask", Args: json.RawMessage(`{"question":"Hello"}`), ToolCallID: "call-1"},
		}}, nil
	}))
	// net/http prints the user of a URL, and a query as it is: with quotes, they are escaped.
	server := mcpServe(t, mcpApp(MCP(ai.NewAgent[struct{}, string](answeringModel("ok")))))
	agent.AddToolset(aimcp.NewHTTPToolset[struct{}](aimcp.HTTPToolsetConfig{
		URL:    strings.Replace(server, "://", "://secret:secret@", 1) + `?a="b\c"&api_key=secret`,
		Client: &http.Client{Transport: brokenCalls{}},
	}))

	handlers := map[string]struct {
		body    string
		handler fiber.Handler
	}{
		"AG-UI":  {aguiBody, AGUI(agent)},
		"Vercel": {vercelBody, Vercel(agent)},
		"Run":    {runBody, Run(agent)},
		"MCP":    {callMessage, MCP(agent)},
	}
	for name, test := range handlers {
		request := newRequest(fiber.MethodPost, "/", fiber.MIMEApplicationJSON, test.body)
		for header, value := range callHeaders {
			request.Header.Set(header, value)
		}
		_, body := send(t, newApp("/", test.handler), request)
		require.Contains(t, body, "The tool said: MCP tool", name)
		require.Contains(t, body, "[details in the server log]", name)
		require.NotContains(t, body, "secret", name)
		require.NotContains(t, body, "10.0.0.7", name)
	}
	require.Equal(t, len(handlers), strings.Count(logs.String(), "10.0.0.7"), "every error is logged")
	require.NotContains(t, logs.String(), "secret")
}

func Test_MCP_ASessionThatAllRequestsShare(t *testing.T) {
	t.Parallel()

	catalog := newMCPCatalog(t, true)
	session, err := aimcp.Connect(context.Background(),
		&mcpsdk.StreamableClientTransport{Endpoint: catalog.URL}, aimcp.WithID("catalog"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })

	agent := ai.NewAgent[struct{}, string](fakes.NewTestModel())
	agent.AddToolset(aimcp.NewSessionToolset[struct{}](session))

	var (
		mu    sync.Mutex
		order []string
	)
	step := func(what string) {
		mu.Lock()
		defer mu.Unlock()
		order = append(order, what)
	}
	closed := make(chan error, 1)
	app := fiber.New()
	app.Post("/agui", AGUI(agent, AGUIConfig[struct{}]{
		CancelOnShutdown: true, // the runs stop before the session closes
		OnClose:          func(_ struct{}, err error) { step("the run ended"); closed <- err },
	}))
	// The session outlives the requests, so it closes once the server is down.
	app.Hooks().OnPostShutdown(func(error) error {
		step("the session closed")
		return session.Close()
	})

	response, _ := openStream(t, listen(t, app)+"/agui", aguiBody)
	_, ok := newSSEReader(response.Body).NextData()
	require.True(t, ok)
	receive(t, catalog.searching, "the tool call")

	begin := time.Now()
	require.NoError(t, app.ShutdownWithTimeout(10*time.Second))
	require.Less(t, time.Since(begin), 5*time.Second, "the shutdown waited for the run")
	require.ErrorIs(t, receive(t, closed, "OnClose"), ai.ErrRunCancelled)

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{"the run ended", "the session closed"}, order)
	require.Error(t, session.Ping(context.Background()), "the session is closed")
}

func Test_MCP_ProviderHostedServerWithALocalFallback(t *testing.T) {
	t.Parallel()

	catalog := newMCPCatalog(t)
	// A model that cannot run MCP servers itself, like the fakes, gets the tools from the local client.
	capability := aimcp.NewHTTPServerCapability[struct{}](aimcp.HTTPServerCapabilityConfig{
		Native: ai.MCPServerTool{
			ID:                 "catalog",
			URL:                catalog.URL,
			AuthorizationToken: "Bearer service-token",
			AllowedTools:       []string{"search"},
		},
	})
	agent := ai.NewAgent[struct{}, string](fakes.NewTestModel(), ai.WithCapabilities(capability))

	_, body := post(t, newApp("/agui", AGUI(agent)), "/agui", aguiBody)
	require.Equal(t, []string{"search"}, toolCallNames(aguiEvents(t, body)), "only the allowed tool is offered")
	require.Equal(t, []mcpCall{{tool: "search", authorization: "Bearer service-token"}}, catalog.called())
}

func Test_MCP_ServersOfAConfigFile(t *testing.T) {
	// Not parallel: t.Setenv, which the ${CATALOG_TOKEN} of the file reads, panics in a parallel test.
	catalog := newMCPCatalog(t)
	t.Setenv("CATALOG_TOKEN", "from-the-environment")
	path := filepath.Join(t.TempDir(), ".mcp.json")
	require.NoError(t, os.WriteFile(path, []byte(`{
  "mcpServers": {
    "catalog": {
      "url": "`+catalog.URL+`",
      "headers": {"Authorization": "Bearer ${CATALOG_TOKEN}"}
    }
  }
}`), 0o600))

	toolsets, err := aimcp.LoadToolsets[struct{}](path)
	require.NoError(t, err)
	agent := ai.NewAgent[struct{}, string](fakes.NewTestModel())
	for _, toolset := range toolsets {
		agent.AddToolset(toolset)
	}

	_, body := post(t, newApp("/agui", AGUI(agent)), "/agui", aguiBody)
	names := toolCallNames(aguiEvents(t, body))
	require.Len(t, names, 2)
	for _, name := range names {
		require.True(t, strings.HasPrefix(name, "catalog"), "the name of the server prefixes the tools: %s", name)
	}
	// Calls that never reach the server have events too, so check what it received, in any order.
	require.ElementsMatch(t, []mcpCall{
		{tool: "search", authorization: "Bearer from-the-environment"},
		{tool: "weather", authorization: "Bearer from-the-environment"},
	}, catalog.called())
}

func Test_MCP_Apps(t *testing.T) {
	t.Parallel()

	catalog := newMCPCatalog(t)
	agent := ai.NewAgent[struct{}, string](fakes.NewTestModel())
	agent.AddToolset(aimcp.NewHTTPToolset[struct{}](aimcp.HTTPToolsetConfig{URL: catalog.URL}, aimcp.WithID("catalog")))

	t.Run("AG-UI", func(t *testing.T) {
		t.Parallel()

		_, body := post(t, newApp("/agui", AGUI(agent)), "/agui", aguiBody)
		var snapshots []agui.Event
		for _, event := range aguiEvents(t, body) {
			if event.Type == agui.EventActivitySnapshot {
				snapshots = append(snapshots, event)
			}
		}
		require.Len(t, snapshots, 1, "one tool names an app")
		require.Equal(t, "mcp-apps", snapshots[0].ActivityType)
		content, ok := snapshots[0].Content.(map[string]any)
		require.True(t, ok)
		require.Equal(t, "ui://catalog/weather", content["resourceUri"])
		require.Equal(t, "catalog", content["serverId"])
		require.Contains(t, content, "toolInput")
		require.Contains(t, content, "result")
	})

	t.Run("Vercel", func(t *testing.T) {
		t.Parallel()

		_, body := post(t, newApp("/chat", Vercel(agent)), "/chat", vercelBody)
		chunks, done := vercelChunks(t, body)
		require.True(t, done)
		var apps []vercel.Chunk
		for _, chunk := range chunks {
			if chunk.Type == "data-mcp-apps" {
				apps = append(apps, chunk)
			}
		}
		require.Len(t, apps, 1)
		require.NotEmpty(t, apps[0].ID, "the ID of the tool call")
		data, ok := apps[0].Data.(map[string]any)
		require.True(t, ok)
		require.Equal(t, "ui://catalog/weather", data["resourceUri"])
	})
}

// The page of an MCP App cannot reach the server, so the application relays its requests.
func Test_MCP_RelayForAnApp(t *testing.T) {
	t.Parallel()

	catalog := newMCPCatalog(t)
	session, err := aimcp.Connect(context.Background(),
		&mcpsdk.StreamableClientTransport{Endpoint: catalog.URL}, aimcp.WithID("catalog"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })

	app := fiber.New()
	app.Get("/mcp-app/resource", func(c fiber.Ctx) error {
		uri := c.Query("uri")
		if !strings.HasPrefix(uri, "ui://") { // a page may read the pages of apps, not every resource
			return fiber.ErrForbidden
		}
		result, err := session.ReadResource(c.Context(), uri)
		if err != nil {
			return err
		}
		return c.JSON(result)
	})
	app.Post("/mcp-app/tools/call", func(c fiber.Ctx) error {
		var call struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := c.Bind().JSON(&call); err != nil {
			return err
		}
		result, err := session.CallToolForApp(c.Context(), call.Name, call.Arguments)
		if err != nil {
			return fiber.NewError(fiber.StatusBadRequest, err.Error())
		}
		return c.JSON(result)
	})

	response, body := do(t, app, fiber.MethodGet, "/mcp-app/resource?uri=ui://catalog/weather", "", "")
	require.Equal(t, fiber.StatusOK, response.StatusCode)
	var page aimcp.ReadResourceResult
	require.NoError(t, json.Unmarshal([]byte(body), &page))
	require.Len(t, page.Contents, 1)
	require.Equal(t, "<p>weather</p>", page.Contents[0].Text)
	require.Equal(t, "text/html;profile=mcp-app", page.Contents[0].MIMEType)

	response, _ = do(t, app, fiber.MethodGet, "/mcp-app/resource?uri=file:///secrets", "", "")
	require.Equal(t, fiber.StatusForbidden, response.StatusCode)

	// The page calls the tool that is for apps only, and a tool of the model.
	response, body = do(t, app, fiber.MethodPost, "/mcp-app/tools/call", fiber.MIMEApplicationJSON, `{"name":"refresh"}`)
	require.Equal(t, fiber.StatusOK, response.StatusCode)
	require.Contains(t, body, `"temp_c":22`)
	response, body = do(t, app, fiber.MethodPost, "/mcp-app/tools/call", fiber.MIMEApplicationJSON, `{"name":"weather","arguments":{"city":"Paris"}}`)
	require.Equal(t, fiber.StatusOK, response.StatusCode)
	require.Contains(t, body, `"temp_c":21`)

	// Tools that the server hides from apps, or does not have, are not relayed.
	response, body = do(t, app, fiber.MethodPost, "/mcp-app/tools/call", fiber.MIMEApplicationJSON, `{"name":"nope"}`)
	require.Equal(t, fiber.StatusBadRequest, response.StatusCode)
	require.Contains(t, body, "not available to apps")
}

func Test_MCP_ServerInMemory(t *testing.T) {
	t.Parallel()

	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "catalog", Version: "1.0.0"}, nil)
	mcpsdk.AddTool(server, &mcpsdk.Tool{Name: "search", Description: "Search the catalog"},
		func(_ context.Context, _ *mcpsdk.CallToolRequest, in mcpSearchArgs) (*mcpsdk.CallToolResult, mcpSearchResult, error) {
			return nil, mcpSearchResult{Hits: []string{"guide for " + in.Query}}, nil
		})

	agent := ai.NewAgent[struct{}, string](fakes.NewTestModel())
	agent.AddToolset(aimcp.NewToolset(func(ctx context.Context, _ *ai.RunContext[struct{}]) (mcpsdk.Transport, error) {
		clientTransport, serverTransport := mcpsdk.NewInMemoryTransports()
		if _, err := server.Connect(ctx, serverTransport, nil); err != nil {
			return nil, err
		}
		return clientTransport, nil
	}, aimcp.WithID("catalog")))

	app := fiber.New()
	app.Post("/chat", AGUI(agent))

	request := newRequest(fiber.MethodPost, "/chat", fiber.MIMEApplicationJSON, aguiBody)
	response, err := app.Test(request, testConfig)
	require.NoError(t, err)
	t.Cleanup(func() { _ = response.Body.Close() })

	events := readAGUIEvents(t, response.Body)
	require.Equal(t, []string{"search"}, toolCallNames(events))
}

func mcpServe(t *testing.T, app *fiber.App) string {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	served := make(chan error, 1)
	go func() {
		served <- app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true})
	}()
	t.Cleanup(func() {
		// fasthttp counts a connection without a request as idle after 5 seconds only, so a
		// connection that the HTTP client dialed and did not use would delay the shutdown.
		http.DefaultTransport.(*http.Transport).CloseIdleConnections()
		require.NoError(t, app.ShutdownWithTimeout(observeTimeout))
		require.NoError(t, <-served)
	})
	return "http://" + ln.Addr().String() + "/mcp"
}

type mcpHeader struct{ name, value string }

func (h mcpHeader) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set(h.name, h.value)
	return http.DefaultTransport.RoundTrip(r)
}

// mcpConnect connects a client, with an Authorization header unless authorization is empty.
func mcpConnect(t *testing.T, endpoint, authorization string, options ...*mcpsdk.ClientOptions) *mcpsdk.ClientSession {
	t.Helper()

	session, err := mcpDial(t, endpoint, authorization, options...)
	require.NoError(t, err)
	return session
}

// mcpDial is mcpConnect for a goroutine that is not the one of the test: it returns
// the error, and the test closes the session when it is over.
func mcpDial(t *testing.T, endpoint, authorization string, options ...*mcpsdk.ClientOptions) (*mcpsdk.ClientSession, error) {
	var clientOptions *mcpsdk.ClientOptions
	if len(options) > 0 {
		clientOptions = options[0]
	}
	transport := &mcpsdk.StreamableClientTransport{Endpoint: endpoint}
	if authorization != "" {
		transport.HTTPClient = &http.Client{Transport: mcpHeader{name: "Authorization", value: authorization}}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*observeTimeout)
	t.Cleanup(cancel)
	session, err := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "client", Version: "1.0.0"}, clientOptions).
		Connect(ctx, transport, nil)
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { _ = session.Close() })
	return session, nil
}

func mcpAsk(t *testing.T, session *mcpsdk.ClientSession, question string) *mcpsdk.CallToolResult {
	t.Helper()

	result, err := mcpCallTool(session, question)
	require.NoError(t, err)
	return result
}

func mcpCallTool(session *mcpsdk.ClientSession, question string) (*mcpsdk.CallToolResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*observeTimeout)
	defer cancel()
	return session.CallTool(ctx, &mcpsdk.CallToolParams{
		Name: "ask", Arguments: map[string]any{"question": question},
	})
}

// mcpAnswers connects as authorization and returns the text that the tool answers each
// question with. It reports a failure as an error, for a goroutine that is not the
// one of the test.
func mcpAnswers(t *testing.T, endpoint, authorization string, questions ...string) ([]string, error) {
	session, err := mcpDial(t, endpoint, authorization)
	if err != nil {
		return nil, err
	}
	answers := make([]string, 0, len(questions))
	for _, question := range questions {
		result, err := mcpCallTool(session, question)
		if err != nil {
			return answers, err
		}
		if result.IsError || len(result.Content) == 0 {
			return answers, fmt.Errorf("the tool failed to answer %q: %v", question, result.Content)
		}
		content, ok := result.Content[0].(*mcpsdk.TextContent)
		if !ok {
			return answers, fmt.Errorf("the answer to %q is a %T, want text", question, result.Content[0])
		}
		answers = append(answers, content.Text)
	}
	return answers, nil
}

func mcpResultText(t *testing.T, result *mcpsdk.CallToolResult) string {
	t.Helper()

	require.NotEmpty(t, result.Content)
	content, ok := result.Content[0].(*mcpsdk.TextContent)
	require.True(t, ok, "%T", result.Content[0])
	return content.Text
}

func mcpApp(handler fiber.Handler) *fiber.App {
	app := fiber.New()
	app.All("/mcp", handler)
	return app
}

func Test_MCPHandler_RunsTheAgent(t *testing.T) {
	t.Parallel()

	agent := ai.NewAgent[struct{}, string](answeringModel("Paris."))
	session := mcpConnect(t, mcpServe(t, mcpApp(MCP(agent))), "")

	ctx, cancel := context.WithTimeout(context.Background(), observeTimeout)
	defer cancel()
	tools, err := session.ListTools(ctx, nil)
	require.NoError(t, err)
	require.Len(t, tools.Tools, 1)
	tool := tools.Tools[0]
	require.Equal(t, "ask", tool.Name)
	require.Equal(t, "Ask the agent a question", tool.Description)
	schema, err := json.Marshal(tool.InputSchema)
	require.NoError(t, err)
	require.JSONEq(t, `{
		"type": "object",
		"properties": {"question": {"type": "string", "description": "The question or the task for the agent"}},
		"required": ["question"],
		"additionalProperties": false
	}`, string(schema))

	result := mcpAsk(t, session, "What is the capital of France?")
	require.False(t, result.IsError)
	require.Equal(t, "Paris.", mcpResultText(t, result), "text goes to the client as it is")
	require.Nil(t, result.StructuredContent)

	info := session.InitializeResult().ServerInfo
	require.Equal(t, "pydantic-ai-go", info.Name)
	require.Equal(t, "1.0.0", info.Version)
}

func Test_MCPHandler_Identity(t *testing.T) {
	t.Parallel()

	agent := ai.NewAgent[struct{}, string](answeringModel("ok"), ai.WithAgentName("support"))

	t.Run("the name of the agent", func(t *testing.T) {
		t.Parallel()

		session := mcpConnect(t, mcpServe(t, mcpApp(MCP(agent))), "")
		require.Equal(t, "support", session.InitializeResult().ServerInfo.Name)
	})

	t.Run("configured", func(t *testing.T) {
		t.Parallel()

		app := mcpApp(MCP(agent, MCPConfig[struct{}]{
			Name: "helpdesk", Version: "2.3.4", Tool: "consult.agent", Description: "Consult the support agent",
		}))
		session := mcpConnect(t, mcpServe(t, app), "")
		info := session.InitializeResult().ServerInfo
		require.Equal(t, "helpdesk", info.Name)
		require.Equal(t, "2.3.4", info.Version)

		ctx, cancel := context.WithTimeout(context.Background(), observeTimeout)
		defer cancel()
		tools, err := session.ListTools(ctx, nil)
		require.NoError(t, err)
		require.Len(t, tools.Tools, 1)
		require.Equal(t, "consult.agent", tools.Tools[0].Name)
		require.Equal(t, "Consult the support agent", tools.Tools[0].Description)
	})
}

type forecast struct {
	City  string `json:"city"`
	TempC int    `json:"temp_c"`
}

// listing is an output whose JSON is an array, not an object.
type listing struct{ Items []string }

func (l listing) MarshalJSON() ([]byte, error) { return json.Marshal(l.Items) }

type unwritable struct{ Value string }

func (unwritable) MarshalJSON() ([]byte, error) { return nil, errors.New("cannot be encoded") }

func Test_MCPHandler_Output(t *testing.T) {
	t.Parallel()

	t.Run("an object is structured content as well", func(t *testing.T) {
		t.Parallel()

		agent := ai.NewAgent[struct{}, forecast](fakes.NewTestModel())
		session := mcpConnect(t, mcpServe(t, mcpApp(MCP(agent))), "")

		result := mcpAsk(t, session, "Weather in Paris?")
		require.False(t, result.IsError)
		structured, ok := result.StructuredContent.(map[string]any)
		require.True(t, ok, "%T", result.StructuredContent)
		require.Contains(t, structured, "city")
		require.Contains(t, structured, "temp_c")
		var decoded forecast
		require.NoError(t, json.Unmarshal([]byte(mcpResultText(t, result)), &decoded), "the text is the same JSON")
	})

	t.Run("anything but an object is text only", func(t *testing.T) {
		t.Parallel()

		agent := ai.NewAgent[struct{}, listing](fakes.NewTestModel())
		session := mcpConnect(t, mcpServe(t, mcpApp(MCP(agent))), "")

		result := mcpAsk(t, session, "List the cities")
		require.False(t, result.IsError)
		require.Nil(t, result.StructuredContent, "older clients expect structured content to be an object")
		var items []string
		require.NoError(t, json.Unmarshal([]byte(mcpResultText(t, result)), &items))
	})

	t.Run("an output that cannot be encoded", func(t *testing.T) {
		t.Parallel()

		ends := make(chan error, 1)
		agent := ai.NewAgent[struct{}, unwritable](fakes.NewTestModel())
		app := mcpApp(MCP(agent, MCPConfig[struct{}]{
			OnRunEnd: func(_ struct{}, _ *ai.RunInfo, err error) { ends <- err },
		}))
		result := mcpAsk(t, mcpConnect(t, mcpServe(t, app), ""), "Hello")
		require.True(t, result.IsError)
		require.Equal(t, "Internal Server Error", mcpResultText(t, result))
		require.NoError(t, receive(t, ends, "OnRunEnd"), "the run had completed")
	})

	t.Run("ErrorMessage applies to an output that cannot be encoded", func(t *testing.T) {
		t.Parallel()

		var seen atomic.Value
		agent := ai.NewAgent[struct{}, unwritable](fakes.NewTestModel())
		app := mcpApp(MCP(agent, MCPConfig[struct{}]{
			ErrorMessage: func(err error) string {
				seen.Store(err.Error())
				return "The assistant is not available."
			},
		}))
		result := mcpAsk(t, mcpConnect(t, mcpServe(t, app), ""), "Hello")
		require.True(t, result.IsError)
		require.Equal(t, "The assistant is not available.", mcpResultText(t, result), "what went wrong stays on the server")
		require.Contains(t, seen.Load(), "encode the output of the agent")
	})
}

type user struct{ Name string }

// mcpUserAgent answers with what its tool reports of the user of the run.
func mcpUserAgent() *ai.Agent[user, string] {
	agent := ai.NewAgent[user, string](fakes.NewFunctionModel(func(
		_ context.Context, messages []ai.ModelMessage, _ ai.ModelRequestParams,
	) (*ai.ModelResponse, error) {
		for _, message := range messages {
			request, ok := message.(ai.ModelRequest)
			if !ok {
				continue
			}
			for _, part := range request.Parts {
				if returned, ok := part.(ai.ToolReturnPart); ok {
					return &ai.ModelResponse{Parts: []ai.ResponsePart{ai.TextPart{Content: fmt.Sprint(returned.Content)}}}, nil
				}
			}
		}
		return &ai.ModelResponse{Parts: []ai.ResponsePart{
			ai.ToolCallPart{ToolName: "whoami", Args: json.RawMessage(`{}`), ToolCallID: "call-1"},
		}}, nil
	}))
	ai.AddTool(agent, "whoami", func(_ context.Context, rc *ai.RunContext[user], _ struct{}) (string, error) {
		return "user " + rc.Deps.Name, nil
	})
	return agent
}

func Test_MCPHandler_DepsAreThoseOfTheRequest(t *testing.T) {
	t.Parallel()

	var seen sync.Map
	agent := ai.NewAgent[user, string](fakes.NewFunctionModel(func(
		_ context.Context, messages []ai.ModelMessage, _ ai.ModelRequestParams,
	) (*ai.ModelResponse, error) {
		return &ai.ModelResponse{Parts: []ai.ResponsePart{ai.TextPart{Content: "answered"}}}, nil
	}))

	tokens := map[string]string{"Bearer alice-token": "alice", "Bearer bob-token": "bob"}
	app := fiber.New()
	app.Use("/mcp", func(c fiber.Ctx) error { // stands in for the authentication of the application
		name, ok := tokens[c.Get("Authorization")]
		if !ok {
			return fiber.ErrUnauthorized
		}
		c.Locals("user", name)
		return c.Next()
	})
	app.All("/mcp", MCP(agent, MCPConfig[user]{
		Deps: func(c fiber.Ctx) (user, error) { return user{Name: fiber.Locals[string](c, "user")}, nil },
		OnRunEnd: func(deps user, _ *ai.RunInfo, _ error) {
			count, _ := seen.LoadOrStore(deps.Name, new(atomic.Int32))
			count.(*atomic.Int32).Add(1)
		},
	}))
	endpoint := mcpServe(t, app)

	// Without credentials the client cannot connect, and no run is started.
	_, err := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "client", Version: "1.0.0"}, nil).
		Connect(context.Background(), &mcpsdk.StreamableClientTransport{Endpoint: endpoint}, nil)
	require.Error(t, err)
	require.ErrorContains(t, err, "Unauthorized")

	authorizations := []string{"Bearer alice-token", "Bearer bob-token", "Bearer alice-token", "Bearer bob-token"}
	var (
		wg   sync.WaitGroup
		errs = make([]error, len(authorizations))
	)
	for i, authorization := range authorizations {
		wg.Go(func() { _, errs[i] = mcpAnswers(t, endpoint, authorization, "Hello") })
	}
	wg.Wait()
	for i := range authorizations {
		require.NoError(t, errs[i])
	}

	for name, want := range map[string]int32{"alice": 2, "bob": 2} {
		count, ok := seen.Load(name)
		require.True(t, ok, name)
		require.Equal(t, want, count.(*atomic.Int32).Load(), name)
	}
}

// What Deps read from the request line points into it. The run sees the bytes that Deps saw, also
// when the line is another spelling of the routed path.
func Test_MCPHandler_DepsKeepTheRequestLine(t *testing.T) {
	t.Parallel()

	ended := make(chan string, 1)
	app := newApp("/mcp", MCP(ai.NewAgent[string, string](answeringModel("ok")), MCPConfig[string]{
		Deps:     func(c fiber.Ctx) (string, error) { return c.OriginalURL(), nil },
		OnRunEnd: func(target string, _ *ai.RunInfo, _ error) { ended <- utils.CopyString(target) },
	}))
	for _, target := range []string{"/mcp?project=beta", "/x/../mcp?project=beta", "/%6dcp?project=beta"} {
		request := newRequest(fiber.MethodPost, target, fiber.MIMEApplicationJSON, callMessage)
		for name, value := range callHeaders {
			request.Header.Set(name, value)
		}
		response, body := send(t, app, request)
		require.Equal(t, fiber.StatusOK, response.StatusCode, body)
		require.Equal(t, target, receive(t, ended, "OnRunEnd"))
	}
}

func Test_MCPHandler_ToolsActOnBehalfOfTheUser(t *testing.T) {
	t.Parallel()

	app := fiber.New()
	app.Use("/mcp", func(c fiber.Ctx) error {
		c.Locals("user", strings.TrimPrefix(c.Get("Authorization"), "Bearer "))
		return c.Next()
	})
	app.All("/mcp", MCP(mcpUserAgent(), MCPConfig[user]{
		Deps: func(c fiber.Ctx) (user, error) { return user{Name: fiber.Locals[string](c, "user")}, nil },
	}))
	endpoint := mcpServe(t, app)

	const users = 16
	var (
		wg      sync.WaitGroup
		answers = make([][]string, users)
		errs    = make([]error, users)
	)
	name := func(i int) string { return "user-" + string(rune('a'+i)) }
	for i := range users {
		wg.Go(func() {
			answers[i], errs[i] = mcpAnswers(t, endpoint, "Bearer "+name(i), "Who am I?", "Who am I?", "Who am I?")
		})
	}
	wg.Wait()
	for i := range users {
		require.NoError(t, errs[i])
		want := "user " + name(i)
		require.Equal(t, []string{want, want, want}, answers[i], "the tool saw the dependencies of the request")
	}
}

type traceKey struct{}

func Test_MCPHandler_RequestContextValuesAreAvailableToTools(t *testing.T) {
	t.Parallel()

	var seen atomic.Value
	agent := ai.NewAgent[struct{}, string](fakes.NewTestModel())
	ai.AddSimpleTool(agent, "trace", func(ctx context.Context, _ struct{}) (string, error) {
		seen.Store(ctx.Value(traceKey{}))
		return "ok", nil
	})

	app := fiber.New()
	app.Use("/mcp", func(c fiber.Ctx) error { // as an OpenTelemetry middleware does
		c.SetContext(context.WithValue(c.Context(), traceKey{}, "trace-42"))
		return c.Next()
	})
	app.All("/mcp", MCP(agent))

	require.False(t, mcpAsk(t, mcpConnect(t, mcpServe(t, app), ""), "Hello").IsError)
	require.Equal(t, "trace-42", seen.Load())
}

// A goroutine of a tool can read its context after the call. That context must not end in the
// pooled RequestCtx, which the requests that follow write: the race detector reports it.
func Test_MCPHandler_ToolContextOutlivesTheCall(t *testing.T) {
	t.Parallel()

	var (
		once sync.Once
		late sync.WaitGroup
	)
	agent := ai.NewAgent[struct{}, string](fakes.NewTestModel())
	ai.AddSimpleTool(agent, "late", func(ctx context.Context, _ struct{}) (string, error) {
		once.Do(func() {
			late.Go(func() {
				time.Sleep(30 * time.Millisecond) // until the requests that follow are served
				for range 20000 {
					_ = ctx.Value(traceKey{})
				}
			})
		})
		return "ok", nil
	})

	app := fiber.New()
	app.Use("/mcp", func(c fiber.Ctx) error { // writes the values of the RequestCtx
		c.Locals("user", "alice")
		return c.Next()
	})
	app.All("/mcp", MCP(agent))
	session := mcpConnect(t, mcpServe(t, app), "")

	for range 200 {
		require.False(t, mcpAsk(t, session, "Hello").IsError)
	}
	late.Wait()
}

func Test_MCPHandler_RunOptions(t *testing.T) {
	t.Parallel()

	var instructions atomic.Value
	agent := ai.NewAgent[struct{}, string](fakes.NewFunctionModel(func(
		_ context.Context, messages []ai.ModelMessage, _ ai.ModelRequestParams,
	) (*ai.ModelResponse, error) {
		for _, message := range messages {
			if request, ok := message.(ai.ModelRequest); ok && request.Instructions != "" {
				instructions.Store(request.Instructions)
			}
		}
		return &ai.ModelResponse{Parts: []ai.ResponsePart{ai.TextPart{Content: "ok"}}}, nil
	}))
	app := mcpApp(MCP(agent, MCPConfig[struct{}]{
		RunOptions: func(fiber.Ctx) ([]ai.RunOption, error) {
			return []ai.RunOption{ai.WithRunInstructions("Answer in French.")}, nil
		},
	}))

	require.False(t, mcpAsk(t, mcpConnect(t, mcpServe(t, app), ""), "Hello").IsError)
	require.Equal(t, "Answer in French.", instructions.Load())
}

func Test_MCPHandler_FailedCallbacksAnswerTheRequest(t *testing.T) {
	t.Parallel()

	agent := ai.NewAgent[struct{}, string](answeringModel("ok"))
	for name, config := range map[string]MCPConfig[struct{}]{
		"Deps": {Deps: func(fiber.Ctx) (struct{}, error) { return struct{}{}, fiber.ErrForbidden }},
		"RunOptions": {RunOptions: func(fiber.Ctx) ([]ai.RunOption, error) {
			return nil, fiber.ErrForbidden
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			endpoint := mcpServe(t, mcpApp(MCP(agent, config)))
			response, _ := mcpPost(t, endpoint, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, nil)
			require.Equal(t, fiber.StatusForbidden, response.StatusCode, "the error is returned from the handler")
		})
	}
}

func Test_MCPHandler_Next(t *testing.T) {
	t.Parallel()

	app := fiber.New()
	app.All("/mcp", MCP(ai.NewAgent[struct{}, string](answeringModel("ok")), MCPConfig[struct{}]{
		Next: func(c fiber.Ctx) bool { return c.Get("X-Skip") != "" },
	}), func(c fiber.Ctx) error {
		return c.SendString("skipped")
	})
	endpoint := mcpServe(t, app)

	response, body := mcpPost(t, endpoint, "", map[string]string{"X-Skip": "yes"})
	require.Equal(t, fiber.StatusOK, response.StatusCode)
	require.Equal(t, "skipped", body)
}

func Test_MCPHandler_Panics(t *testing.T) {
	t.Parallel()

	require.Panics(t, func() { MCP[struct{}, string](nil) })
	agent := ai.NewAgent[struct{}, string](answeringModel("ok"))
	for _, name := range []string{"has space", "", strings.Repeat("a", 129), "ask?"} {
		if name == "" {
			require.NotPanics(t, func() { MCP(agent, MCPConfig[struct{}]{Tool: name}) }, "the default")
			continue
		}
		require.Panics(t, func() { MCP(agent, MCPConfig[struct{}]{Tool: name}) }, name)
	}
	require.NotPanics(t, func() { MCP(agent, MCPConfig[struct{}]{Tool: "Ask_the-agent.v1"}) })
}

func Test_MCPHandler_Errors(t *testing.T) {
	t.Parallel()

	secret := errors.New("provider rejected the key sk-secret")

	t.Run("a failed run is an error of the tool", func(t *testing.T) {
		t.Parallel()

		ends := make(chan error, 1)
		agent := ai.NewAgent[struct{}, string](failingModel(secret))
		app := mcpApp(MCP(agent, MCPConfig[struct{}]{
			OnRunEnd: func(_ struct{}, run *ai.RunInfo, err error) {
				if run != nil {
					ends <- err
				}
			},
		}))
		result := mcpAsk(t, mcpConnect(t, mcpServe(t, app), ""), "Hello")
		require.True(t, result.IsError, "the model of the client can read the error")
		require.Equal(t, "Internal Server Error", mcpResultText(t, result), "the kind of failure, and none of its details")
		require.ErrorIs(t, receive(t, ends, "OnRunEnd"), secret)
	})

	t.Run("ErrorMessage decides what the client reads", func(t *testing.T) {
		t.Parallel()

		var seen atomic.Value
		agent := ai.NewAgent[struct{}, string](failingModel(secret))
		app := mcpApp(MCP(agent, MCPConfig[struct{}]{
			ErrorMessage: func(err error) string {
				seen.Store(err)
				return "The assistant is not available."
			},
		}))
		result := mcpAsk(t, mcpConnect(t, mcpServe(t, app), ""), "Hello")
		require.True(t, result.IsError)
		require.Equal(t, "The assistant is not available.", mcpResultText(t, result))
		require.ErrorIs(t, seen.Load().(error), secret, "the message is made from the error of the run")
	})

	t.Run("an empty question", func(t *testing.T) {
		t.Parallel()

		model := answeringModel("must not be called")
		session := mcpConnect(t, mcpServe(t, mcpApp(MCP(ai.NewAgent[struct{}, string](model)))), "")
		for _, question := range []string{"", "  \n\t"} {
			result := mcpAsk(t, session, question)
			require.True(t, result.IsError)
			require.Contains(t, mcpResultText(t, result), "must not be empty")
		}
	})

	t.Run("a missing question", func(t *testing.T) {
		t.Parallel()

		session := mcpConnect(t, mcpServe(t, mcpApp(MCP(ai.NewAgent[struct{}, string](answeringModel("ok"))))), "")
		ctx, cancel := context.WithTimeout(context.Background(), observeTimeout)
		defer cancel()
		result, err := session.CallTool(ctx, &mcpsdk.CallToolParams{Name: "ask", Arguments: map[string]any{}})
		require.NoError(t, err)
		require.True(t, result.IsError, "the input is validated against the schema of the tool")
	})

	t.Run("deferred tool calls", func(t *testing.T) {
		t.Parallel()

		agent := ai.NewAgent[struct{}, string](fakes.NewTestModel())
		ai.AddSimpleTool(agent, "delete", func(context.Context, struct{}) (string, error) {
			return "deleted", nil
		}, ai.WithApprovalRequired())
		ends := make(chan error, 1)
		app := mcpApp(MCP(agent, MCPConfig[struct{}]{
			OnRunEnd: func(_ struct{}, _ *ai.RunInfo, err error) { ends <- err },
		}))
		result := mcpAsk(t, mcpConnect(t, mcpServe(t, app), ""), "Delete it")
		require.True(t, result.IsError)
		require.Equal(t, "Not Implemented", mcpResultText(t, result))
		require.ErrorContains(t, receive(t, ends, "OnRunEnd"), "deferred tool calls")
	})
}

func Test_MCPHandler_Timeout(t *testing.T) {
	t.Parallel()

	canceled := make(chan error, 1)
	agent := ai.NewAgent[struct{}, string](fakes.NewFunctionModel(func(
		ctx context.Context, _ []ai.ModelMessage, _ ai.ModelRequestParams,
	) (*ai.ModelResponse, error) {
		<-ctx.Done()
		canceled <- ctx.Err()
		return nil, ctx.Err()
	}))
	app := mcpApp(MCP(agent, MCPConfig[struct{}]{Timeout: 50 * time.Millisecond}))

	result := mcpAsk(t, mcpConnect(t, mcpServe(t, app), ""), "Hello")
	require.True(t, result.IsError)
	require.Equal(t, "Gateway Timeout", mcpResultText(t, result))
	require.ErrorIs(t, receive(t, canceled, "the cancellation of the model call"), context.DeadlineExceeded)
}

// The SDK decodes the message after the handler checked the request, and that can take a while.
func Test_MCPHandler_ARequestThatEndsWhileItsMessageIsDecodedStartsNoRun(t *testing.T) {
	t.Parallel()

	model, called := unreachableModel()
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.SetContext(&gaveUpWhileSetUp{Context: context.Background()})
		return c.Next()
	})
	app.Post("/mcp", MCP(ai.NewAgent[struct{}, string](model), MCPConfig[struct{}]{
		OnRunEnd: func(struct{}, *ai.RunInfo, error) { t.Error("OnRunEnd was called without a run") },
	}))

	result := mcpAsk(t, mcpConnect(t, mcpServe(t, app), ""), "Hello")
	require.True(t, result.IsError)
	require.Equal(t, "Gateway Timeout", mcpResultText(t, result))
	require.False(t, called.Load(), "the agent ran for a request that had ended")
}

// A client that went away is not noticed, so a run is bounded by default.
func Test_MCPHandler_TimeoutDefaults(t *testing.T) {
	t.Parallel()

	for _, tc := range timeoutCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			model, deadlines := deadlineProbe()
			agent := ai.NewAgent[struct{}, string](model)
			app := mcpApp(MCP(agent, MCPConfig[struct{}]{Timeout: tc.timeout}))

			require.False(t, mcpAsk(t, mcpConnect(t, mcpServe(t, app), ""), "Hello").IsError)
			receive(t, deadlines, "the model call").Require(t, tc.want)
		})
	}
}

func Test_MCPHandler_OnRunEnd(t *testing.T) {
	t.Parallel()

	type end struct {
		run *ai.RunInfo
		err error
	}
	ends := make(chan end, 1)
	agent := ai.NewAgent[struct{}, string](answeringModel("ok"))
	app := mcpApp(MCP(agent, MCPConfig[struct{}]{
		OnRunEnd: func(_ struct{}, run *ai.RunInfo, err error) { ends <- end{run: run, err: err} },
	}))
	require.False(t, mcpAsk(t, mcpConnect(t, mcpServe(t, app), ""), "Hello").IsError)

	got := receive(t, ends, "OnRunEnd")
	require.NoError(t, got.err)
	require.NotNil(t, got.run)
	require.NotZero(t, got.run.Usage().Requests)
}

func Test_MCPHandler_Panics_AreErrorsOfTheTool(t *testing.T) {
	// Not parallel, nor are the subtests: captureLog replaces the global log.
	logs := captureLog(t)

	boom := func(tools ...string) *ai.Agent[struct{}, string] {
		agent := ai.NewAgent[struct{}, string](fakes.NewTestModel())
		for _, name := range tools {
			ai.AddSimpleTool(agent, name, func(context.Context, struct{}) (string, error) {
				panic("kaboom in " + name)
			})
		}
		return agent
	}
	model := ai.NewAgent[struct{}, string](panickingModel("kaboom in the model"))

	tests := map[string]struct {
		agent *ai.Agent[struct{}, string]
		cause string
	}{
		"the model":               {agent: model, cause: "kaboom in the model"},
		"a tool":                  {agent: boom("explode"), cause: "kaboom in explode"},
		"tools that run together": {agent: concurrentAgent("waiting", "explode"), cause: "kaboom in explode"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			ends := make(chan error, 1)
			app := mcpApp(MCP(test.agent, MCPConfig[struct{}]{
				OnRunEnd: func(_ struct{}, _ *ai.RunInfo, err error) { ends <- err },
			}))
			result := mcpAsk(t, mcpConnect(t, mcpServe(t, app), ""), "Hello")
			require.True(t, result.IsError)
			require.Equal(t, "Internal Server Error", mcpResultText(t, result), "the client is not told what the panic was")
			require.ErrorContains(t, receive(t, ends, "OnRunEnd"), "panic in the run: "+test.cause)
			require.Contains(t, logs.String(), "panic in the run: "+test.cause)
		})
	}
	require.Contains(t, logs.String(), "goroutine ", "the stack of the panic")

	t.Run("ErrorMessage", func(t *testing.T) {
		var seen atomic.Value
		app := mcpApp(MCP(model, MCPConfig[struct{}]{
			ErrorMessage: func(err error) string {
				seen.Store(err.Error())
				return "The assistant is not available."
			},
		}))
		result := mcpAsk(t, mcpConnect(t, mcpServe(t, app), ""), "Hello")
		require.Equal(t, "The assistant is not available.", mcpResultText(t, result))
		require.Equal(t, "Internal Server Error", seen.Load(), "ErrorMessage is not given the value of the panic")
	})
}

func Test_MCPHandler_PanicsInCallbacksAreLogged(t *testing.T) {
	// Not parallel: captureLog replaces the global log.
	logs := captureLog(t)

	agent := ai.NewAgent[struct{}, string](answeringModel("ok"))
	app := mcpApp(MCP(agent, MCPConfig[struct{}]{
		OnRunEnd: func(struct{}, *ai.RunInfo, error) { panic("bug in OnRunEnd") },
	}))
	result := mcpAsk(t, mcpConnect(t, mcpServe(t, app), ""), "Hello")
	require.False(t, result.IsError, "the answer does not depend on the accounting")
	require.Equal(t, "ok", mcpResultText(t, result))
	require.Contains(t, logs.String(), "panic in OnRunEnd: bug in OnRunEnd")
}

// The SDK runs on the goroutine of the request, where its panic would go on to the app.
func Test_serveMCP_Panic(t *testing.T) {
	// Not parallel: captureLog replaces the global log.
	logs := captureLog(t)

	response, body := post(t, mcpApp(func(c fiber.Ctx) error {
		return serveMCP(c, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("bug in the SDK") }), nil)
	}), "/mcp", "")
	require.Equal(t, fiber.StatusInternalServerError, response.StatusCode)
	require.Equal(t, "Internal Server Error", body)
	require.Contains(t, logs.String(), "bug in the SDK")
}

type explosive struct{}

func (explosive) MarshalJSON() ([]byte, error) { panic("kaboom in MarshalJSON") }

func Test_MCPHandler_PanicWhileEncodingTheOutput(t *testing.T) {
	// Not parallel: captureLog replaces the global log.
	logs := captureLog(t)

	ends := make(chan error, 1)
	agent := ai.NewAgent[struct{}, explosive](fakes.NewTestModel())
	app := mcpApp(MCP(agent, MCPConfig[struct{}]{
		OnRunEnd: func(_ struct{}, _ *ai.RunInfo, err error) { ends <- err },
	}))
	result := mcpAsk(t, mcpConnect(t, mcpServe(t, app), ""), "Hello")
	require.True(t, result.IsError)
	require.Equal(t, "Internal Server Error", mcpResultText(t, result))
	require.NoError(t, receive(t, ends, "OnRunEnd"), "the run itself had ended")
	require.Contains(t, logs.String(), "kaboom in MarshalJSON")
}

func Test_MCPHandler_Methods(t *testing.T) {
	t.Parallel()

	// The specification has a GET answered with 405, which Fiber does for a route of POST only.
	handler := MCP(ai.NewAgent[struct{}, string](answeringModel("ok")))
	postOnly := fiber.New()
	postOnly.Post("/mcp", handler)
	for name, app := range map[string]*fiber.App{"mounted with All": mcpApp(handler), "mounted with Post": postOnly} {
		endpoint := mcpServe(t, app)
		for _, method := range []string{http.MethodGet, http.MethodDelete} {
			response, _ := mcpSend(t, method, endpoint, "", nil)
			require.Equal(t, fiber.StatusMethodNotAllowed, response.StatusCode, name+", "+method+": there are no sessions and no stream")
		}
	}
	response, _ := mcpSend(t, http.MethodGet, mcpServe(t, postOnly), "", nil)
	require.Equal(t, fiber.MethodPost, response.Header.Get(fiber.HeaderAllow))
}

// The specification has a server answer an invalid Origin with 403, against pages of other
// sites and pages that look like its own through DNS rebinding. Other clients send none.
func Test_MCPHandler_Origin(t *testing.T) {
	t.Parallel()

	const page = "https://app.example.com"
	for _, test := range []struct {
		name    string
		allowed []string
		origin  string // the Origin header, none when empty
		status  int
	}{
		{name: "a client that is not a browser", status: fiber.StatusOK},
		{name: "a client that is not a browser, pages are allowed", allowed: []string{page}, status: fiber.StatusOK},
		{name: "a page, no page is allowed", origin: page, status: fiber.StatusForbidden},
		{name: "the page that is allowed", allowed: []string{page}, origin: page, status: fiber.StatusOK},
		{name: "one of the pages that are allowed", allowed: []string{"https://other.example", page}, origin: page, status: fiber.StatusOK},
		{name: "the spelling of the list", allowed: []string{"HTTPS://App.Example.com"}, origin: page, status: fiber.StatusOK},
		{name: "the spelling of the header", allowed: []string{page}, origin: "HTTPS://APP.EXAMPLE.COM", status: fiber.StatusOK},
		{name: "the default port in the list", allowed: []string{"https://app.example.com:443"}, origin: page, status: fiber.StatusOK},
		{name: "another port", allowed: []string{page}, origin: page + ":8443", status: fiber.StatusForbidden},
		{name: "another scheme", allowed: []string{page}, origin: "http://app.example.com", status: fiber.StatusForbidden},
		{name: "another page", allowed: []string{page}, origin: "https://evil.example", status: fiber.StatusForbidden},
		{name: "a page of an opaque origin", allowed: []string{page}, origin: "null", status: fiber.StatusForbidden},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			var resolved atomic.Int32
			handler := MCP(ai.NewAgent[struct{}, string](answeringModel("ok")), MCPConfig[struct{}]{
				AllowedOrigins: test.allowed,
				Deps: func(fiber.Ctx) (struct{}, error) {
					resolved.Add(1)
					return struct{}{}, nil
				},
			})
			headers := map[string]string{"Mcp-Protocol-Version": "2026-07-28", "Mcp-Method": "tools/call", "Mcp-Name": "ask"}
			if test.origin != "" {
				headers["Origin"] = test.origin
			}

			response, body := mcpPost(t, mcpServe(t, mcpApp(handler)), callMessage, headers)
			require.Equal(t, test.status, response.StatusCode, body)
			if test.status == fiber.StatusOK {
				require.Contains(t, body, `"result"`)
				require.EqualValues(t, 1, resolved.Load())
				return
			}
			require.EqualValues(t, 0, resolved.Load(), "nothing is resolved for a page that is not allowed")
		})
	}
}

// An origin that no browser sends would silently allow nobody.
func Test_MCPHandler_AllowedOriginsMustBeOrigins(t *testing.T) {
	t.Parallel()

	agent := ai.NewAgent[struct{}, string](answeringModel("ok"))
	for _, origin := range []string{
		"", "*", "app.example.com", "https://", "ftp://app.example.com", "https://app.example.com/",
		"https://app.example.com/path", "https://app.example.com?x=1", "https://user@app.example.com",
		"https://app.example.com:", "https://bücher.example", "https://:443", "https://:8443",
		"https://app.example.com?", "https://app.example.com#", "https://app.example.com:0",
		"https://app.example.com:65536", "https://app.example.com:99999", "https://app.example.com:08443",
	} {
		require.Panics(t, func() {
			MCP(agent, MCPConfig[struct{}]{AllowedOrigins: []string{"https://ok.example", origin}})
		}, "%q", origin)
	}
	for _, origin := range []string{
		"https://app.example.com", "http://localhost:3000", "https://[::1]:8443", "http://[::1]", "http://app.example.com:80",
		"HTTPS://App.Example.COM", "https://app.example.com:443", "http://localhost:65535",
	} {
		require.NotPanics(t, func() {
			MCP(agent, MCPConfig[struct{}]{AllowedOrigins: []string{origin}})
		}, "%q", origin)
	}
}

// A subscription is answered at once: one that stayed open would hold up the shutdown.
func Test_MCPHandler_SubscriptionsDoNotKeepRequestsOpen(t *testing.T) {
	t.Parallel()

	var (
		mu      sync.Mutex
		methods []string
	)
	app := fiber.New()
	app.Use("/mcp", func(c fiber.Ctx) error { // the JSON-RPC methods that reach the route
		var message struct {
			Method string `json:"method"`
		}
		_ = json.Unmarshal(c.Body(), &message)
		mu.Lock()
		methods = append(methods, message.Method)
		mu.Unlock()
		return c.Next()
	})
	app.All("/mcp", MCP(ai.NewAgent[struct{}, string](answeringModel("ok"))))
	endpoint := mcpServe(t, app)

	// The server has nothing to tell, so the response ends with its result. The test subscribes
	// itself, as whether the client of the SDK does depends on its version.
	subscribe := func(id int, notifications string) {
		t.Helper()
		response, body := mcpPost(t, endpoint, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"subscriptions/listen","params":{`+
			`"_meta":{"io.modelcontextprotocol/clientCapabilities":{},"io.modelcontextprotocol/clientInfo":{"name":"c","version":"1"},`+
			`"io.modelcontextprotocol/protocolVersion":"2026-07-28"},"notifications":%s}}`, id, notifications),
			map[string]string{"Mcp-Protocol-Version": "2026-07-28", "Mcp-Method": "subscriptions/listen"})
		require.Equal(t, fiber.StatusOK, response.StatusCode)
		require.Contains(t, body, `"notifications":{}`, "the server agreed to no notification")
		require.Contains(t, body, `"result"`)
	}
	subscribe(7, `{"toolsListChanged":true}`)
	subscribe(8, `{"toolsListChanged":true,"promptsListChanged":true,"resourcesListChanged":true}`)

	changed := make(chan struct{}, 1)
	session := mcpConnect(t, endpoint, "", &mcpsdk.ClientOptions{
		ToolListChangedHandler: func(context.Context, *mcpsdk.ToolListChangedRequest) { changed <- struct{}{} },
	})
	require.Equal(t, "ok", mcpResultText(t, mcpAsk(t, session, "Hello")))
	require.Empty(t, changed)

	mu.Lock()
	defer mu.Unlock()
	require.GreaterOrEqual(t, strings.Count(strings.Join(methods, " "), "subscriptions/listen"), 2, "the requests reached the route")
}

// The SDK starts a goroutine for a subscription that ends with the context of the request, also
// for one that it refuses.
func Test_MCPHandler_ARefusedSubscriptionLeavesNoGoroutine(t *testing.T) {
	t.Parallel()

	handler := mcpApp(MCP(ai.NewAgent[struct{}, string](answeringModel("ok")))).Handler()
	// synctest.Test fails the test when a goroutine of the bubble is still blocked at the end.
	synctest.Test(t, func(t *testing.T) {
		ctx := new(fasthttp.RequestCtx)
		ctx.Request.Header.SetMethod(fiber.MethodPost)
		ctx.Request.SetRequestURI("/mcp")
		ctx.Request.Header.SetContentType(fiber.MIMEApplicationJSON)
		ctx.Request.Header.Set("Accept", "application/json, text/event-stream")
		ctx.Request.Header.Set("Mcp-Protocol-Version", "2026-07-28")
		ctx.Request.Header.Set("Mcp-Method", "subscriptions/listen")
		ctx.Request.SetBodyString(`{"jsonrpc":"2.0","id":1,"method":"subscriptions/listen","params":{"_meta":{` +
			`"io.modelcontextprotocol/clientCapabilities":{},"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`)
		handler(ctx)
		require.Equal(t, fiber.StatusBadRequest, ctx.Response.StatusCode(), "%s", ctx.Response.Body())
		require.Contains(t, string(ctx.Response.Body()), "notifications")
	})
}

func mcpCallAsync(session *mcpsdk.ClientSession, question string) <-chan mcpCallResult {
	answered := make(chan mcpCallResult, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*observeTimeout)
		defer cancel()
		result, err := session.CallTool(ctx, &mcpsdk.CallToolParams{
			Name: "ask", Arguments: map[string]any{"question": question},
		})
		answered <- mcpCallResult{result: result, err: err}
	}()
	return answered
}

type mcpCallResult struct {
	result *mcpsdk.CallToolResult
	err    error
}

func Test_MCPHandler_CancelOnShutdown(t *testing.T) {
	t.Parallel()

	started := make(chan struct{}, 1)
	canceled := make(chan error, 1)
	ends := make(chan error, 1)
	agent := ai.NewAgent[struct{}, string](fakes.NewFunctionModel(func(
		ctx context.Context, _ []ai.ModelMessage, _ ai.ModelRequestParams,
	) (*ai.ModelResponse, error) {
		started <- struct{}{}
		<-ctx.Done()
		canceled <- context.Cause(ctx)
		return nil, ctx.Err()
	}))
	app := mcpApp(MCP(agent, MCPConfig[struct{}]{
		CancelOnShutdown: true,
		OnRunEnd:         func(_ struct{}, _ *ai.RunInfo, err error) { ends <- err },
	}))
	session := mcpConnect(t, mcpServe(t, app), "")

	answered := mcpCallAsync(session, "Hello")
	receive(t, started, "the model call")

	// The run does not end on its own, so a shutdown that waits for it takes the whole timeout.
	begin := time.Now()
	require.NoError(t, app.ShutdownWithTimeout(10*time.Second))
	require.Less(t, time.Since(begin), 5*time.Second, "the shutdown waited for the run")

	require.ErrorIs(t, receive(t, canceled, "the cancellation of the model call"), ai.ErrRunCancelled)
	require.ErrorIs(t, receive(t, ends, "OnRunEnd"), ai.ErrRunCancelled)
	got := receive(t, answered, "the answer")
	require.NoError(t, got.err, "the client gets an answer, not a broken connection")
	require.True(t, got.result.IsError)
	require.Equal(t, "Service Unavailable", mcpResultText(t, got.result))
}

// Both options watch the same run: the timeout must not hide the shutdown.
func Test_MCPHandler_CancelOnShutdownWithATimeout(t *testing.T) {
	t.Parallel()

	started := make(chan struct{}, 1)
	agent := ai.NewAgent[struct{}, string](fakes.NewFunctionModel(func(
		ctx context.Context, _ []ai.ModelMessage, _ ai.ModelRequestParams,
	) (*ai.ModelResponse, error) {
		started <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}))
	app := mcpApp(MCP(agent, MCPConfig[struct{}]{
		CancelOnShutdown: true,
		Timeout:          time.Minute,
	}))
	session := mcpConnect(t, mcpServe(t, app), "")

	answered := mcpCallAsync(session, "Hello")
	receive(t, started, "the model call")
	begin := time.Now()
	require.NoError(t, app.ShutdownWithTimeout(10*time.Second))
	require.Less(t, time.Since(begin), 5*time.Second, "the shutdown waited for the run")
	got := receive(t, answered, "the answer")
	require.NoError(t, got.err)
	require.Equal(t, "Service Unavailable", mcpResultText(t, got.result), "the shutdown, which is not a Gateway Timeout")
}

func Test_MCPHandler_ShutdownWaitsForARunByDefault(t *testing.T) {
	t.Parallel()

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	canceled := make(chan struct{}, 1)
	agent := ai.NewAgent[struct{}, string](fakes.NewFunctionModel(func(
		ctx context.Context, _ []ai.ModelMessage, _ ai.ModelRequestParams,
	) (*ai.ModelResponse, error) {
		started <- struct{}{}
		select {
		case <-ctx.Done():
			canceled <- struct{}{}
			return nil, ctx.Err()
		case <-release:
			return &ai.ModelResponse{Parts: []ai.ResponsePart{ai.TextPart{Content: "late"}}}, nil
		}
	}))
	app := mcpApp(MCP(agent))
	session := mcpConnect(t, mcpServe(t, app), "")

	answered := mcpCallAsync(session, "Hello")
	receive(t, started, "the model call")
	require.ErrorIs(t, app.ShutdownWithTimeout(200*time.Millisecond), context.DeadlineExceeded)
	select {
	case <-canceled:
		t.Fatal("the shutdown canceled the run without CancelOnShutdown")
	default:
	}

	close(release) // the run ends on its own
	got := receive(t, answered, "the answer")
	require.NoError(t, got.err)
	require.Equal(t, "late", mcpResultText(t, got.result))
}

func Test_MCPHandler_AnotherAgentUsesTheServer(t *testing.T) {
	t.Parallel()

	support := ai.NewAgent[struct{}, string](answeringModel("Your order shipped yesterday."))
	app := fiber.New()
	app.Use("/mcp", func(c fiber.Ctx) error {
		if c.Get("Authorization") != "Bearer secret" {
			return fiber.ErrUnauthorized
		}
		return c.Next()
	})
	app.Post("/mcp", MCP(support))
	endpoint := mcpServe(t, app)

	assistant := ai.NewAgent[struct{}, string](fakes.NewTestModel()) // calls every tool once
	assistant.AddToolset(aimcp.NewHTTPToolset[struct{}](aimcp.HTTPToolsetConfig{
		URL:     endpoint,
		Headers: map[string]string{"Authorization": "Bearer secret"},
	}, aimcp.WithID("support")))

	ctx, cancel := context.WithTimeout(context.Background(), 2*observeTimeout)
	defer cancel()
	result, err := assistant.Run(ctx, "Where is my order?", struct{}{})
	require.NoError(t, err)

	var returned []string
	for _, message := range result.NewMessages() {
		if request, ok := message.(ai.ModelRequest); ok {
			for _, part := range request.Parts {
				if part, ok := part.(ai.ToolReturnPart); ok {
					returned = append(returned, fmt.Sprint(part.Content))
				}
			}
		}
	}
	require.Equal(t, []string{"Your order shipped yesterday."}, returned)
}

func mcpSend(t *testing.T, method, endpoint, message string, headers map[string]string) (*http.Response, string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), observeTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, method, endpoint, strings.NewReader(message))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return response, string(body)
}

func mcpPost(t *testing.T, endpoint, message string, headers map[string]string) (*http.Response, string) {
	t.Helper()
	return mcpSend(t, http.MethodPost, endpoint, message, headers)
}

// With StreamRequestBody the handler runs before most of a large body arrived, without the
// BodyLimit: it reads what the SDK accepts, and no more.
func Test_MCPHandler_StreamedBodiesAreReadUpToTheLimitOnly(t *testing.T) {
	t.Parallel()

	const limit = mcpsdk.DefaultMaxRequestBodyBytes
	handler := MCP(ai.NewAgent[struct{}, string](answeringModel("Paris.")))
	url := listen(t, newApp("/mcp", handler, fiber.Config{StreamRequestBody: true, BodyLimit: 1 << 10}))
	addr := strings.TrimPrefix(url, "http://")
	const (
		protocol = "Mcp-Protocol-Version: 2026-07-28\r\nMcp-Method: tools/call\r\nMcp-Name: ask\r\n"
		headers  = "POST /mcp HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\n" +
			"Accept: application/json, text/event-stream\r\n" + protocol
	)
	// message pads a call of the tool to size bytes. Above the BodyLimit, fasthttp streams it.
	message := func(size int) string { return callMessage + strings.Repeat(" ", size-len(callMessage)) }

	t.Run("declared length above the limit", func(t *testing.T) {
		t.Parallel()
		line := statusLine(t, addr, headers+"Content-Length: 1000000000\r\n\r\n"+strings.Repeat("a", partialBody))
		require.Contains(t, line, "413")
	})

	t.Run("chunked above the limit", func(t *testing.T) {
		t.Parallel()
		// One chunk more than the limit holds, and no end of the body.
		chunk := strings.Repeat("a", 64<<10)
		var body strings.Builder
		for range limit/len(chunk) + 1 {
			fmt.Fprintf(&body, "%x\r\n%s\r\n", len(chunk), chunk)
		}
		line := statusLine(t, addr, headers+"Transfer-Encoding: chunked\r\n\r\n"+body.String())
		require.Contains(t, line, "413")
	})

	t.Run("the limit itself", func(t *testing.T) {
		t.Parallel()
		response, body := mcpPost(t, url+"/mcp", message(limit), map[string]string{
			"Mcp-Protocol-Version": "2026-07-28", "Mcp-Method": "tools/call", "Mcp-Name": "ask",
		})
		require.Equal(t, fiber.StatusOK, response.StatusCode, body)
	})

	t.Run("one byte above the limit", func(t *testing.T) {
		t.Parallel()
		// The server answers and closes the connection while the client still writes: read on the side.
		conn, err := net.Dial("tcp", addr)
		require.NoError(t, err)
		defer func() { _ = conn.Close() }()
		require.NoError(t, conn.SetDeadline(time.Now().Add(observeTimeout)))
		go func() {
			_, _ = fmt.Fprintf(conn, "%sContent-Length: %d\r\n\r\n%s", headers, limit+1, message(limit+1))
		}()
		line, err := bufio.NewReader(conn).ReadString('\n')
		require.NoError(t, err)
		require.Contains(t, line, "413")
	})

	t.Run("a complete body that fits", func(t *testing.T) {
		t.Parallel()
		response, body := mcpPost(t, url+"/mcp", message(2<<10), map[string]string{
			"Mcp-Protocol-Version": "2026-07-28", "Mcp-Method": "tools/call", "Mcp-Name": "ask",
		})
		require.Equal(t, fiber.StatusOK, response.StatusCode, body)
		require.Contains(t, body, `"text":"Paris."`)

		conn, err := net.Dial("tcp", addr)
		require.NoError(t, err)
		defer func() { _ = conn.Close() }()
		require.NoError(t, conn.SetDeadline(time.Now().Add(observeTimeout)))
		_, err = fmt.Fprintf(conn, "%sTransfer-Encoding: chunked\r\nConnection: close\r\n\r\n%x\r\n%s\r\n0\r\n\r\n",
			headers, 2<<10, message(2<<10))
		require.NoError(t, err)
		answer, err := io.ReadAll(conn)
		require.NoError(t, err)
		require.Contains(t, string(answer), "200 OK")
		require.Contains(t, string(answer), `"text":"Paris."`)
	})
}

func Test_MCPHandler_StreamedBodiesWaitForDeps(t *testing.T) {
	t.Parallel()

	handler := MCP(ai.NewAgent[struct{}, string](answeringModel("ok")), MCPConfig[struct{}]{
		Deps: func(fiber.Ctx) (struct{}, error) { return struct{}{}, fiber.ErrUnauthorized },
	})
	addr := strings.TrimPrefix(listen(t, newApp("/mcp", handler, fiber.Config{StreamRequestBody: true, BodyLimit: 1 << 10})), "http://")

	// The body is too large as well, but the caller is turned away first.
	line := statusLine(t, addr,
		"POST /mcp HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: 1000000000\r\n\r\n"+
			strings.Repeat("a", partialBody))
	require.Contains(t, line, "401")
}

// A message of more than 4 MiB gets 413 whatever it holds, also when the BodyLimit of the app
// lets it in whole. With StreamRequestBody its declared length is enough, as tested above.
func Test_MCPHandler_LargeMessagesAreTooLarge(t *testing.T) {
	t.Parallel()

	model, called := unreachableModel()
	endpoint := mcpServe(t, newApp("/mcp", MCP(ai.NewAgent[struct{}, string](model)), fiber.Config{BodyLimit: 8 << 20}))
	padding := strings.Repeat(" ", mcpsdk.DefaultMaxRequestBodyBytes)
	for name, message := range map[string]string{
		"a batch":          "[" + callMessage + padding + "]",
		"a single message": callMessage + padding,
	} {
		response, answer := mcpPost(t, endpoint, message, map[string]string{
			"Mcp-Protocol-Version": "2026-07-28", "Mcp-Method": "tools/call", "Mcp-Name": "ask",
		})
		require.Equal(t, fiber.StatusRequestEntityTooLarge, response.StatusCode, "%s: %s", name, answer)
	}
	require.False(t, called.Load())
}

// A batch starts all of its calls behind the one request that a limiter counts. Versions since
// 2025-06-18 have no batches, and the SDK takes a request without a version for 2025-03-26.
func Test_MCPHandler_RejectsBatches(t *testing.T) {
	t.Parallel()

	var runs atomic.Int32
	model := fakes.NewFunctionModel(func(context.Context, []ai.ModelMessage, ai.ModelRequestParams) (*ai.ModelResponse, error) {
		runs.Add(1)
		return textResponse("ok"), nil
	})
	handler := MCP(ai.NewAgent[struct{}, string](model))
	call := func(id int) string {
		return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"ask","arguments":{"question":"Hello"}}}`, id)
	}
	bodies := map[string]string{
		"two calls":              "[" + call(1) + "," + call(2) + "]",
		"one call":               "[" + call(1) + "]",
		"blank before the array": " \r\n\t[" + call(1) + "," + call(2) + "]",
		"notifications":          `[{"jsonrpc":"2.0","method":"notifications/initialized"}]`,
	}
	versions := map[string]map[string]string{
		"no version header": nil,
		"2024-11-05":        {"Mcp-Protocol-Version": "2024-11-05"},
		"2025-03-26":        {"Mcp-Protocol-Version": "2025-03-26"},
		"2025-06-18":        {"Mcp-Protocol-Version": "2025-06-18"},
		"2026-07-28":        {"Mcp-Protocol-Version": "2026-07-28"},
	}

	for name, app := range map[string]*fiber.App{
		"": mcpApp(handler),
		// The body is still on the connection when the handler starts.
		"a streamed body: ": newApp("/mcp", handler, fiber.Config{StreamRequestBody: true, BodyLimit: 1 << 10}),
	} {
		endpoint := mcpServe(t, app)
		for body, text := range bodies {
			for version, headers := range versions {
				response, answer := mcpPost(t, endpoint, text, headers)
				require.Equal(t, fiber.StatusBadRequest, response.StatusCode, "%s%s, %s: %s", name, body, version, answer)
				require.Contains(t, answer, "batching is not supported", "%s%s, %s", name, body, version)
			}
		}
		require.Zero(t, runs.Load(), "no call of a batch ran")

		// A single message is not affected, also after blank space.
		for _, message := range []string{call(1), " \r\n\t" + call(1)} {
			response, answer := mcpPost(t, endpoint, message, nil)
			require.Equal(t, fiber.StatusOK, response.StatusCode, answer)
			require.Contains(t, answer, `"text":"ok"`)
		}
		require.EqualValues(t, 2, runs.Swap(0))

		// An empty or blank body keeps the answer of the SDK.
		for _, message := range []string{"", " \n "} {
			response, answer := mcpPost(t, endpoint, message, nil)
			require.Equal(t, fiber.StatusBadRequest, response.StatusCode, answer)
			require.NotContains(t, answer, "batching")
		}
		require.Zero(t, runs.Load())
	}
}

// Every answer is one JSON document: the route has no stream to keep open.
func Test_MCPHandler_AnswersWithJSON(t *testing.T) {
	t.Parallel()

	endpoint := mcpServe(t, mcpApp(MCP(ai.NewAgent[struct{}, string](answeringModel("ok")))))
	for name, test := range map[string]struct {
		message string
		headers map[string]string
	}{
		"server/discover": {discoverMessage, map[string]string{"Mcp-Protocol-Version": "2026-07-28", "Mcp-Method": "server/discover"}},
		"tools/call": {callMessage, map[string]string{
			"Mcp-Protocol-Version": "2026-07-28", "Mcp-Method": "tools/call", "Mcp-Name": "ask",
		}},
	} {
		response, body := mcpPost(t, endpoint, test.message, test.headers)
		require.Equal(t, fiber.StatusOK, response.StatusCode, name)
		require.Equal(t, "application/json", response.Header.Get("Content-Type"), name)
		require.Contains(t, body, `"result"`, name)
		require.NoError(t, json.Unmarshal([]byte(body), new(map[string]any)), "%s: one JSON document", name)
	}
}

// Clients before 2026-07-28 set up with initialize, and need every message answered on its own.
func Test_MCPHandler_ClientsOfEarlierVersions(t *testing.T) {
	t.Parallel()

	endpoint := mcpServe(t, mcpApp(MCP(ai.NewAgent[struct{}, string](answeringModel("Paris.")))))
	headers := map[string]string{"Mcp-Protocol-Version": "2025-06-18"}

	response, body := mcpPost(t, endpoint, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{`+
		`"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"legacy","version":"1"}}}`, nil)
	require.Equal(t, fiber.StatusOK, response.StatusCode, body)
	require.Empty(t, response.Header.Get("Mcp-Session-Id"), "there are no sessions")
	require.Contains(t, body, `"protocolVersion":"2025-06-18"`)
	require.Contains(t, body, `"tools"`, "the server offers tools")
	require.NotContains(t, body, "listChanged\":true", "nothing changes while the server runs")

	response, _ = mcpPost(t, endpoint, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, headers)
	require.Equal(t, fiber.StatusAccepted, response.StatusCode)

	response, body = mcpPost(t, endpoint, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, headers)
	require.Equal(t, fiber.StatusOK, response.StatusCode, body)
	require.Contains(t, body, `"name":"ask"`)

	response, body = mcpPost(t, endpoint, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{`+
		`"name":"ask","arguments":{"question":"What is the capital of France?"}}}`, headers)
	require.Equal(t, fiber.StatusOK, response.StatusCode, body)
	require.Equal(t, "application/json", response.Header.Get("Content-Type"))
	require.Contains(t, body, `"text":"Paris."`)
}

type supportDeps struct{ UserID string }

// MCP serves an agent at one route, with the dependencies of the user that the
// authentication middleware of the application verified, and turns away a request
// without one.
func ExampleMCP() {
	agent := ai.NewAgent[supportDeps, string](openai.NewModel("gpt-5-mini"))

	app := fiber.New()
	app.Post("/mcp", MCP(agent, MCPConfig[supportDeps]{
		Deps: func(c fiber.Ctx) (supportDeps, error) {
			user, ok := c.Locals("user").(string) // set by your authentication middleware
			if !ok {
				c.Set(fiber.HeaderWWWAuthenticate, `Bearer realm="mcp"`) // the scheme of your middleware
				return supportDeps{}, fiber.ErrUnauthorized
			}
			return supportDeps{UserID: user}, nil
		},
		Description: "Ask the support agent about orders and refunds.",
		Timeout:     2 * time.Minute,
	}))

	log.Fatal(app.Listen(":3000"))
}

// The MCP benchmarks send the messages of a client of the 2026-07-28 protocol, without a server.
const (
	discoverMessage = `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/clientCapabilities":{},"io.modelcontextprotocol/clientInfo":{"name":"c","version":"1"},"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`
	callMessage     = `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"_meta":{"io.modelcontextprotocol/clientCapabilities":{},"io.modelcontextprotocol/clientInfo":{"name":"c","version":"1"},"io.modelcontextprotocol/protocolVersion":"2026-07-28"},"name":"ask","arguments":{"question":"Hello"}}}`
)

// callHeaders are the headers that callMessage needs besides its content type.
var callHeaders = map[string]string{
	"Accept": "application/json, text/event-stream", "Mcp-Protocol-Version": "2026-07-28",
	"Mcp-Method": "tools/call", "Mcp-Name": "ask",
}

func Benchmark_MCP(b *testing.B) {
	app := fiber.New()
	app.Post("/mcp", MCP(ai.NewAgent[struct{}, string](answeringModel("ok"))))
	handler := app.Handler()

	// The headers tell which method a message calls, without parsing the body.
	messages := []struct{ method, name, body string }{
		{method: "server/discover", body: discoverMessage},
		{method: "tools/call", name: "ask", body: callMessage},
	}
	for _, message := range messages {
		b.Run(message.method, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				ctx := new(fasthttp.RequestCtx)
				ctx.Request.Header.SetMethod(fiber.MethodPost)
				ctx.Request.SetRequestURI("/mcp")
				ctx.Request.Header.SetContentType(fiber.MIMEApplicationJSON)
				ctx.Request.Header.Set("Accept", "application/json, text/event-stream")
				ctx.Request.Header.Set("Mcp-Protocol-Version", "2026-07-28")
				ctx.Request.Header.Set("Mcp-Method", message.method)
				if message.name != "" {
					ctx.Request.Header.Set("Mcp-Name", message.name)
				}
				ctx.Request.SetBodyString(message.body)
				handler(ctx)
				if ctx.Response.StatusCode() != fiber.StatusOK || len(ctx.Response.Body()) == 0 {
					b.Fatalf("%d %q", ctx.Response.StatusCode(), ctx.Response.Body())
				}
			}
		})
	}
}
