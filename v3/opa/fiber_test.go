package opa

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/recover"
	"github.com/gofiber/utils/v2"
	"github.com/open-policy-agent/opa/v1/ast"
	"github.com/open-policy-agent/opa/v1/rego"
	"github.com/open-policy-agent/opa/v1/types"
	"github.com/stretchr/testify/assert"
)

func TestPanicWhenRegoQueryEmpty(t *testing.T) {
	app := fiber.New()

	assert.Panics(t, func() {
		app.Use(New(Config{}))
	})
}

func TestDefaultDeniedStatusCode400WhenConfigDeniedStatusCodeEmpty(t *testing.T) {
	app := fiber.New()
	module := `
package example.authz

import future.keywords

default allow := false
`

	cfg := Config{
		RegoQuery:             "data.example.authz.allow",
		RegoPolicy:            bytes.NewBufferString(module),
		DeniedResponseMessage: "not allowed",
	}
	app.Use(New(cfg))

	app.Get("/", func(ctx fiber.Ctx) error {
		return ctx.SendStatus(200)
	})

	r := httptest.NewRequest("GET", "/", nil)
	resp, _ := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})

	assert.Equal(t, 400, resp.StatusCode)

	readedBytes, err := io.ReadAll(resp.Body)
	assert.NoError(t, err)
	assert.Equal(t, "not allowed", utils.UnsafeString(readedBytes))
}

func TestOpaNotAllowedRegoPolicyShouldReturnConfigDeniedStatusCode(t *testing.T) {
	app := fiber.New()
	module := `
package example.authz

import future.keywords

default allow := false
`

	cfg := Config{
		RegoQuery:             "data.example.authz.allow",
		RegoPolicy:            bytes.NewBufferString(module),
		DeniedStatusCode:      401,
		DeniedResponseMessage: "not allowed",
	}
	app.Use(New(cfg))

	app.Get("/", func(ctx fiber.Ctx) error {
		return ctx.SendStatus(200)
	})

	r := httptest.NewRequest("GET", "/", nil)
	resp, _ := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})

	assert.Equal(t, 401, resp.StatusCode)

	readedBytes, err := io.ReadAll(resp.Body)
	assert.NoError(t, err)
	assert.Equal(t, "not allowed", utils.UnsafeString(readedBytes))
}

func TestOpaRequestMethodRegoPolicyShouldReturnConfigDeniedStatusCode(t *testing.T) {
	app := fiber.New()
	module := `
package example.authz

default allow := false

allow if {
        input.method == "GET"
}
`

	cfg := Config{
		RegoQuery:             "data.example.authz.allow",
		RegoPolicy:            bytes.NewBufferString(module),
		DeniedStatusCode:      fiber.StatusMethodNotAllowed,
		DeniedResponseMessage: "method not allowed",
	}
	app.Use(New(cfg))

	app.Get("/", func(ctx fiber.Ctx) error {
		return ctx.SendStatus(200)
	})

	r := httptest.NewRequest("POST", "/", nil)
	resp, _ := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})

	assert.Equal(t, fiber.StatusMethodNotAllowed, resp.StatusCode)

	readedBytes, err := io.ReadAll(resp.Body)
	assert.NoError(t, err)
	assert.Equal(t, "method not allowed", utils.UnsafeString(readedBytes))
}

func TestOpaRequestPathRegoPolicyShouldReturnOK(t *testing.T) {
	app := fiber.New()
	module := `
package example.authz

default allow := false

allow if {
        input.path == "/path"
}
`

	cfg := Config{
		RegoQuery:             "data.example.authz.allow",
		RegoPolicy:            bytes.NewBufferString(module),
		DeniedStatusCode:      fiber.StatusOK,
		DeniedResponseMessage: "OK",
	}
	app.Use(New(cfg))

	app.Post("/path", func(ctx fiber.Ctx) error {
		return ctx.SendStatus(200)
	})

	r := httptest.NewRequest("POST", "/path", nil)
	resp, _ := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})

	assert.Equal(t, fiber.StatusOK, resp.StatusCode)

	readedBytes, err := io.ReadAll(resp.Body)
	assert.NoError(t, err)
	assert.Equal(t, "OK", utils.UnsafeString(readedBytes))
}

func TestOpaQueryStringRegoPolicyShouldReturnOK(t *testing.T) {
	app := fiber.New()
	module := `
package example.authz

import future.keywords.in

default allow := false

allow if {
        input.query == {"testKey": ["testVal"]}
}
`

	cfg := Config{
		RegoQuery:             "data.example.authz.allow",
		RegoPolicy:            bytes.NewBufferString(module),
		IncludeQueryString:    true,
		DeniedStatusCode:      fiber.StatusBadRequest,
		DeniedResponseMessage: "bad request",
	}
	app.Use(New(cfg))

	app.Get("/test", func(ctx fiber.Ctx) error {
		return ctx.SendStatus(200)
	})

	r := httptest.NewRequest("GET", "/test?testKey=testVal", nil)
	resp, _ := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})

	assert.Equal(t, fiber.StatusOK, resp.StatusCode)

	readedBytes, err := io.ReadAll(resp.Body)
	assert.NoError(t, err)
	assert.Equal(t, "OK", utils.UnsafeString(readedBytes))
}

func TestOpaRequestHeadersRegoPolicyShouldReturnOK(t *testing.T) {
	app := fiber.New()
	module := `
package example.authz

import future.keywords.in

default allow := false

allow if {
        input.headers == {"testHeaderKey": "testHeaderVal"}
}
`

	cfg := Config{
		RegoQuery:             "data.example.authz.allow",
		RegoPolicy:            bytes.NewBufferString(module),
		IncludeQueryString:    true,
		DeniedStatusCode:      fiber.StatusBadRequest,
		DeniedResponseMessage: "bad request",
		IncludeHeaders:        []string{"testHeaderKey"},
	}
	app.Use(New(cfg))

	app.Get("/headers", func(ctx fiber.Ctx) error {
		return ctx.SendStatus(200)
	})

	r := httptest.NewRequest("GET", "/headers", nil)
	r.Header.Set("testHeaderKey", "testHeaderVal")
	resp, _ := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})

	assert.Equal(t, fiber.StatusOK, resp.StatusCode)

	readedBytes, err := io.ReadAll(resp.Body)
	assert.NoError(t, err)
	assert.Equal(t, "OK", utils.UnsafeString(readedBytes))
}

func TestOpaRequestWithCustomInput(t *testing.T) {
	app := fiber.New()
	module := `
package example.authz

default allow := false

allow if {
        input.custom == "test"
}
`

	cfg := Config{
		RegoQuery:             "data.example.authz.allow",
		RegoPolicy:            bytes.NewBufferString(module),
		IncludeQueryString:    true,
		DeniedStatusCode:      fiber.StatusBadRequest,
		DeniedResponseMessage: "bad request",
		InputCreationMethod: func(c fiber.Ctx) (map[string]interface{}, error) {
			return map[string]interface{}{
				"custom": "test",
			}, nil
		},
	}
	app.Use(New(cfg))

	app.Get("/headers", func(ctx fiber.Ctx) error {
		return ctx.SendStatus(200)
	})

	r := httptest.NewRequest("GET", "/headers", nil)
	resp, _ := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})

	assert.Equal(t, fiber.StatusOK, resp.StatusCode)

	readedBytes, err := io.ReadAll(resp.Body)
	assert.NoError(t, err)
	assert.Equal(t, "OK", utils.UnsafeString(readedBytes))
}

func TestOpaRequestWithCustomInputError(t *testing.T) {
	app := fiber.New()
	module := `
package example.authz

default allow := false

allow if {
        input.custom == "test"
}
`

	cfg := Config{
		RegoQuery:             "data.example.authz.allow",
		RegoPolicy:            bytes.NewBufferString(module),
		IncludeQueryString:    true,
		DeniedStatusCode:      fiber.StatusBadRequest,
		DeniedResponseMessage: "bad request",
		InputCreationMethod: func(c fiber.Ctx) (map[string]interface{}, error) {
			return nil, errors.New("test error")
		},
	}
	app.Use(New(cfg))

	app.Get("/headers", func(ctx fiber.Ctx) error {
		return ctx.SendStatus(200)
	})

	r := httptest.NewRequest("GET", "/headers", nil)
	resp, _ := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})

	assert.Equal(t, fiber.StatusInternalServerError, resp.StatusCode)

	readedBytes, err := io.ReadAll(resp.Body)
	assert.NoError(t, err)
	assert.Equal(t, "test error", utils.UnsafeString(readedBytes))
}

func TestFillAndValidate(t *testing.T) {
	cfg := Config{}
	err := cfg.fillAndValidate()
	assert.Error(t, err)
	cfg = Config{
		RegoPolicy: bytes.NewBufferString("test"),
	}
	err = cfg.fillAndValidate()
	assert.Error(t, err)
	cfg = Config{
		RegoPolicy: bytes.NewBufferString("test"),
		RegoQuery:  "test",
	}
	err = cfg.fillAndValidate()
	assert.NoError(t, err)

	assert.Equal(t, cfg.DeniedStatusCode, fiber.StatusBadRequest)
	assert.Equal(t, cfg.DeniedResponseMessage, fiber.ErrBadRequest.Error())
	assert.IsType(t, cfg.InputCreationMethod, InputCreationFunc(nil))
	assert.IsType(t, cfg.IncludeHeaders, []string(nil))
}

func TestOpaRequestPathRegoPolicyShouldCoverRouterSpelling(t *testing.T) {
	module := `
package example.authz

default allow := false

allow if {
	not startswith(input.path, "/admin")
	input.path != "/"
	input.path != "/private"
	input.path != "/doc/ABC"
}
`

	testCases := []struct {
		config     fiber.Config
		path       string
		statusCode int
	}{
		{path: "/path", statusCode: 200},
		{path: "/PATH/", statusCode: 200},
		{path: "/admin/secret", statusCode: 400},
		{path: "/ADMIN/secret", statusCode: 400},
		{path: "/%41dmin/secret/", statusCode: 400},
		{path: "/private", statusCode: 400},
		{path: "/private/", statusCode: 400},
		{path: "//", statusCode: 400},
		{path: "/.//", statusCode: 400},
		{path: "/doc/abc", statusCode: 200},
		{path: "/doc/ABC", statusCode: 400},
		{path: "/doc/ABC/", statusCode: 400},
		{path: "/doc/abc/", statusCode: 200},
		{config: fiber.Config{CaseSensitive: true}, path: "/ADMIN/secret", statusCode: 404},
		{config: fiber.Config{StrictRouting: true}, path: "/private/", statusCode: 400},
	}

	ok := func(ctx fiber.Ctx) error {
		return ctx.SendStatus(200)
	}

	for _, tC := range testCases {
		app := fiber.New(tC.config)
		app.Use(New(Config{
			RegoQuery:  "data.example.authz.allow",
			RegoPolicy: bytes.NewBufferString(module),
		}))
		app.Get("/", ok)
		app.Get("/path", ok)
		app.Get("/admin/secret", ok)
		app.Get("/private", ok)
		app.Get("/doc/:id", ok)

		r := httptest.NewRequest("GET", tC.path, nil)
		resp, err := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})

		assert.NoError(t, err)
		assert.Equal(t, tC.statusCode, resp.StatusCode, tC.path)
	}
}

func TestOpaRequestPathIsEvaluatedInEverySpelling(t *testing.T) {
	strict := fiber.Config{StrictRouting: true}

	testCases := []struct {
		desc   string
		config fiber.Config
		opaque bool // AllowAmbiguousSlashes
		host   string
		use    string
		route  string
		path   string
		want   []string // nil if the request is refused without asking the policy
	}{
		{desc: "plain path", route: "/docs/:id", path: "/docs/q3plan", want: []string{"/docs/q3plan"}},
		{desc: "constant part in upper case", route: "/docs/:id", path: "/DOCS/Q3Plan", want: []string{"/DOCS/Q3Plan", "/docs/Q3Plan", "/docs/q3plan"}},
		{desc: "constant part that starts with an escape", route: `/\:Status/:id`, path: "/:Status/Bob", want: []string{"/:Status/Bob", "/:status/Bob", "/:status/bob"}},
		{desc: "constant part in the segment of a param", route: "/export/:name.json", path: "/export/ABC.JSON", want: []string{"/export/ABC.JSON", "/export/ABC.json", "/export/abc.json"}},
		{desc: "param that holds a slash", route: "/export/:name.:ext", path: "/Export/A/B.Csv", want: []string{"/Export/A/B.Csv", "/export/A/B.Csv", "/export/a/b.csv"}},
		{desc: "param that ends in a slash", route: "/export/:name.:ext", path: "/export/a/.csv", want: []string{"/export/a/.csv", "/export/a.csv"}},
		{desc: "wildcard that starts inside a segment", route: "/files*", path: "/files/Report.PDF", want: []string{"/files/Report.PDF", "/files/report.pdf"}},
		{desc: "wildcard that ends inside a segment", route: "/*v1*/proxy", path: "/shop/v1/Cart/proxy", want: []string{"/shop/v1/Cart/proxy", "/shop/v1/cart/proxy"}},
		{desc: "wildcard that is only a slash", route: "/files*.json", path: "/files/.JSON", want: []string{"/files/.JSON", "/files/.json"}},
		{desc: "wildcard with escaped slashes at its ends", route: "/f/*/raw/:id", path: "/f/%2Fa%2F/raw/b", want: []string{"/f/%2Fa%2F/raw/b", "/f/a/raw/b", "/f/%2fa%2f/raw/b"}},
		{desc: "constant part behind a wildcard", route: "/f/*/raw/:id", path: "/f/A/RAW/B/RAW/C", want: []string{"/f/A/RAW/B/RAW/C", "/f/A/RAW/B/raw/C", "/f/a/raw/b/raw/c"}},
		{desc: "constant part twice behind a wildcard", route: "/*/v/:a/v/:b", path: "/x/V/y/V/z/V/w", want: []string{"/x/V/y/V/z/V/w", "/x/V/y/v/z/v/w", "/x/v/y/v/z/v/w"}},
		{desc: "route that ends before the path", route: "/docs/:id", path: "/DOCS/Q3/Plan", want: []string{"/DOCS/Q3/Plan", "/docs/q3/plan"}},
		{desc: "optional param left out", route: "/orgs/:org/tickets/:id?", path: "/orgs/HR/TICKETS", want: []string{"/orgs/HR/TICKETS", "/orgs/HR/tickets", "/orgs/hr/tickets"}},
		{desc: "as many of them as a route can have", route: "/orgs/:org/tickets" + strings.Repeat("/:id?", 29), path: "/orgs/HR/TICKETS", want: []string{"/orgs/HR/TICKETS", "/orgs/HR/tickets", "/orgs/hr/tickets"}},
		{desc: "two of them left out in front of a constant part", route: "/:a?:b?-Edit/:id", path: "/-EDIT/Bob", want: []string{"/-EDIT/Bob", "/-edit/Bob", "/-edit/bob"}},
		{desc: "many of them next to each other", route: "/n/" + strings.Repeat(":id?", 30), path: "/N/Abc", want: []string{"/N/Abc", "/n/Abc", "/n/abc"}},
		{desc: "wildcard in front of a param", route: "/f/*:id?.csv", path: "/f/A.CSV", want: []string{"/f/A.CSV", "/f/A.csv", "/f/a.csv"}},
		{desc: "wildcard in front of two params", route: "/m/*:a:b/:c?", path: "/M/x/Y", want: []string{"/M/x/Y", "/m/x/Y", "/m/x/y", "/m/xY", "/m/xy"}},
		{desc: "param that is a slash in front of another one", route: "/u:a:b", path: "/u/bob", want: []string{"/u/bob", "/ubob"}},
		{desc: "param that starts with a slash", route: "/user-:name.:ext", path: "/user-/bob.csv", want: []string{"/user-/bob.csv", "/user-bob.csv"}},
		{desc: "literal plus in front of a wildcard", use: "/+*:p1/b", route: "/b/x", path: "/b/x", want: []string{"/b/x"}},
		{desc: "percent sign in a constant part", config: fiber.Config{UnescapePath: true}, route: "/50%Off/:id", path: "/50%25OFF/Bob", want: []string{"/50%OFF/Bob", "/50%off/Bob", "/50%off/bob"}},
		{desc: "last wildcard left out behind another one", route: "/*/v/*", path: "/A/V/V", want: []string{"/A/V/V", "/A/V/v", "/A/v/V", "/a/v/v"}},
		{desc: "handler on a prefix", use: "/files", path: "/FILES/Plan.txt", want: []string{"/FILES/Plan.txt", "/files/Plan.txt", "/files/plan.txt"}},
		{desc: "handler on a prefix with two slashes", use: "/files//", path: "/FILES/Plan.txt", want: []string{"/FILES/Plan.txt", "/files/Plan.txt", "/files/plan.txt"}},
		{desc: "middleware of the route", use: "/apiV1", route: "/apiV1/getUser/:id", path: "/apiV1/getUser/Bob", want: []string{"/apiV1/getUser/Bob", "/apiv1/getuser/Bob", "/apiv1/getuser/bob"}},
		{desc: "handler on a prefix in front of the route", use: "/apiV1", route: "/apiV1/:org/reports/:id", path: "/apiV1/hr/Reports/q3", want: []string{"/apiV1/hr/Reports/q3", "/apiv1/hr/Reports/q3", "/apiv1/hr/reports/q3"}},
		{desc: "handler in front that is no part of the route", use: "/:lang/Reports", route: "/apiV1/:id", path: "/apiV1/REPORTS", want: []string{"/apiV1/REPORTS", "/apiv1/REPORTS", "/apiV1/reports", "/apiv1/reports"}},
		{desc: "constant part that the name of a param has too", use: "/apiV1", route: "/apiV1/:B?b", path: "/apiV1/QB", want: []string{"/apiV1/QB", "/apiv1/QB", "/apiv1/Qb", "/apiv1/qb"}},
		{desc: "route with two wildcards in a row", use: "/apiV1", route: "/apiV1/**.csv", path: "/apiV1/Plan.csv", want: []string{"/apiV1/Plan.csv", "/apiv1/Plan.csv", "/apiv1/plan.csv"}},
		{desc: "case-sensitive router", config: fiber.Config{CaseSensitive: true}, route: "/docs/:id", path: "/docs/Q3Plan", want: []string{"/docs/Q3Plan"}},
		{desc: "escape of a byte that needs none", route: "/u/:mail", path: "/u/jo%40example.com", want: []string{"/u/jo%40example.com", "/u/jo@example.com"}},
		{desc: "escape of a byte that needs one", route: "/files/:name", path: "/files/a%20b.csv", want: []string{"/files/a%20b.csv"}},
		{desc: "raw byte that needs an escape", route: "/files/:name", path: "/files/\u00fc.csv", want: []string{"/files/\u00fc.csv", "/files/%C3%BC.csv", "/files/%c3%bc.csv"}},
		{desc: "escaped slash", route: "/files/:name", path: "/files/.%2Fa.csv", want: []string{"/files/.%2Fa.csv", "/files/.%2fa.csv", "/files/a.csv"}},
		{desc: "escaped slash in two params", route: "/p/:id/:name", path: "/p/1%5C2/%5Ca", want: []string{"/p/1%5C2/%5Ca", "/p/1%5c2/%5ca", "/p/1%5C2/a", "/p/1%5c2/a", "/p/1/2/%5Ca", "/p/1/2/%5ca", "/p/1/2/a"}},
		{desc: "escaped slash behind a constant part", route: "/@:user", path: "/@%2Fbob", want: []string{"/@%2Fbob", "/@%2fbob", "/@/bob", "/@bob"}},
		{desc: "escaped slash at the end", route: "/files/:name", path: "/files/a%2F.", want: []string{"/files/a%2F.", "/files/a%2f.", "/files/a%2F./", "/files/a%2f./", "/files/a", "/files/a/"}},
		{desc: "empty segment", route: "/files/*", path: "/files//a/b.csv", want: []string{"/files//a/b.csv", "/files/a/b.csv"}},
		{desc: "empty optional param", route: "/files/:dir?/*", path: "/FILES//Plan.txt", want: []string{"/FILES//Plan.txt", "/files//Plan.txt", "/files//plan.txt", "/FILES/Plan.txt", "/files/Plan.txt", "/files/plan.txt"}},
		{desc: "dots in a name", route: "/export/:name.json", path: "/export/a..b.json", want: []string{"/export/a..b.json"}},
		{desc: "dot segment as a param", route: "/export/:name.json", path: "/export/...json"},
		{desc: "dot segment for the domain", host: "acme.example.com", route: "/export/:name", path: "/export/...json"},
		{desc: "dot segment for another domain only", route: "/export/:name", path: "/export/...json", want: []string{"/export/...json"}},
		{desc: "dot segment behind a param of one byte", route: "/f/:a:b.txt", path: "/F/x...txt"},
		{desc: "dot segment behind an optional param that is left out", route: "/f/:a?:b<minLen(2)>.txt", path: "/f/...txt"},
		{desc: "dot segment behind one whose name a constraint has too", route: "/f/:x<regex(z|:a)>/:a<len(1)>?:b<minLen(2)>.txt", path: "/f/z/...txt"},
		{desc: "dot segment for a handler in front of the route", use: "/v:a", route: "/v:a:b", path: "/v.."},
		{desc: "dots in params that are not optional", route: "/f/:a:b.txt", path: "/f/...txt", want: []string{"/f/...txt", "/f/..txt", "/f/.txt"}},
		{desc: "dot segment behind an escaped slash", route: "/files/*", path: "/files/a/..%2Fb.csv"},
		{desc: "dot segment in front of another param", route: "/files/:dir/:name", path: "/files/..%2Fa/b.csv"},
		{desc: "dot segment in front of a wildcard", route: "/:a?+-", path: "/..--x-"},
		{desc: "ambiguous slashes allowed", opaque: true, route: "/p/:id", path: "/p/..%2F1%40a%2F", want: []string{"/p/..%2F1%40a%2F", "/p/..%2f1%40a%2f", "/p/..%2F1@a%2F", "/p/..%2f1@a%2f"}},
		{desc: "strict router, optional param", config: strict, route: "/tickets/:id?", path: "/tickets/", want: []string{"/tickets/", "/tickets"}},
		{desc: "strict router, handler on a prefix", config: strict, use: "/tickets", path: "/tickets/", want: []string{"/tickets/", "/tickets"}},
		{desc: "strict router, route with a slash", config: strict, use: "/tickets", route: "/tickets/:id/", path: "/tickets/A1/", want: []string{"/tickets/A1/", "/tickets/a1/"}},
		{desc: "line feed", config: fiber.Config{UnescapePath: true}, route: "/docs/:id", path: "/docs/a%0A"},
		{desc: "too many spellings", route: strings.Repeat("/:id?", 30), path: strings.Repeat("/1%2F", 30)},
	}

	for _, tC := range testCases {
		kept := keepInputs()
		app := fiber.New(tC.config)
		app.Use(New(Config{
			RegoQuery:             "data.example.authz.allow",
			RegoPolicy:            bytes.NewBufferString("package example.authz\n\nallow if test.keep(input.path)\n"),
			AllowAmbiguousSlashes: tC.opaque,
		}))
		if tC.use != "" {
			app.Use(tC.use, func(ctx fiber.Ctx) error { return ctx.Next() })
		}
		if tC.route != "" {
			app.Get(tC.route, func(ctx fiber.Ctx) error { return ctx.SendStatus(200) })
		}
		app.Domain(":tenant.example.com").Get("/export/:name.json", func(ctx fiber.Ctx) error { return ctx.SendStatus(200) })

		r := httptest.NewRequest("GET", "/", nil)
		r.URL.Opaque = tC.path // sent as it is
		r.Host = cmp.Or(tC.host, r.Host)
		resp, err := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})

		assert.NoError(t, err)
		assert.Equal(t, tC.want == nil, resp.StatusCode == fiber.StatusBadRequest, tC.desc)
		var paths []string
		for _, path := range *kept {
			paths = append(paths, string(path.(ast.String)))
		}
		assert.ElementsMatch(t, tC.want, paths, tC.desc)
	}
}

func TestOpaRequestMethodRegoPolicyShouldCoverAutoHead(t *testing.T) {
	module := `
package example.authz

default allow := false

allow if not hidden

hidden if {
	input.method == "GET"
	startswith(input.path, "/admin")
}

hidden if {
	input.method == "HEAD"
	input.path == "/archive"
}
`

	testCases := []struct {
		config     fiber.Config
		method     string
		path       string
		statusCode int
	}{
		{method: "GET", path: "/admin/secret", statusCode: 400},
		{method: "HEAD", path: "/admin/secret", statusCode: 400},
		{method: "HEAD", path: "/Admin/secret", statusCode: 400},
		{method: "HEAD", path: "/admin/probe", statusCode: 400},
		{method: "HEAD", path: "/public", statusCode: 200},
		{method: "GET", path: "/archive", statusCode: 200},
		{method: "HEAD", path: "/archive", statusCode: 400},
		{config: fiber.Config{DisableHeadAutoRegister: true}, method: "HEAD", path: "/admin/secret", statusCode: 405},
		{config: fiber.Config{DisableHeadAutoRegister: true}, method: "HEAD", path: "/admin/probe", statusCode: 200},
	}

	ok := func(ctx fiber.Ctx) error {
		return ctx.SendStatus(200)
	}

	for _, tC := range testCases {
		app := fiber.New(tC.config)
		app.Use(New(Config{
			RegoQuery:  "data.example.authz.allow",
			RegoPolicy: bytes.NewBufferString(module),
		}))
		app.Get("/admin/secret", ok)
		app.Head("/admin/probe", ok)
		app.Get("/public", ok)
		app.Get("/archive", ok)

		r := httptest.NewRequest(tC.method, tC.path, nil)
		resp, err := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})

		assert.NoError(t, err)
		assert.Equal(t, tC.statusCode, resp.StatusCode, tC.method+" "+tC.path)
	}
}

func TestOpaRequestHostRegoPolicyShouldCoverDomainSpelling(t *testing.T) {
	module := `
package example.authz

default allow := false

allow if not hidden

hosts := {input.headers[name] | some name in ["Host", "X-Forwarded-Host"]} | {input.site}

hidden if {
	input.method == "GET"
	input.path == "/users"
	"admin.example.com" in hosts
}

hidden if "www.example.com:8080" in hosts

hidden if {
	input.headers.Host == "gateway"
	input.headers["X-Forwarded-Host"] == "www.example.com"
}

hidden if [input.headers.Host, input.headers["X-Forwarded-Host"]] == ["GATEWAY", "gateway"]

hidden if {
	input.site != ""
	some name in ["Host", "X-Forwarded-Host"]
	trim_suffix(input.headers[name], ":80") != input.site
}

hidden if [input.headers.Host, input.headers.Cookie] in [["www.example.com:80", "role=guest"], ["www.example.com", "role=\"user\""]]

hidden if input.method != upper(input.method)
`
	const www, admin = "www.example.com", "admin.example.com"
	proxied := fiber.Config{TrustProxy: true, TrustProxyConfig: fiber.TrustProxyConfig{Proxies: []string{"0.0.0.0"}}}
	direct := fiber.Config{TrustProxy: true, TrustProxyConfig: fiber.TrustProxyConfig{Proxies: []string{"10.0.0.1"}}}

	testCases := []struct {
		desc       string
		config     fiber.Config
		include    []string
		site       func(fiber.Ctx) string
		request    string
		host       string
		forwarded  string
		cookie     string
		statusCode int
	}{
		{desc: "allowed host spelled another way", include: []string{"Host"}, host: "WWW.example.com..:80", statusCode: 200},
		{desc: "refused host spelled another way", include: []string{"Host"}, host: "Admin.example.com..:80", statusCode: 400},
		{desc: "refused port", include: []string{"Host"}, host: www + ":8080", statusCode: 400},
		{desc: "refused path and method spelled another way", include: []string{"Host"}, request: "HEAD /Users/", host: admin + ".", statusCode: 400},
		{desc: "forwarded host", config: proxied, include: []string{"Host"}, host: www, forwarded: "Admin.example.com", statusCode: 400},
		{desc: "two forwarded hosts", config: proxied, include: []string{"X-Forwarded-Host"}, host: www, forwarded: admin + ", " + www, statusCode: 400},
		{desc: "no forwarded host", config: proxied, include: []string{"X-Forwarded-Host"}, host: admin, statusCode: 400},
		{desc: "forwarded host from another peer", config: direct, include: []string{"X-Forwarded-Host"}, host: admin, forwarded: www, statusCode: 400},
		{desc: "forwarded host without TrustProxy", include: []string{"X-Forwarded-Host"}, host: admin, forwarded: www, statusCode: 200},
		{desc: "forwarded host next to the proxy's own", config: proxied, include: []string{"Host", "X-Forwarded-Host"}, host: "gateway", forwarded: "WWW.example.com", statusCode: 400},
		{desc: "forwarded host in another letter case than the proxy's own", config: proxied, include: []string{"Host", "X-Forwarded-Host"}, host: "GATEWAY", forwarded: "GateWay", statusCode: 400},
		{desc: "host that the proxy passes on", config: proxied, include: []string{"Host", "X-Forwarded-Host"}, site: fiber.Ctx.Hostname, host: "WWW.example.com:80", forwarded: "WWW.example.com:80", statusCode: 200},
		{desc: "host as sent, cookie as read", include: []string{"Host", "Cookie"}, host: www + ":80", cookie: `role="guest"`, statusCode: 400},
		{desc: "host as read, cookie as sent", include: []string{"Host", "Cookie"}, host: www + ":80", cookie: `role="user"`, statusCode: 400},
		{desc: "host named like the method", include: []string{"Host"}, host: "GET", statusCode: 404},
		{desc: "input with the header", site: func(c fiber.Ctx) string { return c.Get("Host") }, host: "Admin.example.com:80", statusCode: 400},
		{desc: "input with c.Host", site: fiber.Ctx.Host, host: admin + ":80", statusCode: 400},
		{desc: "input with c.Hostname", site: fiber.Ctx.Hostname, host: admin + ".", statusCode: 400},
	}

	ok := func(ctx fiber.Ctx) error {
		return ctx.SendStatus(200)
	}

	for _, tC := range testCases {
		app := fiber.New(tC.config)
		app.Use(New(Config{
			RegoQuery:      "data.example.authz.allow",
			RegoPolicy:     bytes.NewBufferString(module),
			IncludeHeaders: tC.include,
			InputCreationMethod: func(c fiber.Ctx) (map[string]any, error) {
				input, err := defaultInput(c)
				input["headers"] = map[string]any{"X-Roles": []any{"reader"}} // IncludeHeaders replaces it
				if input["site"] = ""; tC.site != nil {
					input["site"] = tC.site(c)
				}
				return input, err
			},
		}))
		app.Domain(www).Get("/users", ok)
		app.Domain(admin).Get("/users", ok)

		method, path, _ := strings.Cut(cmp.Or(tC.request, "GET /users"), " ")
		r := httptest.NewRequest(method, path, nil)
		r.Host = tC.host
		if tC.forwarded != "" {
			r.Header.Set(fiber.HeaderXForwardedHost, tC.forwarded)
		}
		if tC.cookie != "" {
			r.Header.Set(fiber.HeaderCookie, tC.cookie)
		}
		resp, err := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})

		assert.NoError(t, err)
		assert.Equal(t, tC.statusCode, resp.StatusCode, tC.desc)
	}
}

func TestOpaRequestHeadersOnSeveralLines(t *testing.T) {
	module := `
package example.authz

default allow := false

allow if {
	input.headers["X-Tenant"] != "globex"
	not contains(input.headers.Cookie, "tenant=globex")
}
`

	testCases := []struct {
		desc       string
		config     fiber.Config
		headers    [][2]string
		statusCode int
	}{
		{desc: "no headers", statusCode: 200},
		{desc: "allowed tenant", headers: [][2]string{{"X-Tenant", "demo"}}, statusCode: 200},
		{desc: "refused tenant", headers: [][2]string{{"X-Tenant", "globex"}}, statusCode: 400},
		{desc: "refused tenant after an allowed one", headers: [][2]string{{"X-Tenant", "demo"}, {"X-Tenant", "globex"}}, statusCode: 400},
		{desc: "allowed tenant after a refused one", headers: [][2]string{{"X-Tenant", "globex"}, {"X-Tenant", "demo"}}, statusCode: 400},
		{desc: "empty tenant after an allowed one", headers: [][2]string{{"X-Tenant", "demo"}, {"X-Tenant", ""}}, statusCode: 400},
		{desc: "refused cookie", headers: [][2]string{{"Cookie", "theme=dark; tenant=globex"}}, statusCode: 400},
		{desc: "refused cookie on a second line", headers: [][2]string{{"Cookie", "theme=dark"}, {"Cookie", "tenant=globex"}}, statusCode: 400},
		{desc: "allowed cookies on two lines", headers: [][2]string{{"Cookie", "theme=dark"}, {"Cookie", "lang=en"}}, statusCode: 200},
		{desc: "refused cookie in quotes", headers: [][2]string{{"Cookie", `tenant="globex"`}}, statusCode: 400},
		{desc: "refused cookie in quotes with a space", headers: [][2]string{{"Cookie", `tenant="globex "`}}, statusCode: 400},
		{desc: "refused cookie with spaces on a second line", headers: [][2]string{{"Cookie", "theme=dark"}, {"Cookie", "tenant = globex"}}, statusCode: 400},
		{desc: "refused cookie only raw readers see", headers: [][2]string{{"Cookie", `tenant=globex"`}}, statusCode: 400},
		{desc: "allowed cookies in quotes", headers: [][2]string{{"Cookie", `theme="dark"; lang = en; tour`}}, statusCode: 200},
		{desc: "refused tenant in another letter case", config: fiber.Config{DisableHeaderNormalizing: true}, headers: [][2]string{{"X-Tenant", "demo"}, {"x-tenant", "globex"}}, statusCode: 400},
		{desc: "empty tenant in another letter case", config: fiber.Config{DisableHeaderNormalizing: true}, headers: [][2]string{{"X-Tenant", "demo"}, {"x-tenant", ""}}, statusCode: 400},
	}

	for _, tC := range testCases {
		app := fiber.New(tC.config)
		app.Use(New(Config{
			RegoQuery:      "data.example.authz.allow",
			RegoPolicy:     bytes.NewBufferString(module),
			IncludeHeaders: []string{"X-Tenant", "Cookie"},
		}))
		app.Get("/data", func(ctx fiber.Ctx) error {
			return ctx.SendStatus(200)
		})

		r := httptest.NewRequest("GET", "/data", nil)
		for _, h := range tC.headers {
			r.Header[h[0]] = append(r.Header[h[0]], h[1])
		}
		resp, err := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})

		assert.NoError(t, err)
		assert.Equal(t, tC.statusCode, resp.StatusCode, tC.desc)
	}
}

func TestOpaUserAgentOnTwoLinesReadsAsOneValue(t *testing.T) {
	module := `
package example.authz

default allow := false

allow if input.headers["User-Agent"] == "two"
`
	app := fiber.New()
	app.Use(New(Config{
		RegoQuery:      "data.example.authz.allow",
		RegoPolicy:     bytes.NewBufferString(module),
		IncludeHeaders: []string{"User-Agent"},
	}))
	app.Get("/data", func(ctx fiber.Ctx) error {
		return ctx.SendString(ctx.Get(fiber.HeaderUserAgent))
	})

	r := httptest.NewRequest("GET", "/data", nil)
	r.Header["User-Agent"] = []string{"one", "two"}
	resp, err := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})
	assert.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	assert.NoError(t, err)
	assert.Equal(t, 200, resp.StatusCode)
	assert.Equal(t, "two", string(body))
}

func TestOpaKeepsTheCookieLinesHandlersRead(t *testing.T) {
	app := fiber.New()
	app.Use(New(Config{
		RegoQuery:      "data.example.authz.allow",
		RegoPolicy:     bytes.NewBufferString("package example.authz\n\ndefault allow := true\n"),
		IncludeHeaders: []string{"X-Tenant"},
	}))
	app.Get("/data", func(ctx fiber.Ctx) error {
		return ctx.SendString(ctx.Get(fiber.HeaderCookie) + "|" + strconv.Itoa(len(ctx.GetAll(fiber.HeaderCookie))))
	})

	r := httptest.NewRequest("GET", "/data", nil)
	r.Header["Cookie"] = []string{"theme=dark", "lang=en"}
	resp, err := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})
	assert.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	assert.NoError(t, err)
	assert.Equal(t, "theme=dark|2", string(body))
}

func TestOpaEvalErrorDoesNotRevealPolicyValues(t *testing.T) {
	module := `
package example.authz

default allow := false

secret := "s3cr3t-a" if input.path == "/conflict"

secret := "s3cr3t-b" if startswith(input.path, "/conflict")

allow if secret == "x"
`

	var handlerErr error
	keepBody := func(c fiber.Ctx, err error) error {
		handlerErr = err
		c.Status(fiber.StatusInternalServerError)
		return nil
	}

	for _, errorHandler := range []fiber.ErrorHandler{nil, keepBody} {
		handlerErr = nil
		app := fiber.New(fiber.Config{ErrorHandler: errorHandler})
		app.Use(New(Config{
			RegoQuery:  "data.example.authz.allow",
			RegoPolicy: bytes.NewBufferString(module),
		}))
		app.Get("/conflict", func(ctx fiber.Ctx) error {
			return ctx.SendStatus(200)
		})

		r := httptest.NewRequest("GET", "/conflict", nil)
		resp, err := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})
		assert.NoError(t, err)
		assert.Equal(t, fiber.StatusInternalServerError, resp.StatusCode)

		readedBytes, err := io.ReadAll(resp.Body)
		assert.NoError(t, err)
		assert.Equal(t, "Error evaluating rego policy", utils.UnsafeString(readedBytes))
		if handlerErr != nil {
			assert.NotContains(t, handlerErr.Error(), "s3cr3t")
		}
	}
}

func TestOpaRequestWithNilCustomInput(t *testing.T) {
	module := `
package example.authz

default allow := false

allow if input.query.ok == ["1"]

allow if input.headers["X-Ok"] == "1"

allow if is_null(input)
`

	testCases := []struct {
		desc               string
		includeQueryString bool
		includeHeaders     []string
	}{
		{desc: "query string", includeQueryString: true},
		{desc: "headers", includeHeaders: []string{"X-Ok"}},
		{desc: "neither"},
	}

	for _, tC := range testCases {
		app := fiber.New()
		app.Use(recover.New())
		app.Use(New(Config{
			RegoQuery:          "data.example.authz.allow",
			RegoPolicy:         bytes.NewBufferString(module),
			IncludeQueryString: tC.includeQueryString,
			IncludeHeaders:     tC.includeHeaders,
			InputCreationMethod: func(c fiber.Ctx) (map[string]any, error) {
				return nil, nil
			},
		}))
		app.Get("/", func(ctx fiber.Ctx) error {
			return ctx.SendStatus(200)
		})

		r := httptest.NewRequest("GET", "/?ok=1", nil)
		r.Header.Set("X-Ok", "1")
		resp, err := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})

		assert.NoError(t, err)
		assert.Equal(t, fiber.StatusOK, resp.StatusCode, tC.desc)
	}
}

func TestOpaDenialCarriesChallenge(t *testing.T) {
	const bearer, basic = `Bearer realm="Restricted"`, `Basic realm="app"`

	testCases := []struct {
		desc       string
		statusCode int
		header     string
		existing   string
		tenants    []string
		want       []string
	}{
		{desc: "401", statusCode: 401, header: "WWW-Authenticate", want: []string{bearer}},
		{desc: "401 for a repeated header", statusCode: 401, header: "WWW-Authenticate", tenants: []string{"a", "b"}, want: []string{bearer}},
		{desc: "401 with a challenge of the app", statusCode: 401, header: "WWW-Authenticate", existing: basic, want: []string{basic}},
		{desc: "407", statusCode: 407, header: "Proxy-Authenticate", want: []string{bearer}},
		{desc: "403", statusCode: 403, header: "WWW-Authenticate"},
	}

	for _, tC := range testCases {
		app := fiber.New()
		app.Use(func(ctx fiber.Ctx) error {
			if tC.existing != "" {
				ctx.Set(tC.header, tC.existing)
			}
			return ctx.Next()
		})
		app.Use(New(Config{
			RegoQuery:        "data.example.authz.allow",
			RegoPolicy:       bytes.NewBufferString("package example.authz\n\ndefault allow := false\n"),
			IncludeHeaders:   []string{"X-Tenant"},
			DeniedStatusCode: tC.statusCode,
		}))
		app.Get("/", func(ctx fiber.Ctx) error {
			return ctx.SendStatus(200)
		})

		r := httptest.NewRequest("GET", "/", nil)
		r.Header["X-Tenant"] = tC.tenants
		resp, err := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})

		assert.NoError(t, err)
		assert.Equal(t, tC.statusCode, resp.StatusCode, tC.desc)
		assert.Equal(t, tC.want, resp.Header.Values(tC.header), tC.desc)
	}
}

func TestOpaAnswersAreNotStored(t *testing.T) {
	module := `
package example.authz

default allow := false

allow if input.path == "/open"

allow := "one value" if input.path == "/conflict"

allow := "another" if input.path == "/conflict"
`
	app := fiber.New()
	app.Use(func(ctx fiber.Ctx) error {
		ctx.Set(fiber.HeaderCacheControl, "public, max-age=60")
		return ctx.Next()
	})
	app.Use(New(Config{
		RegoQuery:  "data.example.authz.allow",
		RegoPolicy: bytes.NewBufferString(module),
		InputCreationMethod: func(c fiber.Ctx) (map[string]any, error) {
			if c.Path() == "/gone" {
				return nil, fiber.ErrGone
			}
			return defaultInput(c)
		},
	}))

	for path, want := range map[string]string{"/open": "public, max-age=60", "/denied": "no-store", "/conflict": "no-store", "/gone": "no-store"} {
		resp, err := app.Test(httptest.NewRequest("GET", path, nil), fiber.TestConfig{Timeout: 0, FailOnTimeout: false})
		assert.NoError(t, err)
		assert.Equal(t, want, resp.Header.Get(fiber.HeaderCacheControl), path)
	}
}

func TestOpaDenialOf405ListsAllowedMethods(t *testing.T) {
	module := `
package example.authz

default allow := false

allow if {
	input.method in {"GET", "POST"}
	input.path != "/closed"
	input.path != "/docs/Closed"
}

allow if {
	input.method in {"HEAD", "PUT"}
	input.path == "/head"
}
`

	testCases := []struct {
		desc    string
		input   InputCreationFunc
		method  string
		path    string
		allow   string
		tenants []string
		want    []string
	}{
		{desc: "methods the policy allows", method: "DELETE", path: "/open", want: []string{"GET, POST"}},
		{desc: "HEAD allowed with GET", method: "DELETE", path: "/head", want: []string{"GET, HEAD, POST, PUT"}},
		{desc: "HEAD request", method: "HEAD", path: "/open", want: []string{"GET, POST"}},
		{desc: "path refused in the router's spelling", method: "DELETE", path: "/CLOSED/", want: []string{""}},
		{desc: "path refused as the GET route serves it", method: "DELETE", path: "/DOCS/Closed", want: []string{"POST"}},
		{desc: "no method allowed", method: "GET", path: "/closed", want: []string{""}},
		{desc: "repeated header", method: "GET", path: "/open", tenants: []string{"a", "b"}, want: []string{""}},
		{desc: "path the policy cannot judge", method: "GET", path: "/open/..%2Fclosed", want: []string{""}},
		{desc: "Allow of the app", method: "DELETE", path: "/open", allow: "PATCH", want: []string{"PATCH"}},
		{
			desc: "input without the method", method: "DELETE", path: "/open",
			input: func(fiber.Ctx) (map[string]any, error) { return map[string]any{"verb": "x"}, nil },
		},
	}

	for _, tC := range testCases {
		app := fiber.New()
		app.Use(func(ctx fiber.Ctx) error {
			if tC.allow != "" {
				ctx.Set("Allow", tC.allow)
			}
			return ctx.Next()
		})
		app.Use(New(Config{
			RegoQuery:           "data.example.authz.allow",
			RegoPolicy:          bytes.NewBufferString(module),
			IncludeHeaders:      []string{"X-Tenant"},
			DeniedStatusCode:    fiber.StatusMethodNotAllowed,
			InputCreationMethod: tC.input,
		}))
		app.Get("/docs/:id", func(ctx fiber.Ctx) error {
			return ctx.SendStatus(200)
		})
		app.All("/*", func(ctx fiber.Ctx) error {
			return ctx.SendStatus(200)
		})

		r := httptest.NewRequest(tC.method, tC.path, nil)
		r.Header["X-Tenant"] = tC.tenants
		resp, err := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})

		assert.NoError(t, err)
		assert.Equal(t, fiber.StatusMethodNotAllowed, resp.StatusCode, tC.desc)
		assert.Equal(t, tC.want, resp.Header.Values("Allow"), tC.desc)
	}
}

func TestOpaQueryNamesWithInvalidUTF8StayApart(t *testing.T) {
	app := fiber.New()
	app.Use(New(Config{
		RegoQuery:          "data.example.authz.allow",
		RegoPolicy:         bytes.NewBufferString("package example.authz\n\nallow if {\n\tcount(input.query) == 2\n\t{value | value := input.query[_][_]} == {\"a\", \"b\"}\n}\n"),
		IncludeQueryString: true,
	}))
	app.Get("/", func(ctx fiber.Ctx) error {
		return ctx.SendStatus(200)
	})

	for _, query := range []string{"x[%fe]=a&x[%ff]=b", "%80=a&%EF%BF%BD=b"} {
		resp, err := app.Test(httptest.NewRequest("GET", "/?"+query, nil), fiber.TestConfig{Timeout: 0, FailOnTimeout: false})
		assert.NoError(t, err)
		assert.Equal(t, 200, resp.StatusCode, query)
	}
}

// keepInputs adds a built-in test.keep, which is true for any value, and returns the values it gets.
func keepInputs() *[]ast.Value {
	kept := new([]ast.Value)
	rego.RegisterBuiltin1(&rego.Function{Name: "test.keep", Decl: types.NewFunction(types.Args(types.A), types.B)},
		func(_ rego.BuiltinContext, input *ast.Term) (*ast.Term, error) {
			*kept = append(*kept, input.Value)
			return ast.BooleanTerm(true), nil
		})
	return kept
}

func TestOpaInputOutlivesTheRequest(t *testing.T) {
	kept := keepInputs()
	app := fiber.New()
	app.Use(New(Config{
		RegoQuery:          "data.example.authz.allow",
		RegoPolicy:         bytes.NewBufferString("package example.authz\n\nallow if test.keep(input)\n"),
		IncludeQueryString: true,
		IncludeHeaders:     []string{"X-User"},
		InputCreationMethod: func(c fiber.Ctx) (map[string]any, error) {
			user := c.Get("X-User")
			return map[string]any{
				"path":   c.Path(),
				"nested": map[string]any{user: []any{user, nil}},
				"typed":  map[string][]string{user: {user}},
				"none":   map[string]any(nil),
			}, nil
		},
	}))
	app.Get("/*", func(ctx fiber.Ctx) error {
		// The next request on this context writes to the same buffers.
		query := ctx.Request().URI().QueryArgs()
		for _, buffer := range [][]byte{utils.UnsafeBytes(ctx.Path()), ctx.Request().Header.Peek("X-User"), query.Peek("n")} {
			copy(buffer, "########")
		}
		for name := range query.All() {
			copy(name, "########")
		}
		return ctx.SendStatus(200)
	})

	r := httptest.NewRequest("GET", "/first/?n=1", nil)
	r.Header.Set("X-User", "alice")
	resp, err := app.Test(r, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})
	assert.NoError(t, err)
	assert.Equal(t, 200, resp.StatusCode)
	assert.Len(t, *kept, 2)
	for i, input := range *kept {
		assert.JSONEq(t, `{
			"path": "`+[]string{"/first/", "/first"}[i]+`",
			"nested": {"alice": ["alice", null]},
			"typed": {"alice": ["alice"]},
			"none": null,
			"query": {"n": ["1"]},
			"headers": {"X-User": "alice"}
		}`, input.String())
	}
}

func TestOpaCyclicInputIsAnError(t *testing.T) {
	cyclicMap := map[string]any{}
	cyclicMap["self"] = cyclicMap
	cyclicSlice := []any{nil}
	cyclicSlice[0] = cyclicSlice

	for name, value := range map[string]any{"map": cyclicMap, "slice": cyclicSlice} {
		t.Run(name, func(t *testing.T) {
			app := fiber.New()
			app.Use(New(Config{
				RegoQuery:  "data.example.authz.allow",
				RegoPolicy: strings.NewReader("package example.authz\n\ndefault allow := true\n"),
				InputCreationMethod: func(fiber.Ctx) (map[string]any, error) {
					return map[string]any{"value": value}, nil
				},
			}))
			app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })

			resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/", nil), fiber.TestConfig{Timeout: 0})
			assert.NoError(t, err)
			assert.Equal(t, fiber.StatusInternalServerError, resp.StatusCode)
		})
	}
}

func TestCopyInputSharesNoMemory(t *testing.T) {
	buf := []byte("key name 12")
	view := utils.UnsafeString(buf)
	input, err := copyInput(map[string]any{
		view[:3]: []any{view[4:8], json.Number(view[9:])},
		"list":   []string{view[4:8]},
	})
	assert.NoError(t, err)
	for i := range buf {
		buf[i] = '#'
	}
	assert.Equal(t, map[string]any{
		"key":  []any{"name", json.Number("12")},
		"list": []any{"name"},
	}, input)
}
