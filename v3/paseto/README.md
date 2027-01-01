---
id: paseto
---

# Paseto

![Release](https://img.shields.io/github/v/tag/gofiber/contrib?filter=*paseto*)
[![Discord](https://img.shields.io/discord/704680098577514527?style=flat&label=%F0%9F%92%AC%20discord&color=00ACD7)](https://gofiber.io/discord)
![Test](https://github.com/gofiber/contrib/workflows/Test%20paseto/badge.svg)

PASETO returns a Web Token (PASETO) auth middleware supporting PASETO v2, v3, and v4 tokens.

- For valid token, it sets the payload data in Ctx.Locals (and in the underlying `context.Context` when `PassLocalsToContext` is enabled) and calls next handler.
- For invalid token, it returns "401 - Unauthorized" error.
- For missing token, it returns "400 - BadRequest" error.
- Both carry a `WWW-Authenticate` challenge, such as `Bearer realm="Restricted", error="invalid_token"`. It is set before `ErrorHandler` runs, which can replace it. An `ErrorHandler` that lets the request through or redirects has to remove it if that response should not carry it.


**Compatible with Fiber v3.**

## Go version support

We only support the latest two versions of Go. Visit [https://go.dev/doc/devel/release](https://go.dev/doc/devel/release) for more information.

## Install

```sh
go get -u github.com/gofiber/fiber/v3
go get -u github.com/gofiber/contrib/v3/paseto
go get -u github.com/o1egl/paseto
```

## Signature

```go
pasetoware.New(config ...pasetoware.Config) func(fiber.Ctx) error
pasetoware.FromContext(ctx any) interface{}
pasetoware.CreateToken(key []byte, dataInfo string, duration time.Duration, purpose pasetoware.TokenPurpose) (string, error)
pasetoware.CreateTokenWithVersion(key []byte, dataInfo string, duration time.Duration, purpose pasetoware.TokenPurpose, version pasetoware.Version, implicit []byte) (string, error)
```

`dataInfo` must be valid UTF-8, otherwise `CreateToken` and `CreateTokenWithVersion` return `ErrInvalidUTF8`. Encode binary values first, for example as base64.

`FromContext` accepts a `fiber.Ctx`, `fiber.CustomCtx`, `*fasthttp.RequestCtx`, or a standard `context.Context` (e.g. the value returned by `c.Context()` when `PassLocalsToContext` is enabled).

## Config

| Property       | Type                           | Description                                                                                                                                                                                                                                   | Default                    |
|:---------------|:-------------------------------|:----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|:---------------------------|
| Next           | `func(fiber.Ctx) bool`         | Defines a function to skip this middleware when it returns true.                                                                                                                                                                              | `nil`                      |
| SuccessHandler | `func(fiber.Ctx) error`        | SuccessHandler defines a function which is executed for a valid token.                                                                                                                                                                        | `c.Next()`                 |
| ErrorHandler   | `func(fiber.Ctx, error) error` | ErrorHandler defines a function which is executed for an invalid token. The default sends a fixed text for the module's own errors, such as `token has expired`, the message but not the code of a `*fiber.Error`, and the text on the right for any other error. | `401 Invalid or expired PASETO` |
| Validate       | `PayloadValidator`             | Defines a function to validate if payload is valid. Optional when the token is created with `CreateToken` or `CreateTokenWithVersion`. If created another way, this function must be provided. The middleware only decrypts or verifies the token before calling it, so a custom function must check the expiry (and `nbf`, audience or subject where used) itself; otherwise an expired token is accepted. The default checks `exp`, `nbf`, `iat`, subject and audience. | `nil`                      |
| CheckTimeClaims | `bool` | Checks the payload's registered `exp` and `nbf` claims before calling `Validate`, so expired or not-yet-valid tokens are refused with a custom validator too. Absent claims are not checked; the payload must be a JSON object. A custom field such as `expiresAt` is not a registered claim and is still the validator's job. | `false` |
| SymmetricKey   | `[]byte`                       | 32-byte secret key to decrypt local tokens (`Version2`, `Version3`, or `Version4`). Cannot be combined with `PublicKey` or `PrivateKey`.                                                                                                      | `nil`                      |
| PrivateKey     | `ed25519.PrivateKey`           | Required alongside `PublicKey` when validating `Version2` public tokens. Not required for `Version3` or `Version4` middleware verification.                                                                                                   | `nil`                      |
| PublicKey      | `crypto.PublicKey`             | Public key to verify public tokens. Accepted types: `Version2`: `ed25519.PublicKey` (with `PrivateKey`); `Version3`: `*ecdsa.PublicKey` / `ecdsa.PublicKey` (P-384) or `paseto.V3AsymmetricPublicKey`; `Version4`: `ed25519.PublicKey` / `*ed25519.PublicKey` or `paseto.V4AsymmetricPublicKey`. Other types and invalid Ed25519 keys (wrong length, not a valid point, or small order) make `New` panic. | `nil`                      |
| Extractor      | `Extractor`                    | Extractor defines a function to extract the token from the request.                                                                                                                                                                           | `FromAuthHeader("Bearer")` |
| Version        | `Version`                      | PASETO protocol version to validate: `Version2` (`2`), `Version3` (`3`), or `Version4` (`4`).                                                                                                                                                  | `Version2`                 |
| Implicit       | `[]byte`                       | Optional implicit assertion bytes for `Version3` and `Version4` tokens. Panics if set with `Version2`.                                                                                                                                        | `nil`                      |

`New` with a `Config` uses the defaults above for the fields left unset, never the values an application has given `ConfigDefault`.

### Key Types by Version

- **Local tokens (`PurposeLocal`):** 32-byte symmetric key for `Version2`, `Version3`, and `Version4`.
- **Public tokens (`PurposePublic`):**
  - **`Version2`:** `ed25519.PrivateKey` for signing (`CreateToken` / `CreateTokenWithVersion`); `ed25519.PublicKey` + `ed25519.PrivateKey` in `Config`.
  - **`Version3`:** P-384 ECDSA private key as a raw 48-byte scalar or PKCS#8 DER-encoded bytes for signing (`CreateTokenWithVersion`); `*ecdsa.PublicKey` / `ecdsa.PublicKey` (P-384) or `aidanwoods.dev/go-paseto`'s `paseto.V3AsymmetricPublicKey` in `Config.PublicKey`.
  - **`Version4`:** 64-byte `ed25519.PrivateKey` for signing (`CreateTokenWithVersion`); `ed25519.PublicKey`, `*ed25519.PublicKey`, or `aidanwoods.dev/go-paseto`'s `paseto.V4AsymmetricPublicKey` in `Config.PublicKey`.

## Available Extractors

PASETO middleware uses the shared Fiber extractors (github.com/gofiber/fiber/v3/extractors) and provides several helpers for different token sources:

Import them like this:

```go
import "github.com/gofiber/fiber/v3/extractors"
```

For an overview and additional examples, see the Fiber Extractors guide:

- https://docs.gofiber.io/guide/extractors

- `extractors.FromAuthHeader(prefix string)` - Extracts token from the Authorization header using the given scheme prefix (e.g., "Bearer"). **This is the recommended and most secure method.**
- `extractors.FromHeader(header string)` - Extracts token from the specified HTTP header
- `extractors.FromQuery(param string)` - Extracts token from URL query parameters
- `extractors.FromParam(param string)` - Extracts token from URL path parameters
- `extractors.FromCookie(key string)` - Extracts token from cookies
- `extractors.FromForm(param string)` - Extracts token from form data
- `extractors.Chain(extrs ...extractors.Extractor)` - Tries multiple extractors in order until one succeeds

### Security Considerations

⚠️ **Security Warning**: When choosing an extractor, consider the security implications:

- **URL-based extractors** (`FromQuery`, `FromParam`): Tokens can leak through server logs, browser referrer headers, proxy logs, and browser history. Use only for development or when security is not a primary concern.
- **Form-based extractors** (`FromForm`): Similar risks to URL extractors, especially if forms are submitted via GET requests.
- **Header-based extractors** (`FromAuthHeader`, `FromHeader`): Most secure as headers are not typically logged or exposed in referrers.
- **Cookie-based extractors** (`FromCookie`): Secure for web applications but requires proper cookie security settings (HttpOnly, Secure, SameSite).

**Recommendation**: Use `FromAuthHeader("Bearer")` (the default) for production applications unless you have specific requirements that necessitate alternative extractors.

## Migration from TokenPrefix

If you were previously using `TokenPrefix`, you can now use `extractors.FromAuthHeader` with the prefix:

```go
// Old way
pasetoware.New(pasetoware.Config{
    SymmetricKey: []byte("secret"),
    TokenPrefix:  "Bearer",
})

// New way
pasetoware.New(pasetoware.Config{
    SymmetricKey: []byte("secret"),
    Extractor:    extractors.FromAuthHeader("Bearer"),
})
```

## Examples

Below have a list of some examples that can help you start to use this middleware. In case of any additional example
that doesn't show here, please take a look at the test file.

### SymmetricKey

```go
package main

import (
    "time"

    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/extractors"

    pasetoware "github.com/gofiber/contrib/v3/paseto"
)

const secretSymmetricKey = "symmetric-secret-key (size = 32)"

func main() {

    app := fiber.New()

    // Login route
    app.Post("/login", login)

    // Unauthenticated route
    app.Get("/", accessible)

    // Paseto Middleware with local (encrypted) token
    apiGroup := app.Group("api", pasetoware.New(pasetoware.Config{
        SymmetricKey: []byte(secretSymmetricKey),
        Extractor:    extractors.FromAuthHeader("Bearer"),
    }))

    // Restricted Routes
    apiGroup.Get("/restricted", restricted)

    err := app.Listen(":8088")
    if err != nil {
        return
    }
}

func login(c fiber.Ctx) error {
    user := c.FormValue("user")
    pass := c.FormValue("pass")

    // Throws Forbidden error
    if user != "john" || pass != "doe" {
        return c.SendStatus(fiber.StatusForbidden)
    }

    // Create token and encrypt it
    encryptedToken, err := pasetoware.CreateToken([]byte(secretSymmetricKey), user, 12*time.Hour, pasetoware.PurposeLocal)
    if err != nil {
        return c.SendStatus(fiber.StatusInternalServerError)
    }

    return c.JSON(fiber.Map{"token": encryptedToken})
}

func accessible(c fiber.Ctx) error {
    return c.SendString("Accessible")
}

func restricted(c fiber.Ctx) error {
    payload := pasetoware.FromContext(c).(string)
    return c.SendString("Welcome " + payload)
}

```

#### Test it

_Login using username and password to retrieve a token._

```sh
curl --data "user=john&pass=doe" http://localhost:8088/login
```

_Response_

```json
{
  "token": "<local-token>"
}
```

_Request a restricted resource using the token in Authorization request header._

```sh
curl localhost:8088/api/restricted -H "Authorization: Bearer <local-token>"
```

_Response_

```text
Welcome john
```

### PASETO v4 (Public Token + Implicit Assertion)

```go
package main

import (
    "crypto/ed25519"
    "crypto/rand"
    "time"

    "github.com/gofiber/fiber/v3"

    pasetoware "github.com/gofiber/contrib/v3/paseto"
)

var (
    pubKey, privKey, _ = ed25519.GenerateKey(rand.Reader)
    implicitAssertion  = []byte("tenant-42")
)

func main() {
    app := fiber.New()

    app.Post("/login", func(c fiber.Ctx) error {
        token, err := pasetoware.CreateTokenWithVersion(
            privKey,
            "john",
            12*time.Hour,
            pasetoware.PurposePublic,
            pasetoware.Version4,
            implicitAssertion,
        )
        if err != nil {
            return c.SendStatus(fiber.StatusInternalServerError)
        }
        return c.JSON(fiber.Map{"token": token})
    })

    apiGroup := app.Group("api", pasetoware.New(pasetoware.Config{
        PublicKey: pubKey,
        Version:   pasetoware.Version4,
        Implicit:  implicitAssertion,
    }))

    apiGroup.Get("/restricted", func(c fiber.Ctx) error {
        payload := pasetoware.FromContext(c).(string)
        return c.SendString("Welcome " + payload)
    })

    _ = app.Listen(":8088")
}
```

### SymmetricKey + Custom Validator callback

```go
package main

import (
    "encoding/json"
    "time"

    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/extractors"
    "github.com/o1egl/paseto"

    pasetoware "github.com/gofiber/contrib/v3/paseto"
)

const secretSymmetricKey = "symmetric-secret-key (size = 32)"

type customPayloadStruct struct {
    Name      string    `json:"name"`
    ExpiresAt time.Time `json:"expiresAt"`
}

func main() {

    app := fiber.New()

    // Login route
    app.Post("/login", login)

    // Unauthenticated route
    app.Get("/", accessible)

    // Paseto Middleware with local (encrypted) token
    apiGroup := app.Group("api", pasetoware.New(pasetoware.Config{
        SymmetricKey: []byte(secretSymmetricKey),
        Extractor:    extractors.FromAuthHeader("Bearer"),
        Validate: func(decrypted []byte) (any, error) {
            var payload customPayloadStruct
            if err := json.Unmarshal(decrypted, &payload); err != nil {
                return nil, pasetoware.ErrDataUnmarshal
            }
            // The middleware checks no time claims for a custom Validate:
            // without this check, an expired token is accepted.
            if time.Now().After(payload.ExpiresAt) {
                return nil, pasetoware.ErrExpiredToken
            }
            return payload, nil
        },
    }))

    // Restricted Routes
    apiGroup.Get("/restricted", restricted)

    err := app.Listen(":8088")
    if err != nil {
        return
    }
}

func login(c fiber.Ctx) error {
    user := c.FormValue("user")
    pass := c.FormValue("pass")

    // Throws Forbidden error
    if user != "john" || pass != "doe" {
        return c.SendStatus(fiber.StatusForbidden)
    }

    // Create the payload
    payload := customPayloadStruct{
        Name:      "John Doe",
        ExpiresAt: time.Now().Add(12 * time.Hour),
    }

    // Create token and encrypt it
    encryptedToken, err := paseto.NewV2().Encrypt([]byte(secretSymmetricKey), payload, nil)
    if err != nil {
        return c.SendStatus(fiber.StatusInternalServerError)
    }

    return c.JSON(fiber.Map{"token": encryptedToken})
}

func accessible(c fiber.Ctx) error {
    return c.SendString("Accessible")
}

func restricted(c fiber.Ctx) error {
    payload := pasetoware.FromContext(c).(customPayloadStruct)
    return c.SendString("Welcome " + payload.Name)
}

```

### Cookie Extractor Example

```go
package main

import (
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/extractors"

    pasetoware "github.com/gofiber/contrib/v3/paseto"
)

const secretSymmetricKey = "symmetric-secret-key (size = 32)"

func main() {
    app := fiber.New()

    // Paseto Middleware with cookie extractor
    app.Use(pasetoware.New(pasetoware.Config{
        SymmetricKey: []byte(secretSymmetricKey),
        Extractor:    extractors.FromCookie("token"),
    }))

    app.Get("/protected", func(c fiber.Ctx) error {
        return c.SendString("Protected route")
    })

    app.Listen(":8080")
}
```

### Query Extractor Example

```go
package main

import (
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/extractors"

    pasetoware "github.com/gofiber/contrib/v3/paseto"
)

const secretSymmetricKey = "symmetric-secret-key (size = 32)"

func main() {
    app := fiber.New()

    // Paseto Middleware with query extractor
    app.Use(pasetoware.New(pasetoware.Config{
        SymmetricKey: []byte(secretSymmetricKey),
        Extractor:    extractors.FromQuery("token"),
    }))

    app.Get("/protected", func(c fiber.Ctx) error {
        return c.SendString("Protected route")
    })

    app.Listen(":8080")
}
```

### PublicPrivate Key

```go
package main

import (
    "crypto/ed25519"
    "encoding/hex"
    "time"

    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/extractors"

    pasetoware "github.com/gofiber/contrib/v3/paseto"
)

const privateKeySeed = "e9c67fe2433aa4110caf029eba70df2c822cad226b6300ead3dcae443ac3810f"

var seed, _ = hex.DecodeString(privateKeySeed)
var privateKey = ed25519.NewKeyFromSeed(seed)

type customPayloadStruct struct {
    Name      string    `json:"name"`
    ExpiresAt time.Time `json:"expiresAt"`
}

func main() {

    app := fiber.New()

    // Login route
    app.Post("/login", login)

    // Unauthenticated route
    app.Get("/", accessible)

    // Paseto Middleware with public (signed) token
    apiGroup := app.Group("api", pasetoware.New(pasetoware.Config{
        Extractor:  extractors.FromAuthHeader("Bearer"),
        PrivateKey: privateKey,
        PublicKey:  privateKey.Public(),
    }))

    // Restricted Routes
    apiGroup.Get("/restricted", restricted)

    err := app.Listen(":8088")
    if err != nil {
        return
    }
}

func login(c fiber.Ctx) error {
    user := c.FormValue("user")
    pass := c.FormValue("pass")

    // Throws Forbidden error
    if user != "john" || pass != "doe" {
        return c.SendStatus(fiber.StatusForbidden)
    }

    // Create token and sign it
    signedToken, err := pasetoware.CreateToken(privateKey, user, 12*time.Hour, pasetoware.PurposePublic)
    if err != nil {
        return c.SendStatus(fiber.StatusInternalServerError)
    }

    return c.JSON(fiber.Map{"token": signedToken})
}

func accessible(c fiber.Ctx) error {
    return c.SendString("Accessible")
}

func restricted(c fiber.Ctx) error {
    payload := pasetoware.FromContext(c).(string)
    return c.SendString("Welcome " + payload)
}

```

#### Get the payload from the context

```go
payloadFromCtx := pasetoware.FromContext(c)  
if payloadFromCtx == nil {  
    // Handle case where token is not in context, e.g. by returning an error  
    return  
}  
payload := payloadFromCtx.(string)  
```

`FromContext` accepts a `fiber.Ctx`, `fiber.CustomCtx`, `*fasthttp.RequestCtx`, or a standard `context.Context` (e.g. the value returned by `c.Context()` when `PassLocalsToContext` is enabled):

```go
// From a fiber.Ctx (most common usage)
payload := pasetoware.FromContext(c)

// From the underlying context.Context (useful in service layers or when PassLocalsToContext is enabled)
payload := pasetoware.FromContext(c.Context())
```

#### Test it

_Login using username and password to retrieve a token._

```sh
curl --data "user=john&pass=doe" http://localhost:8088/login
```

_Response_

```json
{
  "token": "<public-token>"
}
```

_Request a restricted resource using the token in Authorization request header._

```sh
curl localhost:8088/api/restricted -H "Authorization: Bearer <public-token>"
```

_Response_

```text
Welcome John Doe
```
