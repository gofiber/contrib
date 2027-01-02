---
id: spnego
---

# SPNEGO Kerberos Authentication Middleware for Fiber

![Release](https://img.shields.io/github/v/tag/gofiber/contrib?filter=*spnego*)
[![Discord](https://img.shields.io/discord/704680098577514527?style=flat&label=%F0%9F%92%AC%20discord&color=00ACD7)](https://gofiber.io/discord)
![Test](https://github.com/gofiber/contrib/workflows/Test%20spnego/badge.svg)

This middleware provides SPNEGO (Simple and Protected GSSAPI Negotiation Mechanism) authentication for [Fiber](https://github.com/gofiber/fiber) applications, enabling Kerberos authentication for HTTP requests and inspired by [gokrb5](https://github.com/jcmturner/gokrb5)

## Features

- Kerberos authentication via SPNEGO mechanism, with mutual authentication when the client asks for it
- Replay protection, which can span restarts and several processes if you provide a store
- Channel bindings, to refuse tickets relayed from another TLS endpoint
- Restrictions on client realms and encryption types, and your own rules for tickets
- Flexible keytab lookup system
- Support for dynamic keytab retrieval from various sources
- User-to-user authentication for services without a keytab
- Integration with Fiber context for authenticated identity storage
- Group-based authorization from Active Directory's PAC, with no extra parsing
- Optional sessions, so an authenticated client is not revalidated per request
- Keytab principal, clock skew and host-address controls
- Hooks for success, rejection and failure, for metrics and audit
- Configurable logging

A few terms: the KDC issues the tickets, and in Active Directory it is a domain controller. A KDC serves a realm, which in Active Directory is the domain in capitals. It knows your service by a service principal name such as `HTTP/www.example.com`. The keytab is the file with your service's keys. A PAC is the data about the user that Active Directory adds to a ticket, such as the identifiers (SIDs) of the user's groups.

## Version Compatibility

This middleware is compatible with:

- **Fiber v3**

## Installation

```bash
# For Fiber v3
go get github.com/gofiber/contrib/v3/spnego
```

## Usage

```go
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/gofiber/contrib/v3/spnego"
	"github.com/gofiber/contrib/v3/spnego/utils"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/log"
)

func main() {
	app := fiber.New()
	// Create a configuration with a keytab lookup function
	// For testing, you can create a mock keytab file using utils.NewMockKeytab
	// In production, use a real keytab file. The key of the mock is public, so anybody can
	// make tickets with it for any user
	// A temporary directory keeps key material out of the working directory.
	tempDir, err := os.MkdirTemp("", "spnego-example")
	if err != nil {
		panic(fmt.Errorf("create temp dir failed: %w", err))
	}
	// panic rather than log.Fatalf below: Fatalf calls os.Exit, which would
	// skip these deferred cleanups and leave the keytab on disk.
	defer func() { _ = os.RemoveAll(tempDir) }()
	keytabPath := filepath.Join(tempDir, "temp-sso.keytab")

	_, clean, err := utils.NewMockKeytab(
		utils.WithPrincipal("HTTP/sso1.example.com"),
		utils.WithRealm("EXAMPLE.LOCAL"),
		utils.WithFilename(keytabPath),
		utils.WithPairs(utils.EncryptTypePair{
			Version:     2,
			EncryptType: 18,
			CreateTime:  time.Now(),
		}),
	)
	if err != nil {
		panic(fmt.Errorf("create mock keytab failed: %w", err))
	}
	defer clean()
	keytabLookup, err := spnego.NewKeytabFileLookupFunc(keytabPath)
	if err != nil {
		panic(fmt.Errorf("create keytab lookup failed: %w", err))
	}

	// Create the middleware
	authMiddleware, err := spnego.New(spnego.Config{
		KeytabLookup: keytabLookup,
	})
	if err != nil {
		panic(fmt.Errorf("create middleware failed: %w", err))
	}

	// Apply the middleware to protected routes
	app.Use("/protected", authMiddleware)

	// Access authenticated identity
	app.Get("/protected/resource", func(c fiber.Ctx) error {
		identity, ok := spnego.GetAuthenticatedIdentityFromContext(c)
		if !ok {
			return c.Status(fiber.StatusUnauthorized).SendString("Unauthorized")
		}
		return c.SendString(fmt.Sprintf("Hello, %s!", identity.UserName()))
	})

	log.Info("Starting server on :3000")
	if err := app.Listen(":3000"); err != nil {
		panic(fmt.Errorf("start server failed: %w", err))
	}
}
```

## Dynamic Keytab Lookup

The middleware is designed with extensibility in mind, allowing keytab retrieval from various sources beyond static files:

> **`KeytabLookup` is called on every request the middleware handles, authenticated or not.** The lookup runs before the ticket is examined, so a client that presents no credentials at all still drives one call per request — size any rate limit or timeout for traffic you do not control. It also sits in the request hot path, so a lookup that contacts an external system adds its latency, and its failure modes, to every request. If you fetch from a database, a secrets manager, or a remote service, cache the result and refresh it out of band (on a TTL or a rotation event), and apply a bounded timeout.
>
> `NewKeytabFileLookupFunc` already does this: it caches the merged keytab and re-reads the files only when one of them changes size, modification time or identity, so rotating a keytab on disk still takes effect without paying for a parse per request. What it does still pay is one `stat` per keytab file per request, which is what makes a rotation — or a revocation — take effect on the next request rather than after some interval. If that cost matters more to you than immediacy, supply your own `KeytabLookup` that re-reads on a timer.
>
> Change detection compares each file's size, modification time and identity. On Unix that means replacing a keytab by rename is picked up even when the staging tool preserved the timestamp of a same-sized file, because identity there is the inode. On Windows it is the creation time, which is a hint rather than a dependable identity — NTFS file tunneling can restore a replaced file's creation time, and some filesystems report none — and on other platforms there is no identity at all; both fall back to size and modification time.
>
> Detection is not exact even on Unix: an in-place rewrite that keeps the same size and lands within one filesystem timestamp tick looks unchanged, since the file's identity does not change either. Rotating by rename avoids that case on Unix. Elsewhere, where identity cannot be relied on, make sure the replacement differs in size or modification time.
>
> A keytab that reads but does not parse is treated as a rotation caught mid-write: the last keytab that parsed cleanly keeps being served, and a retry runs at most once a second while the fault lasts. That cover expires after 30 seconds — long enough to absorb a half-written file, short enough that a rotation to a permanently corrupt keytab surfaces as an error instead of silently keeping superseded keys alive. Entering the degraded state logs a warning, expiry logs an error, and recovery logs an all-clear at warning level too, so a deployment filtering below warnings still sees each alert close. Each is emitted once per episode rather than per request, and an episode can only begin when the files on disk change, so the rate follows rotations rather than request volume. Note that the lines are not ordered against each other across concurrent requests: an all-clear can occasionally print above the warning it clears, so match them on content rather than on arrival order. The lines are written after the reload lock is released, so a blocking log sink cannot queue every other authenticated request behind it — though the request that triggered the transition does wait for the write, as it would for any log call. A keytab that cannot be read at all — deleted, unmounted, replaced by something unreadable — is reported as an error instead of being masked by the cache. Once a request has got that error, the old keys are forgotten, and a half-written replacement does not bring them back.

Note that revoking a keytab with `chmod` alone is not dependable: on Unix it makes the cache re-read the file, which fails only if the process lost read access, and elsewhere it goes unnoticed. Remove or replace the file to revoke it. Then delete the [sessions](#sessions), because they stay valid without the key.

A `KeytabLookupFunc` is any function returning a `*keytab.Keytab`, so the source is yours to choose:

```go
// Example: Retrieve keytab from a database
func dbKeytabLookup() (*keytab.Keytab, error) {
    // Your database lookup logic here
    // ...
    return keytabFromDatabase, nil
}

// Example: Retrieve keytab from a remote service
func remoteKeytabLookup() (*keytab.Keytab, error) {
    // Your remote service call logic here
    // ...
    return keytabFromRemote, nil
}
```

> **Whatever error your lookup returns is logged and passed to `OnError`, so it must not carry anything secret.** That is easy to get wrong with a keytab: gokrb5's length checks interpolate the whole buffer they were handed, which for a single-principal keytab is the entire key. So `return keytab.Load(path)` writes that key to your logs whenever a file ends earlier than its own headers say — which is exactly what a rotation caught mid-write looks like.
>
> Only the parse cause has to go. Reading the file is where the diagnostics worth keeping are — a missing file, a permission change — and none of that carries the contents, so separate the two rather than flattening both into one message:
>
> ```go
> raw, err := os.ReadFile(path)
> if err != nil {
>     return nil, fmt.Errorf("reading %s: %w", path, err)
> }
> kt := keytab.New()
> if err := kt.Unmarshal(raw); err != nil {
>     return nil, fmt.Errorf("%s did not parse (%d bytes read)", path, len(raw))
> }
> ```
>
> `NewKeytabFileLookupFunc` already does this, which is the other reason to prefer it over a hand-rolled file loader.

### Errors

A failed keytab lookup is answered with a bare `500`. The detail from `NewKeytabFileLookupFunc` names the keytab's path, and for a file it could not read the underlying OS error too — a file that read but did not parse reports only its length, for the reason above. A custom `KeytabLookupFunc` may report whatever it likes. None of it should reach an unauthenticated caller, so the response body carries only `Internal Server Error`.

The detail is logged at error level instead, throttled to one line per 30 seconds, so a persistent fault cannot be turned into a log flood by unauthenticated callers.

The status is always `500`: a `*fiber.Error` returned by your own `KeytabLookupFunc` deliberately does not set the response status, since an infrastructure fault reported as, say, `401` would make clients retry credentials against a server that cannot check them.

There are four sentinels, and all of them reach the `ErrorHandler` and `OnError` the same way, with the same sanitised body:

| Sentinel | Raised when |
| --- | --- |
| `ErrLookupKeytabFailed` | `KeytabLookup` returned an error, or no keytab |
| `ErrUserToUserKeysFailed` | `UserToUserKeys` returned an error |
| `ErrStorageFailed` | `Storage` returned an error |
| `ErrSPNEGOHandlerFailed` | `SessionManager` could not persist a session, or one of `SessionManager`, `Storage`, `UserToUserKeys`, `ChannelBindings` and `CheckTicket` panicked |

The returned error still matches them and the underlying cause, so an application `ErrorHandler` can tell each from any other 500.

```go
app := fiber.New(fiber.Config{
	ErrorHandler: func(c fiber.Ctx, err error) error {
		if errors.Is(err, spnego.ErrLookupKeytabFailed) ||
			errors.Is(err, spnego.ErrUserToUserKeysFailed) ||
			errors.Is(err, spnego.ErrStorageFailed) ||
			errors.Is(err, spnego.ErrSPNEGOHandlerFailed) {
			alertOnCall()
		}
		return fiber.DefaultErrorHandler(c, err)
	},
})
```

A panic in `KeytabLookup`, `Next`, `Unauthorized` or one of the hooks is not caught here. If yours can panic, put Fiber's `recover` middleware before this one.

## API Reference

### `New(cfg Config) (fiber.Handler, error)`

Creates a new SPNEGO authentication middleware.

### `GetAuthenticatedIdentityFromContext(ctx FiberContext) (goidentity.Identity, bool)`

Retrieves the authenticated identity from the Fiber context. `FiberContext` is any type exposing `Locals(key any, value ...any) any`, which `fiber.Ctx` satisfies, so handlers call this as `GetAuthenticatedIdentityFromContext(c)`.

### `NewKeytabFileLookupFunc(keytabFiles ...string) (KeytabLookupFunc, error)`

Creates a new KeytabLookupFunc that loads keytab files, caching the merged result until a file changes on disk. At least one path is required and none may be empty — an unset environment variable is refused here rather than at every request.

### `NewSystemKeytabLookupFunc() (KeytabLookupFunc, error)`

Creates a KeytabLookupFunc for the host's system keytab: `$KRB5_KTNAME` when set, otherwise `/etc/krb5.keytab`.

MIT Kerberos writes `KRB5_KTNAME` as an optional `TYPE:residual` pair. The file-backed types (`FILE:`, `WRFILE:`) are accepted and stripped, and the known types that cannot be read as a file (`KEYRING:`, `MEMORY:`, `DIR:`, `ANY:`, `SRVTAB:`) are rejected at construction with `ErrUnsupportedKeytabResidualType` rather than being treated as a literal path that fails on every request.

A prefix matching no known type is taken as part of the filename, since a relative path may legitimately contain a colon. A typo such as `FIEL:/etc/krb5.keytab` is therefore resolved as a path and fails when the file cannot be found — at construction if `FallbackToSystemKeytab` is set, otherwise on the first request.

Note that this resolves a *keytab*, not a credential cache. A ticket for a service is encrypted with the service's long-term key, which a client credential cache (`KRB5CCNAME`) does not hold. For a service that only has such a cache, see [Services without a keytab](#services-without-a-keytab).

### `TLSServerEndPoint(cert *x509.Certificate) ([]byte, error)`

Computes the `tls-server-end-point` channel binding (RFC 5929) of a server's certificate, for `Config.ChannelBindings`. It returns an error for a certificate with an Ed25519 signature, because the RFC defines no binding for one. See [Channel bindings](#channel-bindings).

### `UserToUserKey`

A session key for `Config.UserToUserKeys`, with the realm whose tickets it can open. See [Services without a keytab](#services-without-a-keytab).

### `Ticket`

The ticket that `Config.CheckTicket` gets, with its names, times, addresses and authorization data. `HasFlag(number int) bool` looks up its flags, and `Transited() ([]string, error)` returns the realms that it came through. See [Rules of your own](#rules-of-your-own).

## Configuration

The `Config` struct supports the following fields:

- `Next`: A `func(fiber.Ctx) bool` that, when it returns true, skips authentication for that request — useful for health probes and CORS preflights (optional)
- `KeytabLookup`: A function that retrieves the keytab (required, unless `FallbackToSystemKeytab` or `UserToUserKeys` is set)
- `Log`: A `*log.Logger` receiving a line for every request whose credentials were accepted or refused (optional, defaults to no logging). See [Logging](#logging).
- `UseFiberLogger`: Send those lines to Fiber's default logger when `Log` is nil (optional, defaults to `false`)
- `Unauthorized`: A `func(fiber.Ctx) error` that answers a refused client in place of the plain text (optional). See [Customizing the unauthorized response](#customizing-the-unauthorized-response).
- `FallbackToSystemKeytab`: Load the system keytab when `KeytabLookup` is nil, instead of rejecting the configuration (optional, defaults to `false`). The resolved keytab is loaded once during `New`, so a misconfigured host fails at startup rather than on every request.
- `KeytabPrincipal`: Pin which principal's key decrypts an incoming ticket, out of a keytab holding several (optional, defaults to `""`, which allows every `HTTP/…` principal, or every principal if there is none of those). `"*"` always allows every principal. See [Restricting the accepted principal](#restricting-the-accepted-principal).
- `UserToUserKeys`: A `func() ([]spnego.UserToUserKey, error)` for a service that runs on a user's account and has no keytab (optional, defaults to `nil`). See [Services without a keytab](#services-without-a-keytab).
- `MaxClockSkew`: How far a client's clock may be from this host's (optional, defaults to `0`, for the 5 minutes RFC 4120 recommends). A negative value is rejected by `New`.
- `DisablePACDecoding`: Leave Active Directory's PAC unread and unverified (optional, defaults to `false` — the PAC *is* decoded). Decoding is what populates the group SIDs behind `Identity.Authorized`, so only disable it on a service that never inspects groups. It also decides [what `UserName()` returns](#user-names-from-active-directory).
- `RequireHostAddress`: Reject a ticket that carries no host addresses (optional, defaults to `false`)
- `AllowedRealms`: The realms whose clients may sign in, in the case that their KDC uses (optional, defaults to `nil` for no restriction; an empty list lets no one in). See [Clients from other realms](#clients-from-other-realms).
- `TransitedRealms`: Realms that a ticket from another realm may have come through, besides those the domain hierarchy implies (optional, defaults to `nil`). See [Clients from other realms](#clients-from-other-realms).
- `RequireAES`: Refuse tickets that are encrypted with RC4 or triple DES, or that come with a session key or subkey for them (optional, defaults to `false`, which accepts whatever the keytab has a key for). A domain controller may use RC4 for a service account that has no `msDS-SupportedEncryptionTypes`, so set that to `24` first.
- `RequirePAC`: Refuse tickets without an Active Directory PAC that names the client's account (optional, defaults to `false`). See [User names from Active Directory](#user-names-from-active-directory).
- `CheckTicket`: A `func(fiber.Ctx, spnego.Ticket) error` that refuses tickets by rules of your own (optional, defaults to `nil`). See [Rules of your own](#rules-of-your-own).
- `ChannelBindings`: A `func(fiber.Ctx) [][]byte` returning the bindings that a ticket may have (optional, defaults to `nil`, which ignores bindings). See [Channel bindings](#channel-bindings).
- `OptionalChannelBinding`: Accept tickets without a binding even if `ChannelBindings` is set, unless their client declares support for bindings (optional, defaults to `false`). See [Channel bindings](#channel-bindings).
- `Storage`: A `fiber.Storage` that remembers used authenticators, so that a captured request cannot be sent again (optional, defaults to this process's memory). It must implement `fiber.IncrementStorage`. See [Replay protection](#replay-protection).
- `StrictReplayProtection`: Refuse everyone for `MaxClockSkew` after a start that knows nothing of earlier requests (optional, defaults to `false`, which refuses only requests made before that start). See [Replay protection](#replay-protection).
- `StrictCompliance`: Follow the RFCs to the letter where the defaults make allowances for existing clients or for availability (optional, defaults to `false`). See [Strict compliance](#strict-compliance).
- `SessionManager`: A `service.SessionMgr` that stores the authenticated identity, so that later requests need no ticket (optional, defaults to `nil`). See [Sessions](#sessions).
- `OnSuccess`: A `func(fiber.Ctx, goidentity.Identity)` called once per request that gets in, before the rest of the chain (optional, defaults to `nil`)
- `OnReject`: A `func(fiber.Ctx, error)` called with the reason when a request's credentials are refused, just before the response (optional, defaults to `nil`). See [Observability](#observability).
- `OnError`: A `func(fiber.Ctx, error)` called when the middleware itself fails — a failed key lookup, or a `Storage` or session store that cannot be reached — just before the response (optional, defaults to `nil`)

`ConfigDefault` records these defaults if you would rather start from it than from a zero `Config` — the two are equal. `New` applies them by treating a zero field as unset rather than by reading the variable, so copy it; mutating it changes nothing.

### Group-based authorization

Against Active Directory the middleware gives you more than a username. AD embeds a PAC in the ticket, the middleware verifies and decodes it by default, and the caller's group SIDs land on the identity — so authorization needs no extra parsing:

```go
const admins = "S-1-5-21-1004336348-1177238915-682003330-512"

app.Get("/admin", authMiddleware, func(c fiber.Ctx) error {
    identity, ok := spnego.GetAuthenticatedIdentityFromContext(c)
    if !ok || !identity.Authorized(admins) {
        return fiber.ErrForbidden
    }
    return c.SendString("Hello, " + identity.UserName())
})
```

`identity.AuthzAttributes()` returns every SID if you would rather match against a set. For the full AD payload — effective name, logon domain, primary group — type-assert to gokrb5's concrete type:

```go
if creds, ok := identity.(*credentials.Credentials); ok {
    ad := creds.GetADCredentials()
    log.Printf("%s logged on from %s", ad.EffectiveName, ad.LogonDomainName)
}
```

The PACs that MIT Kerberos issues by itself contain no groups, so on such a realm expect `AuthzAttributes()` to be empty and authorize on the principal name instead.

A client can ask for a ticket without a PAC, and your service then sees no groups for it. A rule that lets a group in still works, but a rule that keeps a group out can be bypassed that way. If you have such a rule, set `RequirePAC` as well.

Every group makes the ticket longer. Fiber answers a request whose headers exceed `ReadBufferSize`, 8 KB by default, with `431`. Raise it if users in many groups cannot sign in.

### User names from Active Directory

A ticket carries the name that the client signed in with, which can differ from the name of its account. It may be the `userPrincipalName`, and anybody who can set that attribute on some account can set it to `Administrator`. The computer account `root$` can sign in as `root`. Active Directory's PAC names the account itself, and `UserName()` returns that name. Without such a PAC it returns the name in the ticket.

Since a client can ask for a ticket without a PAC, set `RequirePAC` if all your clients are in Active Directory:

```go
authMiddleware, err := spnego.New(spnego.Config{
    KeytabLookup: keytabLookup,
    RequirePAC:   true,
})
```

Domain controllers also leave the PAC out if the service's account has `NO_AUTH_DATA_REQUIRED` set, so clear that flag first. Do not authorize by the `CName()` of gokrb5's concrete type, which is always the name in the ticket.

### Restricting the accepted principal

Left unset, the key of every `HTTP/…` principal in the keytab is tried, or every key if there is no such principal, so a ticket for **any** of them is accepted. That is the right behaviour for one service with one SPN, and the wrong one as soon as a keytab is merged from several: a client entitled to one of them gets into all of them. Anybody who knows the key of one can also make tickets for all of them, in any name and with any groups. The service name in a ticket does not prevent this. It is not protected on the way, and a KDC may know your service by names that the keytab does not have.

`KeytabPrincipal` pins the key, so a ticket minted for a different principal fails to decrypt and is refused. Set it whenever the keytab covers more than the service sitting behind it. It also makes forged tickets cheaper to refuse. Without it, each one is tried with every key that fits, and 100 keys take about 1.5 milliseconds.

```go
authMiddleware, err := spnego.New(spnego.Config{
    KeytabLookup:    keytabLookup,
    KeytabPrincipal: "HTTP/sso.example.com",
})
```

The principals of one Active Directory account share its key, and nothing in a ticket proves which of them it was for. To keep two services apart, run them under separate accounts.

Give the principal without a realm. The realm comes from the ticket, and `New` rejects a value containing an `@` rather than letting it look effective.

### Services without a keytab

A program that a user starts has that user's tickets, but may have no long-term key to put in a keytab. Active Directory also issues no ordinary tickets for an account without a service principal name. User-to-user authentication works in both cases. The service gives its ticket-granting ticket to its clients, who can do nothing else with it. A client then has the KDC encrypt its ticket for the service with the session key of that ticket-granting ticket. `UserToUserKeys` returns this session key:

```go
// The ticket-granting ticket, and the session keys of this one and the one before.
type granting struct {
	ticket []byte
	keys   []spnego.UserToUserKey
}
var current atomic.Pointer[granting]

signIn := func() error {
	kerberos := client.NewWithPassword("printer", "EXAMPLE.COM", password, krb5Config)
	defer kerberos.Destroy()
	ticket, key, err := kerberos.GetServiceTicket("krbtgt/EXAMPLE.COM")
	if err != nil {
		return err
	}
	raw, err := ticket.Marshal()
	if err != nil {
		return err
	}
	keys := []spnego.UserToUserKey{{Realm: "EXAMPLE.COM", Key: key}}
	if last := current.Load(); last != nil {
		keys = append(keys, last.keys[0])
	}
	current.Store(&granting{raw, keys})
	return nil
}
if err := signIn(); err != nil {
	return err
}
go func() {
	for range time.Tick(4 * time.Hour) { // the ticket lasts longer
		if err := signIn(); err != nil {
			log.Errorf("no new ticket: %v", err)
		}
	}
}()

app.Get("/ticket", func(c fiber.Ctx) error {
	return c.Send(current.Load().ticket)
})
authMiddleware, err := spnego.New(spnego.Config{
	UserToUserKeys: func() ([]spnego.UserToUserKey, error) {
		return current.Load().keys, nil
	},
})
```

With `client.NewFromCCache` in place of the password, the service uses the tickets that its user already has. `UserToUserKeys` is called for requests that nobody has authenticated yet, so have the keys ready and do not ask the KDC for them there. An error is answered with a `500`, like one from `KeytabLookup`. Keep the keys as secret as a keytab: with one of them, anybody can make tickets for the service.

Neither browsers nor curl can do this, so you need a client of your own. How it gets the service's ticket is up to you. With gokrb5, the rest looks like this:

```go
// theirs is what GET /ticket has returned, and kerberos the user's own *client.Client.
var verifier messages.Ticket
if err := verifier.Unmarshal(theirs); err != nil {
	return err
}
granting, key, err := kerberos.GetServiceTicket("krbtgt/EXAMPLE.COM")
if err != nil {
	return err
}
service := types.NewPrincipalName(nametype.KRB_NT_PRINCIPAL, "printer")
ask, err := messages.NewUser2UserTGSReq(kerberos.Credentials.CName(), "EXAMPLE.COM",
	kerberos.Config, granting, key, service, false, verifier)
if err != nil {
	return err
}
_, reply, err := kerberos.TGSExchange(ask, "EXAMPLE.COM", granting, key, 0)
if err != nil {
	return err
}

// The reply can be used again. The rest is for each request.
token, err := gokrb5.NewKRB5TokenAPREQ(kerberos, reply.Ticket, reply.DecryptedEncPart.Key,
	[]int{gssapi.ContextFlagInteg}, []int{flags.APOptionUseSessionKey})
if err != nil {
	return err
}
mechToken, err := token.Marshal()
if err != nil {
	return err
}
init := gokrb5.SPNEGOToken{Init: true, NegTokenInit: gokrb5.NegTokenInit{
	MechTypes:      []asn1.ObjectIdentifier{gssapi.OIDKRB5.OID()},
	MechTokenBytes: mechToken,
}}
raw, err := init.Marshal()
if err != nil {
	return err
}
req.Header.Set("Authorization", "Negotiate "+base64.StdEncoding.EncodeToString(raw))
```

Here `gokrb5` is its package `spnego`, and `asn1` is `github.com/jcmturner/gofork/encoding/asn1`. In MIT Kerberos, `krb5_get_credentials` with `KRB5_GC_USER_USER` does the first half and `krb5_mk_req_extended` with `AP_OPTS_USE_SESSION_KEY` the second. The client has to add the headers of GSS-API and SPNEGO itself.

- Have the client name the service that it wants, as above. The KDC then refuses a ticket that belongs to anybody else. Without a name, the client signs in to whoever answers in place of the service.
- A client that is refused has to ask for the service's ticket again. The service may have restarted since, or replaced its ticket twice.
- With `Prefork`, or on several hosts, let one process sign in for all of them. If each signed in by itself, it would refuse the tickets meant for the others. The processes then also need a shared [`Storage`](#replay-protection), like any that share a key.

[`KeytabPrincipal`](#restricting-the-accepted-principal) has no effect on these tickets. Without a keytab, an error with `StrictCompliance` uses it and the realm of the first key to name the service, if the request does not.

### Clients from other realms

If your realm trusts another one, the users of that realm can sign in too. `UserName()` does not tell them apart: `alice` of `PARTNER.COM` and `alice` of `EXAMPLE.COM` are different people. Check `Domain()` along with the name, or list the realms you accept:

```go
authMiddleware, err := spnego.New(spnego.Config{
    KeytabLookup:  keytabLookup,
    AllowedRealms: []string{"EXAMPLE.COM"},
})
```

A ticket from another realm lists the realms it came through. RFC 4120 has the service check that list unless the KDC has done so, and Active Directory's KDCs do not. The middleware accepts the realms that lie between the client's and its own in the hierarchy of domain or X.500 names, such as `CORP.COM` between `EU.CORP.COM` and `US.CORP.COM`. In a forest of several domain trees, tickets also come through the forest root, which may lie elsewhere. If so, add it to `TransitedRealms`. The log line and the error given to `OnReject` say which realm was refused.

### Rules of your own

`CheckTicket` gets a ticket that has passed all other checks, and refuses it by returning an error. For example, RFC 4120 leaves it to the service whether to accept a postdated ticket, or one whose client signed in long ago:

```go
authMiddleware, err := spnego.New(spnego.Config{
    KeytabLookup: keytabLookup,
    CheckTicket: func(_ fiber.Ctx, ticket spnego.Ticket) error {
        if ticket.HasFlag(flags.PostDated) {
            return errors.New("postdated tickets are not accepted")
        }
        if time.Since(ticket.AuthTime) > 12*time.Hour {
            return errors.New("the client signed in more than 12 hours ago")
        }
        return nil
    },
})
```

`flags` is gokrb5's `iana/flags`. A `Ticket` also has the realms that it came through, the addresses that it can be used from, and its authorization data. Nobody has verified that data. A client can put anything into it, including a PAC of its own, so use it only to take rights away and never to grant any. The verified PAC is behind the [name and the groups](#group-based-authorization) of the identity.

The error goes to the log and to `OnReject`. The client learns only that it was refused.

`CheckTicket` is called for the request that a ticket would let in. For a client that [needs several](#behind-a-reverse-proxy), that is the last one. A request served from a session has no ticket to check, so a rule like the 12 hours above is only checked when a session begins. If a ticket that comes with a session is refused, the session goes on.

### Channel bindings

Someone who gets a client to connect to them with a ticket for your service can forward that ticket and sign in as the client. Over TLS, the client can bind the ticket to the certificate it was shown. `ChannelBindings` returns the bindings that your service accepts:

```go
cert, err := tls.LoadX509KeyPair("cert.pem", "key.pem")
if err != nil {
    return err
}
binding, err := spnego.TLSServerEndPoint(cert.Leaf)
if err != nil {
    return err
}
authMiddleware, err := spnego.New(spnego.Config{
    KeytabLookup:    keytabLookup,
    ChannelBindings: func(fiber.Ctx) [][]byte { return [][]byte{binding} },
})
```

A ticket that is bound to anything else is refused, and so is a ticket without a binding. Chromium and Firefox on Linux send none, and neither do gokrb5's client or curl on Windows. There are others, so check your clients first.

If you need such clients, set `OptionalChannelBinding`. Tickets without a binding are then accepted, unless their client declares support for bindings. Windows declares it for all of its clients, so curl is still refused there. Tickets of the other clients can be forwarded as if you had not set `ChannelBindings`.

If your service also listens without TLS, redirect to HTTPS there before this middleware runs, because a ticket cannot be bound without TLS. Otherwise every ticket is refused there. With `OptionalChannelBinding` the same tickets are accepted as over TLS, including forwarded ones, and those of Windows only if `ChannelBindings` returns none. If people have to sign in without TLS, give that listener its own middleware without `ChannelBindings`. Give it its own session store as well, or a session begun there with a forwarded ticket is also valid over TLS. HSTS keeps browsers from sending requests without TLS at all.

Behind a proxy that terminates TLS, clients see the proxy's certificate, so compute the binding from that. While a certificate is being replaced, return the bindings of both.

### Replay protection

With each request a client sends an authenticator, which is valid for one request. The middleware remembers each one that it has read for as long as it would be valid, even if it then refused the request. The memory is shared by all its instances in a process.

RFC 4120 allows a client one request to a service in each microsecond, and a second one is refused as a replay. Most clients take the microsecond from the clock. At 1,000 requests a second from one account, about one every two seconds is then refused, and more if they come in bunches. Windows numbers its requests instead. MIT Kerberos asks the clock for the first request of a second and counts on from there, separately in each process. Several such processes with one account collide more often: of two that sent 500 requests a second each, one in 20 was refused. Have such a client try again, or give each process its own account.

Anybody who has seen a request can still use it if the middleware could not read or record it. This applies to a request that came while the key lookup failed, to one that no key could open, and to one with two `Authorization` fields. A request that came while the `Storage` failed is accepted by another process that shares it. A request that was refused because the client's clock is off by more than `MaxClockSkew` is accepted by a middleware with a wider one, and if that clock is ahead, later by the same middleware.

#### After a start

An authenticator made before the process started may have been used already, so it is refused with `KRB_AP_ERR_SKEW`. A client whose clock is 10 seconds slow is therefore refused for the first 10 seconds. Windows sends the time in whole seconds, so its clients are refused for up to one second. The same happens to the credentials in a request that caused the process to start, as on platforms that scale to zero. One gap remains: the last requests of a client whose clock is ahead can be sent again after a restart.

`StrictReplayProtection` closes this gap by refusing everyone for `MaxClockSkew` after such a start, as RFC 4120 requires. A client whose clock is slow is refused for that much longer. A health check that `Next` exempts succeeds in the meantime, so do not stop the old instance as soon as the new one looks healthy. If you lower `MaxClockSkew`, first leave the service down for the difference. Otherwise requests that the wider one has accepted can be sent again.

With or without it, all of this relies on the host's clock not being set back, so synchronize the clock in a way that nobody can tamper with. If a snapshot of the machine is restored, the process also does not know what it has accepted since the snapshot.

#### Several processes

The processes of a service do not share that memory. A request captured on its way to one child of Fiber's `Prefork` can be sent to another, and the middleware logs a warning about that. It cannot tell if any other process has the same key, such as a replica on another host, or another service of the same Active Directory account. All of them need a shared `Storage`, which also closes the gap after a start if it outlives the processes. Those for Redis, Valkey and Rueidis in [gofiber/storage](https://github.com/gofiber/storage) can be used as they are:

```go
authMiddleware, err := spnego.New(spnego.Config{
    KeytabLookup: keytabLookup,
    Storage:      redis.New(redis.Config{URL: "redis://redis.example.com:6379"}),
})
```

Any other `fiber.Storage` works if it implements `fiber.IncrementStorage`, whose atomic counters let only one process accept a request. `New` refuses one that does not. Give the records a database of their own, because `Reset` on any store in the same database deletes them.

The middleware trusts the `Storage` never to lose a record. If it does lose one, that request can be sent again until it is older than `MaxClockSkew`. A `Storage` with a method `Since` can prevent that. It returns the time from which the store has every record, and requests made before that are refused, as after the start of a process. A crash or a failover can cost Redis the latest writes, but also gives it another `master_replid`, so here the time then starts over:

```go
type replayStorage struct{ *redis.Storage }

// Since makes this a spnego.ReplayHistory.
func (s replayStorage) Since(ctx context.Context) (time.Time, error) {
    info := s.Conn().InfoMap(ctx, "replication")
    if err := info.Err(); err != nil {
        return time.Time{}, err
    }
    master := info.Item("Replication", "master_replid")
    if master == "" {
        return time.Time{}, errors.New("this store does not say when it may have lost records")
    }
    key := "spnego-replay:since:" + master
    if err := s.Conn().SetNX(ctx, key, time.Now().UnixMilli(), 0).Err(); err != nil {
        return time.Time{}, err
    }
    since, err := s.Conn().Get(ctx, key).Int64()
    return time.UnixMilli(since), err
}
```

The rest is up to you:

- Set `maxmemory-policy` to `noeviction`, or Redis drops records to make room.
- Have at least two replicas. Set `min-replicas-to-write` to half their number, rounded up, and `min-replicas-max-lag` to less than a failover takes. Otherwise, a master that has been cut off keeps taking records beside the new one, and a request that one of them has recorded can be sent to a server that asks the other. With one replica, the new master would refuse records as well.
- Synchronize the clocks of the Redis hosts as well, since Redis drops records by them.
- If your service has run without the store for a while, delete the `spnego-replay:since:` keys before it uses the store again.

With a `Storage`, `StrictReplayProtection` takes twice as long, since the clocks of the servers may differ as well as that of the client. If that has no `Since`, everyone is refused for that long after each start of a process. A `MaxClockSkew` below the default counts as the default here, because other servers that share the records may use the default.

Every middleware that has the key must use the same `Storage`. A process always refuses what it has just accepted itself, whatever the `Storage` says, but it does not know what others have accepted.

The clocks of the servers that share a `Storage` may be up to `MaxClockSkew` apart. If you raise that above the default, raise it for all of them at once and have the `Storage` start over. Otherwise a request may be forgotten while some of them still accept it. If the `Storage` returns an error, the request is answered with a `500` and `ErrStorageFailed`, since a replay cannot be ruled out.

### Sessions

With a `SessionManager`, a client authenticates once. The middleware stores the identity, and later requests of the session need neither a ticket nor a challenge. This mostly saves the client's work and the round trips. The server remembers the tickets it has opened, so accepting one again is cheap already.

It also changes the trust model. The session becomes a credential in its own right, so its identifier must be unguessable, bound to the client, and expired deliberately — a predictable session identifier is a full authentication bypass. The middleware ignores a session once the ticket that began it would have expired, or if `AllowedRealms` or `RequirePAC` would not let its client in. Until then the client keeps the groups that were in that ticket, unless it sends a newer one. Changing the service's key does not end a session either. If somebody has got hold of the old key, delete all sessions: a ticket made with it can name anybody and have any expiry time. While `KeytabLookup` fails, sessions are answered with a `500` as well.

Each call of `New` has to issue a new identifier. One that the request brought along may have been planted by somebody who waits for a client to sign in with it. A client that sends tickets and keeps no cookies begins a session with every request, so have your store drop unused sessions.

A ticket that comes with a session is validated as well. If its client or groups differ from the session's, it begins another session. If it is refused, the session goes on and also serves that request, unless `StrictCompliance` is set.

A session begun by one middleware is valid for all that share its store, whatever else they require of a ticket. Give a stricter one its own store, for example one with `RequireAES`, `CheckTicket` or another `KeytabPrincipal`.

Shared caches do not keep the response to a request with an `Authorization` header unless told to, but the requests of a session have none. The middleware therefore adds `Cache-Control: private` and `Vary: Cookie` to the responses. A cache between the middleware and your handler only sees the `Vary`. If it ignores that, or if your handler replaces all headers as Fiber's `proxy` does, the session's cookie has to be part of its key.

What the manager writes is replayed selectively. **Headers** — `Set-Cookie` included — reach the Fiber response once `New` has stored the session. The **body and status do not**, ever: they belong to the handler the request is being authenticated for. When `New` fails, the headers are dropped too, so a cookie never advertises a session that was not stored.

The request handed to your manager is built by this middleware rather than by `net/http`, so it carries only what a session store needs to make its decisions: method, host, remote address, cookies, **the `Authorization` header**, protocol, `URL.Scheme`, `TLS`, and the context. `Body` is `http.NoBody` — non-nil, so the usual `defer r.Body.Close()` is safe, but empty. `RequestURI` and the URL's path and query are deliberately absent, so do not key a session on them.

`Authorization` is credential material: the client's Kerberos ticket. Do not log or serialise `r.Header` wholesale from a manager.

Only `Flush` is provided beyond the `http.ResponseWriter` methods themselves, and it does nothing, since there is no connection behind this writer. Probe for anything else with comma-ok or `http.ResponseController`; a bare `w.(http.Hijacker)` panics, which fails the request.

`r.Context()` is Fiber's, so a deadline or a tracing span installed by middleware upstream reaches your store through the usual `QueryContext`. Do not expect more of it than the application put there: Fiber's context is `context.Background()` unless something calls `SetContext`, and Fiber does not cancel it when a client disconnects.

Its strings are yours to keep. Fiber hands out header and URI values as views into fasthttp's request buffer, and fasthttp pools those buffers across connections — so retaining one normally means reading back whichever client came next, not just more of the same one. This middleware copies them before building the request, so a manager that stores `r.Host` alongside a session records the host it actually saw. The copies are made only when `SessionManager` is set, since nothing else outlives the buffer.

The context is the one field that promise cannot cover, because its contents are the application's. `*fasthttp.RequestCtx` satisfies `context.Context`, so an app that does `c.SetContext(context.WithValue(c.RequestCtx(), k, v))` hands your manager a value chain reaching into the very buffer Fiber recycles. If you retain anything you pulled out of the context, copy it.

`Secure: r.TLS != nil` — the usual idiom — is reliable only where Fiber terminates TLS itself. Behind a TLS-terminating proxy the connection into Fiber is plaintext, so `TLS` is nil.

`URL.Scheme` is not a drop-in replacement: Fiber returns `http` regardless of `X-Forwarded-Proto` unless `Config.TrustProxy` is on **and** the peer matches `TrustProxyConfig`. So behind a proxy, both fields can say "not secure" for a connection the client made over HTTPS. Either configure `TrustProxy` for your proxy's address and then trust the scheme, or set `Secure` unconditionally if the service is only ever reached over HTTPS.

The two failure paths are not symmetric, which matters for monitoring. A manager whose `New` cannot persist fails the request: its error is logged, at most once in 30 seconds, passed to `OnError` wrapped in `ErrSPNEGOHandlerFailed`, and kept from the client, who gets the same sanitised `Internal Server Error` as for a keytab failure. A manager whose `Get` fails is different: the request falls through to full ticket validation, so a broken read path degrades silently and is worth watching on the store's own side.

The error is quoted in the log and capped at 512 bytes, with a `(+N bytes)` suffix when there was more. Every string in the `spnego:` lines that the package did not write is treated that way — a manager's or `Storage`'s error, a `KeytabLookupFunc`'s, a keytab path — because a newline in any of them would otherwise start a line of its own under the `spnego:` prefix. Quoting is not redaction: it keeps text from forging log lines and bounds how much of it lands, but a secret inside the cap still reaches the log, which is why what your code returns is yours to keep clean.

gokrb5's own keytab parse errors are not quoted but dropped. They interpolate the whole file they were handed, and that file is key material: for a single-principal keytab the entire key fits inside the 512-byte cap, so quoting would have bounded it and logged it anyway. What is reported instead is the file's name, that it did not parse, and how many bytes were read — a rotation caught mid-write is short, a corrupt file usually is not.

### Observability

`OnSuccess`, `OnReject` and `OnError` are for metrics and audit; none can let a request in or turn it away.

```go
authMiddleware, err := spnego.New(spnego.Config{
    KeytabLookup: keytabLookup,
    OnSuccess: func(c fiber.Ctx, identity goidentity.Identity) {
        authSuccesses.Inc()
    },
    OnReject: func(c fiber.Ctx, err error) {
        code := "not Kerberos"
        var krbErr messages.KRBError
        if errors.As(err, &krbErr) {
            code = errorcode.Lookup(krbErr.ErrorCode)
        }
        authRejections.WithLabelValues(code).Inc()
    },
    OnError: func(c fiber.Ctx, err error) {
        authInternalErrors.Inc()
    },
})
```

The three do not cover every outcome, deliberately. `OnSuccess` fires only for a request that gets in. `OnReject` fires only for credentials that were refused or cannot be used, even if the client may then try others. It does not fire for a challenge, for a negotiation that is still going well, or for a request served from a session, whatever came with it. `OnError` fires only when the middleware itself fails; a refused ticket is not an internal error. What `OnReject` and `OnError` receive names principals, keytab paths and OS errors, so treat it as internal diagnostics rather than something to echo back.

`errorcode` is gokrb5's `iana/errorcode`, with the codes of RFC 4120. The usual causes of a rejection:

| `ErrorCode` | Usual cause |
| --- | --- |
| `KRB_AP_ERR_SKEW` | The clocks of the client and this host differ by more than `MaxClockSkew`, or by any amount [just after a start](#replay-protection) |
| `KRB_AP_ERR_NOKEY` | The keytab has no key of that encryption type for the principal in the ticket, and no other key opens it. Or the key was removed before the last step of the negotiation, or is not for `HTTP/…` while others in the keytab are: see [`KeytabPrincipal`](#restricting-the-accepted-principal) |
| `KRB_AP_ERR_BADKEYVER`, `KRB_AP_ERR_BAD_INTEGRITY` | The keytab is older or newer than the key the ticket was issued with, or has a wrong version number for it. Or `UserToUserKeys` no longer returns the key |
| `KRB_AP_ERR_NO_TGT`, `KRB_AP_ERR_USER_TO_USER_REQUIRED` | `UserToUserKeys` returns no key that fits the ticket, or an ordinary ticket came and there is no keytab |
| `KRB_AP_ERR_REPEAT` | The same request arrived twice, for example because a proxy retried it, or because it passes through two of these middlewares. Or a client made two in the [same microsecond](#replay-protection). The text of the error says which |
| `KRB_AP_PATH_NOT_ACCEPTED` | The client's realm is not in `AllowedRealms`, or the ticket came through a realm that would have to be in `TransitedRealms` |
| `KRB_ERR_GENERIC` | One of the rules that you set refused the ticket, such as `RequireAES`, `RequirePAC`, `ChannelBindings` or `CheckTicket`. The text of the error says which |
| 82, 83, 84 | A name or realm that Kerberos reserves (RFC 6111), such as that of the anonymous client. `errorcode` has no name for these |

An error that is not a `KRBError` is about the token around the ticket. The most common one comes from a client that could not get a ticket and sends NTLM instead.

### Behind a reverse proxy

A ticket can be restricted to its client's addresses. The middleware compares them with the connection's peer, which behind a proxy is the proxy rather than the client. A client presenting an address-restricted ticket will therefore be refused.

The middleware deliberately does **not** read `X-Forwarded-For` here: doing so would let a client choose the address its own ticket is validated against, which defeats the restriction entirely. If your clients use address-restricted tickets, terminate Kerberos at the edge or issue tickets without address restrictions.

A client whose first choice is another mechanism needs two or three requests to authenticate. They have to arrive over one connection, each within a minute of the one before. A proxy breaks such a negotiation if it spreads the requests over several connections, or starts a negotiation for another client in between. Behind Fiber's `adaptor`, connections are told apart by the client's address and port. Those are missing on a Unix socket, so such a negotiation cannot succeed there. Clients that send a Kerberos ticket straight away are not affected.

### Logging

`Log` and `UseFiberLogger` get a line for every request whose `Negotiate` token was accepted or refused, with the client's name or the reason. With a `SessionManager` there is also a line for each new session and for each request served from one. The lines have no level. On a busy service that is a line per request, so enabling this is not cheap on authenticated traffic.

Leaving both unset keeps all of that off the log. Setting either one opts in, and note that neither honours Fiber's log level.

### Customizing the unauthorized response

```go
authMiddleware, err := spnego.New(spnego.Config{
	KeytabLookup: keytabLookup,
	Unauthorized: func(c fiber.Ctx) error {
		return c.JSON(fiber.Map{
			"error": "kerberos authentication required",
		})
	},
})
```

**This handler runs only when a client is refused.** Usually the service has rejected the client's ticket. The handler also runs if the client offers only other mechanisms, such as NTLM, if it breaks off the negotiation, or if its request has two `Authorization` fields.

A `401` is sent in three different situations, and only one of them is a failure:

| WWW-Authenticate | Meaning | Reaches your handler |
|---|---|---|
| `Negotiate` (bare) | Opening challenge that starts the handshake | No |
| `Negotiate oRQwEqADCgEB…` | Continuation token: the negotiation goes on | No |
| `Negotiate oQcwBaADCgEC` | Client rejected | **Yes** |

These are the usual forms, and comparing strings will not tell them apart reliably. A reply that also carries a Kerberos message or a checksum is longer and starts differently. A bare `Negotiate` is also the rejection for a client that sends its Kerberos token without SPNEGO, or that rejects the negotiation itself. That one does reach your handler. With `StrictCompliance`, a token without SPNEGO counts as one that cannot be read. (Success is signalled by `Negotiate oRQwEqADCgEA…`, or by a longer value that proves the server's identity to a client that asked for mutual authentication. A client that did not use SPNEGO gets only that proof, or no header at all.)

The first two are steps in a negotiation that can still succeed. Every major browser begins SPNEGO only when an untouched `401` arrives, so rewriting either one — changing the status to `403`, say — would stop authentication from ever completing. They are always passed straight through, and your handler never sees them.

The bare `Negotiate` is also the answer to a token that cannot be read, such as the NTLM token of a client without a Kerberos ticket. Those requests never reach your handler either. `OnReject` is called for them, with the reason.

The status and the headers of the rejection are already set when your handler runs, so it only has to add the body. Removing the `WWW-Authenticate` header will break negotiation. Do not call `c.Next()` in it: that runs the protected handler for a client that was refused.

A client that has proved who it is, but that `AllowedRealms`, `RequirePAC` or `CheckTicket` turns away, gets a `403` instead, as RFC 9110 recommends. Your handler runs for that response too. The authentication has succeeded, and the header, if there is one, says so.

## Upgrading from v0.0.15 or earlier

No exported name has been removed or has changed its type. `Config` has new fields, so a literal without field names no longer compiles. Check these points before you upgrade:

- After a start, a client whose clock is slow is refused until the service has run for longer than that clock is behind, because its request may have been sent before the start. Keep the clocks synchronized, and use a [`Storage`](#several-processes) that outlives the process if your service starts often.
- A ticket that came through a realm outside the hierarchy of names is refused, unless its KDC has checked the path. In an Active Directory forest of several domain trees, that can affect whole domains until you list the forest root in [`TransitedRealms`](#clients-from-other-realms).
- Sessions stored by the earlier version may have been begun by requests that are refused now. Delete them.
- The log texts for refusals and failures have changed. If something watches them, have it use the error codes that [`OnReject`](#observability) gets.

Also refused now, because the RFCs or the protection of the service require it:

- a request that was already sent under another name of the service
- a client whose authenticator names another realm than its ticket, and a PAC that was issued for another client
- tickets without a client name or realm, and reserved names, such as the anonymous client's
- a ticket that is marked as user-to-user but encrypted with a key from the keytab, since those tickets need [`UserToUserKeys`](#services-without-a-keytab), and messages of another protocol version
- a ticket that is limited to certain addresses, if it comes over a Unix socket whose name looks like one of them
- a token that continues a negotiation, unless the previous one came over the same connection
- authorization data that is not understood, unless it is marked as safe to ignore
- checksums and signatures from the client that do not verify. With a key of RC4 or triple DES, the signature of the negotiation never does
- tickets under the key of another service in the keytab, if the keytab also has a key for `HTTP/…`. A request captured on its way to the other service would otherwise open yours. [`KeytabPrincipal`](#restricting-the-accepted-principal) can name the other service, or `"*"` for all
- two `Authorization` fields in one request, as with Fiber's `basicauth`
- a session whose ticket would have expired. A disabled account would otherwise stay signed in for as long as your store has the session
- a ticket without a start time if its client signed in later than now
- malformed messages, such as one with extra data after the token or with a million microseconds
- names and lists of realms beyond the limits under [Standards](#standards)

Accepted now:

- clients that need several requests, if they all come [over one connection](#behind-a-reverse-proxy)
- tickets of MIT Kerberos 1.20 and later, whose PAC has no groups
- tickets for a name that the keytab does not have, if one of its keys opens them. [`KeytabPrincipal`](#restricting-the-accepted-principal) limits which
- tickets for a key version that the keytab has as 0, or of which it has only the low 8 bits, as in older formats
- `Negotiate` in lower case, and a Kerberos token with the object identifier that Microsoft once gave it
- a PAC that comes after something else in its `AD-IF-RELEVANT` container, or outside of one. The user's name and groups are then taken from it

These are answered differently:

- A client that asks for mutual authentication gets the server's proof, or the Kerberos error if its authentication fails.
- A client that prefers NTLM and also offers Kerberos is asked for a ticket. It used to be rejected, which called `Unauthorized`.
- A token that cannot be read, such as NTLM, is answered with a bare `Negotiate`. The offer of Kerberos that used to come back made Windows report an invalid token.
- A Kerberos token that is not a request for authentication gets an error and another try. It used to call `Unauthorized`.
- A client that puts Microsoft's identifier first, as Windows does, gets that one back.
- A Kerberos token without SPNEGO is also answered without SPNEGO: with the proof, or with no header if the client did not ask for one.
- A ticket that comes with a session is validated, and begins its own session if it belongs to another client. It used to be ignored.
- If a session cannot be stored, `OnError` gets the store's error.

## Requirements

- Fiber v3
- Kerberos infrastructure

## Standards

| | |
|---|---|
| RFC 4559, RFC 9110 | `Negotiate` authentication, over as many requests as the client needs |
| RFC 4178 | SPNEGO, including the integrity check of the negotiation when Kerberos is not the client's first choice |
| RFC 4121 | Kerberos tokens, inside SPNEGO or bare, with mutual authentication |
| RFC 4120, RFC 6111, RFC 6806 | The checks of a ticket and its authenticator in section 3.2.3, for a service that may have several names. Reserved names are refused |
| RFC 3962, RFC 8009 | AES encryption with SHA-1 and SHA-2. RC4 and triple DES also work unless `RequireAES` is set, except for the integrity check of the negotiation, because RFC 8429 retires its formats for them |
| RFC 5929, RFC 6542 | Channel bindings of the `tls-server-end-point` type, or any other that your application computes, with or without MD5 |

User-to-user authentication needs [`UserToUserKeys`](#services-without-a-keytab). NTLM and anonymous tickets are not supported. Delegated credentials are ignored. A request with two `Authorization` fields is refused, since there is no telling which of them another reader would use. A request is also refused if a name in it has more than 32 parts, or if it has more than 1,024 bytes of transited realms that no KDC has checked, including the client's own. The same limit applies to the list of mechanisms from a client that needs several requests.

### Strict compliance

Within the limits above, the middleware does what the RFCs say a server MUST do, except for two rules in section 3.2.3 of RFC 4120. The first would lock everyone out for five minutes after each start, and the second needs a store that only you can provide. `StrictCompliance` follows both:

| RFC 4120, 3.2.3 | By default | With `StrictCompliance` |
|---|---|---|
| A server that has lost track of earlier requests refuses everyone until the clock skew has passed | Refuses requests made before its start, and trusts a `Storage` without `Since` to know them all | Refuses everyone for `MaxClockSkew`, or twice that, as `StrictReplayProtection` does |
| Servers with the same key share a replay cache | Logs a warning in a child of `Prefork` without a `Storage` | `New` fails without a `Storage` |

A [`Storage`](#replay-protection) that outlives the process and is shared by all of them meets both rules without locking anyone out. If its `Since` says that it is new or has lost records, the first rule also needs one of the strict options. Only you can tell whether every server with the key uses the same one.

Elsewhere the RFCs expect or recommend something, or ask it of the client or of whoever makes the keytab. The default makes allowances where existing clients or keytabs would stop working, and `StrictCompliance` does not:

| What the RFC is about | By default | With `StrictCompliance` |
|---|---|---|
| The Kerberos error that explains why an authentication failed (RFC 4120, 5.5.3) | Sends it to clients that asked for mutual authentication, without the client's name | Sends it to every client that negotiates, with the names of the client and the service, and with a description if its code is the generic one. Also sends it if the keytab or the `Storage` fails for the ticket that the client signs in with |
| The service's own sequence numbers (RFC 4120, 5.5.1) | Start within 30 bits, like those of MIT Kerberos, because Kerberos.NET and early versions of MIT's reject larger ones | Start anywhere in 32 bits |
| An authenticator without a sequence number or a GSS-API checksum, or whose checksum announces a credential that is not there (RFC 4121, 4.1.1) | Accepts it | Refuses it |
| A Kerberos token without SPNEGO around it (RFC 4559, 4) | Accepts it | Refuses it |
| RC4 and triple DES (RFC 8429) | Accepts them | Refuses them, as `RequireAES` does |
| A keytab without a key for `HTTP/…` (RFC 4559, 4.1) | Tries the keys that it has | Refuses every ticket, unless `KeytabPrincipal` says which to try |
| Credentials that come with a session and are refused, or that need another request (RFC 9110, 11.4) | Serves the request from the session | Answers them as if there was no session |

The option implies `StrictReplayProtection` and `RequireAES`, and overrides `OptionalChannelBinding`. Errors then include the client's name, so anybody who sends a captured request learns whose it was.

Some clients cannot cope with it:

- Chromium on Linux does not expect an error with a refusal. It shows its own page (`ERR_INVALID_RESPONSE`) in place of yours for the status `401`.
- Kerberos.NET reads sequence numbers as signed, and rejects about every second proof that it was your service that answered.

## Notes

- Let only your service read its keytab. Anybody who has a key from it can make tickets for the service in any name, with a PAC of their choice
- Use TLS. A ticket shows who sent a request and does not protect anything else in it (RFC 4559, 6)
- Everybody in your realm can get a ticket for your service, and so can everybody in a realm that yours trusts. Your handlers decide what they may do there (RFC 4120, 3.2.3)
- Browsers sign in by themselves to sites that they trust, even if another site has sent them there. Protect requests that change something against that, for example with Fiber's `csrf` middleware
- Ensure your Kerberos infrastructure is properly configured
- The middleware handles the SPNEGO negotiation process
- Retrieve authenticated identities with `GetAuthenticatedIdentityFromContext`
