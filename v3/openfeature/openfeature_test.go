package openfeature_test

import (
	"context"
	"fmt"
	"reflect"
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

type (
	config     = fiberopenfeature.Config
	flagConfig = fiberopenfeature.FlagConfig
	flags      = map[string]memprovider.InMemoryFlag
	values     = map[string]any
)

// forAnn is a flag with one value for ann and another for everyone else.
func forAnn(ann, others any) memprovider.InMemoryFlag {
	evaluate := func(_ memprovider.InMemoryFlag, evalCtx openfeature.FlattenedContext) (any, openfeature.ProviderResolutionDetail) {
		if evalCtx[openfeature.TargetingKey] == "ann" {
			return ann, openfeature.ProviderResolutionDetail{}
		}
		return others, openfeature.ProviderResolutionDetail{}
	}
	return memprovider.InMemoryFlag{State: memprovider.Enabled, ContextEvaluator: &evaluate}
}

// newClient returns a client for a domain with its own provider, which has the flags in set.
func newClient(t testing.TB, set flags) *openfeature.Client {
	t.Helper()
	api, shop := isolated.NewAPI(), openfeature.WithDomain("shop")
	require.NoError(t, api.SetProviderAndWait(t.Context(), memprovider.NewInMemoryProvider(set), shop))
	return api.NewClient(shop)
}

// neverReady is a provider that does not finish starting before done is closed.
type neverReady struct {
	openfeature.NoopProvider
	done <-chan struct{}
}

func (p neverReady) Init(openfeature.EvaluationContext) error {
	<-p.done
	return nil
}
func (neverReady) Shutdown() {}

// spyClient keeps what RequireFlag hands to its client and, as an app's own client may, appends an option.
type spyClient struct {
	openfeature.IClient
	ctx     context.Context
	evalCtx openfeature.EvaluationContext
	options []openfeature.Option
}

func (s *spyClient) BooleanValue(ctx context.Context, _ string, _ bool,
	evalCtx openfeature.EvaluationContext, options ...openfeature.Option,
) (bool, error) {
	s.ctx, s.evalCtx, s.options = ctx, evalCtx, append(options, openfeature.WithHooks())
	return true, nil
}

func byUser(c fiber.Ctx) openfeature.EvaluationContext {
	return openfeature.NewEvaluationContext(c.Get("X-User"), values{"plan": "pro", "country": "PR"})
}

// serve returns an app that has one page, behind handlers.
func serve(handlers ...any) fasthttp.RequestHandler {
	app := fiber.New()
	app.Use(handlers...)
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("page") })
	return app.Handler()
}

// get sends a request from user through handlers and returns the status and the body.
func get(path, user string, handlers ...any) string {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI(path)
	ctx.Request.Header.Set("X-User", user)
	serve(handlers...)(ctx)
	return fmt.Sprintf("%d %s", ctx.Response.StatusCode(), ctx.Response.Body())
}

// c is a context.Context too, but the SDK only finds the user in it because New also stores the
// evaluation context there, under the SDK's own key. If an SDK update changes that lookup, c fails.
func TestTheSDKFindsTheUser(t *testing.T) {
	t.Parallel()
	client := newClient(t, flags{
		"beta": forAnn(true, false), "theme": forAnn("dark", ""), "page-size": forAnn(50, 0),
		"ratio": forAnn(0.5, 0.0), "limits": forAnn(values{"rps": 100}, nil),
	})
	none := openfeature.EvaluationContext{}
	read := func(c fiber.Ctx, ctx context.Context) error {
		return c.JSON([]any{
			client.Boolean(ctx, "beta", false, none), client.String(ctx, "theme", "", none), client.Int(ctx, "page-size", 0, none),
			client.Float(ctx, "ratio", 0, none), client.Object(ctx, "limits", nil, none),
		})
	}
	setUser := fiberopenfeature.New(config{EvaluationContext: byUser})
	want := `200 [true,"dark",50,0.5,{"rps":100}]`
	require.Equal(t, want, get("/", "ann", setUser, func(c fiber.Ctx) error { return read(c, c.Context()) }), "c.Context()")
	require.Equal(t, want, get("/", "ann", setUser, func(c fiber.Ctx) error { return read(c, c) }), "c")
}

// Each New adds to what the request already has, so a route can add its own attributes. What
// RequireFlag adds is only for its own check.
func TestEvaluationContextsAddUp(t *testing.T) {
	t.Parallel()
	type traceKey struct{}
	from := func(key string, attributes values) func(fiber.Ctx) openfeature.EvaluationContext {
		return func(fiber.Ctx) openfeature.EvaluationContext {
			return openfeature.NewEvaluationContext(key, attributes)
		}
	}
	client := newClient(t, flags{"for-others": forAnn(false, true)})
	require.Equal(t, `200 ["trace","ann",{"a":1,"b":2,"c":3},{"a":1,"b":2,"c":3}]`, get("/", "",
		func(c fiber.Ctx) error { // by hand, without New
			ctx := context.WithValue(c.Context(), traceKey{}, "trace")
			c.SetContext(openfeature.ContextWithEvaluationContext(ctx, from("eve", values{"a": 1, "b": 1, "c": 1})(c)))
			return c.Next()
		},
		fiberopenfeature.New(config{EvaluationContext: from("ann", values{"b": 2, "c": 2})}),
		fiberopenfeature.New(config{EvaluationContext: from("", values{"c": 3})}),
		fiberopenfeature.RequireFlag("for-others", flagConfig{Client: client, EvaluationContext: from("bob", values{"c": 4})}),
		func(c fiber.Ctx) error {
			evalCtx := openfeature.EvaluationContextFromContext(c.Context())
			return c.JSON([]any{
				c.Context().Value(traceKey{}), evalCtx.TargetingKey(), evalCtx.Attributes(), openfeature.EvaluationContextFromContext(c).Attributes(),
			})
		}))
}

// Providers keep what they get, to report who saw which variant or as a cache key, while Fiber
// reuses the memory behind c.Get for the next request.
func TestProvidersCanKeepWhatTheyGet(t *testing.T) {
	t.Parallel()
	type name string
	attributes := func(user string, raw []byte) values {
		// A map or slice can contain itself, also as another type or with another length.
		group, list := fiber.Map{"user": user}, []any{user, nil, nil, nil}
		group["self"], group["converted"] = group, values(group)
		list[1], list[2] = list, list[:1]
		return values{
			user: true, "text": user, "raw": raw, "name": name(user), "since": time.Unix(1, 0), "group": group, "list": list,
			"strings": []string{user}, "headers": map[string][]string{user: {"Fiber"}},
			"nil": nil, "nilList": []string(nil), "nilMap": map[string]string(nil),
		}
	}
	var raw []byte
	var returned values
	evaluationContext := func(c fiber.Ctx) openfeature.EvaluationContext {
		raw = c.Request().Header.Peek("X-User")
		returned = attributes(c.Get("X-User"), raw)
		return openfeature.NewEvaluationContext(c.Get("X-User"), returned)
	}
	spy := &spyClient{}
	get("/", "ann", fiberopenfeature.New(config{EvaluationContext: evaluationContext}),
		fiberopenfeature.RequireFlag("beta", flagConfig{Client: spy, EvaluationContext: evaluationContext}))
	copy(raw, "bob") // as the next request does
	require.Equal(t, "bob", returned["group"].(fiber.Map)["user"], "requests can share the app's map, so it has to stay as it is")
	for _, kept := range []openfeature.EvaluationContext{openfeature.EvaluationContextFromContext(spy.ctx), spy.evalCtx} {
		require.Equal(t, "ann", kept.TargetingKey())
		for name, want := range attributes("ann", []byte("ann")) {
			// Not with require.Equal, which would print what contains itself without end.
			require.True(t, reflect.DeepEqual(want, kept.Attribute(name)), name)
		}
	}
}

func TestOptionsAreNotSharedBetweenRequests(t *testing.T) {
	t.Parallel()
	spy, options := &spyClient{}, append(make([]openfeature.Option, 0, 2), openfeature.WithHookHints(openfeature.HookHints{}))
	get("/", "", fiberopenfeature.RequireFlag("beta", flagConfig{Client: spy, Options: options}))
	require.Len(t, spy.options, 2)
	require.Nil(t, options[:2][1], "the client's own option went into the app's array")
}

// Next goes first, so the app's functions do not run for requests that it skips.
func TestNext(t *testing.T) {
	t.Parallel()
	calls := 0
	evaluationContext := func(c fiber.Ctx) openfeature.EvaluationContext { calls++; return byUser(c) }
	send := func(skip bool) string {
		next := func(fiber.Ctx) bool { return skip }
		return get("/", "", fiberopenfeature.New(config{Next: next, EvaluationContext: evaluationContext}),
			fiberopenfeature.RequireFlag("beta", flagConfig{Next: next, EvaluationContext: evaluationContext, Client: newClient(t, nil)}))
	}
	require.Equal(t, "200 page", send(true))
	require.Zero(t, calls)
	require.Equal(t, "404 Not Found", send(false))
	require.Equal(t, 2, calls)
}

func TestPanicsOnABadConfig(t *testing.T) {
	t.Parallel()
	require.PanicsWithValue(t, "openfeature middleware: EvaluationContext is required", func() { fiberopenfeature.New(config{}) })
	require.PanicsWithValue(t, "openfeature middleware: RequireFlag needs a flag key", func() { fiberopenfeature.RequireFlag("") })
}

// A closed route answers like an unknown one. No other test uses the SDK's global provider.
func TestAFlagHidesARoute(t *testing.T) {
	t.Parallel()
	t.Cleanup(openfeature.Shutdown)
	require.NoError(t, openfeature.SetProviderAndWait(memprovider.NewInMemoryProvider(flags{"beta": forAnn(true, false)})))
	handlers := []any{fiberopenfeature.New(config{EvaluationContext: byUser}), fiberopenfeature.RequireFlag("beta")}
	require.Equal(t, "200 page", get("/", "ann", handlers...))
	require.Equal(t, get("/unknown", "ann", handlers...), get("/", "bob", handlers...))
}

// What a route answers without other config, with Disabled, with Default, and with Default and ErrorHandler.
func TestWhatRequireFlagAnswers(t *testing.T) {
	t.Parallel()
	starting := isolated.NewAPI()
	require.NoError(t, starting.SetProvider(t.Context(), neverReady{done: t.Context().Done()}))
	const page, closed, old, failed = "200 page", "404 Not Found", "200 old page", "503 Service Unavailable"
	for want, clients := range map[[4]string]map[string]*openfeature.Client{
		{page, page, page, page}:      {"on": newClient(t, flags{"beta": forAnn(true, true)})},
		{closed, old, closed, closed}: {"off": newClient(t, flags{"beta": forAnn(false, false)})},
		{closed, old, page, failed}: {
			"unknown flag":       newClient(t, nil),
			"not a bool":         newClient(t, flags{"beta": forAnn("on", "on")}),
			"provider not ready": starting.NewClient(),
		},
		{closed, old, page, page}: { // the SDK reports no error
			"flag disabled": newClient(t, flags{"beta": {State: memprovider.Disabled}}),
			"no provider":   isolated.NewAPI().NewClient(),
		},
	} {
		for name, client := range clients {
			var got [4]string
			for i, cfg := range []flagConfig{
				{},
				{Disabled: func(c fiber.Ctx) error { return c.SendString("old page") }},
				{Default: true},
				{Default: true, ErrorHandler: func(_ fiber.Ctx, err error) error { require.Error(t, err); return fiber.ErrServiceUnavailable }},
			} {
				cfg.Client = client
				got[i] = get("/", "", fiberopenfeature.RequireFlag("beta", cfg))
			}
			require.Equal(t, want, got, name)
		}
	}
}

// What New and RequireFlag take on top of "function only" is their own cost.
func BenchmarkOpenFeature(b *testing.B) {
	var unused openfeature.EvaluationContext
	function := func(c fiber.Ctx) error { unused = byUser(c); return c.Next() }
	setUser := fiberopenfeature.New(config{EvaluationContext: byUser})
	requireFlag := fiberopenfeature.RequireFlag("beta", flagConfig{Client: newClient(b, flags{"beta": forAnn(true, true)})})
	for name, handlers := range map[string][]any{
		"function only": {function}, "New": {setUser}, "New and RequireFlag": {setUser, requireFlag},
	} {
		b.Run(name, func(b *testing.B) {
			handler, ctx := serve(handlers...), &fasthttp.RequestCtx{}
			ctx.Request.Header.Set("X-User", "ann")
			b.ReportAllocs()
			for b.Loop() {
				ctx.ResetUserValues()
				handler(ctx)
			}
		})
	}
	_ = unused
}
