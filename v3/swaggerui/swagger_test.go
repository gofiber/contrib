package swaggerui

import (
	_ "embed"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/static"
	"github.com/stretchr/testify/require"
)

//go:embed swagger.json
var swaggerJSON []byte

//go:embed swagger.yaml
var swaggerYAML []byte

func performRequest(method, target string, app *fiber.App) *http.Response {
	r := httptest.NewRequest(method, target, nil)
	resp, _ := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})
	return resp
}

func TestNew(t *testing.T) {
	t.Run("Endpoint check with only custom path", func(t *testing.T) {
		app := fiber.New()

		cfg := Config{
			Path: "custompath",
		}
		app.Use(New(cfg))

		w1 := performRequest("GET", "/custompath", app)
		require.Equal(t, 200, w1.StatusCode)

		w2 := performRequest("GET", "/swagger.json", app)
		require.Equal(t, 200, w2.StatusCode)

		w3 := performRequest("GET", "/notfound", app)
		require.Equal(t, 404, w3.StatusCode)
	})

	t.Run("Endpoint check with only custom basepath", func(t *testing.T) {
		app := fiber.New()

		cfg := Config{
			BasePath: "/api/v1",
		}
		app.Use(New(cfg))

		w1 := performRequest("GET", "/api/v1/docs", app)
		require.Equal(t, 200, w1.StatusCode)

		w2 := performRequest("GET", "/api/v1/swagger.json", app)
		require.Equal(t, 200, w2.StatusCode)

		w3 := performRequest("GET", "/notfound", app)
		require.Equal(t, 404, w3.StatusCode)
	})

	t.Run("Endpoint check with custom config", func(t *testing.T) {
		app := fiber.New()

		cfg := Config{
			BasePath: "/",
			FilePath: "swagger.json",
		}
		app.Use(New(cfg))

		w1 := performRequest("GET", "/docs", app)
		require.Equal(t, 200, w1.StatusCode)

		w2 := performRequest("GET", "/swagger.json", app)
		require.Equal(t, 200, w2.StatusCode)

		w3 := performRequest("GET", "/notfound", app)
		require.Equal(t, 404, w3.StatusCode)
	})

	t.Run("Endpoint check with custom path", func(t *testing.T) {
		app := fiber.New()

		cfg := Config{
			BasePath: "/",
			FilePath: "swagger.json",
			Path:     "swagger",
		}
		app.Use(New(cfg))

		w1 := performRequest("GET", "/swagger", app)
		require.Equal(t, 200, w1.StatusCode)

		w2 := performRequest("GET", "/swagger.json", app)
		require.Equal(t, 200, w2.StatusCode)

		w3 := performRequest("GET", "/notfound", app)
		require.Equal(t, 404, w3.StatusCode)
	})

	t.Run("Endpoint check with custom config and yaml spec", func(t *testing.T) {
		app := fiber.New()

		cfg := Config{
			BasePath: "/",
			FilePath: "./swagger.yaml",
		}
		app.Use(New(cfg))

		w1 := performRequest("GET", "/docs", app)
		require.Equal(t, 200, w1.StatusCode)

		w2 := performRequest("GET", "/swagger.yaml", app)
		require.Equal(t, 200, w2.StatusCode)

		w3 := performRequest("GET", "/notfound", app)
		require.Equal(t, 404, w3.StatusCode)
	})

	t.Run("Endpoint check with custom path and yaml spec", func(t *testing.T) {
		app := fiber.New()

		cfg := Config{
			BasePath: "/",
			FilePath: "swagger.yaml",
			Path:     "swagger",
		}
		app.Use(New(cfg))

		w1 := performRequest("GET", "/swagger", app)
		require.Equal(t, 200, w1.StatusCode)

		w2 := performRequest("GET", "/swagger.yaml", app)
		require.Equal(t, 200, w2.StatusCode)

		w3 := performRequest("GET", "/notfound", app)
		require.Equal(t, 404, w3.StatusCode)
	})

	t.Run("Endpoint check with empty custom config", func(t *testing.T) {
		app := fiber.New()

		cfg := Config{}

		app.Use(New(cfg))

		w1 := performRequest("GET", "/docs", app)
		require.Equal(t, 200, w1.StatusCode)

		w2 := performRequest("GET", "/swagger.json", app)
		require.Equal(t, 200, w2.StatusCode)

		w3 := performRequest("GET", "/notfound", app)
		require.Equal(t, 404, w3.StatusCode)
	})

	t.Run("Endpoint check with default config", func(t *testing.T) {
		app := fiber.New()

		app.Use(New())

		w1 := performRequest("GET", "/docs", app)
		require.Equal(t, 200, w1.StatusCode)

		w2 := performRequest("GET", "/swagger.json", app)
		require.Equal(t, 200, w2.StatusCode)

		w3 := performRequest("GET", "/notfound", app)
		require.Equal(t, 404, w3.StatusCode)
	})

	t.Run("Swagger.json file is not exist", func(t *testing.T) {
		app := fiber.New()

		cfg := Config{
			FilePath: "./docs/swagger.json",
		}

		require.Panics(t, func() {
			app.Use(New(cfg))
		}, "/swagger.json file is not exist")
	})

	t.Run("Swagger.json missing file", func(t *testing.T) {
		app := fiber.New()

		cfg := Config{
			FilePath: "./docs/swagger_missing.json",
		}

		require.Panics(t, func() {
			app.Use(New(cfg))
		}, "invalid character ':' after object key:value pair")
	})

	t.Run("Endpoint check with multiple Swagger instances", func(t *testing.T) {
		app := fiber.New()

		app.Use(New(Config{
			BasePath: "/api/v1",
		}))

		app.Use(New(Config{
			BasePath: "/api/v2",
		}))

		w1 := performRequest("GET", "/api/v1/docs", app)
		require.Equal(t, 200, w1.StatusCode)

		w2 := performRequest("GET", "/api/v1/swagger.json", app)
		require.Equal(t, 200, w2.StatusCode)

		w3 := performRequest("GET", "/api/v2/docs", app)
		require.Equal(t, 200, w3.StatusCode)

		w4 := performRequest("GET", "/api/v2/swagger.json", app)
		require.Equal(t, 200, w4.StatusCode)

		w5 := performRequest("GET", "/notfound", app)
		require.Equal(t, 404, w5.StatusCode)
	})

	t.Run("Endpoint check with custom routes", func(t *testing.T) {
		app := fiber.New()

		app.Use(New(Config{
			BasePath: "/api/v1",
		}))

		app.Get("/api/v1/tasks", func(c fiber.Ctx) error {
			return c.SendString("success")
		})

		app.Get("/api/v1", func(c fiber.Ctx) error {
			return c.SendString("success")
		})

		w1 := performRequest("GET", "/api/v1/docs", app)
		require.Equal(t, 200, w1.StatusCode)

		w2 := performRequest("GET", "/api/v1/swagger.json", app)
		require.Equal(t, 200, w2.StatusCode)

		w3 := performRequest("GET", "/notfound", app)
		require.Equal(t, 404, w3.StatusCode)

		// Verify we can send request to handler with the same BasePath as the middleware
		w4 := performRequest("GET", "/api/v1/tasks", app)
		bodyBytes, err := io.ReadAll(w4.Body)
		require.NoError(t, err)
		require.Equal(t, 200, w4.StatusCode)
		require.Equal(t, "success", string(bodyBytes))

		// Verify handler in BasePath still works
		w5 := performRequest("GET", "/api/v1", app)
		bodyBytes, err = io.ReadAll(w5.Body)
		require.NoError(t, err)
		require.Equal(t, 200, w5.StatusCode)
		require.Equal(t, "success", string(bodyBytes))

		w6 := performRequest("GET", "/api/v1/", app)
		bodyBytes, err = io.ReadAll(w6.Body)
		require.NoError(t, err)
		require.Equal(t, 200, w6.StatusCode)
		require.Equal(t, "success", string(bodyBytes))
	})
}

func TestNegativeCacheAge(t *testing.T) {
	original := ConfigDefault
	t.Cleanup(func() { ConfigDefault = original })
	ConfigDefault.FileContent, ConfigDefault.CacheAge = swaggerJSON, -1

	for _, handler := range []fiber.Handler{
		New(Config{FileContent: swaggerJSON, CacheAge: -1}), New(Config{FileContent: swaggerYAML}), New(),
	} {
		app := fiber.New()
		app.Use(handler)

		resp := performRequest("GET", "/swagger.json", app)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Equal(t, "public, max-age=0", resp.Header.Get("Cache-Control"))
	}
}

func TestNewWithFileContent(t *testing.T) {
	t.Run("YAML with the default spec path", func(t *testing.T) {
		app := fiber.New()
		app.Use(New(Config{FileContent: swaggerYAML}))

		resp := performRequest("GET", "/swagger.json", app)
		defer func() { require.NoError(t, resp.Body.Close()) }()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Equal(t, "application/yaml", resp.Header.Get("Content-Type"))
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Equal(t, swaggerYAML, body)
	})

	t.Run("JSON with a number beyond float64 stays JSON", func(t *testing.T) {
		app := fiber.New()
		app.Use(New(Config{FileContent: []byte(`{"swagger":"2.0","x-limit":1e400}`)}))

		resp := performRequest("GET", "/swagger.json", app)
		defer func() { require.NoError(t, resp.Body.Close()) }()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Equal(t, "application/json", resp.Header.Get("Content-Type"))
	})

	t.Run("Endpoint check with only custom path", func(t *testing.T) {
		app := fiber.New()

		cfg := Config{
			Path:        "custompath",
			FileContent: swaggerJSON,
			FilePath:    "doesnotexist-swagger.json",
		}
		app.Use(New(cfg))

		w1 := performRequest("GET", "/custompath", app)
		require.Equal(t, 200, w1.StatusCode)

		w2 := performRequest("GET", "/doesnotexist-swagger.json", app)
		require.Equal(t, 200, w2.StatusCode)

		w3 := performRequest("GET", "/notfound", app)
		require.Equal(t, 404, w3.StatusCode)
	})

	t.Run("Endpoint check with only custom basepath", func(t *testing.T) {
		app := fiber.New()

		cfg := Config{
			BasePath:    "/api/v1",
			FileContent: swaggerJSON,
			FilePath:    "doesnotexist-swagger.json",
		}
		app.Use(New(cfg))

		w1 := performRequest("GET", "/api/v1/docs", app)
		require.Equal(t, 200, w1.StatusCode)

		w2 := performRequest("GET", "/api/v1/doesnotexist-swagger.json", app)
		require.Equal(t, 200, w2.StatusCode)

		w3 := performRequest("GET", "/notfound", app)
		require.Equal(t, 404, w3.StatusCode)
	})

	t.Run("Endpoint check with custom config", func(t *testing.T) {
		app := fiber.New()

		cfg := Config{
			BasePath:    "/",
			FilePath:    "doesnotexist-swagger.json",
			FileContent: swaggerJSON,
		}
		app.Use(New(cfg))

		w1 := performRequest("GET", "/docs", app)
		require.Equal(t, 200, w1.StatusCode)

		w2 := performRequest("GET", "/doesnotexist-swagger.json", app)
		require.Equal(t, 200, w2.StatusCode)

		w3 := performRequest("GET", "/notfound", app)
		require.Equal(t, 404, w3.StatusCode)
	})

	t.Run("Endpoint check with custom path", func(t *testing.T) {
		app := fiber.New()

		cfg := Config{
			BasePath:    "/",
			FilePath:    "doesnotexist-swagger.json",
			Path:        "swagger",
			FileContent: swaggerJSON,
		}
		app.Use(New(cfg))

		w1 := performRequest("GET", "/swagger", app)
		require.Equal(t, 200, w1.StatusCode)

		w2 := performRequest("GET", "/doesnotexist-swagger.json", app)
		require.Equal(t, 200, w2.StatusCode)

		w3 := performRequest("GET", "/notfound", app)
		require.Equal(t, 404, w3.StatusCode)
	})

	t.Run("Endpoint check with custom config and yaml spec", func(t *testing.T) {
		app := fiber.New()

		cfg := Config{
			BasePath:    "/",
			FilePath:    "./doesnotexist-swagger.yaml",
			FileContent: swaggerYAML,
		}
		app.Use(New(cfg))

		w1 := performRequest("GET", "/docs", app)
		require.Equal(t, 200, w1.StatusCode)

		w2 := performRequest("GET", "/doesnotexist-swagger.yaml", app)
		require.Equal(t, 200, w2.StatusCode)

		w3 := performRequest("GET", "/notfound", app)
		require.Equal(t, 404, w3.StatusCode)
	})

	t.Run("Endpoint check with custom path and yaml spec", func(t *testing.T) {
		app := fiber.New()

		cfg := Config{
			BasePath:    "/",
			FilePath:    "doesnotexist-swagger.yaml",
			Path:        "swagger",
			FileContent: swaggerYAML,
		}
		app.Use(New(cfg))

		w1 := performRequest("GET", "/swagger", app)
		require.Equal(t, 200, w1.StatusCode)

		w2 := performRequest("GET", "/doesnotexist-swagger.yaml", app)
		require.Equal(t, 200, w2.StatusCode)

		w3 := performRequest("GET", "/notfound", app)
		require.Equal(t, 404, w3.StatusCode)
	})

	t.Run("Endpoint check with empty custom config", func(t *testing.T) {
		app := fiber.New()

		cfg := Config{
			FileContent: swaggerJSON,
			FilePath:    "doesnotexist-swagger.json",
		}

		app.Use(New(cfg))

		w1 := performRequest("GET", "/docs", app)
		require.Equal(t, 200, w1.StatusCode)

		w2 := performRequest("GET", "/doesnotexist-swagger.json", app)
		require.Equal(t, 200, w2.StatusCode)

		w3 := performRequest("GET", "/notfound", app)
		require.Equal(t, 404, w3.StatusCode)
	})

	t.Run("Swagger file content not specified", func(t *testing.T) {
		app := fiber.New()

		cfg := Config{
			FilePath: "./docs/swagger.json",
		}

		require.Panics(t, func() {
			app.Use(New(cfg))
		}, "content not specified")
	})

	t.Run("Endpoint check with multiple Swagger instances", func(t *testing.T) {
		app := fiber.New()

		app.Use(New(Config{
			BasePath:    "/api/v1",
			FileContent: swaggerJSON,
			FilePath:    "doesnotexist-swagger.json",
		}))

		app.Use(New(Config{
			BasePath:    "/api/v2",
			FileContent: swaggerJSON,
			FilePath:    "doesnotexist-swagger.json",
		}))

		w1 := performRequest("GET", "/api/v1/docs", app)
		require.Equal(t, 200, w1.StatusCode)

		w2 := performRequest("GET", "/api/v1/doesnotexist-swagger.json", app)
		require.Equal(t, 200, w2.StatusCode)

		w3 := performRequest("GET", "/api/v2/docs", app)
		require.Equal(t, 200, w3.StatusCode)

		w4 := performRequest("GET", "/api/v2/doesnotexist-swagger.json", app)
		require.Equal(t, 200, w4.StatusCode)

		w5 := performRequest("GET", "/notfound", app)
		require.Equal(t, 404, w5.StatusCode)
	})

	t.Run("Endpoint check with custom routes", func(t *testing.T) {
		app := fiber.New()

		app.Use(New(Config{
			BasePath:    "/api/v1",
			FileContent: swaggerJSON,
			FilePath:    "doesnotexist-swagger.json",
		}))

		app.Get("/api/v1/tasks", func(c fiber.Ctx) error {
			return c.SendString("success")
		})

		app.Get("/api/v1", func(c fiber.Ctx) error {
			return c.SendString("success")
		})

		w1 := performRequest("GET", "/api/v1/docs", app)
		require.Equal(t, 200, w1.StatusCode)

		w2 := performRequest("GET", "/api/v1/doesnotexist-swagger.json", app)
		require.Equal(t, 200, w2.StatusCode)

		w3 := performRequest("GET", "/notfound", app)
		require.Equal(t, 404, w3.StatusCode)

		// Verify we can send request to handler with the same BasePath as the middleware
		w4 := performRequest("GET", "/api/v1/tasks", app)
		bodyBytes, err := io.ReadAll(w4.Body)
		require.NoError(t, err)
		require.Equal(t, 200, w4.StatusCode)
		require.Equal(t, "success", string(bodyBytes))

		// Verify handler in BasePath still works
		w5 := performRequest("GET", "/api/v1", app)
		bodyBytes, err = io.ReadAll(w5.Body)
		require.NoError(t, err)
		require.Equal(t, 200, w5.StatusCode)
		require.Equal(t, "success", string(bodyBytes))

		w6 := performRequest("GET", "/api/v1/", app)
		bodyBytes, err = io.ReadAll(w6.Body)
		require.NoError(t, err)
		require.Equal(t, 200, w6.StatusCode)
		require.Equal(t, "success", string(bodyBytes))
	})
}

func TestSpecWithoutKnownExtension(t *testing.T) {
	for contentType, spec := range map[string][]byte{"application/json": swaggerJSON, "application/yaml": swaggerYAML} {
		app := fiber.New()
		app.Use(New(Config{FilePath: "openapi", FileContent: spec}))

		resp := performRequest("GET", "/openapi", app)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Equal(t, contentType, resp.Header.Get("Content-Type"))
		require.Equal(t, spec, body)
	}
}

func TestPathsThatNeedEscaping(t *testing.T) {
	for _, unescapePath := range []bool{false, true} {
		app := fiber.New(fiber.Config{UnescapePath: unescapePath})
		app.Use(New(Config{
			BasePath:    "/my api",
			Path:        "döcs|#1",
			FilePath:    "100% spec[1]?.json",
			FileContent: swaggerJSON,
			Template:    "{{ .SpecURL }} {{ .OAuth2CallbackURL }}",
		}))

		status, page := getBody(t, app, "/my%20api/d%C3%B6cs%7C%231")
		require.Equal(t, fiber.StatusOK, status)
		require.Equal(t, "/my%20api/100%25%20spec%5B1%5D%3F.json /my%20api/d%C3%B6cs%7C%231/oauth2-callback", page)

		specURL, callbackURL, _ := strings.Cut(page, " ")
		status, spec := getBody(t, app, specURL)
		require.Equal(t, fiber.StatusOK, status)
		require.Equal(t, string(swaggerJSON), spec)

		status, callback := getBody(t, app, callbackURL)
		require.Equal(t, fiber.StatusOK, status)
		require.Contains(t, callback, "swaggerUIRedirectOauth2")
	}

	t.Run("Escapes in the config are kept", func(t *testing.T) {
		app := fiber.New()
		app.Use(New(Config{FilePath: "my%20spec.json", FileContent: swaggerJSON}))

		_, page := getBody(t, app, "/docs")
		require.Contains(t, page, `url: '\/my%20spec.json'`)
		status, _ := getBody(t, app, "/my%20spec.json")
		require.Equal(t, fiber.StatusOK, status)
	})
}

// getBody sends a GET request for target and returns the status code and body.
func getBody(t *testing.T, app *fiber.App, target string) (int, string) {
	t.Helper()

	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, target, nil), fiber.TestConfig{Timeout: 0, FailOnTimeout: false})
	require.NoError(t, err)
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	return resp.StatusCode, string(body)
}

// docsPage returns the Swagger UI page served at /docs with cfg.
func docsPage(t *testing.T, cfg Config) string {
	t.Helper()

	app := fiber.New()
	app.Use(New(cfg))

	status, page := getBody(t, app, "/docs")
	require.Equal(t, fiber.StatusOK, status)

	return page
}

func TestAssetURLs(t *testing.T) {
	t.Run("Default assets load from unpkg", func(t *testing.T) {
		page := docsPage(t, Config{})

		require.Contains(t, page, `src="https://unpkg.com/swagger-ui-dist/swagger-ui-bundle.js"`)
		require.Contains(t, page, `src="https://unpkg.com/swagger-ui-dist/swagger-ui-standalone-preset.js"`)
		require.Contains(t, page, `href="https://unpkg.com/swagger-ui-dist/swagger-ui.css"`)
		require.Contains(t, page, `href="https://unpkg.com/swagger-ui-dist/favicon-32x32.png"`)
		require.Contains(t, page, `href="https://unpkg.com/swagger-ui-dist/favicon-16x16.png"`)
	})

	t.Run("SwaggerDistURL loads every asset from that folder", func(t *testing.T) {
		page := docsPage(t, Config{SwaggerDistURL: "/swagger-ui"})

		require.Contains(t, page, `src="/swagger-ui/swagger-ui-bundle.js"`)
		require.Contains(t, page, `src="/swagger-ui/swagger-ui-standalone-preset.js"`)
		require.Contains(t, page, `href="/swagger-ui/swagger-ui.css"`)
		require.Contains(t, page, `href="/swagger-ui/favicon-32x32.png"`)
		require.Contains(t, page, `href="/swagger-ui/favicon-16x16.png"`)
		require.NotContains(t, page, "unpkg.com")
	})

	t.Run("SwaggerDistURL as an absolute URL with a trailing slash", func(t *testing.T) {
		page := docsPage(t, Config{SwaggerDistURL: "https://cdn.example.com/swagger-ui-dist/"})

		require.Contains(t, page, `src="https://cdn.example.com/swagger-ui-dist/swagger-ui-bundle.js"`)
		require.Contains(t, page, `src="https://cdn.example.com/swagger-ui-dist/swagger-ui-standalone-preset.js"`)
		require.Contains(t, page, `href="https://cdn.example.com/swagger-ui-dist/swagger-ui.css"`)
		require.Contains(t, page, `href="https://cdn.example.com/swagger-ui-dist/favicon-32x32.png"`)
		require.Contains(t, page, `href="https://cdn.example.com/swagger-ui-dist/favicon-16x16.png"`)
		require.NotContains(t, page, "unpkg.com")
	})

	t.Run("Asset URLs override SwaggerDistURL", func(t *testing.T) {
		page := docsPage(t, Config{
			SwaggerDistURL:   "/swagger-ui",
			SwaggerStylesURL: "/theme/swagger-ui.css",
			Favicon32:        "/favicon.png",
		})

		require.Contains(t, page, `src="/swagger-ui/swagger-ui-bundle.js"`)
		require.Contains(t, page, `src="/swagger-ui/swagger-ui-standalone-preset.js"`)
		require.Contains(t, page, `href="/theme/swagger-ui.css"`)
		require.Contains(t, page, `href="/favicon.png"`)
		require.Contains(t, page, `href="/swagger-ui/favicon-16x16.png"`)
		require.NotContains(t, page, "/swagger-ui/swagger-ui.css")
		require.NotContains(t, page, "/swagger-ui/favicon-32x32.png")
		require.NotContains(t, page, "unpkg.com")
	})

	t.Run("Asset URLs without SwaggerDistURL", func(t *testing.T) {
		page := docsPage(t, Config{
			SwaggerURL:       "/assets/bundle.js",
			SwaggerPresetURL: "/assets/preset.js",
			SwaggerStylesURL: "/assets/styles.css",
			Favicon32:        "/assets/favicon-32.png",
			Favicon16:        "/assets/favicon-16.png",
		})

		require.Contains(t, page, `src="/assets/bundle.js"`)
		require.Contains(t, page, `src="/assets/preset.js"`)
		require.Contains(t, page, `href="/assets/styles.css"`)
		require.Contains(t, page, `href="/assets/favicon-32.png"`)
		require.Contains(t, page, `href="/assets/favicon-16.png"`)
		require.NotContains(t, page, "unpkg.com")
	})

	t.Run("A single favicon is used for both sizes", func(t *testing.T) {
		for _, cfg := range []Config{{Favicon32: "/favicon.png"}, {Favicon16: "/favicon.png"}} {
			page := docsPage(t, cfg)

			require.Equal(t, 2, strings.Count(page, `href="/favicon.png"`))
			require.NotContains(t, page, "favicon-32x32.png")
			require.NotContains(t, page, "favicon-16x16.png")
		}
	})
}

func TestTemplate(t *testing.T) {
	t.Run("Custom template renders the page", func(t *testing.T) {
		page := docsPage(t, Config{
			Title:          "Custom docs",
			SwaggerDistURL: "/swagger-ui",
			Template: `<title>{{ .Title }}</title>` +
				`<link rel="stylesheet" href="{{ .SwaggerStylesURL }}">` +
				`<link rel="icon" href="{{ .Favicon32 }}" sizes="32x32">` +
				`<link rel="icon" href="{{ .Favicon16 }}" sizes="16x16">` +
				`<script src="{{ .AssetsURL }}"></script>` +
				`<script src="{{ .SwaggerPresetURL }}"></script>` +
				`<p>{{ .SpecURL }} {{ .OAuth2CallbackURL }} {{ .BasePath }} {{ .Path }}</p>`,
		})

		require.Equal(t, `<title>Custom docs</title>`+
			`<link rel="stylesheet" href="/swagger-ui/swagger-ui.css">`+
			`<link rel="icon" href="/swagger-ui/favicon-32x32.png" sizes="32x32">`+
			`<link rel="icon" href="/swagger-ui/favicon-16x16.png" sizes="16x16">`+
			`<script src="/swagger-ui/swagger-ui-bundle.js"></script>`+
			`<script src="/swagger-ui/swagger-ui-standalone-preset.js"></script>`+
			`<p>/swagger.json /docs/oauth2-callback / docs</p>`, page)
	})

	t.Run("Without a template the default page is served", func(t *testing.T) {
		page := docsPage(t, Config{Template: ""})

		require.Contains(t, page, `<title>Fiber API documentation</title>`)
		require.Contains(t, page, `<div id="swagger-ui"></div>`)
		require.Contains(t, page, `SwaggerUIBundle(`)
	})

	t.Run("Invalid template panics", func(t *testing.T) {
		// templatePanic returns the error New panics with for tpl
		templatePanic := func(tpl string) (err error) {
			defer func() {
				r := recover()
				require.NotNil(t, r, "New did not panic")
				var ok bool
				err, ok = r.(error)
				require.True(t, ok, "New panicked with %v", r)
			}()
			New(Config{Template: tpl})
			return nil
		}

		require.ErrorContains(t, templatePanic("{{ .Title "), "template: swaggerui", "template that does not parse")
		require.ErrorContains(t, templatePanic("{{ .Unknown }}"), "cannot execute template", "template that does not execute")
	})
}

func TestSelfHostedAssets(t *testing.T) {
	assets := fstest.MapFS{
		"swagger-ui-bundle.js":            {Data: []byte("bundle")},
		"swagger-ui-standalone-preset.js": {Data: []byte("preset")},
		"swagger-ui.css":                  {Data: []byte("styles")},
		"favicon-32x32.png":               {Data: []byte("favicon 32")},
		"favicon-16x16.png":               {Data: []byte("favicon 16")},
	}

	app := fiber.New()
	app.Use("/swagger-ui", static.New("", static.Config{FS: assets}))
	app.Use(New(Config{SwaggerDistURL: "/swagger-ui"}))

	status, page := getBody(t, app, "/docs")
	require.Equal(t, fiber.StatusOK, status)
	require.NotContains(t, page, "unpkg.com")

	for name, file := range assets {
		assetURL := "/swagger-ui/" + name
		require.Contains(t, page, `"`+assetURL+`"`)

		status, body := getBody(t, app, assetURL)
		require.Equal(t, fiber.StatusOK, status, assetURL)
		require.Equal(t, string(file.Data), body, assetURL)
	}
}

func TestOAuth2Callback(t *testing.T) {
	// Marker from the docui script that hands an OAuth2 login back to Swagger UI
	const callbackMarker = "window.opener.swaggerUIRedirectOauth2"

	requireCallback := func(t *testing.T, app *fiber.App, target string) {
		t.Helper()

		resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, target, nil), fiber.TestConfig{Timeout: 0, FailOnTimeout: false})
		require.NoError(t, err)
		defer resp.Body.Close()

		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Equal(t, fiber.StatusOK, resp.StatusCode, target)
		require.Equal(t, "text/html; charset=utf-8", resp.Header.Get(fiber.HeaderContentType), target)
		require.Contains(t, string(body), callbackMarker, target)
	}

	t.Run("Callback page is served", func(t *testing.T) {
		app := fiber.New()
		app.Use(New())

		requireCallback(t, app, "/docs/oauth2-callback")
		requireCallback(t, app, "/docs/oauth2-callback?code=abc&state=xyz")
	})

	t.Run("Default page sends the callback path", func(t *testing.T) {
		page := docsPage(t, Config{})

		require.Contains(t, page, `oauth2RedirectUrl: '\/docs\/oauth2-callback'`)
	})

	t.Run("Callback follows BasePath and Path", func(t *testing.T) {
		app := fiber.New()
		app.Use(New(Config{BasePath: "/api/v1", Path: "swagger"}))

		requireCallback(t, app, "/api/v1/swagger/oauth2-callback")

		status, _ := getBody(t, app, "/docs/oauth2-callback")
		require.Equal(t, fiber.StatusNotFound, status)
	})

	t.Run("BasePath without a leading slash", func(t *testing.T) {
		app := fiber.New()
		app.Use(New(Config{BasePath: "api"}))

		status, _ := getBody(t, app, "/api/docs")
		require.Equal(t, fiber.StatusOK, status)
		requireCallback(t, app, "/api/docs/oauth2-callback")
	})

	t.Run("Next skips the callback", func(t *testing.T) {
		app := fiber.New()
		app.Use(New(Config{Next: func(fiber.Ctx) bool { return true }}))

		status, _ := getBody(t, app, "/docs/oauth2-callback")
		require.Equal(t, fiber.StatusNotFound, status)
	})

	t.Run("Callback with multiple Swagger instances", func(t *testing.T) {
		app := fiber.New()
		app.Use(New(Config{BasePath: "/api/v1"}))
		app.Use(New(Config{BasePath: "/api/v2"}))

		requireCallback(t, app, "/api/v1/docs/oauth2-callback")
		requireCallback(t, app, "/api/v2/docs/oauth2-callback")
	})

	t.Run("Template does not replace the callback page", func(t *testing.T) {
		app := fiber.New()
		app.Use(New(Config{Template: "<p>custom page</p>"}))

		status, page := getBody(t, app, "/docs")
		require.Equal(t, fiber.StatusOK, status)
		require.Equal(t, "<p>custom page</p>", page)

		requireCallback(t, app, "/docs/oauth2-callback")
		_, callback := getBody(t, app, "/docs/oauth2-callback")
		require.NotContains(t, callback, "custom page")
	})

	t.Run("OAuth2CallbackURL is sent to the provider and the callback keeps its path", func(t *testing.T) {
		const callbackURL = "https://api.example.com/docs/oauth2-callback"

		app := fiber.New()
		app.Use(New(Config{OAuth2CallbackURL: callbackURL}))

		status, page := getBody(t, app, "/docs")
		require.Equal(t, fiber.StatusOK, status)
		require.Contains(t, page, `oauth2RedirectUrl: 'https:\/\/api.example.com\/docs\/oauth2-callback'`)

		requireCallback(t, app, "/docs/oauth2-callback")

		page = docsPage(t, Config{OAuth2CallbackURL: callbackURL, Template: "{{ .OAuth2CallbackURL }}"})
		require.Equal(t, callbackURL, page)
	})
}

// Fiber runs the Use chain for a request it refused to read and keeps the headers set there for its error response.
func TestRefusedRequestIsLeftToFiber(t *testing.T) {
	for _, target := range []string{"/docs", "/docs/oauth2-callback", "/swagger.json"} {
		var headers map[string][]string
		app := fiber.New(fiber.Config{Immutable: true, BodyLimit: 1, ErrorHandler: func(c fiber.Ctx, _ error) error {
			headers = c.GetRespHeaders()
			return nil
		}})
		app.Use(New())

		req := httptest.NewRequest(fiber.MethodPost, target, strings.NewReader("too large"))
		_, err := app.Test(req, fiber.TestConfig{Timeout: 0})
		require.Error(t, err, "Test reports the read error of a refused request")
		require.Equal(t, map[string][]string{fiber.HeaderContentType: {fiber.MIMETextPlainCharsetUTF8}}, headers, target)
	}
}

func TestMethods(t *testing.T) {
	app := fiber.New()
	app.Use(New())
	app.Post("/tasks", func(c fiber.Ctx) error { return c.SendString("success") })

	for _, target := range []string{"/docs", "/docs/oauth2-callback", "/swagger.json"} {
		for _, method := range app.Config().RequestMethods {
			status, allow := fiber.StatusMethodNotAllowed, "GET, HEAD"
			if method == fiber.MethodGet || method == fiber.MethodHead {
				status, allow = fiber.StatusOK, ""
			}

			resp := performRequest(method, target, app)
			require.Equal(t, status, resp.StatusCode, "%s %s", method, target)
			require.Equal(t, allow, resp.Header.Get(fiber.HeaderAllow), "%s %s", method, target)
		}
	}

	// Routes on other paths keep their methods
	require.Equal(t, fiber.StatusOK, performRequest(fiber.MethodPost, "/tasks", app).StatusCode)
}

func TestNextFromConfigDefault(t *testing.T) {
	original := ConfigDefault
	t.Cleanup(func() { ConfigDefault = original })
	ConfigDefault.Next = func(fiber.Ctx) bool { return true }

	app := fiber.New()
	app.Use(New(Config{Title: "Billing"}))

	status, _ := getBody(t, app, "/docs")
	require.Equal(t, fiber.StatusNotFound, status)
}
