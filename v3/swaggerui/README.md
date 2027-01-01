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
- [Self-hosting the Swagger UI assets](#self-hosting-the-swagger-ui-assets)
- [Custom template](#custom-template)
- [OAuth2](#oauth2)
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

The page, the spec and the OAuth2 callback support `GET` and `HEAD`. Other methods return `405 Method Not Allowed`.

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

When `FileContent` contains YAML and `FilePath` is omitted, the spec is served at
`/swagger.json` below `BasePath`, with the `application/yaml` content type.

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

### Self-hosting the Swagger UI assets
By default, the documentation page loads the Swagger UI scripts, style sheet and favicons from `unpkg.com`. To serve them from your application instead, for example when browsers have no internet access or must not send the page's address to a third party, keep a copy of the Swagger UI dist files in your project. They are in the `dist` folder of a [swagger-ui release](https://github.com/swagger-api/swagger-ui/releases) and in the [swagger-ui-dist](https://www.npmjs.com/package/swagger-ui-dist) npm package. The page uses five of them: `swagger-ui-bundle.js`, `swagger-ui-standalone-preset.js`, `swagger-ui.css`, `favicon-32x32.png` and `favicon-16x16.png`.

Serve the folder with Fiber's [static](https://docs.gofiber.io/middleware/static) middleware and point `SwaggerDistURL` at the path it is served from:
```go
import (
  "github.com/gofiber/fiber/v3"
  "github.com/gofiber/fiber/v3/middleware/static"
  "github.com/gofiber/contrib/v3/swaggerui"
)

// ./swagger-ui holds the Swagger UI dist files
app.Use("/swagger-ui", static.New("./swagger-ui"))

app.Use(swaggerui.New(swaggerui.Config{
    FilePath:       "./docs/swagger.json",
    SwaggerDistURL: "/swagger-ui",
}))
```

To build the files into the binary, embed the folder instead:
```go
import "embed"

//go:embed swagger-ui
var swaggerUIFiles embed.FS

app.Use("/swagger-ui", static.New("swagger-ui", static.Config{
    FS: swaggerUIFiles,
}))
```

`SwaggerDistURL` can also be the URL of your own CDN or an internal server, such as `https://cdn.example.com/swagger-ui-dist`. To load one asset from elsewhere, set its own field (`SwaggerURL`, `SwaggerPresetURL`, `SwaggerStylesURL`, `Favicon32` or `Favicon16`), which takes precedence over `SwaggerDistURL`. Without `SwaggerDistURL`, each of these fields left empty still loads from `unpkg.com`, except that a favicon given for one size only is used for both sizes.

Serving the assets yourself does not turn off Swagger UI's online validator. The badge it adds to the default page sends the spec's URL to `validator.swagger.io`, unless the page is served from `localhost` or `127.0.0.1`. To keep that address private too, use a [custom template](#custom-template) that sets `validatorUrl: null`, such as the one below.

### Custom template
`Template` replaces the page that loads Swagger UI, for example to change the options passed to `SwaggerUIBundle`. It is a Go [html/template](https://pkg.go.dev/html/template) and can use `.Title`, `.SpecURL`, `.AssetsURL` (the `SwaggerURL` value), `.SwaggerPresetURL`, `.SwaggerStylesURL`, `.Favicon32`, `.Favicon16`, `.OAuth2CallbackURL`, `.BasePath` and `.Path`. `New` panics if the template does not parse or execute.

This template keeps the default page's layout, turns off the online validator, and turns the [OAuth2](#oauth2) callback path into an absolute URL in the browser:
```go
const swaggerUITemplate = `<!DOCTYPE html>
<html lang="en">
  <head>
    <meta charset="UTF-8">
    <title>{{ .Title }}</title>
    <link rel="stylesheet" href="{{ .SwaggerStylesURL }}">
    <link rel="icon" type="image/png" href="{{ .Favicon32 }}" sizes="32x32">
    <link rel="icon" type="image/png" href="{{ .Favicon16 }}" sizes="16x16">
  </head>
  <body>
    <div id="swagger-ui"></div>
    <script src="{{ .AssetsURL }}"></script>
    <script src="{{ .SwaggerPresetURL }}"></script>
    <script>
      window.onload = () => {
        window.ui = SwaggerUIBundle({
          url: "{{ .SpecURL }}",
          dom_id: "#swagger-ui",
          presets: [SwaggerUIBundle.presets.apis, SwaggerUIStandalonePreset],
          layout: "StandaloneLayout",
          validatorUrl: null,
          oauth2RedirectUrl: new URL("{{ .OAuth2CallbackURL }}", location.href).href,
        })
      }
    </script>
  </body>
</html>`

app.Use(swaggerui.New(swaggerui.Config{
    SwaggerDistURL: "/swagger-ui",
    Template:       swaggerUITemplate,
}))
```

### OAuth2
When the spec has an OAuth2 security scheme with the authorization code or implicit flow, Swagger UI's Authorize button opens the provider's login page in a popup. After the login, the provider sends the browser back to a callback page, which the middleware serves at `<BasePath>/<Path>/oauth2-callback` (`/docs/oauth2-callback` with the default config). That page hands the result to Swagger UI and closes the popup.

Providers expect the callback's absolute URL, and the default page sends only its path. Register the absolute URL with your provider and set `OAuth2CallbackURL` to it:
```go
app.Use(swaggerui.New(swaggerui.Config{
    FilePath:          "./docs/swagger.json",
    OAuth2CallbackURL: "https://api.example.com/docs/oauth2-callback",
}))
```

A [custom template](#custom-template) can make the path absolute in the browser instead, as the example above does. Behind a proxy that changes the path, set `OAuth2CallbackURL` to the callback's public URL either way.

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

    // SwaggerDistURL is the URL of a folder that holds the Swagger UI dist
    // files, such as "/swagger-ui" for a copy that the application serves
    // itself. It fills each asset URL below that is left empty with the
    // matching file in that folder, so that no asset is loaded from unpkg.com.
    //
    // Optional. Default: ""
    SwaggerDistURL string

    // SwaggerURL points to the js that generates the SwaggerUI site.
    //
    // Optional. Default: https://unpkg.com/swagger-ui-dist/swagger-ui-bundle.js,
    // or swagger-ui-bundle.js in SwaggerDistURL if that is set
    SwaggerURL string

    // SwaggerPresetURL points to the js of the Swagger UI standalone preset.
    //
    // Optional. Default: https://unpkg.com/swagger-ui-dist/swagger-ui-standalone-preset.js,
    // or swagger-ui-standalone-preset.js in SwaggerDistURL if that is set
    SwaggerPresetURL string

    // SwaggerStylesURL points to the Swagger UI style sheet.
    //
    // Optional. Default: https://unpkg.com/swagger-ui-dist/swagger-ui.css,
    // or swagger-ui.css in SwaggerDistURL if that is set
    SwaggerStylesURL string

    // Favicon32 and Favicon16 point to the 32x32 and 16x16 favicons. When only
    // one of them is set and SwaggerDistURL is not, it is used for both sizes.
    //
    // Optional. Default: https://unpkg.com/swagger-ui-dist/favicon-32x32.png and
    // https://unpkg.com/swagger-ui-dist/favicon-16x16.png, or favicon-32x32.png
    // and favicon-16x16.png in SwaggerDistURL if that is set
    Favicon32 string
    Favicon16 string

    // Template is a custom html/template that renders the Swagger UI page in
    // place of the default one. It can use .Title, .SpecURL, .AssetsURL (the
    // SwaggerURL value), .SwaggerPresetURL, .SwaggerStylesURL, .Favicon32,
    // .Favicon16, .OAuth2CallbackURL, .BasePath and .Path.
    //
    // New panics if the template does not parse or execute.
    //
    // Optional. Default: "" (the default Swagger UI page)
    Template string

    // OAuth2CallbackURL is the redirect URL that Swagger UI sends to an OAuth2
    // provider. The middleware serves the page that completes an OAuth2 login
    // at BasePath/Path/oauth2-callback. Set this to that page's absolute URL,
    // as registered with the provider, such as
    // "https://api.example.com/docs/oauth2-callback": providers expect an
    // absolute URL.
    //
    // Optional. Default: BasePath/Path/oauth2-callback
    OAuth2CallbackURL string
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

Each of these fields that a `Config` leaves unset, `Next` included, is taken from `ConfigDefault`.
