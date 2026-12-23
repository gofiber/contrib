package openfeature_test

import (
	"context"
	"io"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	fiberopenfeature "github.com/gofiber/contrib/v3/openfeature"
	"github.com/gofiber/fiber/v3"
	"github.com/open-feature/go-sdk/openfeature"
	"github.com/open-feature/go-sdk/openfeature/isolated"
	"github.com/open-feature/go-sdk/openfeature/memprovider"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// rule makes a flag whose value depends on the evaluation context.
func rule(isOn func(evalCtx openfeature.FlattenedContext) bool) memprovider.InMemoryFlag {
	evaluate := func(_ memprovider.InMemoryFlag, evalCtx openfeature.FlattenedContext) (any, openfeature.ProviderResolutionDetail) {
		return isOn(evalCtx), openfeature.ProviderResolutionDetail{Reason: openfeature.TargetingMatchReason}
	}
	return memprovider.InMemoryFlag{State: memprovider.Enabled, ContextEvaluator: &evaluate}
}

// onlyAnn is a flag that is on for ann and off for everyone else.
func onlyAnn() memprovider.InMemoryFlag {
	return rule(func(evalCtx openfeature.FlattenedContext) bool { return evalCtx[openfeature.TargetingKey] == "ann" })
}

// newClient returns a client whose provider no other test sees.
func newClient(t *testing.T, flags map[string]memprovider.InMemoryFlag) *openfeature.Client {
	t.Helper()
	api := isolated.NewAPI()
	require.NoError(t, api.SetProviderAndWait(t.Context(), memprovider.NewInMemoryProvider(flags)))
	return api.NewClient()
}

// byUser targets the user that the request names.
func byUser(c fiber.Ctx) openfeature.EvaluationContext {
	return openfeature.NewEvaluationContext(c.Get("X-User"), nil)
}

func page(content string) fiber.Handler {
	return func(c fiber.Ctx) error { return c.SendString(content) }
}

func get(t *testing.T, app *fiber.App, path, user string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(fiber.MethodGet, path, nil)
	req.Header.Set("X-User", user)
	resp, err := app.Test(req, fiber.TestConfig{Timeout: 10 * time.Second, FailOnTimeout: true})
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(body)
}

// The SDK takes any context.Context. c is one as well, but the SDK only finds the user in it because
// New stores it under the SDK's own key. If an SDK update changes that lookup, "c" fails here.
func TestFlagChecksFindTheUser(t *testing.T) {
	t.Parallel()
	client := newClient(t, map[string]memprovider.InMemoryFlag{"beta": onlyAnn()})
	app := fiber.New()
	app.Use(fiberopenfeature.New(fiberopenfeature.Config{EvaluationContext: byUser}))
	app.Get("/c.Context()", func(c fiber.Ctx) error {
		on, err := client.BooleanValue(c.Context(), "beta", false, openfeature.EvaluationContext{})
		require.NoError(t, err)
		return c.JSON(on)
	})
	app.Get("/c", func(c fiber.Ctx) error {
		on, err := client.BooleanValue(c, "beta", false, openfeature.EvaluationContext{})
		require.NoError(t, err)
		return c.JSON(on)
	})
	for _, passed := range []string{"c.Context()", "c"} {
		t.Run(passed, func(t *testing.T) {
			t.Parallel()
			_, on := get(t, app, "/"+passed, "ann")
			require.Equal(t, "true", on, "ann")
			_, on = get(t, app, "/"+passed, "bob")
			require.Equal(t, "false", on, "bob")
		})
	}
}

// Each New adds to the one before, so a route can add what only it knows, such as a param.
func TestEvaluationContextsAddUp(t *testing.T) {
	t.Parallel()
	seen := make(chan openfeature.FlattenedContext, 2)
	client := newClient(t, map[string]memprovider.InMemoryFlag{
		"beta": rule(func(evalCtx openfeature.FlattenedContext) bool { seen <- evalCtx; return true }),
	})
	app := fiber.New()
	app.Use(fiberopenfeature.New(fiberopenfeature.Config{EvaluationContext: func(fiber.Ctx) openfeature.EvaluationContext {
		return openfeature.NewEvaluationContext("ann", map[string]any{"plan": "free", "country": "PR"})
	}}))
	app.Get("/:tenant", fiberopenfeature.New(fiberopenfeature.Config{EvaluationContext: func(c fiber.Ctx) openfeature.EvaluationContext {
		return openfeature.NewTargetlessEvaluationContext(map[string]any{"plan": "pro", "tenant": c.Params("tenant")})
	}}), func(c fiber.Ctx) error {
		client.Boolean(c.Context(), "beta", false, openfeature.EvaluationContext{})
		client.Boolean(c, "beta", false, openfeature.EvaluationContext{})
		return nil
	})
	get(t, app, "/acme", "")
	want := openfeature.FlattenedContext{
		openfeature.TargetingKey: "ann", "plan": "pro", "country": "PR", "tenant": "acme",
	}
	require.Equal(t, want, <-seen, "c.Context()")
	require.Equal(t, want, <-seen, "c")
}

// Providers keep what they are given, to report who saw which variant or as a cache key,
// while Fiber uses the memory behind c.Get and c.Params again for the next request.
func TestAProviderCanKeepTheEvaluationContext(t *testing.T) {
	t.Parallel()
	type name string
	attributes := func(user string) map[string]any {
		return map[string]any{
			user:       true,
			"text":     user,
			"name":     name(user),
			"list":     []string{user},
			"mixed":    []any{1, user, nil},
			"nested":   map[string]any{user: map[string]any{"name": user}},
			"fiberMap": fiber.Map{user: user},
			"queries":  map[string]string{user: user},
			"headers":  map[string][]string{user: {user}},
			"maps":     []map[string]any{{user: user}},
			"nil":      nil,
			"nilList":  []string(nil),
			"nilMap":   map[string]string(nil),
			"since":    time.Unix(1, 0),
		}
	}
	var kept []openfeature.FlattenedContext
	client := newClient(t, map[string]memprovider.InMemoryFlag{
		"beta": rule(func(evalCtx openfeature.FlattenedContext) bool { kept = append(kept, evalCtx); return true }),
	})
	app := fiber.New()
	app.Use(fiberopenfeature.New(fiberopenfeature.Config{EvaluationContext: func(c fiber.Ctx) openfeature.EvaluationContext {
		return openfeature.NewEvaluationContext(c.Get("X-User"), attributes(c.Get("X-User")))
	}}))
	app.Get("/", func(c fiber.Ctx) error {
		client.Boolean(c.Context(), "beta", false, openfeature.EvaluationContext{})
		return nil
	})
	handler := app.Handler()
	users := []string{"ann", "bob"}
	ctx := &fasthttp.RequestCtx{} // the server uses it again as well
	for _, user := range users {
		ctx.Request.Reset()
		ctx.ResetUserValues()
		ctx.Request.Header.SetMethod(fiber.MethodGet)
		ctx.Request.SetRequestURI("/")
		ctx.Request.Header.Set("X-User", user)
		handler(ctx)
	}
	for i, user := range users {
		want := openfeature.FlattenedContext(attributes(user))
		want[openfeature.TargetingKey] = user
		require.Equal(t, want, kept[i])
	}
}

// Requests can share what the app returns, so the middleware must not change it. Only the race
// detector sees a write, as it would not change the text.
func TestRequestsCanShareAttributes(t *testing.T) {
	t.Parallel()
	shared := openfeature.NewEvaluationContext("ann", map[string]any{
		"list": []string{"a"}, "mixed": []any{"a"}, "nested": map[string]any{"a": "a"},
	})
	app := fiber.New()
	app.Use(fiberopenfeature.New(fiberopenfeature.Config{
		EvaluationContext: func(fiber.Ctx) openfeature.EvaluationContext { return shared },
	}))
	handler := app.Handler()
	var requests sync.WaitGroup
	for range 4 {
		requests.Go(func() {
			for range 100 {
				handler(&fasthttp.RequestCtx{})
			}
		})
	}
	requests.Wait()
}

func TestNextSkipsTheEvaluationContext(t *testing.T) {
	t.Parallel()
	calls := 0
	app := fiber.New()
	app.Use(fiberopenfeature.New(fiberopenfeature.Config{
		Next:              func(c fiber.Ctx) bool { return c.Path() == "/healthz" },
		EvaluationContext: func(c fiber.Ctx) openfeature.EvaluationContext { calls++; return byUser(c) },
	}))
	app.Use(func(c fiber.Ctx) error {
		return c.SendString(openfeature.TransactionContext(c.Context()).TargetingKey())
	})
	_, user := get(t, app, "/healthz", "ann")
	require.Empty(t, user)
	require.Zero(t, calls)
	_, user = get(t, app, "/", "ann")
	require.Equal(t, "ann", user)
	require.Equal(t, 1, calls)
}

func TestPanicsOnABadConfig(t *testing.T) {
	t.Parallel()
	require.PanicsWithValue(t, "openfeature middleware: EvaluationContext is required", func() {
		fiberopenfeature.New(fiberopenfeature.Config{})
	})
	require.PanicsWithValue(t, "openfeature middleware: RequireFlag needs a flag key", func() {
		fiberopenfeature.RequireFlag("")
	})
}

func TestAFlagHidesItsRoute(t *testing.T) {
	t.Parallel()
	client := newClient(t, map[string]memprovider.InMemoryFlag{"beta": onlyAnn()})
	app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, err error) error {
		return c.Status(fiber.StatusNotFound).SendString("app's own page for " + err.Error())
	}})
	app.Use(fiberopenfeature.New(fiberopenfeature.Config{EvaluationContext: byUser}))
	app.Get("/beta", fiberopenfeature.RequireFlag("beta", fiberopenfeature.FlagConfig{Client: client}), page("beta"))

	status, body := get(t, app, "/beta", "ann")
	require.Equal(t, fiber.StatusOK, status)
	require.Equal(t, "beta", body)

	status, body = get(t, app, "/beta", "bob")
	unknownStatus, unknownBody := get(t, app, "/no-such-route", "bob")
	require.Equal(t, fiber.StatusNotFound, status)
	require.Equal(t, unknownStatus, status)
	require.Equal(t, unknownBody, body)
}

// failing is a flag that its provider cannot evaluate.
func failing() memprovider.InMemoryFlag {
	evaluate := func(memprovider.InMemoryFlag, openfeature.FlattenedContext) (any, openfeature.ProviderResolutionDetail) {
		return true, openfeature.ProviderResolutionDetail{
			ResolutionError: openfeature.NewGeneralResolutionError("dial tcp 10.0.0.7:443: connection refused"),
		}
	}
	return memprovider.InMemoryFlag{State: memprovider.Enabled, ContextEvaluator: &evaluate}
}

// slowProvider never gets ready.
type slowProvider struct {
	openfeature.NoopProvider
	stop <-chan struct{}
}

func (p slowProvider) Init(openfeature.EvaluationContext) error { <-p.stop; return nil }
func (slowProvider) Shutdown()                                  {}

// The SDK reports an error for the first three, but not for the others.
func TestDefaultDecidesWhenTheProviderHasNoValue(t *testing.T) {
	t.Parallel()
	slow := isolated.NewAPI()
	require.NoError(t, slow.SetProvider(t.Context(), slowProvider{stop: t.Context().Done()}))
	for name, client := range map[string]*openfeature.Client{
		"provider fails": newClient(t, map[string]memprovider.InMemoryFlag{"beta": failing()}),
		"not ready yet":  slow.NewClient(),
		"flag unknown":   newClient(t, nil),
		"flag disabled":  newClient(t, map[string]memprovider.InMemoryFlag{"beta": {State: memprovider.Disabled}}),
		"no provider":    isolated.NewAPI().NewClient(),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := fiber.New()
			app.Get("/closed", fiberopenfeature.RequireFlag("beta", fiberopenfeature.FlagConfig{Client: client}), page("beta"))
			app.Get("/open", fiberopenfeature.RequireFlag("beta", fiberopenfeature.FlagConfig{
				Client: client, Default: true,
			}), page("beta"))
			status, body := get(t, app, "/closed", "ann")
			require.Equal(t, fiber.StatusNotFound, status)
			require.Equal(t, "Not Found", body, "without the provider's error")
			status, _ = get(t, app, "/open", "ann")
			require.Equal(t, fiber.StatusOK, status)
		})
	}
}

func TestDisabledAnswersInstead(t *testing.T) {
	t.Parallel()
	client := newClient(t, map[string]memprovider.InMemoryFlag{"new-search": onlyAnn(), "broken": failing()})
	config := fiberopenfeature.FlagConfig{Client: client, Disabled: page("old search")}
	app := fiber.New()
	app.Use(fiberopenfeature.New(fiberopenfeature.Config{EvaluationContext: byUser}))
	app.Get("/search", fiberopenfeature.RequireFlag("new-search", config), page("new search"))
	app.Get("/broken", fiberopenfeature.RequireFlag("broken", config), page("new search"))
	for _, tc := range []struct{ path, user, body string }{
		{"/search", "ann", "new search"},
		{"/search", "bob", "old search"},
		{"/broken", "ann", "old search"},
	} {
		status, body := get(t, app, tc.path, tc.user)
		require.Equal(t, fiber.StatusOK, status)
		require.Equal(t, tc.body, body, "%s for %s", tc.path, tc.user)
	}
}

func TestErrorHandlerAnswersOnlyFailures(t *testing.T) {
	t.Parallel()
	client := newClient(t, map[string]memprovider.InMemoryFlag{"beta": onlyAnn(), "broken": failing()})
	var failure error
	config := fiberopenfeature.FlagConfig{
		Client:  client,
		Default: true, // ErrorHandler goes first
		ErrorHandler: func(_ fiber.Ctx, err error) error {
			failure = err
			return fiber.ErrServiceUnavailable
		},
	}
	app := fiber.New()
	app.Use(fiberopenfeature.New(fiberopenfeature.Config{EvaluationContext: byUser}))
	app.Get("/beta", fiberopenfeature.RequireFlag("beta", config), page("beta"))
	app.Get("/broken", fiberopenfeature.RequireFlag("broken", config), page("beta"))
	for user, want := range map[string]int{"ann": fiber.StatusOK, "bob": fiber.StatusNotFound} {
		status, _ := get(t, app, "/beta", user)
		require.Equal(t, want, status, user)
	}
	require.NoError(t, failure)
	status, _ := get(t, app, "/broken", "ann")
	require.Equal(t, fiber.StatusServiceUnavailable, status)
	require.ErrorContains(t, failure, "connection refused")
}

func TestNextSkipsTheFlag(t *testing.T) {
	t.Parallel()
	app := fiber.New()
	app.Use("/beta", fiberopenfeature.RequireFlag("beta", fiberopenfeature.FlagConfig{
		Client: newClient(t, map[string]memprovider.InMemoryFlag{"beta": onlyAnn()}),
		Next:   func(c fiber.Ctx) bool { return c.Path() == "/beta/about" },
	}))
	app.Get("/beta/*", page("beta"))
	status, _ := get(t, app, "/beta/about", "bob")
	require.Equal(t, fiber.StatusOK, status)
	status, _ = get(t, app, "/beta/page", "bob")
	require.Equal(t, fiber.StatusNotFound, status)
}

type traceKey struct{}

// traceHook records what the SDK's hooks and providers find in the context they get.
type traceHook struct {
	openfeature.UnimplementedHook
	trace any
}

func (h *traceHook) Before(ctx context.Context, _ openfeature.HookContext, _ openfeature.HookHints) (*openfeature.EvaluationContext, error) {
	h.trace = ctx.Value(traceKey{})
	return nil, nil
}

func TestTheProviderGetsTheContextOfTheRequest(t *testing.T) {
	t.Parallel()
	client := newClient(t, map[string]memprovider.InMemoryFlag{"beta": onlyAnn()})
	hook := &traceHook{}
	client.AddHooks(hook)
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.SetContext(context.WithValue(c.Context(), traceKey{}, "trace"))
		return c.Next()
	})
	app.Get("/beta", fiberopenfeature.RequireFlag("beta", fiberopenfeature.FlagConfig{Client: client}))
	get(t, app, "/beta", "ann")
	require.Equal(t, "trace", hook.trace)
}

// An app can set its provider after its routes. No other test uses the SDK's global one.
func TestTheDefaultClientUsesTheGlobalProvider(t *testing.T) {
	t.Parallel()
	t.Cleanup(openfeature.Shutdown)
	app := fiber.New()
	app.Use(fiberopenfeature.New(fiberopenfeature.Config{EvaluationContext: byUser}))
	app.Get("/beta", fiberopenfeature.RequireFlag("beta"), page("beta"))
	require.NoError(t, openfeature.SetProviderAndWait(memprovider.NewInMemoryProvider(
		map[string]memprovider.InMemoryFlag{"beta": onlyAnn()},
	)))
	for user, want := range map[string]int{"ann": fiber.StatusOK, "bob": fiber.StatusNotFound} {
		status, _ := get(t, app, "/beta", user)
		require.Equal(t, want, status, user)
	}
}
