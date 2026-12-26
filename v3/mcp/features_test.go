package mcp

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

// Test_AddTool_Progress checks that a tool can report its progress to every kind of client, on the stream of the
// call's own response. A response sent in one piece has no such stream, and outside a session there is no other, which
// the tool is told.
func Test_AddTool_Progress(t *testing.T) {
	t.Parallel()
	eachKind(t, func(t *testing.T, k clientKind) {
		for _, inOnePiece := range []bool{false, true} {
			srv := k.server(Config{Transport: mcp.StreamableHTTPOptions{JSONResponse: inOnePiece}})
			AddTool(srv, &mcp.Tool{Name: "work"}, func(ctx context.Context, _ fiber.Ctx, req *mcp.CallToolRequest, _ none) (*mcp.CallToolResult, none, error) {
				progress := &mcp.ProgressNotificationParams{ProgressToken: req.Params.GetProgressToken(), Progress: 1}
				return nil, none{}, req.Session.NotifyProgress(ctx, progress)
			})
			reported := make(chan float64, 1)
			session, _ := k.connect(t, srv, testClient(&mcp.ClientOptions{
				ProgressNotificationHandler: func(_ context.Context, req *mcp.ProgressNotificationClientRequest) { reported <- req.Params.Progress },
			}))
			params := &mcp.CallToolParams{Name: "work"}
			params.SetProgressToken("work-1")
			result, err := session.CallTool(context.Background(), params)
			require.NoError(t, err)
			require.Equal(t, inOnePiece && !k.run && k != oldClient, result.IsError)
			if !inOnePiece {
				require.InDelta(t, 1, recv(t, reported, "the client was not told of the progress"), 0)
			}
		}
	})
}

// Test_AddTool_InputRequests checks that a tool can ask the client for input by returning input requests. The SDK
// sends them to a new client in the result and asks an old client itself, which takes a session. It refuses a tool's
// own request to a client that has no session to answer in.
func Test_AddTool_InputRequests(t *testing.T) {
	t.Parallel()
	eachKind(t, func(t *testing.T, k clientKind) {
		srv := k.server()
		question := &mcp.ElicitParams{Message: "Who are you?"}
		AddTool(srv, &mcp.Tool{Name: "greet"}, func(_ context.Context, c fiber.Ctx, req *mcp.CallToolRequest, _ none) (*mcp.CallToolResult, string, error) {
			answer, answered := req.Params.InputResponses["name"].(*mcp.ElicitResult)
			if !answered {
				return &mcp.CallToolResult{InputRequests: mcp.InputRequestMap{"name": question}}, "", nil
			}
			return nil, answer.Action + " " + c.Path(), nil
		})
		AddTool(srv, &mcp.Tool{Name: "ask"}, func(ctx context.Context, _ fiber.Ctx, req *mcp.CallToolRequest, _ none) (*mcp.CallToolResult, none, error) {
			_, err := req.Session.Elicit(ctx, question)
			return nil, none{}, err //nolint:wrapcheck // only whether it failed matters
		})
		session, _ := k.connect(t, srv, testClient(&mcp.ClientOptions{ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			return &mcp.ElicitResult{Action: "accept"}, nil
		}}))
		if !k.listens() {
			require.Error(t, <-goCall(context.Background(), session, "greet"), "a stateless server has no way to ask an old client")
			return
		}
		text, _ := callTool(t, session, "greet")
		require.Equal(t, "accept /", text)
		_, failed := callTool(t, session, "ask")
		require.Equal(t, k != oldClient, failed)
	})
}

// Test_New_Options checks that the server New builds takes the SDK's server options: its instructions reach the
// client, its lists come in pages of PageSize, and its completion handler runs with the call's Fiber context.
func Test_New_Options(t *testing.T) {
	t.Parallel()
	eachKind(t, func(t *testing.T, k clientKind) {
		srv := k.server(Config{Name: "optioned", Version: "1.2.3", Options: mcp.ServerOptions{
			Instructions: "be kind",
			PageSize:     1,
			CompletionHandler: func(ctx context.Context, _ *mcp.CompleteRequest) (*mcp.CompleteResult, error) {
				c, ok := FromContext(ctx)
				if !ok {
					return nil, ErrNoContext
				}
				return &mcp.CompleteResult{Completion: mcp.CompletionResultDetails{Values: []string{describe(c)}}}, nil
			},
		}})
		Tool(srv, "one", "", ping)
		Tool(srv, "two", "", ping)
		session, _ := k.connect(t, srv, nil)
		ctx := context.Background()
		info := session.InitializeResult()
		require.Equal(t, []string{"optioned", "1.2.3", "be kind"}, []string{info.ServerInfo.Name, info.ServerInfo.Version, info.Instructions})
		page, err := session.ListTools(ctx, nil)
		require.NoError(t, err)
		require.Len(t, page.Tools, 1)
		page, err = session.ListTools(ctx, &mcp.ListToolsParams{Cursor: page.NextCursor})
		require.NoError(t, err)
		require.Equal(t, "two", page.Tools[0].Name)
		completion, err := session.Complete(ctx, &mcp.CompleteParams{
			Ref: &mcp.CompleteReference{Type: "ref/prompt", Name: "greeting"}, Argument: mcp.CompleteParamsArgument{Name: "name", Value: "f"},
		})
		require.NoError(t, err)
		require.Equal(t, []string{k.described()}, completion.Completion.Values)
	})
}

// Test_Server_Changes checks that a client hears of a tool added after it connected and of an update of a resource it
// subscribed to, unless it is an old client of a stateless server, which holds no stream open. The handler of the
// subscription runs with the Fiber context of the request that carried it. A client that listens does not hold up a
// graceful shutdown of the app.
func Test_Server_Changes(t *testing.T) {
	t.Parallel()
	eachKind(t, func(t *testing.T, k clientKind) {
		subscribed := make(chan string, 1)
		srv := k.server(Config{
			Transport: mcp.StreamableHTTPOptions{StreamKeepAlive: time.Hour}, // only the shutdown can end the streams
			Options: mcp.ServerOptions{
				SubscribeHandler: func(ctx context.Context, _ *mcp.SubscribeRequest) error {
					if c, ok := FromContext(ctx); ok {
						subscribed <- describe(c)
					}
					return nil
				},
				UnsubscribeHandler: func(context.Context, *mcp.UnsubscribeRequest) error { return nil },
			},
		})
		register(srv)
		var changes, updates atomic.Int32
		session, app := k.connect(t, srv, testClient(&mcp.ClientOptions{
			ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) { changes.Add(1) },
			ResourceUpdatedHandler: func(context.Context, *mcp.ResourceUpdatedNotificationRequest) { updates.Add(1) },
		}))
		ctx := context.Background()
		require.NoError(t, session.Subscribe(ctx, &mcp.SubscribeParams{URI: "test://resource"}))
		require.Equal(t, k.described(), recv(t, subscribed, "the subscription's handler had no Fiber context"))
		// The client starts to listen without waiting for the server, so the changes are made until it has heard. The
		// SDK tells of a list once it has been still for 10 ms, so they are further apart.
		heard := func() bool {
			srv.MCP().RemoveTools("late")
			Tool(srv, "late", "", ping)
			if err := srv.MCP().ResourceUpdated(ctx, &mcp.ResourceUpdatedNotificationParams{URI: "test://resource"}); err != nil {
				return false
			}
			return changes.Load() > 0 && updates.Load() > 0
		}
		if !k.listens() {
			require.Never(t, func() bool { return heard() || changes.Load()+updates.Load() > 0 }, 200*time.Millisecond, 50*time.Millisecond)
			return
		}
		require.Eventually(t, heard, timeout, 50*time.Millisecond, "the client was not told of the changes")
		if !k.run {
			require.NoError(t, app.ShutdownWithTimeout(timeout))
		}
	})
}

// Test_Tool_Shutdown checks that a graceful shutdown of the app lets a running call finish and its client get the
// result. The shutdown does not cancel the tool's context, and a tool that waits learns of it from the app's
// ShutdownSignal.
func Test_Tool_Shutdown(t *testing.T) {
	t.Parallel()
	eachKind(t, func(t *testing.T, k clientKind) {
		if k.run {
			t.Skip("Run does not end with the app")
		}
		srv := k.server()
		started := make(chan struct{})
		Tool(srv, "wait", "", func(ctx context.Context, c fiber.Ctx, _ none) (none, error) {
			close(started)
			<-c.App().ShutdownSignal()
			select {
			case <-ctx.Done():
				return none{}, errors.New("the shutdown canceled the call")
			case <-time.After(100 * time.Millisecond):
				return none{}, nil
			}
		})
		session, app := k.connect(t, srv, nil)
		called := goCall(context.Background(), session, "wait")
		recv(t, started, "the tool did not start")
		require.NoError(t, app.ShutdownWithTimeout(timeout))
		require.NoError(t, recv(t, called, "the call did not end"), "the client did not get the result")
	})
}

// Test_Server_Run_Ends checks when Run returns: with the context's error once its context is canceled, which does not
// cancel a running call, and once its client has left, which does. Either way it waits for the call, which reads its
// Fiber context until it returns. A transport that cannot be connected is reported.
func Test_Server_Run_Ends(t *testing.T) {
	t.Parallel()
	for _, clientLeaves := range []bool{true, false} {
		t.Run(fmt.Sprint("client leaves=", clientLeaves), func(t *testing.T) {
			t.Parallel()
			srv := New()
			started, release, finished := make(chan struct{}), make(chan struct{}), make(chan bool, 1)
			Tool(srv, "slow", "", func(ctx context.Context, c fiber.Ctx, _ none) (none, error) {
				close(started)
				<-release
				if clientLeaves {
					<-ctx.Done()
				}
				finished <- ctx.Err() != nil && c.App().Config().AppName == "app"
				return none{}, nil
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			transport, returned := run(ctx, srv, newApp(srv))
			called := goCall(context.Background(), connect(t, transport, "", nil), "slow")
			recv(t, started, "the tool did not start")
			if clientLeaves { // as a process that ends does: both of its pipes close
				require.NoError(t, transport.Writer.Close())
				require.NoError(t, transport.Reader.Close())
			} else {
				cancel()
			}
			require.Never(t, func() bool { return len(returned) > 0 }, 100*time.Millisecond, 10*time.Millisecond, "Run returned while a call was running")
			close(release)
			err := recv(t, returned, "Run did not return once the call had")
			require.Equal(t, clientLeaves, recv(t, finished, "Run returned before the call"))
			if !clientLeaves {
				require.ErrorIs(t, err, context.Canceled)
			}
			recv(t, called, "the client's call did not end") //nolint:errcheck // answered or cut off, as the SDK has it
		})
	}
	require.ErrorIs(t, New().Run(context.Background(), fiber.New(), failingTransport{}), errNoTransport)
}

var errNoTransport = errors.New("no transport")

// failingTransport is a transport that cannot be connected.
type failingTransport struct{}

func (failingTransport) Connect(context.Context) (mcp.Connection, error) { return nil, errNoTransport }
