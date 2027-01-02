package casbin

import (
	"cmp"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/casbin/casbin/v3"
	"github.com/casbin/casbin/v3/model"
	"github.com/casbin/casbin/v3/persist"
	stringadapter "github.com/casbin/casbin/v3/persist/string-adapter"
	"github.com/gofiber/fiber/v3"
	"github.com/valyala/fasthttp"
)

var (
	subjectAlice = func(c fiber.Ctx) string { return "alice" }
	subjectBob   = func(c fiber.Ctx) string { return "bob" }
	subjectEmpty = func(c fiber.Ctx) string { return "" }
)

const (
	modelConf = `
	[request_definition]
	r = sub, obj, act

	[policy_definition]
	p = sub, obj, act

	[role_definition]
	g = _, _

	[policy_effect]
	e = some(where (p.eft == allow))

	[matchers]
	m = g(r.sub, p.sub) && r.obj == p.obj && r.act == p.act`

	policyList = `
	p,admin,blog,create
	p,admin,blog,update
	p,admin,blog,delete
	p,user,comment,create
	p,user,comment,delete

	p,admin,/blog,POST
	p,admin,/blog/1,PUT
	p,admin,/blog/1,DELETE
	p,user,/comment,POST


	g,alice,admin
	g,alice,user
	g,bob,user`
)

// mockAdapter is an in-memory policy adapter for testing.
type mockAdapter struct {
	text string
}

func newMockAdapter(text string) *mockAdapter {
	return &mockAdapter{text: text}
}

func (ma *mockAdapter) LoadPolicy(model model.Model) error {
	if ma.text == "" {
		return errors.New("text is required")
	}

	for _, str := range strings.Split(ma.text, "\n") {
		if str == "" {
			continue
		}
		if err := persist.LoadPolicyLine(str, model); err != nil {
			return err
		}
	}

	return nil
}

func (ma *mockAdapter) SavePolicy(model model.Model) error {
	return errors.New("not implemented")
}

func (ma *mockAdapter) AddPolicy(sec string, ptype string, rule []string) error {
	return errors.New("not implemented")
}

func (ma *mockAdapter) RemovePolicy(sec string, ptype string, rule []string) error {
	return errors.New("not implemented")
}

func (ma *mockAdapter) RemoveFilteredPolicy(sec string, ptype string, fieldIndex int, fieldValues ...string) error {
	return errors.New("not implemented")
}

func setup() (*casbin.Enforcer, error) {
	m, err := model.NewModelFromString(modelConf)
	if err != nil {
		return nil, err
	}

	enf, err := casbin.NewEnforcer(m, newMockAdapter(policyList))
	if err != nil {
		return nil, err
	}

	return enf, nil
}

func Test_RequiresPermission(t *testing.T) {
	enf, err := setup()
	if err != nil {
		t.Fatal(err)
	}

	testCases := []struct {
		desc        string
		lookup      func(fiber.Ctx) string
		permissions []string
		opts        []Option
		statusCode  int
	}{
		{
			desc:        "alice has permission to create blog",
			lookup:      subjectAlice,
			permissions: []string{"blog:create"},
			opts:        []Option{WithValidationRule(MatchAllRule)},
			statusCode:  200,
		},
		{
			desc:        "alice has permission to create blog",
			lookup:      subjectAlice,
			permissions: []string{"blog:create"},
			opts:        []Option{WithValidationRule(AtLeastOneRule)},
			statusCode:  200,
		},
		{
			desc:        "alice has permission to create and update blog",
			lookup:      subjectAlice,
			permissions: []string{"blog:create", "blog:update"},
			opts:        []Option{WithValidationRule(MatchAllRule)},
			statusCode:  200,
		},
		{
			desc:        "alice has permission to create comment or blog",
			lookup:      subjectAlice,
			permissions: []string{"comment:create", "blog:create"},
			opts:        []Option{WithValidationRule(AtLeastOneRule)},
			statusCode:  200,
		},
		{
			desc:        "bob has only permission to create comment",
			lookup:      subjectBob,
			permissions: []string{"comment:create", "blog:create"},
			opts:        []Option{WithValidationRule(AtLeastOneRule)},
			statusCode:  200,
		},
		{
			desc:        "unauthenticated user has no permissions",
			lookup:      subjectEmpty,
			permissions: []string{"comment:create"},
			opts:        []Option{WithValidationRule(MatchAllRule)},
			statusCode:  401,
		},
		{
			desc:        "bob has not permission to create blog",
			lookup:      subjectBob,
			permissions: []string{"blog:create"},
			opts:        []Option{WithValidationRule(MatchAllRule)},
			statusCode:  403,
		},
		{
			desc:        "bob has not permission to delete blog",
			lookup:      subjectBob,
			permissions: []string{"blog:delete"},
			opts:        []Option{WithValidationRule(MatchAllRule)},
			statusCode:  403,
		},
		{
			desc:        "invalid permission",
			lookup:      subjectBob,
			permissions: []string{"unknown"},
			opts:        []Option{WithValidationRule(MatchAllRule)},
			statusCode:  500,
		},
	}

	for _, tC := range testCases {
		app := fiber.New()

		authz := New(Config{
			Enforcer: enf,
			Lookup:   tC.lookup,
		})

		app.Post("/blog",
			authz.RequiresPermissions(tC.permissions, tC.opts...),
			func(c fiber.Ctx) error {
				return c.SendStatus(fiber.StatusOK)
			},
		)

		t.Run(tC.desc, func(t *testing.T) {
			req, err := http.NewRequest("POST", "/blog", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Host = "localhost"

			resp, err := app.Test(req)
			if err != nil {
				t.Fatal(err)
			}

			if resp.StatusCode != tC.statusCode {
				t.Errorf(`StatusCode: got %v - expected %v`, resp.StatusCode, tC.statusCode)
			}
		})
	}
}

// bob is moved from user to admin between two checks and never holds the permissions of both.
func Test_RequiresPermissions_OnePolicyForAll(t *testing.T) {
	type syncedEnforcer interface {
		casbin.IEnforcer
		GetLock() *sync.RWMutex
	}

	testCases := []struct {
		desc string
		new  func(params ...any) (syncedEnforcer, error)
	}{
		{"SyncedEnforcer", func(params ...any) (syncedEnforcer, error) { return casbin.NewSyncedEnforcer(params...) }},
		{"SyncedCachedEnforcer", func(params ...any) (syncedEnforcer, error) { return casbin.NewSyncedCachedEnforcer(params...) }},
		{"SyncedContextEnforcer", func(params ...any) (syncedEnforcer, error) { return casbin.NewSyncedContextEnforcer(params...) }},
		{"DistributedEnforcer", func(params ...any) (syncedEnforcer, error) { return casbin.NewDistributedEnforcer(params...) }},
	}

	for _, tC := range testCases {
		t.Run(tC.desc, func(t *testing.T) {
			m, err := model.NewModelFromString(strings.Replace(modelConf, "m = ", "m = checking(r.sub) && ", 1))
			if err != nil {
				t.Fatal(err)
			}
			enf, err := tC.new(m, stringadapter.NewAdapter(policyList))
			if err != nil {
				t.Fatal(err)
			}
			enf.EnableAutoSave(false)

			var once sync.Once
			moved := make(chan error, 1)
			enf.AddFunction("checking", func(...any) (any, error) {
				once.Do(func() {
					go func() {
						_, err := enf.UpdateGroupingPolicy([]string{"bob", "user"}, []string{"bob", "admin"})
						moved <- err
					}()
					// The update is next in line once it keeps new readers out.
					for enf.GetLock().TryRLock() {
						enf.GetLock().RUnlock()
						runtime.Gosched()
					}
				})
				return true, nil
			})

			app := fiber.New()
			app.Get("/", New(Config{Enforcer: enf, Lookup: subjectBob}).RequiresPermissions([]string{"comment:create", "blog:create"}), func(c fiber.Ctx) error {
				return c.SendStatus(fiber.StatusOK)
			})
			req, err := http.NewRequest(fiber.MethodGet, "/", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := app.Test(req)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != fiber.StatusForbidden {
				t.Errorf("StatusCode: got %v - expected %v", resp.StatusCode, fiber.StatusForbidden)
			}
			if err := <-moved; err != nil {
				t.Error(err)
			}
		})
	}
}

func Test_RequiresRoles(t *testing.T) {
	enf, err := setup()
	if err != nil {
		t.Fatal(err)
	}

	testCases := []struct {
		desc       string
		lookup     func(fiber.Ctx) string
		roles      []string
		opts       []Option
		statusCode int
	}{
		{
			desc:       "alice has user role",
			lookup:     subjectAlice,
			roles:      []string{"user"},
			opts:       []Option{WithValidationRule(MatchAllRule)},
			statusCode: 200,
		},
		{
			desc:       "alice has admin role",
			lookup:     subjectAlice,
			roles:      []string{"admin"},
			opts:       []Option{WithValidationRule(AtLeastOneRule)},
			statusCode: 200,
		},
		{
			desc:       "alice has both user and admin roles",
			lookup:     subjectAlice,
			roles:      []string{"user", "admin"},
			opts:       []Option{WithValidationRule(MatchAllRule)},
			statusCode: 200,
		},
		{
			desc:       "alice has both user and admin roles",
			lookup:     subjectAlice,
			roles:      []string{"user", "admin"},
			opts:       []Option{WithValidationRule(AtLeastOneRule)},
			statusCode: 200,
		},
		{
			desc:       "bob has only user role",
			lookup:     subjectBob,
			roles:      []string{"user"},
			opts:       []Option{WithValidationRule(AtLeastOneRule)},
			statusCode: 200,
		},
		{
			desc:       "unauthenticated user has no permissions",
			lookup:     subjectEmpty,
			roles:      []string{"user"},
			opts:       []Option{WithValidationRule(MatchAllRule)},
			statusCode: 401,
		},
		{
			desc:       "bob has not admin role",
			lookup:     subjectBob,
			roles:      []string{"admin"},
			opts:       []Option{WithValidationRule(MatchAllRule)},
			statusCode: 403,
		},
		{
			desc:       "bob has only user role",
			lookup:     subjectBob,
			roles:      []string{"admin", "user"},
			opts:       []Option{WithValidationRule(AtLeastOneRule)},
			statusCode: 200,
		},
		{
			desc:       "invalid role",
			lookup:     subjectBob,
			roles:      []string{"unknown"},
			opts:       []Option{WithValidationRule(MatchAllRule)},
			statusCode: 403,
		},
	}

	for _, tC := range testCases {
		app := fiber.New()

		authz := New(Config{
			Enforcer: enf,
			Lookup:   tC.lookup,
		})

		app.Post("/blog",
			authz.RequiresRoles(tC.roles, tC.opts...),
			func(c fiber.Ctx) error {
				return c.SendStatus(fiber.StatusOK)
			},
		)

		t.Run(tC.desc, func(t *testing.T) {
			req, err := http.NewRequest("POST", "/blog", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Host = "localhost"

			resp, err := app.Test(req)
			if err != nil {
				t.Fatal(err)
			}

			if resp.StatusCode != tC.statusCode {
				t.Errorf(`StatusCode: got %v - expected %v`, resp.StatusCode, tC.statusCode)
			}
		})
	}
}

func Test_RoutePermission(t *testing.T) {
	enf, err := setup()
	if err != nil {
		t.Fatal(err)
	}

	testCases := []struct {
		desc       string
		url        string
		method     string
		subject    string
		statusCode int
	}{
		{
			desc:       "alice has permission to create blog",
			url:        "/blog",
			method:     "POST",
			subject:    "alice",
			statusCode: 200,
		},
		{
			desc:       "alice has permission to update blog",
			url:        "/blog/1",
			method:     "PUT",
			subject:    "alice",
			statusCode: 200,
		},
		{
			desc:       "bob has only permission to create comment",
			url:        "/comment",
			method:     "POST",
			subject:    "bob",
			statusCode: 200,
		},
		{
			desc:       "unauthenticated user has no permissions",
			url:        "/",
			method:     "POST",
			subject:    "",
			statusCode: 401,
		},
		{
			desc:       "bob has not permission to create blog",
			url:        "/blog",
			method:     "POST",
			subject:    "bob",
			statusCode: 403,
		},
		{
			desc:       "bob has not permission to delete blog",
			url:        "/blog/1",
			method:     "DELETE",
			subject:    "bob",
			statusCode: 403,
		},
	}

	app := fiber.New()

	authz := New(Config{
		Enforcer: enf,
		Lookup: func(c fiber.Ctx) string {
			return c.Get("x-subject")
		},
	})

	app.Use(authz.RoutePermission())

	app.Post("/blog",
		func(c fiber.Ctx) error {
			return c.SendStatus(fiber.StatusOK)
		},
	)
	app.Put("/blog/:id",
		func(c fiber.Ctx) error {
			return c.SendStatus(fiber.StatusOK)
		},
	)
	app.Delete("/blog/:id",
		func(c fiber.Ctx) error {
			return c.SendStatus(fiber.StatusOK)
		},
	)
	app.Post("/comment",
		func(c fiber.Ctx) error {
			return c.SendStatus(fiber.StatusOK)
		},
	)

	for _, tC := range testCases {
		t.Run(tC.desc, func(t *testing.T) {
			req, err := http.NewRequest(tC.method, tC.url, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Host = "localhost"

			req.Header.Set("x-subject", tC.subject)
			resp, err := app.Test(req)
			if err != nil {
				t.Fatal(err)
			}

			if resp.StatusCode != tC.statusCode {
				t.Errorf(`StatusCode: got %v - expected %v`, resp.StatusCode, tC.statusCode)
			}
		})
	}
}

// The router folds case and trailing slashes while params keep the client's spelling, so both must be allowed.
func Test_RoutePermission_RouterSpelling(t *testing.T) {
	const restModel = `
	[request_definition]
	r = sub, obj, act

	[policy_definition]
	p = sub, obj, act, eft

	[policy_effect]
	e = some(where (p.eft == allow)) && !some(where (p.eft == deny))

	[matchers]
	m = r.sub == p.sub && keyMatch(r.obj, p.obj) && regexMatch(r.act, p.act)`

	const restPolicy = `
	p,bob,*,GET,allow
	p,bob,/,GET,deny
	p,bob,/admin,GET,deny
	p,bob,/admin/*,GET,deny
	p,bob,/blog/*,DELETE,allow
	p,bob,/doc/abc,PUT,allow
	p,bob,/doc/ABC/*,PUT,allow`

	testCases := []struct {
		desc       string
		config     fiber.Config
		url        string
		method     string
		statusCode int
	}{
		{desc: "denied path", url: "/admin", method: "GET", statusCode: 403},
		{desc: "denied path in upper case", url: "/ADMIN", method: "GET", statusCode: 403},
		{desc: "denied path in escaped upper case", url: "/%41dmin", method: "GET", statusCode: 403},
		{desc: "denied sub path in mixed case", url: "/Admin/users", method: "GET", statusCode: 403},
		{desc: "denied root spelled with slashes only", url: "///", method: "GET", statusCode: 403},
		{desc: "denied root behind a dot segment", url: "/.//", method: "GET", statusCode: 403},
		{desc: "collection is not covered by the item pattern", url: "/blog", method: "DELETE", statusCode: 403},
		{desc: "collection with a trailing slash", url: "/blog/", method: "DELETE", statusCode: 403},
		{desc: "collection with trailing slashes", url: "/blog//", method: "DELETE", statusCode: 403},
		{desc: "allowed item", url: "/blog/1", method: "DELETE", statusCode: 200},
		{desc: "allowed item with a trailing slash", url: "/blog/1/", method: "DELETE", statusCode: 200},
		{desc: "allowed path", url: "/blog", method: "GET", statusCode: 200},
		{desc: "allowed path in upper case", url: "/BLOG/", method: "GET", statusCode: 200},
		{desc: "allowed parameter", url: "/doc/abc", method: "PUT", statusCode: 200},
		{desc: "another parameter that folds to the allowed one", url: "/doc/ABC", method: "PUT", statusCode: 403},
		{desc: "another parameter that folds to the allowed one, with a trailing slash", url: "/doc/ABC/", method: "PUT", statusCode: 403},
		{desc: "case sensitive router", config: fiber.Config{CaseSensitive: true}, url: "/ADMIN", method: "GET", statusCode: 404},
		{desc: "strict router", config: fiber.Config{StrictRouting: true}, url: "/blog/", method: "DELETE", statusCode: 403},
	}

	m, err := model.NewModelFromString(restModel)
	if err != nil {
		t.Fatal(err)
	}

	enf, err := casbin.NewEnforcer(m, newMockAdapter(restPolicy))
	if err != nil {
		t.Fatal(err)
	}

	authz := New(Config{
		Enforcer: enf,
		Lookup:   subjectBob,
	})

	ok := func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	}

	for _, tC := range testCases {
		app := fiber.New(tC.config)
		app.Use(authz.RoutePermission())
		app.Get("/", ok)
		app.Get("/admin", ok)
		app.Get("/admin/users", ok)
		app.Get("/blog", ok)
		app.Delete("/blog", ok)
		app.Delete("/blog/:id", ok)
		app.Put("/doc/:id", ok)

		t.Run(tC.desc, func(t *testing.T) {
			req, err := http.NewRequest(tC.method, tC.url, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Host = "localhost"

			resp, err := app.Test(req)
			if err != nil {
				t.Fatal(err)
			}

			if resp.StatusCode != tC.statusCode {
				t.Errorf(`StatusCode: got %v - expected %v`, resp.StatusCode, tC.statusCode)
			}
		})
	}
}

func Test_RoutePermission_AutoHead(t *testing.T) {
	const restModel = `
	[request_definition]
	r = sub, obj, act

	[policy_definition]
	p = sub, obj, act, eft

	[policy_effect]
	e = some(where (p.eft == allow)) && !some(where (p.eft == deny))

	[matchers]
	m = r.sub == p.sub && keyMatch(r.obj, p.obj) && regexMatch(r.act, p.act)`

	const restPolicy = `
	p,bob,/reports/*,.*,allow
	p,bob,/reports/export,GET,deny
	p,bob,/reports/archive,HEAD,deny
	p,bob,/reports/probe,GET,deny`

	testCases := []struct {
		desc       string
		config     fiber.Config
		url        string
		method     string
		statusCode int
	}{
		{desc: "GET denied", url: "/reports/export", method: "GET", statusCode: 403},
		{desc: "HEAD on a path denied for GET", url: "/reports/export", method: "HEAD", statusCode: 403},
		{desc: "HEAD on a path denied for GET, with a trailing slash", url: "/reports/export/", method: "HEAD", statusCode: 403},
		{desc: "HEAD on a path allowed for GET", url: "/reports/summary", method: "HEAD", statusCode: 200},
		{desc: "HEAD denied", url: "/reports/archive", method: "HEAD", statusCode: 403},
		{desc: "GET on a path denied for HEAD", url: "/reports/archive", method: "GET", statusCode: 200},
		{desc: "own HEAD route on a path denied for GET", url: "/reports/probe", method: "HEAD", statusCode: 403},
		{desc: "no automatic HEAD routes", config: fiber.Config{DisableHeadAutoRegister: true}, url: "/reports/export", method: "HEAD", statusCode: 405},
		{desc: "own HEAD route without automatic HEAD routes", config: fiber.Config{DisableHeadAutoRegister: true}, url: "/reports/probe", method: "HEAD", statusCode: 200},
	}

	m, err := model.NewModelFromString(restModel)
	if err != nil {
		t.Fatal(err)
	}

	enf, err := casbin.NewEnforcer(m, newMockAdapter(restPolicy))
	if err != nil {
		t.Fatal(err)
	}

	authz := New(Config{
		Enforcer: enf,
		Lookup:   subjectBob,
	})

	ok := func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	}

	for _, tC := range testCases {
		app := fiber.New(tC.config)
		app.Get("/reports/export", authz.RoutePermission(), ok)
		app.Get("/reports/summary", authz.RoutePermission(), ok)
		app.Get("/reports/archive", authz.RoutePermission(), ok)
		app.Get("/reports/probe", authz.RoutePermission(), ok)
		app.Head("/reports/probe", authz.RoutePermission(), ok)

		t.Run(tC.desc, func(t *testing.T) {
			req, err := http.NewRequest(tC.method, tC.url, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Host = "localhost"

			resp, err := app.Test(req)
			if err != nil {
				t.Fatal(err)
			}

			if resp.StatusCode != tC.statusCode {
				t.Errorf(`StatusCode: got %v - expected %v`, resp.StatusCode, tC.statusCode)
			}
		})
	}
}

type retainingEnforcer struct {
	casbin.IEnforcer
	subjects []string
	objects  []string
}

func (e *retainingEnforcer) Enforce(rvals ...any) (bool, error) {
	e.subjects = append(e.subjects, rvals[0].(string))
	e.objects = append(e.objects, rvals[1].(string))
	return true, nil
}

func (e *retainingEnforcer) GetRolesForUser(name string, _ ...string) ([]string, error) {
	e.subjects = append(e.subjects, name)
	return []string{"admin"}, nil
}

func Test_RoutePermission_EnforcedPaths(t *testing.T) {
	strict := fiber.Config{StrictRouting: true}

	testCases := []struct {
		desc   string
		config fiber.Config
		opaque bool // AllowAmbiguousSlashes
		host   string
		use    string
		route  string
		path   string
		want   []string // nil if the request is forbidden without asking the enforcer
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

		{desc: "decoded question mark", config: fiber.Config{UnescapePath: true}, route: "/:lang/staff", path: "/en%3F/staff", want: []string{"/en?/staff", "/en=/staff", "/en@/staff"}},
		{desc: "too many spellings", route: strings.Repeat("/:id?", 30), path: strings.Repeat("/1%2F", 30)},
	}

	for _, tC := range testCases {
		t.Run(tC.desc, func(t *testing.T) {
			enf := &retainingEnforcer{}
			authz := New(Config{Enforcer: enf, Lookup: subjectBob, AllowAmbiguousSlashes: tC.opaque})

			app := fiber.New(tC.config)
			app.Use(authz.RoutePermission())
			if tC.use != "" {
				app.Use(tC.use, func(c fiber.Ctx) error { return c.Next() })
			}
			if tC.route != "" {
				app.Get(tC.route, func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })
			}
			app.Domain(":tenant.example.com").Get("/export/:name.json", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })

			fctx := &fasthttp.RequestCtx{}
			fctx.Request.SetRequestURI(tC.path)
			fctx.Request.Header.SetHost(cmp.Or(tC.host, "example.com"))
			app.Handler()(fctx)

			if code := fctx.Response.StatusCode(); (code == fiber.StatusForbidden) != (tC.want == nil) {
				t.Errorf("StatusCode: got %v", code)
			}
			slices.Sort(enf.objects)
			slices.Sort(tC.want)
			if !slices.Equal(enf.objects, tC.want) {
				t.Errorf("enforced paths: got %q - expected %q", enf.objects, tC.want)
			}
		})
	}
}

// A path the policy denies stays denied when it is spelled another way that the same handler serves.
func Test_RoutePermission_DeniedInAnySpelling(t *testing.T) {
	testCases := []struct {
		desc     string
		config   fiber.Config
		matcher  string
		policy   string
		route    string
		denied   string
		spelling string
	}{
		{"line feed", fiber.Config{UnescapePath: true}, "keyMatch2", "p,bob,*,allow\np,bob,/admin/*,deny", "/admin/:page", "/admin/users", "/admin/users%0A"},
		{"question mark", fiber.Config{UnescapePath: true}, "keyMatch5", "p,bob,/{lang},allow", "/:lang/staff", "/en/staff", "/en%3F/staff"},
		{"escaped slash", fiber.Config{}, "keyMatch2", "p,bob,/files/*,allow\np,bob,/files/a.csv,deny", "/files/:name", "/files/a.csv", "/files/%2Fa.csv"},
		{"slash at the start of a param", fiber.Config{}, "keyMatch2", "p,bob,/*,allow\np,bob,/user-bob.csv,deny", "/user-:name.:ext", "/user-bob.csv", "/user-/bob.csv"},
		{"constant part in upper case", fiber.Config{}, "keyMatch2", "p,bob,/*,allow\np,bob,/docs/Q3Plan,deny", "/docs/:id", "/docs/Q3Plan", "/DOCS/Q3Plan"},
		{"trailing slash on a strict router", fiber.Config{StrictRouting: true}, "keyMatch2", "p,bob,/*,allow\np,bob,/tickets,deny", "/tickets/:id?", "/tickets", "/tickets/"},
	}

	for _, tC := range testCases {
		t.Run(tC.desc, func(t *testing.T) {
			m, err := model.NewModelFromString(`
			[request_definition]
			r = sub, obj, act
			[policy_definition]
			p = sub, obj, eft
			[policy_effect]
			e = some(where (p.eft == allow)) && !some(where (p.eft == deny))
			[matchers]
			m = r.sub == p.sub && ` + tC.matcher + `(r.obj, p.obj)`)
			if err != nil {
				t.Fatal(err)
			}
			enf, err := casbin.NewEnforcer(m, newMockAdapter(tC.policy))
			if err != nil {
				t.Fatal(err)
			}

			app := fiber.New(tC.config)
			app.Use(New(Config{Enforcer: enf, Lookup: subjectBob}).RoutePermission())
			app.Get(tC.route, func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })

			for _, path := range []string{tC.denied, tC.spelling} {
				fctx := &fasthttp.RequestCtx{}
				fctx.Request.SetRequestURI(path)
				app.Handler()(fctx)
				if code := fctx.Response.StatusCode(); code != fiber.StatusForbidden {
					t.Errorf("%s: StatusCode: got %v - expected %v", path, code, fiber.StatusForbidden)
				}
			}
		})
	}
}

func Test_EnforcerGetsCopiesOfRequestStrings(t *testing.T) {
	testCases := []struct {
		desc    string
		handler func(*Middleware) fiber.Handler
		objects string
	}{
		{"RoutePermission", func(m *Middleware) fiber.Handler { return m.RoutePermission() }, "/first"},
		{"RequiresPermissions", func(m *Middleware) fiber.Handler { return m.RequiresPermissions([]string{"blog:create"}) }, "blog"},
		{"RequiresRoles", func(m *Middleware) fiber.Handler { return m.RequiresRoles([]string{"admin"}) }, ""},
	}

	for _, tC := range testCases {
		t.Run(tC.desc, func(t *testing.T) {
			fctx := &fasthttp.RequestCtx{}
			for range 50 {
				enf := &retainingEnforcer{}
				authz := New(Config{
					Enforcer: enf,
					Lookup:   func(c fiber.Ctx) string { return c.Get("X-User") },
				})

				app := fiber.New()
				app.Get("/:name", tC.handler(authz), func(c fiber.Ctx) error {
					return c.SendStatus(fiber.StatusOK)
				})
				h := app.Handler()

				for _, r := range []struct{ path, user string }{{"/first", "alice"}, {"/other", "admin"}} {
					fctx.Request.Reset()
					fctx.Request.SetRequestURI(r.path)
					fctx.Request.Header.Set("X-User", r.user)
					h(fctx)

					if code := fctx.Response.StatusCode(); code != fiber.StatusOK {
						t.Fatalf("StatusCode: got %v - expected %v", code, fiber.StatusOK)
					}
				}

				var object string
				if len(enf.objects) > 0 {
					object = enf.objects[0]
				}
				if enf.subjects[0] != "alice" || object != tC.objects {
					t.Fatalf("first request's strings after the next request: got %q, %q - expected %q, %q", enf.subjects[0], object, "alice", tC.objects)
				}
			}
		})
	}
}

func Test_EnforcerImplementations(t *testing.T) {
	newModel := func(t *testing.T) model.Model {
		t.Helper()
		m, err := model.NewModelFromString(modelConf)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}

	enforcers := []struct {
		desc string
		new  func(t *testing.T) (casbin.IEnforcer, error)
	}{
		{"Enforcer", func(t *testing.T) (casbin.IEnforcer, error) {
			return casbin.NewEnforcer(newModel(t), newMockAdapter(policyList))
		}},
		{"SyncedEnforcer", func(t *testing.T) (casbin.IEnforcer, error) {
			return casbin.NewSyncedEnforcer(newModel(t), newMockAdapter(policyList))
		}},
		{"CachedEnforcer", func(t *testing.T) (casbin.IEnforcer, error) {
			return casbin.NewCachedEnforcer(newModel(t), newMockAdapter(policyList))
		}},
		{"DistributedEnforcer", func(t *testing.T) (casbin.IEnforcer, error) {
			return casbin.NewDistributedEnforcer(newModel(t), newMockAdapter(policyList))
		}},
		{"SyncedCachedEnforcer", func(t *testing.T) (casbin.IEnforcer, error) {
			return casbin.NewSyncedCachedEnforcer(newModel(t), newMockAdapter(policyList))
		}},
	}

	testCases := []struct {
		desc       string
		lookup     func(fiber.Ctx) string
		handler    func(*Middleware) fiber.Handler
		statusCode int
	}{
		{"alice may create blog", subjectAlice, func(m *Middleware) fiber.Handler { return m.RequiresPermissions([]string{"blog:create"}) }, 200},
		{"bob may not create blog", subjectBob, func(m *Middleware) fiber.Handler { return m.RequiresPermissions([]string{"blog:create"}) }, 403},
		{"empty subject is unauthorized", subjectEmpty, func(m *Middleware) fiber.Handler { return m.RequiresPermissions([]string{"blog:create"}) }, 401},
		{"alice has admin role", subjectAlice, func(m *Middleware) fiber.Handler { return m.RequiresRoles([]string{"admin"}) }, 200},
		{"bob lacks admin role", subjectBob, func(m *Middleware) fiber.Handler { return m.RequiresRoles([]string{"admin"}) }, 403},
		{"alice route permission allowed", subjectAlice, func(m *Middleware) fiber.Handler { return m.RoutePermission() }, 200},
		{"bob route permission forbidden", subjectBob, func(m *Middleware) fiber.Handler { return m.RoutePermission() }, 403},
	}

	for _, e := range enforcers {
		enf, err := e.new(t)
		if err != nil {
			t.Fatal(err)
		}

		for _, tC := range testCases {
			t.Run(e.desc+"/"+tC.desc, func(t *testing.T) {
				authz := New(Config{Enforcer: enf, Lookup: tC.lookup})

				app := fiber.New()
				app.Post("/blog", tC.handler(authz), func(c fiber.Ctx) error {
					return c.SendStatus(fiber.StatusOK)
				})

				req, err := http.NewRequest(http.MethodPost, "/blog", nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Host = "localhost"

				resp, err := app.Test(req)
				if err != nil {
					t.Fatal(err)
				}

				if resp.StatusCode != tC.statusCode {
					t.Errorf("StatusCode: got %v - expected %v", resp.StatusCode, tC.statusCode)
				}
			})
		}
	}
}

func Test_NilEnforcerPointerUsesDefault(t *testing.T) {
	modelPath := filepath.Join(t.TempDir(), "model.conf")
	if err := os.WriteFile(modelPath, []byte(modelConf), 0o600); err != nil {
		t.Fatal(err)
	}

	var enf *casbin.Enforcer
	authz := New(Config{
		Enforcer:      enf,
		ModelFilePath: modelPath,
		PolicyAdapter: newMockAdapter(policyList),
		Lookup:        subjectAlice,
	})

	app := fiber.New()
	app.Post("/blog", authz.RequiresRoles([]string{"admin"}), func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusOK)
	})

	req, err := http.NewRequest(http.MethodPost, "/blog", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "localhost"

	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != fiber.StatusOK {
		t.Errorf("StatusCode: got %v - expected %v", resp.StatusCode, fiber.StatusOK)
	}
}

func Test_NewWithoutConfigUsesDefaultFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "model.conf"), []byte(modelConf), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "policy.csv"), []byte(policyList), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	authz := New()

	if ok, err := authz.enforce("alice", "blog", "create"); err != nil || !ok {
		t.Errorf("alice blog:create: got %v, %v - expected true, nil", ok, err)
	}
	if ok, err := authz.enforce("bob", "blog", "create"); err != nil || ok {
		t.Errorf("bob blog:create: got %v, %v - expected false, nil", ok, err)
	}
}

func Test_DefaultUnauthorizedChallenge(t *testing.T) {
	enf, err := setup()
	if err != nil {
		t.Fatal(err)
	}
	authz := New(Config{Enforcer: enf})

	testCases := []struct {
		desc     string
		existing string
		want     string
	}{
		{desc: "adds a challenge", want: `Bearer realm="Restricted"`},
		{desc: "keeps an existing challenge", existing: `Basic realm="app"`, want: `Basic realm="app"`},
	}

	for _, tC := range testCases {
		t.Run(tC.desc, func(t *testing.T) {
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				if tC.existing != "" {
					c.Set(fiber.HeaderWWWAuthenticate, tC.existing)
				}
				return c.Next()
			})
			app.Get("/blog", authz.RoutePermission(), func(c fiber.Ctx) error {
				return c.SendStatus(fiber.StatusOK)
			})

			req, err := http.NewRequest(fiber.MethodGet, "/blog", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := app.Test(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != fiber.StatusUnauthorized {
				t.Errorf("StatusCode: got %v - expected %v", resp.StatusCode, fiber.StatusUnauthorized)
			}
			if got := resp.Header.Values(fiber.HeaderWWWAuthenticate); len(got) != 1 || got[0] != tC.want {
				t.Errorf("WWW-Authenticate: got %q - expected %q", got, tC.want)
			}
		})
	}
}

func Test_CustomHandlersStartFromTheirStatus(t *testing.T) {
	enf, err := setup()
	if err != nil {
		t.Fatal(err)
	}
	body := func(c fiber.Ctx) error { return c.JSON(fiber.Map{"error": "no"}) }

	testCases := []struct {
		desc   string
		config Config
		want   int
	}{
		{"unauthorized, body only", Config{Unauthorized: body}, fiber.StatusUnauthorized},
		{"forbidden, body only", Config{Lookup: subjectBob, Forbidden: body}, fiber.StatusForbidden},
		{"forbidden, own status", Config{Lookup: subjectBob, Forbidden: func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusNotFound) }}, fiber.StatusNotFound},
	}

	for _, tC := range testCases {
		t.Run(tC.desc, func(t *testing.T) {
			tC.config.Enforcer = enf
			app := fiber.New()
			app.Get("/blog", New(tC.config).RequiresRoles([]string{"admin"}))

			req, err := http.NewRequest(fiber.MethodGet, "/blog", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := app.Test(req)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != tC.want {
				t.Errorf("StatusCode: got %v - expected %v", resp.StatusCode, tC.want)
			}
		})
	}
}
