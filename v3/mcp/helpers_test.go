package mcp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp/fasthttputil"
)

const (
	endpoint    = "http://mcp.test/" // the URL that test clients use, whatever listener the server has
	oldProtocol = "2025-11-25"       // the last protocol revision with sessions
	timeout     = 10 * time.Second   // how long a test waits for what is to happen
)

// clientKind is one of the ways a client is served. It decides what the server can send the client besides the answer
// to a call.
type clientKind struct {
	name      string
	version   string // the protocol revision the client asks for, or empty for the newest
	stateless bool   // whether the server has sessions turned off
	run       bool   // whether Run serves the client, which then sends no requests
}

var (
	oldClient   = clientKind{name: "old client in a session", version: oldProtocol}
	newClient   = clientKind{name: "new client"}
	clientKinds = []clientKind{
		oldClient, newClient, {name: "old client on a stateless server", version: oldProtocol, stateless: true}, {name: "client of Run", run: true},
	}
)

// eachKind runs test for every kind of client.
func eachKind(t *testing.T, test func(t *testing.T, k clientKind)) {
	t.Helper()
	for _, k := range clientKinds {
		t.Run(k.name, func(t *testing.T) {
			t.Parallel()
			test(t, k)
		})
	}
}

// listens reports whether the server can reach the client outside a call: an old client holds a stream open only in a
// session, and a new client asks for what it wants to hear of in a request of its own.
func (k clientKind) listens() bool { return k.version == "" || !k.stateless }

// server returns a server for clients of kind k.
func (k clientKind) server(config ...Config) *Server {
	cfg := configDefault(config...)
	cfg.Transport.Stateless = k.stateless
	return New(cfg)
}

// connect serves srv to client, which may be nil for one without options, and returns its session and the app.
func (k clientKind) connect(t *testing.T, srv *Server, client *mcp.Client) (*mcp.ClientSession, *fiber.App) {
	t.Helper()
	app := newApp(srv)
	if k.run {
		transport, returned := run(context.WithValue(context.Background(), runKey{}, true), srv, app)
		t.Cleanup(func() { require.NoError(t, recv(t, returned, "Run did not return once its client had left")) })
		return connect(t, transport, k.version, client), app
	}
	_, httpClient := serve(t, app)
	return connect(t, &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: httpClient}, k.version, client), app
}

// connect opens a session of client over transport, which is closed when the test ends.
func connect(t *testing.T, transport mcp.Transport, version string, client *mcp.Client) *mcp.ClientSession {
	t.Helper()
	if client == nil {
		client = testClient(nil)
	}
	session, err := client.Connect(context.Background(), transport, &mcp.ClientSessionOptions{ProtocolVersion: version})
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() }) //nolint:errcheck // a test may have ended the session or the server
	return session
}

func testClient(opts *mcp.ClientOptions) *mcp.Client {
	return mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1.0.0"}, opts)
}

// openSession opens a session of an old client that holds no stream open, for a test that sends its own requests.
func openSession(t *testing.T, client *http.Client) *mcp.ClientSession {
	t.Helper()
	return connect(t, &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: client, DisableStandaloneSSE: true}, oldProtocol, nil)
}

// newApp returns an app that serves srv. A middleware stores in a Local whether a request opens a session.
func newApp(srv *Server) *fiber.App {
	app := fiber.New(fiber.Config{AppName: "app"})
	app.Use(func(c fiber.Ctx) error {
		user := "caller"
		if bytes.Contains(c.Body(), []byte(`"initialize"`)) {
			user = "opener"
		}
		c.Locals("user", user)
		return c.Next()
	}, srv.Handler())
	return app
}

// serve runs app over an in-memory listener until the test ends and returns the listener and a client that reaches it.
func serve(t *testing.T, app *fiber.App) (*fasthttputil.InmemoryListener, *http.Client) {
	t.Helper()
	ln := fasthttputil.NewInmemoryListener()
	served := make(chan error, 1)
	go func() { served <- app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true}) }()
	t.Cleanup(func() {
		require.NoError(t, app.ShutdownWithTimeout(timeout))
		require.NoError(t, recv(t, served, "the server did not stop"))
	})
	dial := func(context.Context, string, string) (net.Conn, error) { return ln.Dial() }
	return ln, &http.Client{Timeout: timeout, Transport: &http.Transport{DialContext: dial, DisableKeepAlives: true}}
}

// runKey is the key of a value in the context a test gives Run.
type runKey struct{}

// run serves srv with Run over a pair of pipes that carry newline-delimited JSON, as the SDK's StdioTransport does
// over a process's standard input and output. It returns the client's end and what Run returns.
func run(ctx context.Context, srv *Server, app *fiber.App) (client *mcp.IOTransport, returned <-chan error) { //nolint:nonamedreturns // the names tell the two apart
	toServer, fromClient := io.Pipe()
	toClient, fromServer := io.Pipe()
	ran := make(chan error, 1)
	go func() { ran <- srv.Run(ctx, app, &mcp.IOTransport{Reader: toServer, Writer: fromServer}) }()
	return &mcp.IOTransport{Reader: toClient, Writer: fromClient}, ran
}

// recv returns the next value from ch and fails the test with message when none arrives in time.
func recv[T any](t *testing.T, ch <-chan T, message string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(timeout):
		require.FailNow(t, message)
		panic("unreachable") // FailNow stops the test
	}
}

// none is what a tool takes that needs no arguments, or returns that has nothing to say.
type none = struct{}

// ping is the handler of a tool that does nothing.
func ping(context.Context, fiber.Ctx, none) (string, error) { return "pong", nil }

// callTool calls the tool called name and returns the text of its result and whether the tool failed.
func callTool(t *testing.T, session *mcp.ClientSession, name string) (string, bool) {
	t.Helper()
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: name})
	require.NoError(t, err)
	return textOf(t, result), result.IsError
}

// textOf returns the text of a tool's result, without the quotes of a string the SDK encoded.
func textOf(t *testing.T, result *mcp.CallToolResult) string {
	t.Helper()
	require.NotEmpty(t, result.Content)
	text, ok := result.Content[0].(*mcp.TextContent)
	require.True(t, ok, "the result carries %T", result.Content[0])
	return strings.Trim(text.Text, `"`)
}

// goCall calls the tool called name in the background. The channel gets the error of the call or of the tool.
func goCall(ctx context.Context, session *mcp.ClientSession, name string) <-chan error {
	called := make(chan error, 1)
	go func() {
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name})
		if err == nil && result.IsError {
			err = errors.New("the tool failed")
		}
		called <- err
	}()
	return called
}

// toolCall is the body of a request that calls the tool called name.
func toolCall(name string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":{}}}`, name)
}

// request returns a request as an MCP client sends one, with the headers given as names and values.
func request(method, body string, headers ...string) *http.Request {
	req, err := http.NewRequestWithContext(context.Background(), method, endpoint, strings.NewReader(body))
	if err != nil {
		panic(err)
	}
	req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
	req.Header.Set(fiber.HeaderAccept, fiber.MIMEApplicationJSON+", "+fiber.MIMETextEventStream)
	for i := 0; i < len(headers); i += 2 {
		req.Header[headers[i]] = []string{headers[i+1]} // set directly, because Set would change the name's case
	}
	return req
}

// inSession are the headers of a request in session.
func inSession(session *mcp.ClientSession) []string {
	return []string{sessionHeader, session.ID(), protocolHeader, oldProtocol}
}

// send sends req and returns the body of the response, which must have the given status.
func send(t *testing.T, client *http.Client, req *http.Request, status int) string {
	t.Helper()
	resp, err := client.Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, status, resp.StatusCode, "%s: %s", req.Method, body)
	return string(body)
}

// sendRaw writes request to a connection of its own and returns the status line of the response.
func sendRaw(t *testing.T, ln *fasthttputil.InmemoryListener, request string) string {
	t.Helper()
	conn, err := ln.Dial()
	require.NoError(t, err)
	defer func() { _ = conn.Close() }() //nolint:errcheck // the server may have closed it
	require.NoError(t, conn.SetDeadline(time.Now().Add(timeout)))
	_, err = io.WriteString(conn, request)
	require.NoError(t, err)
	status := make([]byte, len("HTTP/1.1 200"))
	_, err = io.ReadFull(conn, status)
	require.NoError(t, err, "the server did not answer")
	return string(status[len("HTTP/1.1 "):])
}

// withHeader sends each request with a header.
type withHeader struct {
	base        http.RoundTripper
	name, value string
}

func (h *withHeader) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set(h.name, h.value)
	return h.base.RoundTrip(r) //nolint:wrapcheck // the transport's own
}

// as returns client with every request sent in the name of user.
func as(user string, client *http.Client) *http.Client {
	return &http.Client{Timeout: timeout, Transport: &withHeader{client.Transport, fiber.HeaderAuthorization, "Bearer " + user}}
}
