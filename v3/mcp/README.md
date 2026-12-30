---
id: mcp
---

# MCP [Beta]

![Release](https://img.shields.io/github/v/tag/gofiber/contrib?filter=*mcp*)
[![Discord](https://img.shields.io/discord/704680098577514527?style=flat&label=%F0%9F%92%AC%20discord&color=00ACD7)](https://gofiber.io/discord)
![Test](https://github.com/gofiber/contrib/workflows/Test%20mcp/badge.svg)

The MCP middleware lets [Model Context Protocol](https://modelcontextprotocol.io) clients, such as AI assistants, list and call the tools of a [Fiber](https://github.com/gofiber/fiber) app. It serves them over MCP's Streamable HTTP transport, and the same tools over stdio for a client that starts the app itself.

The protocol and the transport come from the [official Go SDK](https://github.com/modelcontextprotocol/go-sdk). This package mounts the SDK's HTTP handler in your app and lets you write tools, resources and prompts as Fiber-style handlers. A tool receives a `fiber.Ctx` for the request that carried the call and the client's arguments decoded into a struct, and it returns its result as a struct.

The handler does not authenticate requests. Register it behind a middleware that does; see [Authentication](#authentication).

**Compatible with Fiber v3.**

## Go version support

We only support the latest two versions of Go. Visit [https://go.dev/doc/devel/release](https://go.dev/doc/devel/release) for more information.

## Install

```sh
go get -u github.com/gofiber/fiber/v3
go get -u github.com/gofiber/contrib/v3/mcp
go get -u github.com/modelcontextprotocol/go-sdk
```

The module needs a Fiber release that has `fiber.CopyCtx`, `fiber.IsSameOrigin` and `fiber.NewOriginList`. That is the release after v3.8.0. It also needs a release of the SDK that has the `extensions/skills` package, which is the one after v1.9.1.

## Signatures

```go
func New(config ...Config) *Server

func Tool[In, Out any](s *Server, name, description string, h ToolHandler[In, Out])

type ToolHandler[In, Out any] func(ctx context.Context, c fiber.Ctx, in In) (Out, error)

func AddTool[In, Out any](s *Server, t *gomcp.Tool, h ToolCallHandler[In, Out])

type ToolCallHandler[In, Out any] func(ctx context.Context, c fiber.Ctx, req *gomcp.CallToolRequest, in In) (*gomcp.CallToolResult, Out, error)

func Resource(s *Server, r *gomcp.Resource, h ResourceHandler)

func ResourceTemplate(s *Server, t *gomcp.ResourceTemplate, h ResourceHandler)

type ResourceHandler func(ctx context.Context, c fiber.Ctx, req *gomcp.ReadResourceRequest) (*gomcp.ReadResourceResult, error)

func Prompt(s *Server, p *gomcp.Prompt, h PromptHandler)

type PromptHandler func(ctx context.Context, c fiber.Ctx, req *gomcp.GetPromptRequest) (*gomcp.GetPromptResult, error)

func FromContext(ctx context.Context) (fiber.Ctx, bool)

func (s *Server) Handler() fiber.Handler

func (s *Server) Run(ctx context.Context, app *fiber.App, t gomcp.Transport) error

func (s *Server) MCP() *gomcp.Server
```

`Tool` and the other helpers are package-level functions because Go 1.26 does not allow type parameters on methods. `gomcp` is the SDK's package, and this middleware does not re-export its types. `mcp` is this middleware's package.

## Examples

Import the packages the examples use:

```go
import (
    "context"
    "crypto/sha256"
    "errors"
    "fmt"
    "log"
    "os"
    "time"

    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/basicauth"
    "github.com/gofiber/contrib/v3/mcp"
    "github.com/google/jsonschema-go/jsonschema"
    "github.com/modelcontextprotocol/go-sdk/extensions/skills"
    gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
)
```

Fiber runs handlers in the order you register them. Register any middleware a tool depends on, such as authentication or one that sets a Local, before the MCP route. The examples below do this. If your app already has the MCP route, put the middleware in front of it.

### Serve one tool

```go
type helloIn struct {
    Name string `json:"name"`
}

type helloOut struct {
    Greeting string `json:"greeting"`
}

srv := mcp.New(mcp.Config{Name: "hello-server", Version: "1.0.0"})

mcp.Tool(srv, "hello", "Greets someone", func(_ context.Context, c fiber.Ctx, in helloIn) (helloOut, error) {
    return helloOut{Greeting: "Hello, " + in.Name + "!"}, nil
})

app := fiber.New()
app.All("/mcp", srv.Handler())
```

The JSON field tags of `In` define the tool's input schema, and those of `Out` define its output schema, which the client shows to the model. If a client sends arguments that don't match the schema, it gets a failed tool result and the handler never runs. An error the handler returns is sent the same way. MCP reports a failed call in the result, so the HTTP status stays 200. If a tool panics, the client gets a failed tool result that says only that the tool panicked. The panic is logged with its stack trace, as the recover middleware does for a handler.

### A tool that reads what an earlier middleware set

```go
app := fiber.New()

app.Use(func(c fiber.Ctx) error {
    c.Locals("user", "alice")
    return c.Next()
})

mcp.Tool(srv, "whoami", "Names the caller", func(_ context.Context, c fiber.Ctx, _ struct{}) (helloOut, error) {
    user, ok := c.Locals("user").(string)
    if !ok {
        return helloOut{}, errors.New("no user")
    }
    return helloOut{Greeting: user}, nil
})

app.All("/mcp", srv.Handler()) // after the middleware, which runs first
```

The `fiber.Ctx` a tool receives belongs to the call. The middleware builds it from a copy of the request, made with [`fiber.CopyCtx`](https://docs.gofiber.io/next/api/fiber#copyctx) when the request reaches the MCP handler. It has the request's method, path, headers, IP and Locals, and `c.Context()` returns the values of the request's context.

The copy is needed because the SDK can stream its response while a call is still running, for example when a long call's stream gets keep-alive comments. When that happens, the MCP handler returns and the middleware in front of it carry on with the request's own context while the tool reads its copy.

Because `c` is a copy:

- Anything a tool writes to `c` reaches no response.
- The route's params are not set.
- A Local holds the request's own value, except for a string, which is copied. The middleware that stored a value may change or release it once the response starts streaming.
- `session.FromContext(c)` returns `nil`: Fiber's session middleware gives a copy no session, and a `*session.Session` stored in a Local is left out too. Have a middleware registered after it store the values your tools need in Locals.
- A value a tool stores in a Local is not closed when the tool returns. A request's Locals are closed when the request ends, so close what you store on `c` yourself.
- `c` is valid only until the tool returns. Don't keep it.

A tool's first parameter is the call's context. Its values are not the call's: in a session, they are those of the request that opened the session, so read what a middleware set from `c`. The context is canceled when the client abandons the call, so a long-running tool can stop early:

```go
mcp.Tool(srv, "slow", "Does slow work", func(ctx context.Context, c fiber.Ctx, _ struct{}) (helloOut, error) {
    select {
    case <-ctx.Done():
        return helloOut{}, ctx.Err()
    case <-time.After(10 * time.Second):
        return helloOut{Greeting: "done"}, nil
    }
})
```

How a client abandons a call depends on its protocol revision; see [Clients with and without sessions](#clients-with-and-without-sessions).

### A tool with the SDK's definition, request and result

`Tool` takes a name and a description, and its handler returns a struct. `AddTool` takes the SDK's tool definition, and its handler also receives the SDK's request and may return the SDK's result. Use it when a tool needs any of these:

- A definition that says more: a title, annotations, or a schema you wrote yourself.
- The request: the client's answers to input requests, the token to report progress under, or the call's session.
- A result that carries content such as text or images, or a failure the tool reports itself.

```go
mcp.AddTool(srv, &gomcp.Tool{Name: "whoami", Title: "Who am I", Annotations: &gomcp.ToolAnnotations{ReadOnlyHint: true}},
    func(_ context.Context, c fiber.Ctx, _ *gomcp.CallToolRequest, _ struct{}) (*gomcp.CallToolResult, helloOut, error) {
        return nil, helloOut{Greeting: c.IP()}, nil
    })
```

A nil result leaves the result to `Out`, as with `Tool`. Everything said above about a tool's `fiber.Ctx`, its context, its errors and its panics holds for these tools too.

A long-running tool can tell the client how far it is:

```go
mcp.AddTool(srv, &gomcp.Tool{Name: "import"},
    func(ctx context.Context, _ fiber.Ctx, req *gomcp.CallToolRequest, _ struct{}) (*gomcp.CallToolResult, helloOut, error) {
        for step := 1; step <= 3; step++ {
            // ... one step of the work ...
            progress := &gomcp.ProgressNotificationParams{ProgressToken: req.Params.GetProgressToken(), Progress: float64(step), Total: 3}
            _ = req.Session.NotifyProgress(ctx, progress) // a client that takes no progress still gets the result
        }
        return nil, helloOut{Greeting: "imported"}, nil
    })
```

The notification travels on the stream of the call's own response. A response sent in one piece, as with `Transport.JSONResponse`, has no stream, and `NotifyProgress` then returns an error unless the client is in a session.

A tool can also ask the client for input, such as a question for the user, by returning input requests instead of a result. The client answers and calls the tool again, so the handler runs once to ask and once more with the answers:

```go
mcp.AddTool(srv, &gomcp.Tool{Name: "greet"},
    func(_ context.Context, _ fiber.Ctx, req *gomcp.CallToolRequest, _ struct{}) (*gomcp.CallToolResult, helloOut, error) {
        answer, answered := req.Params.InputResponses["name"].(*gomcp.ElicitResult)
        if !answered {
            ask := &gomcp.ElicitParams{
                Message: "What is your name?",
                RequestedSchema: &jsonschema.Schema{
                    Type:       "object",
                    Properties: map[string]*jsonschema.Schema{"name": {Type: "string"}},
                },
            }
            return &gomcp.CallToolResult{InputRequests: gomcp.InputRequestMap{"name": ask}}, helloOut{}, nil
        }
        name, ok := answer.Content["name"].(string)
        if !ok {
            return nil, helloOut{}, errors.New("no name")
        }
        return nil, helloOut{Greeting: "Hello, " + name + "!"}, nil
    })
```

The SDK describes schemas with the `jsonschema` package. Return input requests rather than calling `req.Session.Elicit`: the SDK refuses that call, and the session's other requests to the client, while it serves a client on revision `2026-07-28` or later. Input requests work for older clients too, as long as they have a session; see [What each kind of client gets](#what-each-kind-of-client-gets).

### Resources and prompts

`Resource`, `ResourceTemplate` and `Prompt` register a resource, the resources that match a URI template, and a prompt. Each takes the SDK's own definition type. Their handlers receive the same kind of `fiber.Ctx` as a tool, along with the SDK's request, and return the SDK's result:

```go
mcp.Resource(srv, &gomcp.Resource{URI: "app://profile", Name: "profile"},
    func(_ context.Context, c fiber.Ctx, req *gomcp.ReadResourceRequest) (*gomcp.ReadResourceResult, error) {
        user, ok := c.Locals("user").(string)
        if !ok {
            return nil, errors.New("no user")
        }
        return &gomcp.ReadResourceResult{Contents: []*gomcp.ResourceContents{{URI: req.Params.URI, Text: user}}}, nil
    })

mcp.Prompt(srv, &gomcp.Prompt{Name: "greet"},
    func(_ context.Context, c fiber.Ctx, _ *gomcp.GetPromptRequest) (*gomcp.GetPromptResult, error) {
        text := "Greet the user at " + c.IP()
        return &gomcp.GetPromptResult{Messages: []*gomcp.PromptMessage{{Role: "user", Content: &gomcp.TextContent{Text: text}}}}, nil
    })
```

If such a handler returns an error, the client's request fails with that error. If it panics, the panic is logged with its stack trace and the client is told only that the handler panicked.

### Clients with and without sessions

MCP clients come in two kinds, and every request says which revision of the protocol its client speaks:

- A client on revision `2026-07-28` or later has no session. Each request stands on its own, so any instance of your app can answer it. To abandon a call, the client closes the request.
- A client on an older revision opens a session with its first request and sends the session's ID in the `Mcp-Session-Id` header of later ones. The server keeps the session in memory and can send the client messages on a stream the client holds open. To abandon a call, the client sends a message.

One mount serves both kinds with no configuration. A request on a revision without sessions is answered without one, and a client on an older revision gets a session.

The server closes a session that has received no request for `Transport.SessionTimeout` (five minutes by default), which also ends its stream. If the client later sends a request in that session, it gets a 404 and opens a new session, as the protocol requires. Only POST requests count as activity. A client that only listens on its stream keeps its session alive with pings. A negative value disables the timeout: an idle session stays until the client deletes it, so a client that leaves without deleting its session leaves it behind.

```go
srv := mcp.New(mcp.Config{Transport: gomcp.StreamableHTTPOptions{SessionTimeout: time.Hour}})
```

When a stream has carried nothing for `Transport.StreamKeepAlive` (30 seconds by default), the server writes a comment on it, which clients ignore. This keeps proxies from closing an idle stream. It is also how the server learns that a client has gone, because fasthttp notices a disconnected client only when a write to it fails. Within a few keep-alive intervals, the failed write:

- ends the stream of a session whose client left without deleting it,
- ends a stream that a client resumed, with a `Transport.EventStore`, and left again, so that the client can resume it once more, and
- cancels the context of the tools that a client on a revision without sessions was waiting for.

A response sent in one piece, as with `Transport.JSONResponse`, has no such write, so a disconnected client goes unnoticed until the tool returns. Bound a long tool's work yourself, for example with `context.WithTimeout`.

A graceful shutdown of the app, such as `app.ShutdownWithTimeout`, waits for running calls and does not cancel their contexts, like net/http's `Shutdown`. A tool that may wait for long should also wait on `c.App().ShutdownSignal()`, or the shutdown runs into its timeout.

A call holds the request that carried it until its tool returns, because the tool's `fiber.Ctx` reads the request's Locals, which are closed when the request ends. This matters to a server with a `Transport.EventStore`, where a tool can have the SDK close its response's stream with `CloseSSEStream` so that the client comes back for the result later: the stream's events stop, but the response and its connection stay until the tool returns.

Sessions live in the memory of one instance. If your load balancer does not send a client's requests to the instance that holds its session, turn sessions off:

```go
srv := mcp.New(mcp.Config{Transport: gomcp.StreamableHTTPOptions{Stateless: true}})
```

A stateless server also answers clients on older revisions without a session. It neither reads nor sets the `Mcp-Session-Id` header, and it answers GET and DELETE with 405. Those clients then have no stream for the server to send messages on. The message such a client sends to abandon a call arrives in a separate request and never reaches the call, so the tool's context is not canceled.

### The SDK's server and options

`Config.Options` holds the SDK's options for the server that `New` builds: its instructions, the size of a page of a list, a logger, and the handlers of completions and of resource subscriptions. `Config.Transport` holds the SDK's transport options. Both are passed to the SDK unchanged, except for the transport options described above:

```go
srv := mcp.New(mcp.Config{
    Name: "hello-server",
    Options: gomcp.ServerOptions{
        Instructions: "Greets people.",
        PageSize:     50,
        CompletionHandler: func(ctx context.Context, _ *gomcp.CompleteRequest) (*gomcp.CompleteResult, error) {
            c, ok := mcp.FromContext(ctx)
            if !ok {
                return nil, mcp.ErrNoContext
            }
            user, ok := c.Locals("user").(string)
            if !ok {
                return nil, errors.New("no user")
            }
            return &gomcp.CompleteResult{Completion: gomcp.CompletionResultDetails{Values: []string{user}}}, nil
        },
    },
    Transport: gomcp.StreamableHTTPOptions{MaxRequestBodyBytes: 1 << 20},
})
```

The handler applies `MaxRequestBodyBytes` itself, before the SDK does, and answers a larger body with 413. In an app that sets `StreamRequestBody`, no more of the body than that limit is read into memory, however large the app's `BodyLimit` is. A smaller `BodyLimit` still applies.

A handler in `Options` is the SDK's, so it gets no `fiber.Ctx` as a parameter. It gets its call's `fiber.Ctx` by passing the context it was given to `FromContext`, as the completion handler above does. The same goes for anything you register on the SDK's server, which `MCP` returns: a handler for another kind of request, or an SDK middleware. An SDK middleware gets a context for each request it runs for, as long as you add it before the app starts, and may read that context until it returns.

`FromContext` has no context in two cases:

- The call came over another transport that you connected yourself through `MCP`. The helpers answer such a call with `ErrNoContext`. Serve the transport with `Run` to give its calls a context; see [Stdio and other transports](#stdio-and-other-transports).
- The message is a notification. The SDK handles a notification after it has answered the request that carried it.

A panic in a handler registered on the SDK's server is handled like a panic in one registered with `Tool`.

To serve a server you built yourself, for example one that another transport serves too, set `Config.Server`. `Tool` and the other helpers register on it, and `Name`, `Version` and `Options` are not used:

```go
own := gomcp.NewServer(&gomcp.Implementation{Name: "hello-server", Version: "1.0.0"}, nil)
srv := mcp.New(mcp.Config{Server: own})
```

### What each kind of client gets

The server can send a client more than the answer to a call. What arrives depends on how the client is served; see [Clients with and without sessions](#clients-with-and-without-sessions) for the three kinds.

| | Older client in a session | Older client, `Stateless` server | Client on `2026-07-28` or later |
| :-- | :-- | :-- | :-- |
| Progress of a call | Yes | Yes | Yes |
| Completions and lists in pages | Yes | Yes | Yes |
| Input requests a tool returns | Yes | No, the call fails | Yes |
| Updates of a resource it subscribed to | Yes | No | Yes |
| Changes to the lists of tools, resources and prompts | Yes | No | Yes |

An older client of a stateless server holds no stream open, so the server has no way to reach it outside a call. The other two do: an older client in a session on its session's stream, and a newer client on a request it sends to listen.

To publish a change to a resource, set `Options.SubscribeHandler` and `Options.UnsubscribeHandler`, which make the server offer subscriptions, and call `srv.MCP().ResourceUpdated`. Adding or removing a tool, resource or prompt while the app runs tells the clients by itself. Both reach only the clients of this instance of the app.

See the SDK's documentation for everything else.

### Skills

The SDK's `skills` package serves skills, which are instructions and files a client can discover and load, under the [Skills extension](https://github.com/modelcontextprotocol/ext-skills/blob/main/specification/beta/skills.mdx) of MCP. That extension is a beta specification. The package registers on the SDK's server, so its skills are served through this handler to every kind of client.

Declare the extension in the server's capabilities, serve each file of a skill as a resource, and register the catalog:

```go
capabilities := &gomcp.ServerCapabilities{}
capabilities.AddExtension(skills.ExtensionID, nil)
srv := mcp.New(mcp.Config{Options: gomcp.ServerOptions{Capabilities: capabilities}})

const uri = "skill://greeting/SKILL.md"
const content = "---\nname: greeting\ndescription: Greet the user.\n---\n# Greeting\nSay hello to the user.\n"

mcp.Resource(srv, &gomcp.Resource{URI: uri, Name: "greeting", MIMEType: "text/markdown"},
    func(_ context.Context, _ fiber.Ctx, req *gomcp.ReadResourceRequest) (*gomcp.ReadResourceResult, error) {
        file := &gomcp.ResourceContents{URI: req.Params.URI, MIMEType: "text/markdown", Text: content}
        return &gomcp.ReadResourceResult{Contents: []*gomcp.ResourceContents{file}}, nil
    })

entry := &skills.Skill{
    URI:         uri,
    Frontmatter: skills.Frontmatter{"name": "greeting", "description": "Greet the user."},
    Resources: skills.StaticResources(&skills.Resource{
        URI: uri, Digest: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(content))), Size: int64(len(content)),
    }),
}
if err := skills.Add(srv.MCP(), []*skills.Skill{entry}, nil); err != nil {
    log.Fatal(err)
}
```

A client lists the catalog, reads a skill's files as resources and checks them against the digests the catalog gives.

For a catalog that depends on the request, such as each user's own skills, register handlers with `skills.AddHandlers`. They are the SDK's handlers, so they get the request's `fiber.Ctx` from `FromContext`:

```go
err := skills.AddHandlers(srv.MCP(), &skills.Handlers{
    List: func(ctx context.Context, _ *skills.ListSkillsRequest) (*skills.ListSkillsResult, error) {
        c, ok := mcp.FromContext(ctx)
        if !ok {
            return nil, mcp.ErrNoContext
        }
        return &skills.ListSkillsResult{Skills: skillsOf(c.Locals("user"))}, nil // skillsOf is yours
    },
    Get: func(ctx context.Context, req *skills.GetSkillRequest) (*skills.GetSkillResult, error) {
        c, ok := mcp.FromContext(ctx)
        if !ok {
            return nil, mcp.ErrNoContext
        }
        for _, skill := range skillsOf(c.Locals("user")) {
            if skill.URI == req.Params.URI {
                return &skills.GetSkillResult{Skill: skill}, nil
            }
        }
        return nil, nil // a skill the user does not have is unknown to them
    },
}, nil)
```

These handlers decide what `skills/list` and `skills/get` answer, not who reads a skill's files. A resource registered with `Resource` is listed to every client, and any client that names its URI reads it. Serve the files of skills that are not everyone's with `ResourceTemplate`, which lists no file, and have its handler refuse the file of a skill the request's user does not have:

```go
mcp.ResourceTemplate(srv, &gomcp.ResourceTemplate{URITemplate: "skill://{name}/SKILL.md", Name: "skills"},
    func(_ context.Context, c fiber.Ctx, req *gomcp.ReadResourceRequest) (*gomcp.ReadResourceResult, error) {
        for _, skill := range skillsOf(c.Locals("user")) {
            if skill.URI == req.Params.URI {
                file := &gomcp.ResourceContents{URI: req.Params.URI, MIMEType: "text/markdown", Text: contentOf(skill)} // contentOf is yours
                return &gomcp.ReadResourceResult{Contents: []*gomcp.ResourceContents{file}}, nil
            }
        }
        return nil, gomcp.ResourceNotFoundError(req.Params.URI)
    })
```

See the SDK's documentation of the package for directories, pagination and limits.

### Stdio and other transports

`Handler` serves the Streamable HTTP transport. `Run` serves the same server over a transport that carries no HTTP requests, such as the SDK's `StdioTransport`, which a client speaks with a server it starts as a subprocess:

```go
func main() {
    app := fiber.New()
    srv := mcp.New(mcp.Config{Name: "hello-server", Version: "1.0.0"})
    mcp.Tool(srv, "hello", "Greets someone", func(_ context.Context, c fiber.Ctx, in helloIn) (helloOut, error) {
        return helloOut{Greeting: "Hello, " + in.Name + "!"}, nil
    })

    if len(os.Args) > 1 && os.Args[1] == "stdio" {
        if err := srv.Run(context.Background(), app, &gomcp.StdioTransport{}); err != nil {
            log.Fatal(err)
        }
        return // the client closed the connection
    }
    app.All("/mcp", srv.Handler())
    log.Fatal(app.Listen(":3000"))
}
```

`Run` takes the place of the SDK's own `Server.Run`. It returns when the client closes the connection or the context is canceled. Canceling the context does not cancel a call that is running: `Run` returns once that call has.

The tools, resources and prompts you registered answer a call over `Run` as they answer one over HTTP. No request carried the call, so the `fiber.Ctx` a handler gets holds none:

- It has no headers and no Locals, because no middleware of the app ran. A tool that reads the user that the authentication stored in a Local finds nothing there.
- `c.App()` is the app you passed to `Run`, and `c.Context()` has the values of the context you passed.
- Each call has a `fiber.Ctx` of its own, as over HTTP.

Nothing authenticates a call over stdio: the client is the process that started your app. Decide in each tool what a caller without a user may do.

Stdio carries the protocol on the standard output, so nothing else may write there. Fiber's logger writes to the standard error. Its startup message goes to the standard output, so an app that listens for HTTP and serves stdio in one process must turn it off with `ListenConfig.DisableStartupMessage`.

A client over `Run` holds its connection open, so the server can reach it at any time, as it can an older client in a session: the progress of a call, a tool's input requests and changes to the lists all arrive.

### Authentication

```go
app := fiber.New()

app.Use(basicauth.New(basicauth.Config{
    Authorizer: func(user, pass string, c fiber.Ctx) bool {
        return user == "alice" && pass == "secret"
    },
}))

app.All("/mcp", srv.Handler()) // after the authentication, which runs first
```

The handler answers every request that reaches it, so register authentication before the MCP route. A route registered before the authentication middleware serves requests that never pass through it. Any middleware that authenticates a request works, such as `keyauth` or a session middleware. The client then sends its credential with every request.

Authentication alone does not tie a session to a user. Any client that passes authentication and knows a session's `Mcp-Session-Id`, for instance from a log, can send requests in that session and read its stream. To prevent this, set `SessionOwner` to a function that returns who a request is from. A session then belongs to whoever opened it, and a request in it from anyone else is refused with 403:

```go
srv := mcp.New(mcp.Config{
    SessionOwner: func(c fiber.Ctx) string {
        return basicauth.UsernameFromContext(c)
    },
})
```

An empty string is an owner like any other: all callers it is returned for, such as anonymous ones, can use each other's sessions.

The SDK has its own bearer authentication, which you mount with the [adaptor](https://docs.gofiber.io/next/middleware/adaptor) middleware. It also ties a session to its user, and it answers a request without a token the way OAuth expects a resource server to.

You write the verifier. It must reject every token it does not know by returning an error that is `auth.ErrInvalidToken`. If it doesn't, anyone with any token gets in.

`auth.ProtectedResourceMetadataHandler` serves the metadata that tells a client where the authorization server is. The answer to a request without a token points to it. Register it before the authentication, because clients read it without a token:

```go
import (
    "net/http"

    "github.com/gofiber/fiber/v3/middleware/adaptor"
    "github.com/modelcontextprotocol/go-sdk/auth"
    "github.com/modelcontextprotocol/go-sdk/oauthex"
)

verify := func(ctx context.Context, token string, r *http.Request) (*auth.TokenInfo, error) {
    // lookupToken is yours: it returns the user and the expiry of a token you issued.
    user, expires, ok := lookupToken(ctx, token)
    if !ok {
        return nil, auth.ErrInvalidToken // any other token is refused with 401
    }
    return &auth.TokenInfo{UserID: user, Expiration: expires}, nil // UserID names the user a session is tied to
}

const metadataURL = "https://api.example.com/.well-known/oauth-protected-resource"
metadata := &oauthex.ProtectedResourceMetadata{
    Resource:             "https://api.example.com/mcp",
    AuthorizationServers: []string{"https://auth.example.com"},
}
app.All("/.well-known/oauth-protected-resource", adaptor.HTTPHandler(auth.ProtectedResourceMetadataHandler(metadata)))

app.Use(adaptor.HTTPMiddleware(auth.RequireBearerToken(verify, &auth.RequireBearerTokenOptions{ResourceMetadataURL: metadataURL})))
app.All("/mcp", srv.Handler())
```

Each session holds memory until it is deleted or times out. On an endpoint open to untrusted clients, also register the [limiter](https://docs.gofiber.io/next/middleware/limiter) middleware before the MCP route.

### Requests from a browser

A browser's `Origin` header names the origin of the page a request comes from. A page of another site must not be able to drive an MCP server that the user's browser can reach. The handler therefore refuses, with 403, a request whose `Origin` differs from the scheme, host and port the request was sent to. It compares them the way the [csrf](https://docs.gofiber.io/next/middleware/csrf) middleware does. A request without an `Origin` header, which is how clients other than browsers send theirs, is served.

Behind a proxy that terminates TLS, a request from a page loaded over HTTPS reaches the app over HTTP, so the schemes differ. Either enable `TrustProxy` so the app knows the original scheme, or list the origin.

To accept requests from the pages of another origin, list it:

```go
srv := mcp.New(mcp.Config{AllowedOrigins: []string{"https://app.example.com"}})
```

Entries are read the way the [cors](https://docs.gofiber.io/next/middleware/cors) middleware reads its `AllowOrigins`:

- Write an origin as a browser sends it, without the default port of its scheme. `New` panics on an entry that has that port, such as `"https://app.example.com:443"`, or a port written with leading zeros, because no request would match it.
- An entry can cover the subdomains of a host, as in `"https://*.example.com"`.
- An entry can be the origin of an app's own pages, such as `"tauri://localhost"`.
- `"*"` allows every origin.

Before it sends the request itself, a browser sends an OPTIONS request to ask whether the page may. This handler does not answer that request. For pages of another origin, register the [cors](https://docs.gofiber.io/next/middleware/cors) middleware before the MCP route with the same origins.

This check does not stop DNS rebinding, where a page points its own host name at the server's address: the `Origin` and `Host` headers then both name the page's host, and match. On a loopback address the SDK refuses such a request, because its `Host` header names another machine. For a server on any other address, such as one on a local network, register the [hostauthorization](https://docs.gofiber.io/next/middleware/hostauthorization) middleware before the MCP route and list the hosts the server answers to.

## Config

| Property | Type | Description | Default |
| :------- | :--- | :---------- | :------ |
| Server | `*gomcp.Server` | An SDK server for the handler to serve. Set it when the app builds the server itself. | A server named `Name` at version `Version`, with `Options` |
| Name | `string` | The server's name, as MCP clients show it. Ignored when `Server` is set. | `"fiber-mcp"` |
| Version | `string` | The server's version. Ignored when `Server` is set. | `fiber.Version` |
| Options | `gomcp.ServerOptions` | The SDK's options for the server `New` builds, such as instructions, the page size of lists, and the handlers of completions and resource subscriptions. Ignored when `Server` is set. | The SDK's defaults |
| Transport | `gomcp.StreamableHTTPOptions` | The SDK's transport options. `Stateless` turns sessions off. A zero `SessionTimeout` means five minutes, and a negative one keeps idle sessions. A zero `StreamKeepAlive` means 30 seconds, and a negative one writes no keep-alive comments. `PropagateRequestCancellation` is always on for requests on a revision without sessions. | See below |
| AllowedOrigins | `[]string` | Origins a request may name in its `Origin` header, in addition to the origin the request was sent to. An entry can cover the subdomains of a host, as in `"https://*.example.com"`, and `"*"` allows every origin. | `nil` |
| SessionOwner | `func(fiber.Ctx) string` | Returns who a request is from. When set, a session belongs to whoever opened it, and a request in it from anyone else is refused with 403. | `nil` |

## Default Config

```go
var ConfigDefault = Config{
    Name:    "fiber-mcp",
    Version: fiber.Version,
    Transport: gomcp.StreamableHTTPOptions{
        SessionTimeout:  5 * time.Minute,
        StreamKeepAlive: 30 * time.Second,
    },
}
```
