---
id: swaggerui
---

# Swagger UI

> ⚠️ This module was renamed from `gofiber/contrib/swagger` to `swaggerui` to clearly distinguish it from the ported `swaggo` middleware. Update your imports accordingly.

![Release](https://img.shields.io/github/v/tag/gofiber/contrib?filter=*swaggerui*)
[![Discord](https://img.shields.io/discord/704680098577514527?style=flat&label=%F0%9F%92%AC%20discord&color=00ACD7)](https://gofiber.io/discord)
![Test](https://github.com/gofiber/contrib/workflows/Test%20swaggerui/badge.svg)

Swagger UI middleware for [Fiber](https://github.com/gofiber/fiber). This handler serves pre-generated Swagger/OpenAPI specs via the swagger-ui package.


**Compatible with Fiber v3.**

## Go version support

We only support the latest two versions of Go. Visit [https://go.dev/doc/devel/release](https://go.dev/doc/devel/release) for more information.

### Table of Contents
- [Signatures](#signatures)
- [Installation](#installation)
- [Examples](#examples)
- [Config](#config)
- [Default Config](#default-config)

### Signatures
```go
func New(config ...swaggerui.Config) fiber.Handler
```

### Installation
Swagger is tested on the latests [Go versions](https://golang.org/dl/) with support for modules. So make sure to initialize one first if you didn't do that yet:
```bash
go mod init github.com/<user>/<repo>
```
And then install the Swagger UI middleware:
```bash
go get github.com/gofiber/contrib/v3/swaggerui
```

### Examples
Import the middleware package
```go
import (
  "github.com/gofiber/fiber/v3"
  "github.com/gofiber/contrib/v3/swaggerui"
)
```

Using the default config:
```go
app.Use(swaggerui.New())
```

Using a custom config:
```go
cfg := swaggerui.Config{
    BasePath: "/",
    FilePath: "./docs/swagger.json",
    Path:     "swagger",
    Title:    "Swagger API Docs",
}

app.Use(swaggerui.New(cfg))
```

Use program data for Swagger content:
```go
cfg := swaggerui.Config{
    BasePath:    "/",
    FilePath:    "./docs/swagger.json",
    FileContent: mySwaggerByteSlice,
    Path:        "swagger",
    Title:       "Swagger API Docs",
}

app.Use(swaggerui.New(cfg))
```

Using multiple instances of Swagger:
```go
// Create Swagger middleware for v1
//
// Swagger will be available at: /api/v1/docs
app.Use(swaggerui.New(swaggerui.Config{
    BasePath: "/api/v1/",
    FilePath: "./docs/v1/swagger.json",
    Path:     "docs",
}))

// Create Swagger middleware for a second API version
//
// Swagger will be available at: /api/v2/docs
app.Use(swaggerui.New(swaggerui.Config{
    BasePath: "/api/v2/",
    FilePath: "./docs/v2/swagger.json",
    Path:     "docs",
}))
```

Self-hosting Swagger UI assets (offline / air-gapped):
1. Download the `dist/` files from [swagger-api/swagger-ui](https://github.com/swagger-api/swagger-ui/releases) into `./public/swagger-ui`.
2. Serve them with Fiber's `static` middleware and point `swaggerui.Config` to those local paths:
```go
import (
    "github.com/gofiber/contrib/v3/swaggerui"
    "github.com/gofiber/fiber/v3"
    "github.com/gofiber/fiber/v3/middleware/static"
)

app.Get("/swagger-assets/*", static.New("./public/swagger-ui"))

app.Use(swaggerui.New(swaggerui.Config{
    BasePath:         "/",
    FilePath:         "./docs/swagger.json",
    Path:             "docs",
    SwaggerURL:       "/swagger-assets/swagger-ui-bundle.js",
    SwaggerPresetURL: "/swagger-assets/swagger-ui-standalone-preset.js",
    SwaggerStylesURL: "/swagger-assets/swagger-ui.css",
    Favicon32:        "/swagger-assets/favicon-32x32.png",
    Favicon16:        "/swagger-assets/favicon-16x16.png",
}))
```

### Config
```go
type Config struct {
    // Next defines a function to skip this middleware when returned true.
    //
    // Optional. Default: nil
    Next func(c fiber.Ctx) bool

    // BasePath for the UI path
    //
    // Optional. Default: /
    BasePath string

    // FilePath for the swagger.json or swagger.yaml file
    //
    // Optional. Default: ./swagger.json
    FilePath string

    // FileContent for the content of the swagger.json or swagger.yaml file.
    // If provided, FilePath will not be read.
    //
    // Optional. Default: nil
    FileContent []byte

    // Path combines with BasePath for the full UI path
    //
    // Optional. Default: docs
    Path string

    // Title for the documentation site
    //
    // Optional. Default: Fiber API documentation
    Title string

    // CacheAge defines the max-age for the Cache-Control header in seconds.
    //
    // Optional. Default: 3600 (1 hour)
    CacheAge int

    // SwaggerURL points to the JS bundle that generates the SwaggerUI site.
    //
    // Optional. Default: https://unpkg.com/swagger-ui-dist/swagger-ui-bundle.js
    SwaggerURL string

    // SwaggerPresetURL points to the SwaggerUI standalone preset JS.
    //
    // Optional. Default: https://unpkg.com/swagger-ui-dist/swagger-ui-standalone-preset.js
    SwaggerPresetURL string

    // SwaggerStylesURL points to the SwaggerUI CSS stylesheet.
    //
    // Optional. Default: https://unpkg.com/swagger-ui-dist/swagger-ui.css
    SwaggerStylesURL string

    // Favicon32 points to the 32x32 favicon.
    //
    // Optional. Default: https://unpkg.com/swagger-ui-dist/favicon-32x32.png
    Favicon32 string

    // Favicon16 points to the 16x16 favicon.
    //
    // Optional. Default: https://unpkg.com/swagger-ui-dist/favicon-16x16.png
    Favicon16 string

    // OAuth2CallbackURL sets the URL called after OAuth2 login.
    //
    // Optional. Default: ""
    OAuth2CallbackURL string

    // Template overrides the default SwaggerUI HTML template.
    //
    // Optional. Default: ""
    Template string
}
```

### Default Config
```go
var ConfigDefault = Config{
    Next:     nil,
    BasePath: "/",
    FilePath: "./swagger.json",
    Path:     "docs",
    Title:    "Fiber API documentation",
    CacheAge: 3600, // Default to 1 hour
}
```
