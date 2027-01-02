---
id: websocket
---

# Websocket

![Release](https://img.shields.io/github/v/tag/gofiber/contrib?filter=*websocket*)
[![Discord](https://img.shields.io/discord/704680098577514527?style=flat&label=%F0%9F%92%AC%20discord&color=00ACD7)](https://gofiber.io/discord)
![Test](https://github.com/gofiber/contrib/workflows/Test%20websocket/badge.svg)

Based on [`github.com/valyala/fasthttp/websocket`](https://github.com/valyala/fasthttp/tree/master/websocket) for [Fiber](https://github.com/gofiber/fiber) with available `fiber.Ctx` methods like [Locals](https://docs.gofiber.io/api/ctx#locals), [Params](https://docs.gofiber.io/api/ctx#params), [Query](https://docs.gofiber.io/api/ctx#query) and [Cookies](https://docs.gofiber.io/api/ctx#cookies).

For a plain WebSocket event-bus helper, use the [`event`](./event/README.md) subpackage. It keeps ordinary WebSocket wire compatibility and is separate from the Socket.IO protocol implementation in `github.com/gofiber/contrib/v3/socketio`.


**Compatible with Fiber v3.**

## Go version support

We only support the latest two versions of Go. Visit [https://go.dev/doc/devel/release](https://go.dev/doc/devel/release) for more information.

## Install

```sh
go get -u github.com/gofiber/fiber/v3
go get -u github.com/gofiber/contrib/v3/websocket
```

## Signatures
```go
func New(handler func(*websocket.Conn), config ...websocket.Config) fiber.Handler {
```

## Config

| Property            | Type                         | Description                                                                                                                   | Default                |
|:--------------------|:-----------------------------|:------------------------------------------------------------------------------------------------------------------------------|:-----------------------|
| Next                | `func(fiber.Ctx) bool`       | Defines a function to skip this middleware when it returns true.                                                              | `nil`                  |
| HandshakeTimeout    | `time.Duration`              | Bounds sending the 101 response, which fasthttp writes once the handler chain returns. The server's `WriteTimeout`, when set, applies instead. | `0` (No timeout)       |
| Subprotocols        | `[]string`                   | Subprotocols this server supports, in order of preference. The first entry the client also offers is negotiated.               | `nil`                  |
| Origins             | `[]string`                   | Allowed Origins based on the Origin header, compared case-insensitively. If empty, everything is allowed.                     | `nil`                  |
| AllowEmptyOrigin    | `bool`                       | Allows connections without an Origin header when Origins is configured. Useful for non-browser clients.                       | `false`                |
| ReadBufferSize      | `int`                        | Deprecated: has no effect, the connection sizes its own buffers.                                                              | `0`                    |
| WriteBufferSize     | `int`                        | Deprecated: has no effect, the connection sizes its own buffers.                                                              | `0`                    |
| WriteBufferPool     | `websocket.BufferPool`       | Deprecated: has no effect, write buffers are pooled by the connection.                                                        | `nil`                  |
| EnableCompression   | `bool`                       | Negotiates per-message compression (RFC 7692) without context takeover when the client offers it. Messages below 512 bytes are sent uncompressed. | `false`                |
| RecoverHandler      | `func(*websocket.Conn)`      | RecoverHandler is a panic handler function that recovers from panics.                                                         | `defaultRecover`       |

## Example

```go
package main

import (
    "log"

    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/contrib/v3/websocket"
)

func main() {
    app := fiber.New()

    app.Use("/ws", func(c fiber.Ctx) error {
        // IsWebSocketUpgrade returns true if the client
        // requested upgrade to the WebSocket protocol.
        if websocket.IsWebSocketUpgrade(c) {
            c.Locals("allowed", true)
        }
        return c.Next() // websocket.New answers any other request with 426
    })

    app.Get("/ws/:id", websocket.New(func(c *websocket.Conn) {
        // Returning alone leaves the socket open
        defer c.Close()

        // c.Locals is added to the *websocket.Conn
        log.Println(c.Locals("allowed"))  // true
        log.Println(c.Params("id"))       // 123
        log.Println(c.Query("v"))         // 1.0
        log.Println(c.Cookies("session")) // ""

        // websocket.Conn has the methods of https://pkg.go.dev/github.com/gorilla/websocket#Conn
        var (
            mt  int
            msg []byte
            err error
        )
        for {
            if mt, msg, err = c.ReadMessage(); err != nil {
                log.Println("read:", err)
                break
            }
            log.Printf("recv: %s", msg)

            if err = c.WriteMessage(mt, msg); err != nil {
                log.Println("write:", err)
                break
            }
        }

    }))

    log.Fatal(app.Listen(":3000"))
    // Access the websocket server: ws://localhost:3000/ws/123?v=1.0
    // https://www.websocket.org/echo.html
}

```

## Handshake rejections

A request that carries neither an `Upgrade` header nor an `upgrade` token in
`Connection` never asked to switch protocols and is answered with `426 Upgrade Required`:
the handler sets `Upgrade: websocket` and returns `fiber.ErrUpgradeRequired` itself.

A request that *does* ask to upgrade but whose handshake is rejected is returned as a
`*websocket.UpgradeError`. It wraps a `*fiber.Error` carrying the status RFC 6455
defines for that failure, so it reaches the app's `ErrorHandler` like any other error
and takes its body and format from there; match it with `errors.As`, not a type
assertion:

| Reason                                                     | Status                    |
|:-----------------------------------------------------------|:--------------------------|
| Origin not in `Origins` (RFC 6455 section 4.2.2)            | `403 Forbidden`           |
| Only one of the `Upgrade`/`Connection` signals, `Connection: close`, HTTP/1.0, a request body, an unsupported version, a missing, repeated or malformed `Sec-WebSocket-Key` or `Sec-WebSocket-Version`, or a malformed `Sec-WebSocket-Protocol` or `Sec-WebSocket-Extensions` | `400 Bad Request` |
| Request method is not `GET`                                 | `405 Method Not Allowed`  |
| Earlier middleware set `Sec-WebSocket-Extensions` on the response (application extensions are unsupported), or a `Sec-WebSocket-Protocol` that is not one token | `500 Internal Server Error` |

Rejected handshakes also carry `Sec-WebSocket-Version: 13` so a client that asked for
another version learns which one the server speaks (RFC 6455 section 4.4). Headers set
by earlier middleware are left in place.

The `Err` field of the `*websocket.UpgradeError` holds why the handshake was refused,
usually the error from the library's `Accept`, such as `websocket: origin not allowed`, and its
`StatusCode()` method returns the status. `Error()` returns only the status text, so
the reason reaches the client only if the `ErrorHandler` sends it. To log it:

```go
app := fiber.New(fiber.Config{
    ErrorHandler: func(c fiber.Ctx, err error) error {
        var upgradeErr *websocket.UpgradeError
        if errors.As(err, &upgradeErr) {
            log.Printf("websocket upgrade refused (%d): %v", upgradeErr.StatusCode(), upgradeErr.Err)
        }
        return fiber.DefaultErrorHandler(c, err)
    },
})
```

`websocket.NewUpgradeError(status, reason)` builds one, for example to test an
`ErrorHandler` without a handshake. A zero status means none, and the error is then
answered with `500 Internal Server Error`.

## Reads and writes

`c.ReadMessage()` returns a buffer the caller owns. Without a read limit the library reads the
message whole and `ReadMessage` returns an exact-size copy. With one, it reads messages up to
64 KiB into a pooled buffer and returns an exact-size copy, and a larger message comes back in
its own buffer. Bound message size with `SetReadLimit`: `ReadMessage`, `ReadJSON` and
`NextReader` apply it to the message as read, so with `EnableCompression` it bounds what a
compressed message inflates to, not only the bytes on the wire. For zero-copy reads use
`NextReader` with your own buffer.

The upgrade runs through the library's `Accept`. fasthttp still sends the 101, so middleware
running after `c.Next()` sees the status and headers and can add its own. If it replaces the
status, the client is refused: the handler does not run, and the connection is closed after the
response. `c.NetConn()` returns the socket. Reads fail after `Close`, also for messages that had
already arrived.

A read error is final, so leave the read loop on any error but a JSON decode error: a loop that
goes on ends in a panic.

## Compared to versions based on `github.com/fasthttp/websocket`

`*websocket.Conn` keeps the methods of gorilla's connection, emulated on the library's
context-based API, with these differences:

- `c.Conn` is no longer a `*github.com/fasthttp/websocket.Conn`, and `WritePreparedMessage`
  is gone. `JoinMessages` takes any value with a `NextReader` method, so `c.Conn` and `c`
  both work.
- Errors come from `github.com/valyala/fasthttp/websocket`: a peer's Close frame is its
  `CloseError`, which `IsCloseError` and `IsUnexpectedCloseError` understand.
  `errors.As` with `*github.com/fasthttp/websocket.CloseError` and comparisons with that
  package's `ErrCloseSent` or `ErrReadLimit` no longer match; use this package's.
  `UpgradeError.Err` is the library's error rather than a `HandshakeError`.
- A connection the peer resets fails reads and writes with a `CloseError` of code 1006 instead
  of the `*net.OpError`: `errors.Is` with `syscall.ECONNRESET` no longer matches, and
  `IsUnexpectedCloseError` is true for it.
- A text message that is not valid UTF-8 closes the connection with code 1007. Before, it was
  returned as it came.
- The library answers every ping and the peer's Close frame itself. A ping handler cannot
  withhold the Pong. A close handler runs after the reply, so it cannot change it or send
  anything else: `WriteControl` returns nil there, and other writes fail with `ErrCloseSent`. It
  also runs for the Close frame the library sends after a protocol error by the peer, which then
  fails the read with that `CloseError`. An error a ping or pong handler returns ends the read,
  as before, and also closes the connection.
- `WriteControl` sends a Ping from its own goroutine and returns without its write error. The
  Ping carries the library's payload rather than the one given, and is skipped while an
  earlier one waits for its Pong, at most until the earlier Ping's deadline
  (`WriteMessage` uses the write deadline). The library only sees a Pong while a read is in
  progress, so a handler that pings but never reads sends the next Ping only once that
  deadline has passed, and none after a Ping without one. A Pong written outside a ping
  handler is skipped as well, so use a Ping as a heartbeat.
- A Close frame without a status is sent as a normal closure, and one with a code RFC 6455
  section 7.4 does not allow on the wire is refused. `WriteControl` still returns once the frame
  is out; `Close` then gives the peer up to 100 ms to reply before it closes the socket. Until
  the reply arrives the library reads on its own between your reads, and with a read limit also
  within the message a read has begun: data messages that arrive meanwhile can be discarded, and
  pings and pongs do not reach the handlers. The deadline given to `WriteControl` also bounds the
  wait for the reply, and the connection is closed when it passes.
- A ping whose Pong cannot be sent within five seconds, because a write is blocked, closes the
  connection. Before, that Pong was skipped.
- A panic in a ping, pong or close handler reaches `RecoverHandler` once the connection is
  closed, so the default one cannot send its message.
- `NextWriter` takes text and binary messages only. Send a control message with `WriteControl` or
  `WriteMessage`.
- `NextReader` also returns a message that is over the read limit; reading past the limit fails.
- `EnableWriteCompression` and `SetCompressionLevel` have no effect.
- A read or write that runs past its deadline closes the connection, and so does a write
  started after its deadline. A read after the read deadline fails even when the message has
  already arrived.
- Writes of pipelined replies are no longer coalesced into fewer socket writes, and
  `c.NetConn()` returns the socket rather than a wrapper with an `UnsafeConn` method.
- The handshake is checked more strictly; the `400` row above lists what is refused. A request
  with several defects can get a different status than before, as the origin is checked after
  the handshake headers.
- Empty and repeated `Subprotocols` entries are dropped, and `New` panics on one that is not an
  HTTP token. A Sec-WebSocket-Protocol set on the response by earlier middleware must be one
  subprotocol, and is only kept when the client offered it.
- A refused handshake answers `405` with an `Allow: GET` header.
- The methods of a zero `Conn` panic instead of returning an error.

## Note with cache middleware

If you get the error `websocket: bad handshake` when using the [cache middleware](https://github.com/gofiber/fiber/tree/master/middleware/cache), please use `config.Next` to skip websocket path.

```go
app := fiber.New()
app.Use(cache.New(cache.Config{
        Next: func(c fiber.Ctx) bool {
            return strings.Contains(c.Route().Path, "/ws")
        },
}))

app.Get("/ws/:id", websocket.New(func(c *websocket.Conn) {}))
```

## Note with recover middleware

For internal implementation reasons, currently recover middleware does not work with websocket middleware, please use `config.RecoverHandler` to add recover handler to websocket endpoints.
By default, config `RecoverHandler` recovers from panic, writes the value and stack trace to stderr, and sends the peer a fixed `{"error":"internal error"}`.

Nothing derived from the panic reaches the client: the operator already has the
full detail on stderr, and a panic value can carry internal paths, connection
strings or schema names. If you want the peer told more than that, supply your
own `RecoverHandler` — it receives the `*websocket.Conn` and calls `recover()`
itself, so it can write whatever the application considers safe.

Once the recover handler returns, the connection is closed: a handler that panicked
cannot be assumed to still own it.

A handler that returns normally leaves the socket open, so it may hand the
connection to another goroutine before returning and keep writing after. Whoever
holds the `*websocket.Conn` last closes it: one that is only dropped stays open until
the garbage collector finds it. Once a read or write has failed on the connection, other
than by a deadline, no `Close` is needed: it is closed already. After a close frame of your
own, do call `Close`: later writes only return `ErrCloseSent`. The `*websocket.Conn` is
allocated for that upgrade alone and never reused, so `Locals`, `Params`, `Query`, `Cookies`, `Headers` and `IP` keep answering with
that connection's own data for as long as anything holds it. Locals keys and values of
a string or byte-slice kind, named types such as `json.RawMessage` included, are copied
at the upgrade, once per connection, so share a large one through a pointer. Other values
are kept as stored, so request strings such a value holds must be copied first (or
taken from Fiber's getters with `Immutable` set), and objects middleware recycles
after `c.Next()`, such as the session from `session.FromContext`, must not be passed
through `Locals`: the connection outlives the request.

`Params`, `Query`, `Cookies` and `Headers` answer as `c.Params`, `c.Query`, `c.Cookies`
and `c.Get` do, so the handler sees the value middleware in front of the upgrade checked.
`Headers("Cookie")` is the first `Cookie` line as sent, or all of them in one if something
in front of the upgrade has read a cookie, while `Cookies` always reads all of them: hand a
value over through `Locals` rather than check it with one and use the other.

```go
app := fiber.New()

app.Use(cache.New(cache.Config{
    Next: func(c fiber.Ctx) bool {
        return strings.Contains(c.Route().Path, "/ws")
    },
}))

cfg := Config{
    RecoverHandler: func(conn *Conn) {
        if err := recover(); err != nil {
            conn.WriteJSON(fiber.Map{"customError": "error occurred"})
        }
    },
}

app.Get("/ws/:id", websocket.New(func(c *websocket.Conn) {}, cfg))

```

## Note for WebSocket subprotocols

The config `Subprotocols` only helps you negotiate subprotocols and sets a `Sec-Websocket-Protocol` header if it has a suitable subprotocol. For more about negotiates process, check the comment for `Subprotocols` in [`AcceptOptions`](https://pkg.go.dev/github.com/valyala/fasthttp/websocket#AcceptOptions).

All connections will be sent to the handler function no matter whether the subprotocol negotiation is successful or not. You can get the selected subprotocol from `conn.Subprotocol()`. 

If a connection includes the `Sec-Websocket-Protocol` header in the request but the protocol negotiation fails, the browser will immediately disconnect the connection after receiving the upgrade response.
