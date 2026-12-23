package openfeature_test

import (
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"reflect"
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

type (
	flags   = map[string]memprovider.InMemoryFlag
	details = openfeature.ProviderResolutionDetail
)

// rule makes a flag whose value depends on the evaluation context.
func rule(evaluate func(evalCtx openfeature.FlattenedContext) (any, details)) memprovider.InMemoryFlag {
	evaluator := func(_ memprovider.InMemoryFlag, evalCtx openfeature.FlattenedContext) (any, details) {
		return evaluate(evalCtx)
	}
	return memprovider.InMemoryFlag{State: memprovider.Enabled, ContextEvaluator: &evaluator}
}

// forAnn is a flag with one value for ann and another for everyone else.
func forAnn(ann, others any) memprovider.InMemoryFlag {
	return rule(func(evalCtx openfeature.FlattenedContext) (any, details) {
		if evalCtx[openfeature.TargetingKey] == "ann" {
			return ann, details{}
		}
		return others, details{}
	})
}

func onlyAnn() memprovider.InMemoryFlag         { return forAnn(true, false) }
func always(value any) memprovider.InMemoryFlag { return forAnn(value, value) }

// failing is a flag that its provider cannot evaluate.
func failing(err openfeature.ResolutionError) memprovider.InMemoryFlag {
	return rule(func(openfeature.FlattenedContext) (any, details) { return true, details{ResolutionError: err} })
}

// recording is a flag that keeps every evaluation context it gets.
func recording(kept *[]openfeature.FlattenedContext) memprovider.InMemoryFlag {
	return rule(func(evalCtx openfeature.FlattenedContext) (any, details) {
		*kept = append(*kept, evalCtx)
		return true, details{}
	})
}

// newAPI returns a separate SDK instance, so tests do not share providers.
func newAPI(t testing.TB, provider openfeature.FeatureProvider) *openfeature.EvaluationAPI {
	t.Helper()
	api := isolated.NewAPI()
	require.NoError(t, api.SetProviderAndWait(t.Context(), provider))
	return api
}

func newClient(t *testing.T, set flags) *openfeature.Client {
	t.Helper()
	return newAPI(t, memprovider.NewInMemoryProvider(set)).NewClient()
}

// byUser uses the X-User header as the targeting key.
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

// c is a context.Context too, but the SDK only finds the user in it because New also stores the
// evaluation context there, under the SDK's own key. If an SDK update changes that lookup, "c" fails.
func TestTheSDKFindsTheUser(t *testing.T) {
	t.Parallel()
	provider := memprovider.NewInMemoryProvider(flags{
		"beta":      onlyAnn(),
		"theme":     forAnn("dark", "light"),
		"page-size": forAnn(50, 20),
		"ratio":     forAnn(0.5, 0.1),
		"limits":    forAnn(fiber.Map{"rps": 100}, fiber.Map{"rps": 10}),
	})
	client := newAPI(t, provider).NewClient()
	useSDK := func(c fiber.Ctx, ctx context.Context) error {
		none := openfeature.EvaluationContext{}
		client.Track(ctx, c.Route().Path, none, openfeature.NewTrackingEventDetails(1))
		return c.JSON([]any{
			client.Boolean(ctx, "beta", false, none),
			client.String(ctx, "theme", "", none),
			client.Int(ctx, "page-size", 0, none),
			client.Float(ctx, "ratio", 0, none),
			client.Object(ctx, "limits", nil, none),
		})
	}
	app := fiber.New()
	app.Use(fiberopenfeature.New(fiberopenfeature.Config{EvaluationContext: func(c fiber.Ctx) openfeature.EvaluationContext {
		return openfeature.NewEvaluationContext(c.Get("X-User"), map[string]any{"user": c.Get("X-User")})
	}}))
	app.Get("/c.Context()", func(c fiber.Ctx) error { return useSDK(c, c.Context()) })
	app.Get("/c", func(c fiber.Ctx) error { return useSDK(c, c) })
	for _, passed := range []string{"c.Context()", "c"} {
		t.Run(passed, func(t *testing.T) {
			t.Parallel()
			_, values := get(t, app, "/"+passed, "ann")
			require.Equal(t, `[true,"dark",50,0.5,{"rps":100}]`, values)
			_, values = get(t, app, "/"+passed, "bob")
			require.Equal(t, `[false,"light",20,0.1,{"rps":10}]`, values)

			events := provider.TrackingEvents("/" + passed)
			require.Len(t, events, 2)
			require.Equal(t, "ann", events[0].ContextAttributes["user"])
			require.Equal(t, "bob", events[1].ContextAttributes["user"])
		})
	}
}

// Each New adds to the one before, so a route can add its own attributes, such as a param.
func TestEvaluationContextsAddUp(t *testing.T) {
	t.Parallel()
	var kept []openfeature.FlattenedContext
	client := newClient(t, flags{"beta": recording(&kept)})
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error { // set by hand, without New
		evalCtx := openfeature.NewTargetlessEvaluationContext(map[string]any{"plan": "none", "region": "eu"})
		c.SetContext(openfeature.WithTransactionContext(c.Context(), evalCtx))
		return c.Next()
	})
	app.Use(fiberopenfeature.New(fiberopenfeature.Config{EvaluationContext: func(fiber.Ctx) openfeature.EvaluationContext {
		return openfeature.NewEvaluationContext("ann", map[string]any{"plan": "free", "country": "PR"})
	}}))
	app.Get("/:tenant", fiberopenfeature.New(fiberopenfeature.Config{EvaluationContext: func(c fiber.Ctx) openfeature.EvaluationContext {
		return openfeature.NewEvaluationContext(c.Query("as"), map[string]any{"plan": "pro", "tenant": c.Params("tenant")})
	}}), func(c fiber.Ctx) error {
		client.Boolean(c.Context(), "beta", false, openfeature.EvaluationContext{})
		client.Boolean(c, "beta", false, openfeature.EvaluationContext{})
		return nil
	})
	for path, user := range map[string]string{"/acme": "ann", "/acme?as=bob": "bob"} {
		kept = nil
		get(t, app, path, "")
		want := openfeature.FlattenedContext{
			openfeature.TargetingKey: user, "plan": "pro", "region": "eu", "country": "PR", "tenant": "acme",
		}
		require.Equal(t, []openfeature.FlattenedContext{want, want}, kept, "for c.Context() and for c")
	}
}

// An app can also set evaluation contexts on the SDK and on a client. If two of them have the
// same attribute, the more specific one wins.
func TestTheMostSpecificEvaluationContextWins(t *testing.T) {
	t.Parallel()
	levels := []string{"SDK", "request", "client", "check"}
	// from sets the attribute of its own level and of every level that should override it.
	from := func(level int) openfeature.EvaluationContext {
		attributes := map[string]any{}
		for _, name := range levels[level:] {
			attributes[name] = levels[level]
		}
		return openfeature.NewEvaluationContext(levels[level], attributes)
	}
	var kept []openfeature.FlattenedContext
	var afterwards openfeature.EvaluationContext
	api := newAPI(t, memprovider.NewInMemoryProvider(flags{"beta": recording(&kept)}))
	api.SetEvaluationContext(from(0))
	client := api.NewClient()
	client.SetEvaluationContext(from(2))
	app := fiber.New()
	app.Use(fiberopenfeature.New(fiberopenfeature.Config{
		EvaluationContext: func(fiber.Ctx) openfeature.EvaluationContext { return from(1) },
	}))
	app.Get("/", fiberopenfeature.RequireFlag("beta", fiberopenfeature.FlagConfig{
		Client:            client,
		EvaluationContext: func(fiber.Ctx) openfeature.EvaluationContext { return from(3) },
	}), func(c fiber.Ctx) error {
		afterwards = openfeature.TransactionContext(c.Context())
		return nil
	})
	get(t, app, "/", "")
	require.Equal(t, []openfeature.FlattenedContext{
		{openfeature.TargetingKey: "check", "SDK": "SDK", "request": "request", "client": "client", "check": "check"},
	}, kept)
	require.Equal(t, from(1), afterwards, "the context of this check must not reach the next one")
}

// Providers keep what they get, to report who saw which variant or as a cache key, while Fiber
// reuses the memory behind c.Get and c.Params for the next request.
func TestAProviderCanKeepTheEvaluationContext(t *testing.T) {
	t.Parallel()
	type name string
	attributes := func(user string, bytes []byte) map[string]any {
		return map[string]any{
			user:       true,
			"text":     user,
			"bytes":    bytes,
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
	evaluationContext := func(c fiber.Ctx) openfeature.EvaluationContext {
		user := c.Get("X-User")
		return openfeature.NewEvaluationContext(user, attributes(user, c.Request().Header.Peek("X-User")))
	}
	for _, setBy := range []string{"New", "RequireFlag"} {
		t.Run(setBy, func(t *testing.T) {
			t.Parallel()
			var kept []openfeature.FlattenedContext
			config := fiberopenfeature.FlagConfig{Client: newClient(t, flags{"beta": recording(&kept)})}
			app := fiber.New()
			if setBy == "New" {
				app.Use(fiberopenfeature.New(fiberopenfeature.Config{EvaluationContext: evaluationContext}))
			} else {
				config.EvaluationContext = evaluationContext
			}
			app.Get("/", fiberopenfeature.RequireFlag("beta", config))
			handler := app.Handler()
			users := []string{"ann", "bob"}
			ctx := &fasthttp.RequestCtx{} // the server reuses it too
			for _, user := range users {
				ctx.Request.Reset()
				ctx.ResetUserValues()
				ctx.Request.Header.SetMethod(fiber.MethodGet)
				ctx.Request.SetRequestURI("/")
				ctx.Request.Header.Set("X-User", user)
				handler(ctx)
			}
			for i, user := range users {
				want := openfeature.FlattenedContext(attributes(user, []byte(user)))
				want[openfeature.TargetingKey] = user
				require.Equal(t, want, kept[i])
			}
		})
	}
}

// JSON cannot express it, but a map or slice in Go can contain itself.
func TestAnAttributeCanContainItself(t *testing.T) {
	t.Parallel()
	attributes := func(user string) map[string]any {
		group, list := fiber.Map{"user": user}, []any{user, nil, nil}
		group["self"], group["converted"] = group, map[string]any(group)
		list[1], list[2] = list, list[:1]
		return map[string]any{"group": group, "list": list}
	}
	original := attributes("ann")
	var kept []openfeature.FlattenedContext
	app := fiber.New()
	app.Get("/", fiberopenfeature.RequireFlag("beta", fiberopenfeature.FlagConfig{
		Client: newClient(t, flags{"beta": recording(&kept)}),
		EvaluationContext: func(fiber.Ctx) openfeature.EvaluationContext {
			return openfeature.NewTargetlessEvaluationContext(original)
		},
	}))
	get(t, app, "/", "")
	original["group"].(fiber.Map)["user"], original["list"].([]any)[0] = "bob", "bob"
	// Not with require.Equal, which would print a difference without end.
	require.True(t, reflect.DeepEqual(openfeature.FlattenedContext(attributes("ann")), kept[0]))
}

// Requests can share what the app returns, so the middleware must not write to it. A write would put
// back the same text, so only the race detector can notice it.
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
	client := newClient(t, flags{"beta": onlyAnn()})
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

func TestARouteCanNeedSeveralFlags(t *testing.T) {
	t.Parallel()
	config := fiberopenfeature.FlagConfig{Client: newClient(t, flags{"reports": always(true), "beta": onlyAnn()})}
	reports, beta := fiberopenfeature.RequireFlag("reports", config), fiberopenfeature.RequireFlag("beta", config)
	app := fiber.New()
	app.Use(fiberopenfeature.New(fiberopenfeature.Config{EvaluationContext: byUser}))
	app.Get("/reports/beta", reports, beta, page("reports"))
	app.Get("/beta/reports", beta, reports, page("reports"))
	for _, path := range []string{"/reports/beta", "/beta/reports"} {
		for user, want := range map[string]int{"ann": fiber.StatusOK, "bob": fiber.StatusNotFound} {
			status, _ := get(t, app, path, user)
			require.Equal(t, want, status, "%s for %s", path, user)
		}
	}
}

// Providers also give a reason for each value. RequireFlag only looks at the value.
func TestTheReasonDoesNotMatter(t *testing.T) {
	t.Parallel()
	for _, reason := range []openfeature.Reason{
		openfeature.DefaultReason, openfeature.TargetingMatchReason, openfeature.SplitReason, openfeature.DisabledReason,
		openfeature.StaticReason, openfeature.CachedReason, openfeature.UnknownReason, openfeature.ErrorReason,
	} {
		for value, want := range map[bool]int{true: fiber.StatusOK, false: fiber.StatusNotFound} {
			client := newClient(t, flags{"beta": rule(func(openfeature.FlattenedContext) (any, details) {
				return value, details{Reason: reason}
			})})
			app := fiber.New()
			app.Get("/beta", fiberopenfeature.RequireFlag("beta", fiberopenfeature.FlagConfig{
				Client: client, Default: !value,
			}), page("beta"))
			status, _ := get(t, app, "/beta", "ann")
			require.Equal(t, want, status, "%t because of %s", value, reason)
		}
	}
}

// Switching a flag off at the provider closes the route without a restart.
func TestAChangedFlagCountsFromTheNextRequest(t *testing.T) {
	t.Parallel()
	provider := memprovider.NewInMemoryProvider(flags{"beta": always(true)})
	app := fiber.New()
	app.Get("/beta", fiberopenfeature.RequireFlag("beta", fiberopenfeature.FlagConfig{
		Client: newAPI(t, provider).NewClient(),
	}), page("beta"))
	status, _ := get(t, app, "/beta", "ann")
	require.Equal(t, fiber.StatusOK, status)
	provider.UpdateFlags(flags{"beta": always(false)})
	status, _ = get(t, app, "/beta", "ann")
	require.Equal(t, fiber.StatusNotFound, status)
}

func TestAClientCanUseTheProviderOfADomain(t *testing.T) {
	t.Parallel()
	api := newAPI(t, memprovider.NewInMemoryProvider(flags{"beta": always(false)}))
	require.NoError(t, api.SetProviderAndWait(t.Context(), memprovider.NewInMemoryProvider(flags{"beta": always(true)}),
		openfeature.WithDomain("checkout")))
	app := fiber.New()
	app.Get("/shop", fiberopenfeature.RequireFlag("beta", fiberopenfeature.FlagConfig{
		Client: api.NewClient(openfeature.WithDomain("shop")), // has no provider of its own
	}), page("shop"))
	app.Get("/checkout", fiberopenfeature.RequireFlag("beta", fiberopenfeature.FlagConfig{
		Client: api.NewClient(openfeature.WithDomain("checkout")),
	}), page("checkout"))
	status, _ := get(t, app, "/shop", "ann")
	require.Equal(t, fiber.StatusNotFound, status)
	status, _ = get(t, app, "/checkout", "ann")
	require.Equal(t, fiber.StatusOK, status)
}

// eventfulProvider sends events, as providers do when they lose the connection to their vendor.
type eventfulProvider struct {
	*memprovider.InMemoryProvider
	events chan openfeature.Event
}

func (p *eventfulProvider) EventChannel() <-chan openfeature.Event { return p.events }

// The SDK still asks a provider that is stale or reports an error, because it may have kept its flags.
func TestAProviderInTroubleStillDecides(t *testing.T) {
	t.Parallel()
	for state, event := range map[openfeature.State]openfeature.EventType{
		openfeature.StaleState: openfeature.ProviderStale,
		openfeature.ErrorState: openfeature.ProviderError,
	} {
		t.Run(string(state), func(t *testing.T) {
			t.Parallel()
			provider := &eventfulProvider{memprovider.NewInMemoryProvider(flags{"beta": onlyAnn()}), make(chan openfeature.Event, 1)}
			client := newAPI(t, provider).NewClient()
			provider.events <- openfeature.Event{EventType: event}
			waitFor(t, client, state)
			app := fiber.New()
			app.Use(fiberopenfeature.New(fiberopenfeature.Config{EvaluationContext: byUser}))
			app.Get("/beta", fiberopenfeature.RequireFlag("beta", fiberopenfeature.FlagConfig{Client: client}), page("beta"))
			for user, want := range map[string]int{"ann": fiber.StatusOK, "bob": fiber.StatusNotFound} {
				status, _ := get(t, app, "/beta", user)
				require.Equal(t, want, status, user)
			}
		})
	}
}

func waitFor(t *testing.T, client *openfeature.Client, state openfeature.State) {
	t.Helper()
	require.Eventually(t, func() bool { return client.State() == state }, 10*time.Second, time.Millisecond)
}

// startingProvider calls start when the SDK initializes it, so a test can make that hang or fail.
type startingProvider struct {
	openfeature.NoopProvider
	start func() error
}

func (p *startingProvider) Init(openfeature.EvaluationContext) error { return p.start() }
func (*startingProvider) Shutdown()                                  {}

func TestDefaultDecidesWhenThereIsNoValue(t *testing.T) {
	t.Parallel()
	starting := func(state openfeature.State, start func() error) *openfeature.Client {
		api := isolated.NewAPI()
		require.NoError(t, api.SetProvider(t.Context(), &startingProvider{start: start}))
		client := api.NewClient()
		waitFor(t, client, state)
		return client
	}
	brokenHook := newClient(t, flags{"beta": always(true)})
	brokenHook.AddHooks(&recordingHook{err: errors.New("hook failed")})
	const secret = "dial tcp 10.0.0.7:443: connection refused"
	for name, tc := range map[string]struct {
		client *openfeature.Client
		err    string // what the SDK reports, if anything
	}{
		"flag not found": {newClient(t, nil), string(openfeature.FlagNotFoundCode)},
		"type mismatch":  {newClient(t, flags{"beta": always("on")}), string(openfeature.TypeMismatchCode)},
		"parse error": {newClient(t, flags{"beta": failing(openfeature.NewParseErrorResolutionError(secret))}),
			string(openfeature.ParseErrorCode)},
		"targeting key missing": {newClient(t, flags{"beta": failing(openfeature.NewTargetingKeyMissingResolutionError(secret))}),
			string(openfeature.TargetingKeyMissingCode)},
		"invalid context": {newClient(t, flags{"beta": failing(openfeature.NewInvalidContextResolutionError(secret))}),
			string(openfeature.InvalidContextCode)},
		"provider fails": {newClient(t, flags{"beta": failing(openfeature.NewGeneralResolutionError(secret))}),
			string(openfeature.GeneralCode)},
		"provider not ready": {starting(openfeature.NotReadyState, func() error { <-t.Context().Done(); return nil }),
			string(openfeature.ProviderNotReadyCode)},
		"provider cannot start": {starting(openfeature.FatalState, func() error {
			return &openfeature.ProviderInitError{ErrorCode: openfeature.ProviderFatalCode, Message: secret}
		}), string(openfeature.ProviderFatalCode)},
		"hook fails":    {brokenHook, "hook failed"},
		"flag disabled": {newClient(t, flags{"beta": {State: memprovider.Disabled}}), ""},
		"no provider":   {isolated.NewAPI().NewClient(), ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var reported error
			app := fiber.New()
			app.Get("/closed", fiberopenfeature.RequireFlag("beta", fiberopenfeature.FlagConfig{Client: tc.client}), page("beta"))
			app.Get("/open", fiberopenfeature.RequireFlag("beta", fiberopenfeature.FlagConfig{
				Client: tc.client, Default: true,
			}), page("beta"))
			app.Get("/handled", fiberopenfeature.RequireFlag("beta", fiberopenfeature.FlagConfig{
				Client: tc.client, Default: true, // ErrorHandler goes first
				ErrorHandler: func(_ fiber.Ctx, err error) error { reported = err; return fiber.ErrServiceUnavailable },
			}), page("beta"))

			status, body := get(t, app, "/closed", "ann")
			require.Equal(t, fiber.StatusNotFound, status)
			require.Equal(t, "Not Found", body, "the provider's error must not reach the response")
			status, _ = get(t, app, "/open", "ann")
			require.Equal(t, fiber.StatusOK, status)

			status, _ = get(t, app, "/handled", "ann")
			if tc.err == "" {
				require.NoError(t, reported)
				require.Equal(t, fiber.StatusOK, status)
			} else {
				require.ErrorContains(t, reported, tc.err)
				require.Equal(t, fiber.StatusServiceUnavailable, status)
			}
		})
	}
}

func TestDisabledAnswersInstead(t *testing.T) {
	t.Parallel()
	client := newClient(t, flags{"new-search": onlyAnn()})
	config := fiberopenfeature.FlagConfig{
		Client:       client,
		Disabled:     page("old search"),
		ErrorHandler: func(fiber.Ctx, error) error { return fiber.ErrServiceUnavailable },
	}
	app := fiber.New()
	app.Use(fiberopenfeature.New(fiberopenfeature.Config{EvaluationContext: byUser}))
	app.Get("/search", fiberopenfeature.RequireFlag("new-search", config), page("new search"))
	config.ErrorHandler = nil
	app.Get("/unknown", fiberopenfeature.RequireFlag("unknown", config), page("new search"))
	for _, tc := range []struct{ path, user, body string }{
		{"/search", "ann", "new search"},
		{"/search", "bob", "old search"},
		{"/unknown", "ann", "old search"},
	} {
		status, body := get(t, app, tc.path, tc.user)
		require.Equal(t, fiber.StatusOK, status)
		require.Equal(t, tc.body, body, "%s for %s", tc.path, tc.user)
	}
}

func TestNextSkipsTheFlag(t *testing.T) {
	t.Parallel()
	calls := 0
	app := fiber.New()
	app.Use("/beta", fiberopenfeature.RequireFlag("beta", fiberopenfeature.FlagConfig{
		Client:            newClient(t, flags{"beta": onlyAnn()}),
		Next:              func(c fiber.Ctx) bool { return c.Path() == "/beta/about" },
		EvaluationContext: func(c fiber.Ctx) openfeature.EvaluationContext { calls++; return byUser(c) },
	}))
	app.Get("/beta/*", page("beta"))
	status, _ := get(t, app, "/beta/about", "bob")
	require.Equal(t, fiber.StatusOK, status)
	require.Zero(t, calls)
	status, _ = get(t, app, "/beta/page", "bob")
	require.Equal(t, fiber.StatusNotFound, status)
	require.Equal(t, 1, calls)
}

type traceKey struct{}

// recordingHook records the trace and the hint that reach it, and returns err. The SDK gives
// providers the same ctx.
type recordingHook struct {
	openfeature.UnimplementedHook
	trace, hint any
	err         error
}

func (h *recordingHook) Before(ctx context.Context, _ openfeature.HookContext, hints openfeature.HookHints) (*openfeature.EvaluationContext, error) {
	h.trace, h.hint = ctx.Value(traceKey{}), hints.Value("hint")
	return nil, h.err
}

func TestHooksAndProvidersGetTheContextOfTheRequest(t *testing.T) {
	t.Parallel()
	client := newClient(t, flags{"beta": onlyAnn()})
	hook := &recordingHook{}
	client.AddHooks(hook)
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.SetContext(context.WithValue(c.Context(), traceKey{}, "trace"))
		return c.Next()
	})
	app.Use(fiberopenfeature.New(fiberopenfeature.Config{EvaluationContext: byUser}))
	app.Get("/beta", fiberopenfeature.RequireFlag("beta", fiberopenfeature.FlagConfig{Client: client}))
	get(t, app, "/beta", "ann")
	require.Equal(t, "trace", hook.trace)
}

func TestOptionsAreForTheirFlagOnly(t *testing.T) {
	t.Parallel()
	client := newClient(t, flags{"beta": always(true)})
	hook := &recordingHook{}
	app := fiber.New()
	app.Get("/other", fiberopenfeature.RequireFlag("beta", fiberopenfeature.FlagConfig{Client: client}))
	app.Get("/beta", fiberopenfeature.RequireFlag("beta", fiberopenfeature.FlagConfig{
		Client: client,
		Options: []openfeature.Option{
			openfeature.WithHooks(hook),
			openfeature.WithHookHints(openfeature.NewHookHints(map[string]any{"hint": "from the route"})),
		},
	}))
	get(t, app, "/beta", "ann")
	require.Equal(t, "from the route", hook.hint)
	hook.hint = "unchanged"
	get(t, app, "/other", "ann")
	require.Equal(t, "unchanged", hook.hint)
}

// appendingClient is a custom client that appends an option to every check.
type appendingClient struct{ openfeature.IClient }

func (a appendingClient) BooleanValue(ctx context.Context, flag string, defaultValue bool,
	evalCtx openfeature.EvaluationContext, options ...openfeature.Option,
) (bool, error) {
	options = append(options, openfeature.WithHookHints(openfeature.HookHints{}))
	return a.IClient.BooleanValue(ctx, flag, defaultValue, evalCtx, options...)
}

func TestWhatAClientAppendsStaysWithItsRequest(t *testing.T) {
	t.Parallel()
	options := make([]openfeature.Option, 0, 1) // has room, so append would write into it
	app := fiber.New()
	app.Get("/beta", fiberopenfeature.RequireFlag("beta", fiberopenfeature.FlagConfig{
		Client:  appendingClient{newClient(t, flags{"beta": always(true)})},
		Options: options,
	}))
	get(t, app, "/beta", "ann")
	require.Nil(t, options[:1][0], "a request wrote into the array that all of them share")
}

// An app can set its provider after its routes. This is the only test with the SDK's global one.
func TestTheDefaultClientUsesTheGlobalProvider(t *testing.T) {
	t.Parallel()
	t.Cleanup(openfeature.Shutdown)
	app := fiber.New()
	app.Use(fiberopenfeature.New(fiberopenfeature.Config{EvaluationContext: byUser}))
	app.Get("/beta", fiberopenfeature.RequireFlag("beta"), page("beta"))
	require.NoError(t, openfeature.SetProviderAndWait(memprovider.NewInMemoryProvider(flags{"beta": onlyAnn()})))
	for user, want := range map[string]int{"ann": fiber.StatusOK, "bob": fiber.StatusNotFound} {
		status, _ := get(t, app, "/beta", user)
		require.Equal(t, want, status, user)
	}
}

// unused keeps the compiler from optimizing away a result that nothing else uses.
var unused openfeature.EvaluationContext

// "function only" measures the app's own function. What the others take on top is the middleware.
func BenchmarkOpenFeature(b *testing.B) {
	evaluationContext := func(c fiber.Ctx) openfeature.EvaluationContext {
		return openfeature.NewEvaluationContext(c.Get("X-User"), map[string]any{"plan": "pro", "country": c.Get("X-Country")})
	}
	functionOnly := func(c fiber.Ctx) error { unused = evaluationContext(c); return c.Next() }
	setUser := fiberopenfeature.New(fiberopenfeature.Config{EvaluationContext: evaluationContext})
	requireFlag := fiberopenfeature.RequireFlag("beta", fiberopenfeature.FlagConfig{
		Client: newAPI(b, memprovider.NewInMemoryProvider(flags{"beta": always(true)})).NewClient(),
	})
	for _, bc := range []struct {
		name     string
		handlers []any
	}{
		{"function only", []any{functionOnly}},
		{"New", []any{setUser}},
		{"New and RequireFlag", []any{setUser, requireFlag}},
	} {
		b.Run(bc.name, func(b *testing.B) {
			app := fiber.New()
			app.Use(bc.handlers...)
			app.Get("/", page("page"))
			handler := app.Handler()
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.Header.SetMethod(fiber.MethodGet)
			ctx.Request.SetRequestURI("/")
			ctx.Request.Header.Set("X-User", "ann")
			ctx.Request.Header.Set("X-Country", "PR")
			b.ReportAllocs()
			for b.Loop() {
				ctx.ResetUserValues()
				handler(ctx)
			}
		})
	}
}
