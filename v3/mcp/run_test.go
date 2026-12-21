package mcp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

// runKey is the key of a value in the context a test gives Run.
type runKey struct{}

// run serves srv with Run over a pair of pipes that carry newline-delimited JSON, as the SDK's StdioTransport does
// over a process's standard input and output, and returns the session of a client at the other end. No request ever
// reaches the app. The client is closed when the test ends, and Run must then have returned without an error.
func run(t *testing.T, srv *Server, app *fiber.App) *mcp.ClientSession {
	t.Helper()
	return runWith(t, srv, app, nil)
}

// runWith is run for a client with the given options.
func runWith(t *testing.T, srv *Server, app *fiber.App, opts *mcp.ClientOptions) *mcp.ClientSession {
	t.Helper()
	toServer, fromClient := io.Pipe()
	toClient, fromServer := io.Pipe()
	ctx := context.WithValue(context.Background(), runKey{}, "run")
	returned := make(chan error, 1)
	go func() { returned <- srv.Run(ctx, app, &mcp.IOTransport{Reader: toServer, Writer: fromServer}) }()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1.0.0"}, opts)
	session, err := client.Connect(context.Background(), &mcp.IOTransport{Reader: toClient, Writer: fromClient}, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, session.Close())
		require.NoError(t, recv(t, returned, 5*time.Second, "Run did not return once its client had left"))
	})
	return session
}

// Test_Server_Run checks that the handlers of every helper answer a call that came over a transport with no
// requests, such as stdio. Each gets a Fiber context of the app that holds no request: no header and no Local, but
// the app, and the values of the context Run was given.
func Test_Server_Run(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{AppName: "run-app"})
	app.Use(func(c fiber.Ctx) error {
		c.Locals("user", "alice") // no call over Run passes here
		return c.Next()
	})
	describe := func(c fiber.Ctx) string {
		value, ok := c.Context().Value(runKey{}).(string)
		if !ok || c.Locals("user") != nil || c.Get(fiber.HeaderAuthorization) != "" {
			return "the context holds a request"
		}
		return c.App().Config().AppName + " " + value
	}
	srv := New()
	Tool(srv, "tool", "", func(_ context.Context, c fiber.Ctx, _ struct{}) (greetOut, error) {
		out := greetOut{Greeting: describe(c)}
		c.Locals("user", "stored by a call") // the next call must not find it: each has a context of its own
		return out, nil
	})
	AddTool(srv, &mcp.Tool{Name: "add-tool"}, func(_ context.Context, c fiber.Ctx, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, greetOut, error) {
		return nil, greetOut{Greeting: describe(c)}, nil
	})
	Resource(srv, &mcp.Resource{URI: "app://name", Name: "name"}, func(_ context.Context, c fiber.Ctx, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: req.Params.URI, Text: describe(c)}}}, nil
	})
	Prompt(srv, &mcp.Prompt{Name: "prompt"}, func(_ context.Context, c fiber.Ctx, _ *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		return &mcp.GetPromptResult{Messages: []*mcp.PromptMessage{{Role: "user", Content: &mcp.TextContent{Text: describe(c)}}}}, nil
	})
	session := run(t, srv, app)
	ctx := context.Background()
	const want = "run-app run"

	for _, name := range []string{"tool", "add-tool", "tool"} {
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name})
		require.NoError(t, err)
		require.False(t, result.IsError, "%s: %v", name, result.Content)
		require.Equal(t, map[string]any{"greeting": want}, result.StructuredContent, name)
	}
	resource, err := session.ReadResource(ctx, &mcp.ReadResourceParams{URI: "app://name"})
	require.NoError(t, err)
	require.Equal(t, want, resource.Contents[0].Text)
	prompt, err := session.GetPrompt(ctx, &mcp.GetPromptParams{Name: "prompt"})
	require.NoError(t, err)
	text, ok := prompt.Messages[0].Content.(*mcp.TextContent)
	require.True(t, ok)
	require.Equal(t, want, text.Text)
}

// Test_Server_Run_Features checks that a client over Run, which holds its connection open, gets what the server
// sends besides the answer to a call: the progress of a call, a tool's input requests and a change to the tools.
func Test_Server_Run_Features(t *testing.T) {
	t.Parallel()
	srv := New()
	AddTool(srv, &mcp.Tool{Name: "greet"}, func(ctx context.Context, c fiber.Ctx, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, greetOut, error) {
		answer, answered := req.Params.InputResponses["name"].(*mcp.ElicitResult)
		if !answered {
			return &mcp.CallToolResult{InputRequests: mcp.InputRequestMap{"name": &mcp.ElicitParams{Message: "Who are you?"}}}, greetOut{}, nil
		}
		err := req.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{ProgressToken: req.Params.GetProgressToken(), Progress: 1})
		if err != nil {
			return nil, greetOut{}, fmt.Errorf("progress: %w", err)
		}
		return nil, greetOut{Greeting: "hi " + answer.Action + " at " + c.Path()}, nil
	})
	var progress, changes atomic.Int32
	session := runWith(t, srv, fiber.New(), &mcp.ClientOptions{
		ProgressNotificationHandler: func(context.Context, *mcp.ProgressNotificationClientRequest) { progress.Add(1) },
		ToolListChangedHandler:      func(context.Context, *mcp.ToolListChangedRequest) { changes.Add(1) },
		ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			return &mcp.ElicitResult{Action: "accept"}, nil
		},
	})
	params := &mcp.CallToolParams{Name: "greet"}
	params.SetProgressToken("greet-1")
	result, err := session.CallTool(context.Background(), params)
	require.NoError(t, err)
	require.False(t, result.IsError, "%v", result.Content)
	require.Equal(t, map[string]any{"greeting": "hi accept at /"}, result.StructuredContent)
	require.Eventually(t, func() bool { return progress.Load() > 0 }, time.Second, time.Millisecond, "the client was not told of the progress")

	// The SDK sends the notification once the list has been still for 10 ms, so the changes are further apart.
	require.Eventually(t, func() bool {
		srv.MCP().RemoveTools("late")
		Tool(srv, "late", "", func(context.Context, fiber.Ctx, struct{}) (struct{}, error) { return struct{}{}, nil })
		return changes.Load() > 0
	}, 2*time.Second, 50*time.Millisecond, "the client was not told of the new tool")
}

// Test_Server_Run_WaitsForCalls checks that Run returns only once the calls it served have, when the client leaves
// while a call is running: the call is canceled, and it reads its Fiber context, which is built on what Run gives
// back, until it returns.
func Test_Server_Run_WaitsForCalls(t *testing.T) {
	t.Parallel()
	app := fiber.New(fiber.Config{AppName: "run-app"})
	srv := New()
	started := make(chan struct{})
	var finished atomic.Bool
	Tool(srv, "slow", "", func(ctx context.Context, c fiber.Ctx, _ struct{}) (struct{}, error) {
		close(started)
		select {
		case <-ctx.Done(): // the client left
		case <-time.After(5 * time.Second):
			return struct{}{}, errors.New("the call was not canceled")
		}
		time.Sleep(20 * time.Millisecond) // a call that takes its time to stop
		finished.Store(c.App().Config().AppName == "run-app")
		return struct{}{}, nil
	})
	toServer, fromClient := io.Pipe()
	toClient, fromServer := io.Pipe()
	returned := make(chan error, 1)
	go func() {
		returned <- srv.Run(context.Background(), app, &mcp.IOTransport{Reader: toServer, Writer: fromServer})
	}()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1.0.0"}, nil)
	session, err := client.Connect(context.Background(), &mcp.IOTransport{Reader: toClient, Writer: fromClient}, nil)
	require.NoError(t, err)
	called := make(chan error, 1)
	go func() {
		_, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "slow"})
		called <- err
	}()
	recv(t, started, 5*time.Second, "the tool did not start")

	// The client goes as a process that ends does: both of its pipes close.
	require.NoError(t, fromClient.Close())
	require.NoError(t, toClient.Close())
	recv(t, returned, 10*time.Second, "Run did not return once its client had left") //nolint:errcheck // what the SDK makes of a lost client
	require.True(t, finished.Load(), "Run returned while a call was still reading its Fiber context")
	require.Error(t, recv(t, called, 5*time.Second, "the client's call did not end"))
}

// Test_Server_Run_Canceled_RunningCall checks what canceling Run's context does to a call that is running: the SDK
// does not cancel the call, and Run returns once the call has.
func Test_Server_Run_Canceled_RunningCall(t *testing.T) {
	t.Parallel()
	srv := New()
	started, release := make(chan struct{}), make(chan struct{})
	var canceled atomic.Bool
	Tool(srv, "slow", "", func(ctx context.Context, _ fiber.Ctx, _ struct{}) (struct{}, error) {
		close(started)
		<-release
		canceled.Store(ctx.Err() != nil)
		return struct{}{}, nil
	})
	toServer, fromClient := io.Pipe()
	toClient, fromServer := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	returned := make(chan error, 1)
	go func() { returned <- srv.Run(ctx, fiber.New(), &mcp.IOTransport{Reader: toServer, Writer: fromServer}) }()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1.0.0"}, nil)
	session, err := client.Connect(context.Background(), &mcp.IOTransport{Reader: toClient, Writer: fromClient}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() }) //nolint:errcheck // the server has gone first
	called := make(chan error, 1)
	go func() {
		_, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "slow"})
		called <- err
	}()
	recv(t, started, 5*time.Second, "the tool did not start")

	cancel()
	require.Never(t, func() bool { return len(returned) > 0 }, 100*time.Millisecond, 10*time.Millisecond, "Run returned while a call was running")
	close(release)
	require.ErrorIs(t, recv(t, returned, 5*time.Second, "Run did not return once the call had"), context.Canceled)
	require.False(t, canceled.Load(), "the call was canceled")
	recv(t, called, 5*time.Second, "the client's call did not end") //nolint:errcheck // answered or cut off, as the SDK has it
}

// Test_Server_Run_Panic checks that a panic in a handler is answered over Run as it is over HTTP, on a server no
// request ever reached: the SDK runs the handler on a goroutine of its own, where the panic would end the process.
func Test_Server_Run_Panic(t *testing.T) {
	t.Parallel()
	srv := New()
	Tool(srv, "boom", "", func(context.Context, fiber.Ctx, struct{}) (struct{}, error) { panic("secret detail") })
	session := run(t, srv, fiber.New())
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "boom"})
	require.NoError(t, err)
	require.True(t, result.IsError)
	require.Equal(t, errToolPanicked.Error(), resultText(t, result))
}

// Test_Server_Run_Canceled checks that Run returns once its context is canceled, with the context's error, and that
// a transport that cannot be connected is reported.
func Test_Server_Run_Canceled(t *testing.T) {
	t.Parallel()
	srv := New()
	toServer, fromClient := io.Pipe()
	t.Cleanup(func() { require.NoError(t, fromClient.Close()) })
	ctx, cancel := context.WithCancel(context.Background())
	returned := make(chan error, 1)
	go func() {
		returned <- srv.Run(ctx, fiber.New(), &mcp.IOTransport{Reader: toServer, Writer: nopWriteCloser{io.Discard}})
	}()
	cancel()
	require.ErrorIs(t, recv(t, returned, 5*time.Second, "Run did not return once its context was canceled"), context.Canceled)

	require.ErrorIs(t, srv.Run(context.Background(), fiber.New(), failingTransport{}), errNoTransport)
}

// nopWriteCloser is a writer whose Close does nothing.
type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

var errNoTransport = errors.New("no transport")

// failingTransport is a transport that cannot be connected.
type failingTransport struct{}

func (failingTransport) Connect(context.Context) (mcp.Connection, error) { return nil, errNoTransport }
