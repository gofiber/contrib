package pydanticai

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	ai "github.com/Kludex/pydantic-ai-go/ai"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	defaultMCPName        = "pydantic-ai-go"
	defaultMCPVersion     = "1.0.0"
	defaultMCPTool        = "ask"
	defaultMCPDescription = "Ask the agent a question"
)

// maxMCPRequestBytes bounds the body of a message: the default of the SDK, stated so
// that its limit and the one that the handler applies first stay equal.
const maxMCPRequestBytes int64 = mcpsdk.DefaultMaxRequestBodyBytes

var mcpToolName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

// errMCPDeferred has the status of errDeferred: by default a client reads its
// reason phrase.
var errMCPDeferred = fiber.NewError(
	fiber.StatusNotImplemented,
	"the run ended with deferred tool calls, which a tool call cannot resume",
)

// MCPConfig defines the config of the MCP handler.
type MCPConfig[Deps any] struct {
	// Next defines a function to skip this handler when it returns true.
	//
	// Optional. Default: nil
	Next func(c fiber.Ctx) bool

	// Deps resolves the dependencies of the agent for one request: derive them from
	// the authenticated request, never from the arguments of the tool. An error is
	// returned as it is, before the message is read. It runs for every message of the
	// route, so keep it cheap.
	//
	// Optional. Default: the zero value of Deps
	Deps func(c fiber.Ctx) (Deps, error)

	// RunOptions returns additional agent run options for one request. Like Deps it
	// runs for every message of the route, also for those that run no agent, and an
	// error is returned as it is: keep it cheap.
	//
	// Optional. Default: nil
	RunOptions func(c fiber.Ctx) ([]ai.RunOption, error)

	// AllowedOrigins lists the origins of the browser pages that may call the handler,
	// as browsers send them, for example "https://app.example.com". A request with
	// another Origin header gets 403. It panics on a malformed origin.
	//
	// Optional. Default: nil (no browser page may call the handler)
	AllowedOrigins []string

	// Name and Version identify the server to its clients.
	//
	// Optional. Default: the name of the agent, or "pydantic-ai-go", and "1.0.0"
	Name    string
	Version string

	// Tool is the name of the tool that runs the agent, 1 to 128 characters of
	// A-Z, a-z, 0-9, _, . and -. Description tells the model what it is for.
	//
	// Optional. Default: "ask" and "Ask the agent a question"
	Tool        string
	Description string

	// ErrorMessage returns the text that the client receives for a failed run; it
	// also applies to panics and encoding errors. The default tells the client what
	// kind of failure it was and none of its details, such as those of a provider:
	// return err.Error() to send them.
	//
	// Optional. Default: the reason phrase of StatusCode(err), such as "Bad Gateway"
	ErrorMessage func(err error) string

	// OnRunEnd is called once the agent has run, with what the run consumed and the
	// error that ended it: the place to record token usage. run is nil if the agent
	// did not start the run. A panic in it is logged and recovered.
	//
	// Optional. Default: nil
	OnRunEnd func(deps Deps, run *ai.RunInfo, err error)

	// Timeout bounds the duration of one run, which fails with the context error. A
	// negative value turns it off.
	//
	// Optional. Default: 5 * time.Minute
	Timeout time.Duration

	// CancelOnShutdown cancels the runs when the server starts shutting down, with
	// an error that matches ai.ErrRunCancelled. Without it the shutdown waits for them.
	//
	// Optional. Default: false
	CancelOnShutdown bool
}

func (cfg *MCPConfig[Deps]) failure(err error) error {
	return errors.New(clientText(messageFor(cfg.ErrorMessage), err))
}

type mcpAskInput struct {
	Question string `json:"question" jsonschema:"The question or the task for the agent"`
}

// MCP returns a handler that serves agent as an MCP server over Streamable HTTP,
// with one tool that runs the agent with the question of the caller (see
// ExampleMCP). It has no sessions: each request is answered with one JSON
// response. A message of more than 4 MiB or 100,000 array elements gets 413,
// whatever it holds, and a JSON-RPC batch gets 400. It panics when agent is nil,
// the tool name is invalid or an allowed origin is malformed.
func MCP[Deps, Output any](agent *ai.Agent[Deps, Output], config ...MCPConfig[Deps]) fiber.Handler {
	if agent == nil {
		panic("pydanticai: agent must not be nil")
	}
	var cfg MCPConfig[Deps]
	if len(config) > 0 {
		cfg = config[0]
	}
	tool := &mcpsdk.Tool{
		Name:        cmp.Or(cfg.Tool, defaultMCPTool),
		Description: cmp.Or(cfg.Description, defaultMCPDescription),
	}
	if !mcpToolName.MatchString(tool.Name) {
		panic(fmt.Sprintf("pydanticai: invalid MCP tool name %q", tool.Name))
	}
	origins := mcpOrigins(cfg.AllowedOrigins)
	implementation := &mcpsdk.Implementation{
		Name:    cmp.Or(cfg.Name, agent.Name(), defaultMCPName),
		Version: cmp.Or(cfg.Version, defaultMCPVersion),
	}
	serverOptions := &mcpsdk.ServerOptions{
		// No notifications: a subscribing client would keep a request open.
		Capabilities: &mcpsdk.ServerCapabilities{Tools: &mcpsdk.ToolCapabilities{}},
		SchemaCache:  mcpsdk.NewSchemaCache(),
	}
	httpOptions := &mcpsdk.StreamableHTTPOptions{Stateless: true, JSONResponse: true, MaxRequestBodyBytes: maxMCPRequestBytes}
	limits := requestLimits{maxBytes: maxMCPRequestBytes, maxArrayElements: defaultMaxArrayElements}

	return func(c fiber.Ctx) error {
		if cfg.Next != nil && cfg.Next(c) {
			return c.Next()
		}
		if origin := c.Get(fiber.HeaderOrigin); origin != "" && !mcpOriginAllowed(origins, origin) {
			return fiber.NewError(fiber.StatusForbidden, "forbidden origin")
		}

		deps, options, err := resolve(c, cfg.Deps, cfg.RunOptions)
		if err != nil {
			return err
		}
		// With StreamRequestBody the body is still on the connection and the BodyLimit of the
		// app does not apply: read what the SDK accepts, and no more. The size is checked
		// first, also for a buffered body that a larger BodyLimit let in, so a large batch
		// gets 413 too.
		body, err := limits.read(c)
		if err != nil {
			return err
		}
		if err = limits.checkElements(arrayElements(body)); err != nil {
			return err
		}
		// A request that a middleware gave up on, also while its body arrived, is never
		// answered, so run nothing. The tool looks again once the SDK decoded the message.
		request := c.Context()
		if err = context.Cause(request); err != nil {
			return newError(err)
		}
		// The protocol versions that allow a batch (2025-03-26 and before, also a request
		// without Mcp-Protocol-Version) would start all of its calls at once, behind the one
		// request that a limiter in front of the route counts.
		if bytes.HasPrefix(bytes.TrimLeft(body, " \t\r\n"), []byte("[")) {
			return fiber.NewError(fiber.StatusBadRequest, "JSON-RPC batching is not supported")
		}

		server := mcpsdk.NewServer(implementation, serverOptions)
		mcpsdk.AddTool(server, tool, mcpTool(request, agent, cfg, deps, options, shutdownSignal(c, cfg.CancelOnShutdown)))
		return serveMCP(c, mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server { return server }, httpOptions), body)
	}
}

// serveMCP answers c with the response of handler to the message in body. Not through
// the adaptor of Fiber: for as long as handler runs, that one writes the routed path
// over the request line, and what Deps read from c can point into it. The SDK does not
// look at the URL.
func serveMCP(c fiber.Ctx, handler http.Handler, body []byte) (err error) {
	defer recoverPanic(func(error) { err = errPanicked })

	// Tools get the values of the request context, not its cancellation or the pooled
	// RequestCtx: fasthttp closes it on shutdown, which the SDK takes for a client that
	// left. CancelOnShutdown stops runs instead. As under net/http, the context ends when
	// handler returns: goroutines of the SDK wait for that.
	ctx, cancel := context.WithCancel(context.WithoutCancel(c.Context()))
	defer cancel()

	request, err := http.NewRequestWithContext(ctx, c.Method(), "/", bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Host = string(c.RequestCtx().Host())
	for name, value := range c.Request().Header.All() {
		request.Header.Add(string(name), string(value))
	}
	response := &mcpResponse{header: make(http.Header)}
	handler.ServeHTTP(response, request)
	for name, values := range response.header {
		for _, value := range values {
			c.Response().Header.Add(name, value)
		}
	}
	return c.Status(cmp.Or(response.status, fiber.StatusOK)).Send(response.body.Bytes())
}

// mcpResponse holds the response of the SDK until it is complete.
type mcpResponse struct {
	header http.Header
	body   bytes.Buffer
	status int
}

func (r *mcpResponse) Header() http.Header { return r.header }

// WriteHeader keeps the first status, as net/http does.
func (r *mcpResponse) WriteHeader(status int) { r.status = cmp.Or(r.status, status) }

func (r *mcpResponse) Write(p []byte) (int, error) {
	r.WriteHeader(fiber.StatusOK)
	return r.body.Write(p)
}

// mcpOrigins returns the allowed origins as browsers send them (lower case, no
// default port). It panics on one that is not an origin, also with an empty query
// or fragment, and on one that no browser sends: a port that is empty, outside 1
// to 65535 or with leading zeros, or a host that is not in its ASCII form.
func mcpOrigins(allowed []string) []string {
	origins := make([]string, len(allowed))
	for i, origin := range allowed {
		parsed, err := url.Parse(origin)
		// The scheme and the host must be all there is: no path, user, query or fragment.
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" ||
			!strings.EqualFold(parsed.Scheme+"://"+parsed.Host, origin) || !browserPort(parsed) ||
			strings.ContainsFunc(parsed.Host, func(r rune) bool { return r > unicode.MaxASCII }) {
			panic(fmt.Sprintf("pydanticai: invalid MCP origin %q, want a scheme, a host and an optional port", origin))
		}
		host := parsed.Host
		if port := parsed.Port(); (parsed.Scheme == "http" && port == "80") || (parsed.Scheme == "https" && port == "443") {
			host = strings.TrimSuffix(host, ":"+port)
		}
		origins[i] = strings.ToLower(parsed.Scheme + "://" + host)
	}
	return origins
}

// browserPort reports whether origin has no port or one that browsers send: a
// number from 1 to 65535 without leading zeros.
func browserPort(origin *url.URL) bool {
	port := origin.Port()
	if port == "" {
		return !strings.HasSuffix(origin.Host, ":")
	}
	number, err := strconv.Atoi(port)
	return err == nil && number >= 1 && number <= 65535 && strconv.Itoa(number) == port
}

func mcpOriginAllowed(allowed []string, origin string) bool {
	for _, candidate := range allowed {
		if utils.EqualFold(candidate, origin) {
			return true
		}
	}
	return false
}

// mcpTool returns the handler of the tool, which recovers its own panics: nothing
// else does on this goroutine. It starts no run once request, the context of the
// request, has ended.
func mcpTool[Deps, Output any](
	request context.Context,
	agent *ai.Agent[Deps, Output], cfg MCPConfig[Deps], deps Deps, options []ai.RunOption, shutdown <-chan struct{},
) mcpsdk.ToolHandlerFor[mcpAskInput, any] {
	return func(ctx context.Context, _ *mcpsdk.CallToolRequest, in mcpAskInput) (result *mcpsdk.CallToolResult, out any, err error) {
		defer recoverPanic(func(panicErr error) {
			result, out, err = nil, nil, cfg.failure(panicErr)
		})

		if utils.TrimSpace(in.Question) == "" {
			return nil, nil, errors.New("the question must not be empty")
		}
		if cause := context.Cause(request); cause != nil {
			return nil, nil, cfg.failure(cause)
		}
		run, runErr := runSupervised(ctx, agent, in.Question, options, supervision[Deps]{
			Deps:     deps,
			OnRunEnd: cfg.OnRunEnd,
			Timeout:  oneShotTimeout(cfg.Timeout),
			Shutdown: shutdown,
			Deferred: errMCPDeferred,
		})
		if runErr != nil {
			return nil, nil, cfg.failure(runErr)
		}
		result, out, err = mcpOutput(run.Output)
		if err != nil {
			return nil, nil, cfg.failure(err)
		}
		return result, out, nil
	}
}

// mcpOutput returns text as it is and anything else as JSON text, with
// structured content too when it is an object.
func mcpOutput[Output any](value Output) (*mcpsdk.CallToolResult, any, error) {
	if reflected := reflect.ValueOf(value); reflected.Kind() == reflect.String {
		return mcpText(reflected.String()), nil, nil
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, nil, fmt.Errorf("encode the output of the agent: %w", err)
	}
	result := mcpText(string(encoded))
	if bytes.HasPrefix(encoded, []byte("{")) {
		return result, json.RawMessage(encoded), nil
	}
	return result, nil, nil
}

func mcpText(content string) *mcpsdk.CallToolResult {
	return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: content}}}
}
