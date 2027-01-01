package swaggerui

import (
	"cmp"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"reflect"
	"strings"

	"github.com/go-openapi/runtime/server-middleware/docui"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
	"gopkg.in/yaml.v3"
)

// Config defines the config for middleware.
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

// ConfigDefault is the default config
var ConfigDefault = Config{
	Next:     nil,
	BasePath: "/",
	FilePath: "./swagger.json",
	Path:     "docs",
	Title:    "Fiber API documentation",
	CacheAge: 3600, // Default to 1 hour
}

// New creates a new middleware handler
func New(config ...Config) fiber.Handler {
	// Set default config
	cfg := ConfigDefault

	// Override config if provided
	if len(config) > 0 {
		cfg = config[0]

		// Set default values
		if cfg.Next == nil {
			cfg.Next = ConfigDefault.Next
		}
		if len(cfg.BasePath) == 0 {
			cfg.BasePath = ConfigDefault.BasePath
		}
		if len(cfg.FilePath) == 0 {
			cfg.FilePath = ConfigDefault.FilePath
		}
		if len(cfg.Path) == 0 {
			cfg.Path = ConfigDefault.Path
		}
		if len(cfg.Title) == 0 {
			cfg.Title = ConfigDefault.Title
		}
		if cfg.CacheAge == 0 {
			cfg.CacheAge = ConfigDefault.CacheAge
		}
		// max-age takes no negative number (RFC 9111 Section 1.2.2)
		cfg.CacheAge = max(cfg.CacheAge, 0)
	}

	rawSpec := cfg.FileContent
	if len(rawSpec) == 0 {
		// Verify Swagger file exists
		_, err := os.Stat(cfg.FilePath)
		if os.IsNotExist(err) {
			panic(fmt.Errorf("%s file does not exist", cfg.FilePath))
		}

		// Read Swagger Spec into memory
		rawSpec, err = os.ReadFile(cfg.FilePath)
		if err != nil {
			log.Fatalf("Failed to read provided Swagger file (%s): %v", cfg.FilePath, err.Error())
			panic(err)
		}
	}

	// Validate we have valid JSON or YAML
	var jsonData map[string]any
	errJSON := json.Unmarshal(rawSpec, &jsonData)
	var yamlData map[string]any
	errYAML := yaml.Unmarshal(rawSpec, &yamlData)

	if errJSON != nil && errYAML != nil {
		log.Fatalf("Failed to parse the Swagger spec as JSON or YAML: JSON error: %s, YAML error: %s", errJSON, errYAML)
		if len(cfg.FileContent) != 0 {
			panic(fmt.Errorf("Invalid Swagger spec: %s", string(rawSpec)))
		}
		panic(fmt.Errorf("Invalid Swagger spec file: %s", cfg.FilePath))
	}

	// Request paths start with "/", and docui adds it to BasePath too
	if !strings.HasPrefix(cfg.BasePath, "/") {
		cfg.BasePath = "/" + cfg.BasePath
	}

	// Generate URL path's for the middleware
	specPath := path.Join(cfg.BasePath, cfg.FilePath)
	swaggerUIPath := path.Join(cfg.BasePath, cfg.Path)
	oauth2CallbackPath := path.Join(swaggerUIPath, "oauth2-callback")

	// Browsers send these paths percent-encoded
	specURL := escapePath(specPath)
	swaggerUIURL := escapePath(swaggerUIPath)
	oauth2CallbackURL := escapePath(oauth2CallbackPath)

	// Serve the Swagger spec from memory
	contentType := "application/json"
	if strings.HasSuffix(specPath, ".yaml") || strings.HasSuffix(specPath, ".yml") || !json.Valid(rawSpec) {
		contentType = "application/yaml"
	}
	swaggerSpecHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", fmt.Sprintf("public, max-age=%d", cfg.CacheAge))
		if _, err := w.Write(rawSpec); err != nil {
			http.Error(w, "Error processing Swagger Spec", http.StatusInternalServerError)
		}
	})

	// Resolve the Swagger UI asset URLs
	resolveAssetURLs(&cfg)

	// Define UI Options. docui matches the decoded request path.
	uiOpts := []docui.Option{
		docui.WithUIBasePath(unescapePath(cfg.BasePath)),
		docui.WithSpecURL(specURL),
		docui.WithUIPath(unescapePath(cfg.Path)),
		docui.WithUITitle(cfg.Title),
	}
	if cfg.SwaggerURL != "" {
		uiOpts = append(uiOpts, docui.WithUIAssetsURL(cfg.SwaggerURL))
	}
	if cfg.Template != "" {
		uiOpts = append(uiOpts, docui.WithUITemplate(cfg.Template))
	}

	swaggerOpts := docui.SwaggerUIOptions{
		OAuth2CallbackURL: cmp.Or(cfg.OAuth2CallbackURL, oauth2CallbackURL),
		SwaggerPresetURL:  cfg.SwaggerPresetURL,
		SwaggerStylesURL:  cfg.SwaggerStylesURL,
		Favicon32:         cfg.Favicon32,
		Favicon16:         cfg.Favicon16,
	}
	uiOpts = append(uiOpts, docui.WithSwaggerUIOptions(swaggerOpts))

	// Serve the page that completes an OAuth2 login, given its path alone:
	// with the page's options, docui would match requests against an absolute
	// OAuth2CallbackURL and render Template instead of the callback script.
	// The title stays out too, since docui renders this page with
	// text/template.
	oauth2CallbackHandler := docui.SwaggerUIOAuth2Callback(swaggerSpecHandler,
		docui.WithSwaggerUIOptions(docui.SwaggerUIOptions{OAuth2CallbackURL: unescapePath(oauth2CallbackPath)}),
	)

	// Create UI middleware
	middlewareHandler := adaptor.HTTPHandler(docui.SwaggerUI(oauth2CallbackHandler, uiOpts...))

	// Return new handler
	return func(c fiber.Ctx) error {
		// Don't execute middleware if Next returns true
		if cfg.Next != nil && cfg.Next(c) {
			return c.Next()
		}

		// Only respond to requests to SwaggerUI, SpecURL (swagger.json) and the OAuth2 callback
		switch c.Path() {
		case swaggerUIPath, specPath, oauth2CallbackPath: // as configured
		case swaggerUIURL, specURL, oauth2CallbackURL: // percent-encoded
		default:
			return c.Next()
		}

		// No route guarding the page ran for a refused request, and the headers set for the page
		// would be sent with Fiber's answer to the refusal.
		if refused(c) {
			return c.Next()
		}

		// Mounted with app.Use, this runs for every method
		if method := c.Method(); method != fiber.MethodGet && method != fiber.MethodHead {
			c.Set(fiber.HeaderAllow, fiber.MethodGet+", "+fiber.MethodHead)
			return fiber.ErrMethodNotAllowed
		}

		// Pass Fiber context to handler
		return middlewareHandler(c)
	}
}

// replayPackage is the package of the key Fiber marks a refused request with. Being internal, it
// cannot be imported, so the key is recognised by the package its type belongs to.
var replayPackage = reflect.TypeFor[fiber.App]().PkgPath() + "/internal/errorreplay"

// refused reports whether the server refused this request while reading it. Fiber runs the Use
// chain for such a request all the same, with the routes skipped, discards the error and the body
// the chain produced, and sends its own answer with the headers the chain left.
func refused(c fiber.Ctx) (marked bool) {
	c.RequestCtx().VisitUserValuesAll(func(key, _ any) {
		marked = marked || (key != nil && reflect.TypeOf(key).PkgPath() == replayPackage)
	})
	return marked
}

// escapePath percent-encodes the characters of p that a URL path cannot hold,
// and a "%" that begins no escape. Escapes that p already has are kept.
func escapePath(p string) string {
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		c := p[i]
		escape := c <= ' ' || c >= 0x7f || strings.IndexByte("\"#<>?[\\]^`{|}", c) >= 0
		if c == '%' {
			_, err := url.PathUnescape(p[i:min(i+3, len(p))])
			escape = err != nil
		}
		if escape {
			fmt.Fprintf(&b, "%%%02X", c)
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// unescapePath returns p as the handlers see it in a request: decoded.
func unescapePath(p string) string {
	decoded, err := url.PathUnescape(escapePath(p))
	if err != nil { // not reached: escapePath leaves only valid escapes
		return p
	}
	return decoded
}

// resolveAssetURLs fills the asset URLs left empty with the matching file in
// SwaggerDistURL, if set, and uses a favicon given for one size only for both.
func resolveAssetURLs(cfg *Config) {
	if cfg.SwaggerDistURL != "" {
		// Concatenate: path.Join would turn "https://" into "https:/"
		base := strings.TrimRight(cfg.SwaggerDistURL, "/") + "/"
		cfg.SwaggerURL = cmp.Or(cfg.SwaggerURL, base+"swagger-ui-bundle.js")
		cfg.SwaggerPresetURL = cmp.Or(cfg.SwaggerPresetURL, base+"swagger-ui-standalone-preset.js")
		cfg.SwaggerStylesURL = cmp.Or(cfg.SwaggerStylesURL, base+"swagger-ui.css")
		cfg.Favicon32 = cmp.Or(cfg.Favicon32, base+"favicon-32x32.png")
		cfg.Favicon16 = cmp.Or(cfg.Favicon16, base+"favicon-16x16.png")
	}

	// docui loads both favicons from unpkg.com unless both are set
	cfg.Favicon16 = cmp.Or(cfg.Favicon16, cfg.Favicon32)
	cfg.Favicon32 = cmp.Or(cfg.Favicon32, cfg.Favicon16)
}
