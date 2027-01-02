package swaggo

import (
	"io"
	"mime"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
	"github.com/gofiber/fiber/v3/middleware/cache"
	"github.com/swaggo/swag"
)

type mockedSwag struct{}

func (s *mockedSwag) ReadDoc() string {
	return `{
    "swagger": "2.0",
    "info": {
        "description": "This is a sample server.",
        "title": "Swagger Example API",
        "termsOfService": "http://swagger.io/terms/",
        "contact": {
            "name": "API Support",
            "url": "http://www.swagger.io/support",
            "email": "support@swagger.io"
        },
        "license": {
            "name": "Apache 2.0",
            "url": "http://www.apache.org/licenses/LICENSE-2.0.html"
        },
        "version": "1.0"
    },
    "host": "petstore.swagger.io",
    "basePath": "/v2",
    "paths": {}
}`
}

var (
	registrationOnce sync.Once
)

func Test_Swagger(t *testing.T) {
	app := fiber.New()

	registrationOnce.Do(func() {
		swag.Register(swag.Name, &mockedSwag{})
	})

	app.Get("/swag/*", HandlerDefault)

	tests := []struct {
		name        string
		url         string
		statusCode  int
		contentType string
		location    string
	}{
		{
			name:        "Should be returns status 200 with 'text/html' content-type",
			url:         "/swag/index.html",
			statusCode:  200,
			contentType: "text/html",
		},
		{
			name:        "Should be returns status 200 with 'application/json' content-type",
			url:         "/swag/doc.json",
			statusCode:  200,
			contentType: "application/json",
		},
		{
			name:        "Should be returns status 200 with 'image/png' content-type",
			url:         "/swag/favicon-16x16.png",
			statusCode:  200,
			contentType: "image/png",
		},
		{
			name:       "Should return status 301",
			url:        "/swag/",
			statusCode: 301,
			location:   "/swag/index.html",
		},
		{
			name:       "Should return status 404",
			url:        "/swag/notfound",
			statusCode: 404,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, tt.url, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Host = "localhost"

			resp, err := app.Test(req)
			if err != nil {
				t.Fatal(err)
			}

			if resp.StatusCode != tt.statusCode {
				t.Fatalf(`StatusCode: got %v - expected %v`, resp.StatusCode, tt.statusCode)
			}

			if tt.contentType != "" {
				ct := resp.Header.Get("Content-Type")
				mediaType, _, err := mime.ParseMediaType(ct)
				if err != nil {
					t.Fatalf("invalid content type %q: %v", ct, err)
				}
				if mediaType != tt.contentType {
					t.Fatalf(`Content-Type: got %s - expected %s`, mediaType, tt.contentType)
				}
			}

			if tt.location != "" {
				location := resp.Header.Get("Location")
				if location != tt.location {
					t.Fatalf(`Location: got %s - expected %s`, location, tt.location)
				}
			}
		})
	}
}

func Test_Swagger_HandlerDefault_Uses_Changed_ConfigDefault(t *testing.T) {
	original := ConfigDefault
	t.Cleanup(func() { ConfigDefault = original })
	ConfigDefault.Title = "Changed"

	app := fiber.New()
	app.Get("/swag/*", HandlerDefault)

	if _, body := swaggerRequest(t, app, "/swag/index.html", ""); !strings.Contains(body, "<title>Changed</title>") {
		t.Fatal("the page does not have the title set in ConfigDefault")
	}
}

// app.Test connects from 0.0.0.0.
var trustTestProxy = fiber.Config{
	TrustProxy:       true,
	TrustProxyConfig: fiber.TrustProxyConfig{Proxies: []string{"0.0.0.0"}},
}

func Test_Swagger_Proxy_Redirect(t *testing.T) {
	app := fiber.New(trustTestProxy)

	registrationOnce.Do(func() {
		swag.Register(swag.Name, &mockedSwag{})
	})

	app.Get("/swag/*", New())

	statusCode := 301
	location := "/custom/path/swag/index.html"

	t.Run("Should return status 301 with proxy redirect", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, "/swag/", nil)
		if err != nil {
			t.Fatal(err)
		}

		req.Host = "localhost"
		req.Header.Set("X-Forwarded-Prefix", "/custom/path/")

		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}

		if resp.StatusCode != statusCode {
			t.Fatalf(`StatusCode: got %v - expected %v`, resp.StatusCode, statusCode)
		}

		if location != "" {
			responseLocation := resp.Header.Get("Location")
			if responseLocation != location {
				t.Fatalf(`Location: got %s - expected %s`, responseLocation, location)
			}
		}
	})
}

func swaggerRequest(t *testing.T, app *fiber.App, url, forwardedPrefix string) (*http.Response, string) {
	t.Helper()

	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "localhost"
	if forwardedPrefix != "" {
		req.Header.Set("X-Forwarded-Prefix", forwardedPrefix)
	}

	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(body)
}

func Test_Swagger_Forwarded_Prefix_Requires_Trusted_Proxy(t *testing.T) {
	registrationOnce.Do(func() {
		swag.Register(swag.Name, &mockedSwag{})
	})

	configs := map[string]fiber.Config{
		"TrustProxy disabled": {},
		"peer not listed": {
			TrustProxy:       true,
			TrustProxyConfig: fiber.TrustProxyConfig{Proxies: []string{"10.0.0.1"}},
		},
	}

	for name, cfg := range configs {
		t.Run(name, func(t *testing.T) {
			app := fiber.New(cfg)
			app.Get("/swag/*", New())

			resp, _ := swaggerRequest(t, app, "/swag/", "/custom/path")
			if location := resp.Header.Get("Location"); location != "/swag/index.html" {
				t.Fatalf(`Location: got %s - expected /swag/index.html`, location)
			}
			if cc := resp.Header.Get("Cache-Control"); cc != "private" {
				t.Fatalf(`Cache-Control: got %q - expected private`, cc)
			}

			_, body := swaggerRequest(t, app, "/swag/index.html", "/custom/path")
			if !strings.Contains(body, `"url":"/swag/doc.json"`) {
				t.Fatal(`index.html does not load the spec from /swag/doc.json`)
			}
		})
	}
}

func Test_Swagger_Forwarded_Prefix_Stays_On_Origin(t *testing.T) {
	registrationOnce.Do(func() {
		swag.Register(swag.Name, &mockedSwag{})
	})

	app := fiber.New(trustTestProxy)
	app.Get("/swag/*", New())

	tests := []struct {
		prefix   string
		location string
	}{
		{prefix: "/custom/../other//path/", location: "/other/path/swag/index.html"},
		{prefix: `\\other.example`, location: "/swag/index.html"},
		{prefix: `/\other.example`, location: "/swag/index.html"},
		{prefix: "//other.example", location: "/swag/index.html"},
		{prefix: "https://other.example", location: "/swag/index.html"},
		{prefix: "other.example", location: "/swag/index.html"},
		{prefix: "/custom?x=1", location: "/swag/index.html"},
		{prefix: "/custom#frag", location: "/swag/index.html"},
		{prefix: "/custom\tpath", location: "/swag/index.html"},
	}

	for _, tt := range tests {
		t.Run(tt.prefix, func(t *testing.T) {
			resp, _ := swaggerRequest(t, app, "/swag/", tt.prefix)
			if resp.StatusCode != fiber.StatusMovedPermanently {
				t.Fatalf(`StatusCode: got %v - expected %v`, resp.StatusCode, fiber.StatusMovedPermanently)
			}
			if location := resp.Header.Get("Location"); location != tt.location {
				t.Fatalf(`Location: got %s - expected %s`, location, tt.location)
			}

			_, body := swaggerRequest(t, app, "/swag/index.html", tt.prefix)
			specURL := strings.TrimSuffix(tt.location, "index.html") + "doc.json"
			if !strings.Contains(body, `"url":"`+specURL+`"`) {
				t.Fatalf(`index.html does not load the spec from %s`, specURL)
			}
		})
	}
}

func Test_Swagger_Forwarded_Prefix_Not_Shared_By_Cache(t *testing.T) {
	registrationOnce.Do(func() {
		swag.Register(swag.Name, &mockedSwag{})
	})

	app := fiber.New(trustTestProxy)
	app.Get("/swag/*", cache.New(), New())

	for _, url := range []string{"/swag/", "/swag/index.html"} {
		t.Run(url, func(t *testing.T) {
			resp, _ := swaggerRequest(t, app, url, "/other")
			if vary := resp.Header.Get("Vary"); !strings.Contains(vary, "X-Forwarded-Prefix") {
				t.Fatalf(`Vary: got %q - expected X-Forwarded-Prefix`, vary)
			}
			if cc := resp.Header.Get("Cache-Control"); cc != "private" {
				t.Fatalf(`Cache-Control: got %q - expected private`, cc)
			}

			resp, body := swaggerRequest(t, app, url, "")
			if location := resp.Header.Get("Location"); strings.Contains(location, "/other") {
				t.Fatalf(`Location: got %s from another client's cached response`, location)
			}
			if strings.Contains(body, "/other") {
				t.Fatal(`index.html is another client's cached response`)
			}
		})
	}
}

func Test_Swagger_Ignored_Forwarded_Prefix_Not_Cached(t *testing.T) {
	registrationOnce.Do(func() {
		swag.Register(swag.Name, &mockedSwag{})
	})

	proxy := &net.TCPAddr{IP: net.IPv4(10, 0, 0, 1)}
	peer := &net.TCPAddr{IP: net.IPv4(203, 0, 113, 1)}
	app := fiber.New(fiber.Config{
		TrustProxy:       true,
		TrustProxyConfig: fiber.TrustProxyConfig{Proxies: []string{proxy.IP.String()}},
	})
	app.Use(func(c fiber.Ctx) error {
		c.RequestCtx().SetRemoteAddr(peer)
		return c.Next()
	})
	app.Get("/swag/*", cache.New(), New())

	swaggerRequest(t, app, "/swag/", "/tenant")
	swaggerRequest(t, app, "/swag/index.html", "/tenant")

	peer = proxy
	resp, _ := swaggerRequest(t, app, "/swag/", "/tenant")
	if location := resp.Header.Get("Location"); location != "/tenant/swag/index.html" {
		t.Fatalf(`Location: got %s - expected /tenant/swag/index.html`, location)
	}
	_, body := swaggerRequest(t, app, "/swag/index.html", "/tenant")
	if !strings.Contains(body, `"url":"/tenant/swag/doc.json"`) {
		t.Fatal(`index.html does not load the spec from /tenant/swag/doc.json`)
	}
}

// RFC 9110 Section 5.1: field names are case-insensitive, also where the app
// keeps them as sent.
func Test_Swagger_Forwarded_Prefix_In_Any_Case(t *testing.T) {
	cfg := trustTestProxy
	cfg.DisableHeaderNormalizing = true
	app := fiber.New(cfg)
	app.Get("/swag/*", New())

	req := httptest.NewRequest(http.MethodGet, "/swag/", nil)
	req.Header["x-forwarded-prefix"] = []string{"/tenant"}
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	if location := resp.Header.Get("Location"); location != "/tenant/swag/index.html" {
		t.Errorf(`Location: got %q - expected /tenant/swag/index.html`, location)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "private" {
		t.Errorf(`Cache-Control: got %q - expected private`, cc)
	}
}

func Test_Swagger_Forwarded_Prefix_Keeps_Cache_Control(t *testing.T) {
	registrationOnce.Do(func() {
		swag.Register(swag.Name, &mockedSwag{})
	})

	tests := []struct {
		upstream string
		expected string
	}{
		{upstream: "no-store", expected: "no-store, private"},
		{upstream: "private", expected: "private"},
	}

	for _, tt := range tests {
		t.Run(tt.upstream, func(t *testing.T) {
			app := fiber.New(trustTestProxy)
			app.Get("/swag/*", func(c fiber.Ctx) error {
				c.Set(fiber.HeaderCacheControl, tt.upstream)
				return c.Next()
			}, New())

			for _, url := range []string{"/swag/", "/swag/index.html"} {
				resp, _ := swaggerRequest(t, app, url, "/tenant")
				if cc := resp.Header.Get("Cache-Control"); cc != tt.expected {
					t.Fatalf(`%s Cache-Control: got %q - expected %q`, url, cc, tt.expected)
				}
			}
		})
	}
}

func Test_Swagger_Escaped_Last_Segment(t *testing.T) {
	registrationOnce.Do(func() {
		swag.Register(swag.Name, &mockedSwag{})
	})

	app := fiber.New(fiber.Config{UnescapePath: true})
	app.Get("/swag/*", New())

	for url, statusCode := range map[string]int{
		"/uploads/mallory/..%2F..%2Fswag%2Findex.html":    fiber.StatusNotFound,
		"/uploads/mallory/..%2f..%2fswag%2f%2findex.html": fiber.StatusNotFound,
		"/swag%2Findex.html":                              fiber.StatusNotFound,
		"/swag/index%2Ehtml":                              fiber.StatusNotFound,
		"/swag/%FF/swagger-ui.css":                        fiber.StatusNotFound,
		"/swag/index.html":                                fiber.StatusOK,
		"/swag/swagger-ui-bundle.js":                      fiber.StatusOK,
		"/swag/..%2Fswag/index.html":                      fiber.StatusOK,
		"/swag/":                                          fiber.StatusMovedPermanently,
	} {
		resp, _ := swaggerRequest(t, app, url, "")
		if resp.StatusCode != statusCode {
			t.Fatalf("%s: got %d, expected %d", url, resp.StatusCode, statusCode)
		}
	}
}

// The adaptor sets the request line to the decoded path, so only the page still
// knows the path its relative URLs are resolved against.
func Test_Swagger_Scripts_Depend_On_Page_Location(t *testing.T) {
	app := fiber.New(fiber.Config{UnescapePath: true})
	app.Use(adaptor.HTTPMiddleware(func(next http.Handler) http.Handler { return next }))
	app.Get("/swag/*", New())

	for _, page := range []string{"index.html", "%2Findex.html", "oauth2-redirect.html"} {
		_, body := swaggerRequest(t, app, "/uploads/someone/..%2F..%2Fswag%2F"+page, "")
		checked := strings.Contains(body, `if (location.pathname.split("/").pop().includes("%"))`)
		if strings.Contains(body, "<script src=") || checked != (page == "index.html") {
			t.Errorf("%s loads scripts from any directory it is opened in", page)
		}
	}
}

func Test_Swagger_Refused_Request_Not_Served(t *testing.T) {
	var contentType string
	app := fiber.New(fiber.Config{BodyLimit: 1, ErrorHandler: func(c fiber.Ctx, err error) error {
		contentType = c.GetRespHeader(fiber.HeaderContentType)
		return fiber.DefaultErrorHandler(c, err)
	}})
	app.Use("/swag/*", New())

	// For a request the server could not read, Test returns the read error and no response.
	if _, err := app.Test(httptest.NewRequest(http.MethodPost, "/swag/index.html", strings.NewReader("too large"))); err == nil {
		t.Fatal("the body over BodyLimit was not refused")
	}
	if contentType != fiber.MIMETextPlainCharsetUTF8 {
		t.Fatalf("Content-Type: got %s - expected %s", contentType, fiber.MIMETextPlainCharsetUTF8)
	}
}

// RFC 9110 Section 10.2.2: Location is a URI-reference, so its path holds only
// the characters of RFC 3986 Section 3.3.
func Test_Swagger_Redirect_Location_Is_URI_Reference(t *testing.T) {
	tests := []struct {
		name     string
		unescape bool
		route    string
		url      string
		prefix   string
		location string
	}{
		{name: "prefix with characters no URI has", route: "/swag/*", url: "/swag/", prefix: "/a[^`{|}]", location: "/a%5B%5E%60%7B%7C%7D%5D/swag/index.html"},
		{name: "prefix with stray percent", route: "/swag/*", url: "/swag/", prefix: "/a%zz%", location: "/a%25zz%25/swag/index.html"},
		{name: "prefix with escapes", route: "/swag/*", url: "/swag/", prefix: "/a%20b%2Fc:@", location: "/a%20b%2Fc:@/swag/index.html"},
		{name: "route path", route: "/a[b]/*", url: "/a[b]/", location: "/a%5Bb%5D/index.html"},
		{name: "decoded route path", unescape: true, route: "/a#b 100%25/*", url: "/a%23b%20100%2525/", location: "/a%23b%20100%2525/index.html"},
		{name: "path of another authority", route: "/:a?/:b/*", url: "http://localhost//other.example/", location: "/other.example/index.html"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := trustTestProxy
			cfg.UnescapePath = tt.unescape
			app := fiber.New(cfg)
			app.Get(tt.route, New())

			resp, _ := swaggerRequest(t, app, tt.url, tt.prefix)
			if location := resp.Header.Get("Location"); location != tt.location {
				t.Fatalf(`Location: got %q - expected %q`, location, tt.location)
			}
		})
	}
}

// RFC 9110 Section 15.4.2: Location refers to the new URI of the target
// resource, which the route pattern is not.
func Test_Swagger_Redirect_Location_Keeps_Route_Parameters(t *testing.T) {
	registrationOnce.Do(func() {
		swag.Register(swag.Name, &mockedSwag{})
	})

	tests := []struct {
		route string
		url   string
		base  string
	}{
		{route: "/:version/swag/*", url: "/v1/swag/", base: "/v1/swag/"},
		{route: "/:version/swag/*", url: "/v1/swag", base: "/v1/swag/"},
		{route: "/:version/swag/*/", url: "/v1/swag/", base: "/v1/swag/"},
		{route: "/:version?/swag/*", url: "/v1/swag/", base: "/v1/swag/"},
		{route: "/:id<int>/swag/*", url: "/7/swag/", base: "/7/swag/"},
		{route: `/a\:b/*`, url: "/a:b/", base: "/a:b/"},
	}

	handler := New()
	for _, tt := range tests {
		t.Run(tt.route+" "+tt.url, func(t *testing.T) {
			app := fiber.New()
			app.Get(tt.route, handler)

			resp, _ := swaggerRequest(t, app, "http://localhost"+tt.url, "")
			location := resp.Header.Get("Location")
			if location != tt.base+"index.html" {
				t.Fatalf(`Location: got %q - expected %q`, location, tt.base+"index.html")
			}

			resp, body := swaggerRequest(t, app, location, "")
			if resp.StatusCode != fiber.StatusOK || !strings.Contains(body, `"url":"`+tt.base+`doc.json"`) {
				t.Fatalf(`%s: got status %d or a spec URL other than %sdoc.json`, location, resp.StatusCode, tt.base)
			}
		})
	}
}

func Test_Swagger_Spec_URL_Trailing_Slash(t *testing.T) {
	registrationOnce.Do(func() {
		swag.Register(swag.Name, &mockedSwag{})
	})

	app := fiber.New()
	app.Get("/swag/*", New())

	_, body := swaggerRequest(t, app, "http://localhost/swag/index.html/", "")
	if !strings.Contains(body, `"url":"/swag/doc.json"`) {
		t.Fatal("expected the spec URL /swag/doc.json")
	}
}

func Test_Swagger_Redirect_Location_From_Route_Without_Wildcard(t *testing.T) {
	app := fiber.New()
	handler := New()
	app.Get("/:version/swag", handler)
	app.Get("/:version/swag/*", handler)

	resp, _ := swaggerRequest(t, app, "/v1/swag", "")
	if location := resp.Header.Get("Location"); location != "/v1/swag/index.html" {
		t.Fatalf(`Location: got %q - expected /v1/swag/index.html`, location)
	}
}

// barrierSwag holds every ReadDoc call until all the expected ones have arrived,
// so the requests are in the handler at the same time.
type barrierSwag struct {
	wg sync.WaitGroup
}

func (s *barrierSwag) ReadDoc() string {
	s.wg.Done()
	s.wg.Wait()
	return (&mockedSwag{}).ReadDoc()
}

var (
	barrierDoc          = &barrierSwag{}
	barrierRegistration sync.Once
)

func Test_Swagger_ConcurrentDocRequests(t *testing.T) {
	const instanceName = "concurrent"
	barrierRegistration.Do(func() {
		swag.Register(instanceName, barrierDoc)
	})

	app := fiber.New()
	app.Get("/swag/*", New(Config{InstanceName: instanceName}))

	const requests = 2
	barrierDoc.wg.Add(requests)
	expected := (&mockedSwag{}).ReadDoc()

	var wg sync.WaitGroup
	for range requests {
		wg.Add(1)
		go func() {
			defer wg.Done()

			req, err := http.NewRequest(http.MethodGet, "/swag/doc.json", nil)
			if err != nil {
				t.Errorf("new request: %v", err)
				return
			}
			resp, err := app.Test(req)
			if err != nil {
				t.Errorf("request: %v", err)
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("status: got %d, expected %d", resp.StatusCode, http.StatusOK)
			}
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Errorf("read body: %v", err)
				return
			}
			if string(body) != expected {
				t.Errorf("body: got %q, expected the registered document", body)
			}
		}()
	}
	wg.Wait()
}
