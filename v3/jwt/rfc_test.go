package jwtware_test

import (
	"context"
	stdecdsa "crypto/ecdsa"
	"crypto/elliptic"
	stdrsa "crypto/rsa"
	"encoding/base64"
	"encoding/hex"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/extractors"
	recoverer "github.com/gofiber/fiber/v3/middleware/recover"
	"github.com/gofiber/fiber/v3/middleware/timeout"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"

	jwtware "github.com/gofiber/contrib/v3/jwt"
)

// signWith builds a token signed with the shared HMAC test key, applying the
// given mutations to its header first.
func signWith(tb testing.TB, claims jwt.Claims, header map[string]any) string {
	tb.Helper()

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	for name, value := range header {
		token.Header[name] = value
	}
	signed, err := token.SignedString([]byte(defaultSigningKey))
	require.NoError(tb, err)
	return signed
}

// protectedApp guards a single route with the middleware and echoes the token's
// "name" claim, so a test can tell whose token was accepted.
func protectedApp(cfg jwtware.Config) *fiber.App {
	app := fiber.New()
	app.Use(jwtware.New(cfg))
	app.Get("/ok", func(c fiber.Ctx) error {
		token := jwtware.FromContext(c)
		if token == nil {
			return c.SendStatus(fiber.StatusInternalServerError)
		}
		claims, _ := token.Claims.(jwt.MapClaims)
		name, _ := claims["name"].(string)
		return c.SendString("OK " + name)
	})
	return app
}

// doGet sends a GET to the protected route, optionally with an Authorization
// header, and returns the response for the caller to assert on.
func doGet(t *testing.T, app *fiber.App, authorization string) *http.Response {
	t.Helper()

	req := httptest.NewRequest(http.MethodGet, "/ok", nil)
	if authorization != "" {
		req.Header.Set(fiber.HeaderAuthorization, authorization)
	}
	resp, err := app.Test(req)
	require.NoError(t, err)
	return resp
}

// TestCriticalHeaders covers RFC 7515 Section 4.1.11: a JWS that marks header
// parameters critical may only be accepted when every one of them is understood.
func TestCriticalHeaders(t *testing.T) {
	t.Parallel()

	claims := jwt.MapClaims{"name": "John Doe"}

	tests := []struct {
		header map[string]any
		name   string
		known  []string
		status int
	}{
		{
			name:   "unknown extension is rejected",
			header: map[string]any{"crit": []string{"exp_ext"}, "exp_ext": "value"},
			status: fiber.StatusUnauthorized,
		},
		{
			name:   "declared extension is accepted",
			header: map[string]any{"crit": []string{"exp_ext"}, "exp_ext": "value"},
			known:  []string{"exp_ext"},
			status: fiber.StatusOK,
		},
		{
			name:   "declaring one extension does not cover another",
			header: map[string]any{"crit": []string{"exp_ext", "other"}, "exp_ext": "v", "other": "v"},
			known:  []string{"exp_ext"},
			status: fiber.StatusUnauthorized,
		},
		{
			name:   "registered header parameter may not be critical",
			header: map[string]any{"crit": []string{"alg"}},
			known:  []string{"alg"},
			status: fiber.StatusUnauthorized,
		},
		{
			name:   "name absent from the header is rejected",
			header: map[string]any{"crit": []string{"exp_ext"}},
			known:  []string{"exp_ext"},
			status: fiber.StatusUnauthorized,
		},
		{
			name:   "duplicate name is rejected",
			header: map[string]any{"crit": []string{"exp_ext", "exp_ext"}, "exp_ext": "v"},
			known:  []string{"exp_ext"},
			status: fiber.StatusUnauthorized,
		},
		{
			name:   "empty list is rejected",
			header: map[string]any{"crit": []string{}},
			known:  []string{"exp_ext"},
			status: fiber.StatusUnauthorized,
		},
		{
			name:   "non-array value is rejected",
			header: map[string]any{"crit": "exp_ext", "exp_ext": "v"},
			known:  []string{"exp_ext"},
			status: fiber.StatusUnauthorized,
		},
		{
			name:   "non-string entry is rejected",
			header: map[string]any{"crit": []any{1}, "1": "v"},
			known:  []string{"exp_ext"},
			status: fiber.StatusUnauthorized,
		},
		{
			name:   "token without crit is untouched",
			header: nil,
			status: fiber.StatusOK,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			app := protectedApp(jwtware.Config{
				SigningKey:           jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
				KnownCriticalHeaders: test.known,
			})

			resp := doGet(t, app, "Bearer "+signWith(t, claims, test.header))
			require.Equal(t, test.status, resp.StatusCode)
		})
	}
}

// TestUnencodedPayloadIsRejected covers RFC 7797's "b64". golang-jwt always
// base64url-decodes the second segment, so a JWS that says the payload is
// unencoded would be verified over the payload as it stands and then read as
// the decoding of that payload - claims its signer never asserted. The header
// is refused whether or not it is marked critical, since the parser has settled
// the encoding either way.
func TestUnencodedPayloadIsRejected(t *testing.T) {
	t.Parallel()

	claims := jwt.MapClaims{"name": "John Doe"}

	for name, header := range map[string]map[string]any{
		"marked critical":        {"crit": []string{"b64"}, "b64": false},
		"without the crit entry": {"b64": false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			app := protectedApp(jwtware.Config{
				SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
			})

			resp := doGet(t, app, "Bearer "+signWith(t, claims, header))
			require.Equal(t, fiber.StatusUnauthorized, resp.StatusCode)
		})
	}
}

// TestCriticalHeaderWrapsCustomKeyfunc makes sure the "crit" check is not
// something a caller loses by supplying a key function of their own.
func TestCriticalHeaderWrapsCustomKeyfunc(t *testing.T) {
	t.Parallel()

	app := protectedApp(jwtware.Config{KeyFunc: customKeyfunc()})

	header := map[string]any{"crit": []string{"exp_ext"}, "exp_ext": "value"}
	resp := doGet(t, app, "Bearer "+signWith(t, jwt.MapClaims{"name": "John Doe"}, header))
	require.Equal(t, fiber.StatusUnauthorized, resp.StatusCode)
}

// TestUnusableKeyIsRefused covers keys that no token may be verified with: the
// empty ones that a lookup returns without an error when it finds nothing, and
// an RSA key so large that each token naming it keeps a CPU busy.
func TestUnusableKeyIsRefused(t *testing.T) {
	t.Parallel()

	const refused, verified = "could not be verified", "signature is invalid"

	encode := base64.RawURLEncoding.EncodeToString
	unsigned := func(alg string) string {
		return encode([]byte(`{"alg":"`+alg+`","kid":"k"}`)) + "." + encode([]byte(`{}`))
	}
	junk := "." + encode([]byte(strings.Repeat("x", 64)))
	signedWithNothing, err := jwt.SigningMethodHS256.Sign(unsigned("HS256"), []byte{})
	require.NoError(t, err)
	rsaKey := func(bits int) *stdrsa.PublicKey {
		return &stdrsa.PublicKey{N: new(big.Int).SetBit(big.NewInt(1), bits-1, 1), E: 65537}
	}
	jwkSet := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"keys":[{"kty":"RSA","kid":"k","e":"AQAB","n":"`+encode(rsaKey(8193).N.Bytes())+`"}]}`)
	}))
	defer jwkSet.Close()

	description := func(cfg jwtware.Config, token string) string {
		app := fiber.New()
		app.Use(recoverer.New(), jwtware.New(cfg))
		app.Get("/ok", func(c fiber.Ctx) error { return c.SendString("OK") })
		return doGet(t, app, "Bearer "+token).Header.Get(fiber.HeaderWWWAuthenticate)
	}

	for name, test := range map[string]struct {
		key      any
		token    string
		expected string
	}{
		"no secret":         {[]byte(nil), unsigned("HS256") + "." + encode(signedWithNothing), refused},
		"no RSA key":        {(*stdrsa.PublicKey)(nil), unsigned("RS256") + junk, refused},
		"no ECDSA key":      {(*stdecdsa.PublicKey)(nil), unsigned("ES256") + junk, refused},
		"zero ECDSA key":    {&stdecdsa.PublicKey{}, unsigned("ES256") + junk, refused},
		"ECDSA curve only":  {&stdecdsa.PublicKey{Curve: elliptic.P256()}, unsigned("ES256") + junk, refused},
		"RSA key too large": {rsaKey(8193), unsigned("RS256") + junk, refused},
		"largest RSA key":   {rsaKey(8192), unsigned("RS256") + junk, verified},
	} {
		for _, key := range []any{test.key, jwt.VerificationKeySet{Keys: []jwt.VerificationKey{test.key}}} {
			cfg := jwtware.Config{KeyFunc: func(*jwt.Token) (any, error) { return key, nil }}
			require.Contains(t, description(cfg, test.token), test.expected, "%s, %T", name, key)
		}
	}
	for _, cfg := range []jwtware.Config{
		{SigningKeys: map[string]jwtware.SigningKey{"k": {Key: rsaKey(8193)}}},
		{JWKSetURLs: []string{jwkSet.URL}},
	} {
		require.Contains(t, description(cfg, unsigned("RS256")+junk), refused)
	}

	// The other keys of a set stay in use.
	keys := jwt.VerificationKeySet{Keys: []jwt.VerificationKey{[]byte(nil), []byte(defaultSigningKey)}}
	app := protectedApp(jwtware.Config{KeyFunc: func(*jwt.Token) (any, error) { return keys, nil }})
	require.Equal(t, fiber.StatusOK, doGet(t, app, "Bearer "+hamac[0].Token).StatusCode)
}

// TestChallengeOnRejection covers RFC 9110 Section 15.5.2 and RFC 6750
// Section 3: a rejected request has to be told how to authenticate, and why the
// credentials it sent were refused.
func TestChallengeOnRejection(t *testing.T) {
	t.Parallel()

	expired := signWith(t, jwt.RegisteredClaims{
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(-time.Hour)),
	}, nil)

	tests := []struct {
		name      string
		authValue string
		challenge string
		status    int
	}{
		{
			name:      "missing credentials",
			authValue: "",
			status:    fiber.StatusBadRequest,
			// RFC 6750 Section 3.1: nothing usable was presented, so the
			// challenge names no error about it.
			challenge: `Bearer realm="Restricted"`,
		},
		{
			name:      "malformed credentials",
			authValue: "Bearer not-a-jwt",
			status:    fiber.StatusUnauthorized,
			challenge: `Bearer realm="Restricted", error="invalid_token", error_description="The access token is malformed"`,
		},
		{
			name:      "expired token",
			authValue: "Bearer " + expired,
			status:    fiber.StatusUnauthorized,
			challenge: `Bearer realm="Restricted", error="invalid_token", error_description="The access token expired"`,
		},
		{
			name:      "signature from another key",
			authValue: "Bearer " + hamac[1].Token,
			status:    fiber.StatusUnauthorized,
			challenge: `Bearer realm="Restricted", error="invalid_token", error_description="The access token signature is invalid"`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			app := protectedApp(jwtware.Config{
				SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
			})

			resp := doGet(t, app, test.authValue)
			require.Equal(t, test.status, resp.StatusCode)
			require.Equal(t, test.challenge, resp.Header.Get(fiber.HeaderWWWAuthenticate))
		})
	}
}

// TestChallengeIsAbsentOnSuccess keeps the challenge on the rejection path: a
// request whose token verified is not being asked for credentials.
func TestChallengeIsAbsentOnSuccess(t *testing.T) {
	t.Parallel()

	app := protectedApp(jwtware.Config{
		SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
	})

	resp := doGet(t, app, "Bearer "+hamac[0].Token)
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Empty(t, resp.Header.Get(fiber.HeaderWWWAuthenticate))
}

// TestChallengeUsesConfiguredRealmAndScheme reads the realm from Config.Realm
// and the scheme from the extractor rather than assuming Bearer.
func TestChallengeUsesConfiguredRealmAndScheme(t *testing.T) {
	t.Parallel()

	app := protectedApp(jwtware.Config{
		SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
		Realm:      "api",
		Extractor:  extractors.FromAuthHeader("JWT"),
	})

	resp := doGet(t, app, "JWT not-a-jwt")
	require.Equal(t, fiber.StatusUnauthorized, resp.StatusCode)
	// The RFC 6750 error parameters are defined for the bearer scheme only.
	require.Equal(t, `JWT realm="api"`, resp.Header.Get(fiber.HeaderWWWAuthenticate))
}

// TestChallengeForNonHeaderExtractor checks that a token read from somewhere
// other than the Authorization header still produces the challenge RFC 9110
// Section 15.5.2 requires.
func TestChallengeForNonHeaderExtractor(t *testing.T) {
	t.Parallel()

	app := protectedApp(jwtware.Config{
		SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
		Extractor:  extractors.FromCookie("token"),
	})

	req := httptest.NewRequest(http.MethodGet, "/ok", nil)
	req.AddCookie(&http.Cookie{Name: "token", Value: "not-a-jwt"})
	resp, err := app.Test(req)
	require.NoError(t, err)

	require.Equal(t, fiber.StatusUnauthorized, resp.StatusCode)
	require.Equal(t,
		`Bearer realm="Restricted", error="invalid_token", error_description="The access token is malformed"`,
		resp.Header.Get(fiber.HeaderWWWAuthenticate))
}

// TestChallengeFromCustomErrorHandlerIsKept covers the rule that a challenge
// already on the response is never replaced, whoever put it there.
func TestChallengeFromCustomErrorHandlerIsKept(t *testing.T) {
	t.Parallel()

	app := protectedApp(jwtware.Config{
		SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
		ErrorHandler: func(c fiber.Ctx, _ error) error {
			c.Set(fiber.HeaderWWWAuthenticate, `Bearer realm="custom"`)
			return c.SendStatus(fiber.StatusUnauthorized)
		},
	})

	resp := doGet(t, app, "Bearer not-a-jwt")
	require.Equal(t, fiber.StatusUnauthorized, resp.StatusCode)
	require.Equal(t, `Bearer realm="custom"`, resp.Header.Get(fiber.HeaderWWWAuthenticate))
}

// TestChallengeForDeferredStatus covers an error handler that leaves the status
// to Fiber by returning a *fiber.Error instead of writing a response.
func TestChallengeForDeferredStatus(t *testing.T) {
	t.Parallel()

	app := protectedApp(jwtware.Config{
		SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
		ErrorHandler: func(_ fiber.Ctx, _ error) error {
			return fiber.ErrUnauthorized
		},
	})

	resp := doGet(t, app, "Bearer not-a-jwt")
	require.Equal(t, fiber.StatusUnauthorized, resp.StatusCode)
	require.Equal(t,
		`Bearer realm="Restricted", error="invalid_token", error_description="The access token is malformed"`,
		resp.Header.Get(fiber.HeaderWWWAuthenticate))
}

// TestNoChallengeOnUnrelatedStatus limits the header to the statuses RFC 9110
// defines it for: an ErrorHandler answering with anything else gets none.
func TestNoChallengeOnUnrelatedStatus(t *testing.T) {
	t.Parallel()

	app := protectedApp(jwtware.Config{
		SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
		ErrorHandler: func(c fiber.Ctx, _ error) error {
			return c.SendStatus(fiber.StatusTeapot)
		},
	})

	resp := doGet(t, app, "Bearer not-a-jwt")
	require.Equal(t, fiber.StatusTeapot, resp.StatusCode)
	require.Empty(t, resp.Header.Get(fiber.HeaderWWWAuthenticate))
}

// TestAlgorithmIsPinnedToConfiguration covers RFC 8725 Section 3.1: the
// algorithm comes from the configuration, never from the token.
func TestAlgorithmIsPinnedToConfiguration(t *testing.T) {
	t.Parallel()

	t.Run("single key", func(t *testing.T) {
		t.Parallel()

		app := protectedApp(jwtware.Config{
			SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS512, Key: []byte(defaultSigningKey)},
		})

		// hamac[0] is signed with the same key, but with HS256.
		resp := doGet(t, app, "Bearer "+hamac[0].Token)
		require.Equal(t, fiber.StatusUnauthorized, resp.StatusCode)
	})

	t.Run("key set", func(t *testing.T) {
		t.Parallel()

		app := protectedApp(jwtware.Config{
			SigningKeys: map[string]jwtware.SigningKey{
				"one": {JWTAlg: jwtware.HS512, Key: []byte(defaultSigningKey)},
				"two": {JWTAlg: jwtware.HS384, Key: []byte(defaultSigningKey)},
			},
		})

		accepted := signWith(t, jwt.MapClaims{"name": "John Doe"}, nil)
		resp := doGet(t, app, "Bearer "+accepted)
		require.Equal(t, fiber.StatusUnauthorized, resp.StatusCode, "HS256 is not one of the configured algorithms")
	})

	t.Run("caller options win", func(t *testing.T) {
		t.Parallel()

		app := protectedApp(jwtware.Config{
			SigningKey:    jwtware.SigningKey{Key: []byte(defaultSigningKey)},
			ParserOptions: []jwt.ParserOption{jwt.WithValidMethods([]string{jwtware.HS512})},
		})

		resp := doGet(t, app, "Bearer "+hamac[0].Token)
		require.Equal(t, fiber.StatusUnauthorized, resp.StatusCode)
	})
}

// TestUnexpectedAlgorithmIsReported checks that ErrJWTAlg survives to the
// ErrorHandler when the key function is the one refusing the algorithm.
func TestUnexpectedAlgorithmIsReported(t *testing.T) {
	t.Parallel()

	var handled error
	app := protectedApp(jwtware.Config{
		// Without a pinned algorithm the parser accepts the token and the key
		// function is the one that has to refuse it.
		KeyFunc: func(_ *jwt.Token) (any, error) {
			return nil, jwtware.ErrJWTAlg
		},
		ErrorHandler: func(c fiber.Ctx, err error) error {
			handled = err
			return c.SendStatus(fiber.StatusUnauthorized)
		},
	})

	resp := doGet(t, app, "Bearer "+hamac[0].Token)
	require.Equal(t, fiber.StatusUnauthorized, resp.StatusCode)
	require.ErrorIs(t, handled, jwtware.ErrJWTAlg)
}

// TestClaimsAreNotSharedBetweenRequests makes sure the configured Claims value
// only ever supplies the type. Sharing the value itself would leak one request's
// claims into the next.
func TestClaimsAreNotSharedBetweenRequests(t *testing.T) {
	t.Parallel()

	configured := &customClaims{}

	app := fiber.New()
	app.Use(jwtware.New(jwtware.Config{
		SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
		Claims:     configured,
	}))
	app.Get("/ok", func(c fiber.Ctx) error {
		claims, ok := jwtware.FromContext(c).Claims.(*customClaims)
		require.True(t, ok)
		return c.SendString(claims.Name)
	})

	for _, name := range []string{"first", "second"} {
		token := signWith(t, jwt.MapClaims{"name": name}, nil)

		req := httptest.NewRequest(http.MethodGet, "/ok", nil)
		req.Header.Set(fiber.HeaderAuthorization, "Bearer "+token)
		resp, err := app.Test(req)
		require.NoError(t, err)
		require.Equal(t, fiber.StatusOK, resp.StatusCode)

		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Equal(t, name, string(body))
	}

	require.Empty(t, configured.Name, "the configured claims value must not be written to")
}

// TestClaimsWithAnEmbeddedPointer covers claims types that take the methods of
// jwt.Claims from a pointer they embed. encoding/json leaves it nil for a token
// without any claim it holds, and the methods are called all the same.
func TestClaimsWithAnEmbeddedPointer(t *testing.T) {
	t.Parallel()

	type embedded struct {
		*jwt.RegisteredClaims
	}
	type named struct {
		*jwt.RegisteredClaims `json:"registered"`
	}
	type Base struct {
		*jwt.RegisteredClaims
	}
	type nested struct {
		*Base
	}

	for _, test := range []struct {
		claims  jwt.Claims
		payload jwt.MapClaims
	}{
		{claims: &embedded{}, payload: jwt.MapClaims{}},
		{claims: &named{}, payload: jwt.MapClaims{"registered": nil}},
		{claims: nested{}, payload: jwt.MapClaims{}},
	} {
		app := fiber.New()
		app.Use(recoverer.New(), jwtware.New(jwtware.Config{
			Claims: test.claims,
			KeyFunc: func(token *jwt.Token) (any, error) {
				_, err := token.Claims.GetIssuer()
				return []byte(defaultSigningKey), err
			},
		}))
		app.Get("/ok", func(c fiber.Ctx) error { return c.SendString("OK") })

		resp := doGet(t, app, "Bearer "+signWith(t, test.payload, nil))
		require.Equal(t, fiber.StatusOK, resp.StatusCode, "%T", test.claims)
	}
}

// TestQueryTokenResponseIsPrivate covers RFC 6750 Section 2.3: a token in the
// query string travels in the URL, so a shared cache must not keep the response.
func TestQueryTokenResponseIsPrivate(t *testing.T) {
	t.Parallel()

	newApp := func(handler fiber.Handler) *fiber.App {
		app := fiber.New()
		app.Use(jwtware.New(jwtware.Config{
			SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
			Extractor:  extractors.FromQuery("token"),
		}))
		app.Get("/ok", handler)
		return app
	}

	get := func(t *testing.T, app *fiber.App, target string) *http.Response {
		t.Helper()
		resp, err := app.Test(httptest.NewRequest(http.MethodGet, target, nil))
		require.NoError(t, err)
		return resp
	}

	okHandler := func(c fiber.Ctx) error { return c.SendString("OK") }

	t.Run("success is marked private", func(t *testing.T) {
		t.Parallel()

		resp := get(t, newApp(okHandler), "/ok?token="+hamac[0].Token)
		require.Equal(t, fiber.StatusOK, resp.StatusCode)
		require.Equal(t, "private", resp.Header.Get(fiber.HeaderCacheControl))
	})

	t.Run("handler keeps its own policy", func(t *testing.T) {
		t.Parallel()

		app := newApp(func(c fiber.Ctx) error {
			c.Set(fiber.HeaderCacheControl, "no-store")
			return c.SendString("OK")
		})

		resp := get(t, app, "/ok?token="+hamac[0].Token)
		require.Equal(t, "no-store", resp.Header.Get(fiber.HeaderCacheControl))
	})

	t.Run("rejection is not marked", func(t *testing.T) {
		t.Parallel()

		resp := get(t, newApp(okHandler), "/ok?token=not-a-jwt")
		require.Equal(t, fiber.StatusUnauthorized, resp.StatusCode)
		require.Empty(t, resp.Header.Get(fiber.HeaderCacheControl))
	})

	t.Run("header tokens are left alone", func(t *testing.T) {
		t.Parallel()

		app := fiber.New()
		app.Use(jwtware.New(jwtware.Config{
			SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
		}))
		app.Get("/ok", okHandler)

		resp := doGet(t, app, "Bearer "+hamac[0].Token)
		require.Equal(t, fiber.StatusOK, resp.StatusCode)
		require.Empty(t, resp.Header.Get(fiber.HeaderCacheControl))
	})
}

// TestChallengeOffersBearerForMixedChains covers a chain that reads both an
// Authorization header with its own scheme and a URL parameter. A token refused
// from the query is a bearer token, so the challenge has to offer Bearer beside
// the header's scheme rather than answering with a scheme the client never used.
func TestChallengeOffersBearerForMixedChains(t *testing.T) {
	t.Parallel()

	app := fiber.New()
	app.Use(jwtware.New(jwtware.Config{
		SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
		Extractor: extractors.Chain(
			extractors.FromAuthHeader("Basic"),
			extractors.FromQuery("token"),
		),
	}))
	app.Get("/ok", func(c fiber.Ctx) error { return c.SendString("OK") })

	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/ok?token=not-a-jwt", nil))
	require.NoError(t, err)
	require.Equal(t, fiber.StatusUnauthorized, resp.StatusCode)
	require.Equal(
		t,
		`Basic realm="Restricted", Bearer realm="Restricted", error="invalid_token", error_description="The access token is malformed"`,
		resp.Header.Get(fiber.HeaderWWWAuthenticate))
}

// TestChallengeJoinsAnEarlierMiddlewares checks that a challenge another
// authentication middleware already put on the response survives and that this
// middleware's own goes beside it: RFC 9110 Section 11.6.1 lets the field carry
// several, the client may be able to use either scheme, and a request refused
// for a bad token is still owed the reason it was refused.
func TestChallengeJoinsAnEarlierMiddlewares(t *testing.T) {
	t.Parallel()

	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Set(fiber.HeaderWWWAuthenticate, `Basic realm="other"`)
		return c.Next()
	})
	app.Use(jwtware.New(jwtware.Config{
		SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
	}))
	app.Get("/ok", func(c fiber.Ctx) error { return c.SendString("OK") })

	resp := doGet(t, app, "Bearer not-a-jwt")
	require.Equal(t, fiber.StatusUnauthorized, resp.StatusCode)
	require.Equal(
		t,
		`Basic realm="other", Bearer realm="Restricted", error="invalid_token", error_description="The access token is malformed"`,
		resp.Header.Get(fiber.HeaderWWWAuthenticate))
}

// TestChallengeJoinsEveryEarlierLine is the same with two challenges on lines of
// their own.
func TestChallengeJoinsEveryEarlierLine(t *testing.T) {
	t.Parallel()

	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Res().Add(fiber.HeaderWWWAuthenticate, `Basic realm="other"`)
		c.Res().Add(fiber.HeaderWWWAuthenticate, "Negotiate")
		return c.Next()
	})
	app.Use(jwtware.New(jwtware.Config{
		SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
		Extractor:  extractors.FromAuthHeader("JWT"),
	}))

	resp := doGet(t, app, "JWT not-a-jwt")
	require.Equal(t, fiber.StatusUnauthorized, resp.StatusCode)
	require.Equal(t, `Basic realm="other", Negotiate, JWT realm="Restricted"`, resp.Header.Get(fiber.HeaderWWWAuthenticate))
}

// TestQueryTokenIsPrivateOverPublicPolicy covers a handler that would otherwise
// let a shared cache store a response whose URL carries the token.
func TestQueryTokenIsPrivateOverPublicPolicy(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		policy   string
		expected string
	}{
		{name: "public is replaced", policy: "public, max-age=60", expected: "max-age=60, private"},
		{name: "no-store is enough", policy: "no-store", expected: "no-store"},
		{name: "no-store that must-understand lifts is not", policy: "must-understand, no-store", expected: "must-understand, no-store, private"},
		{name: "private is enough", policy: "private, max-age=60", expected: "private, max-age=60"},
		{name: "field-scoped private is not", policy: `private="x-user", max-age=60`, expected: `private="x-user", max-age=60, private`},
		{name: "unrelated policy is kept", policy: "max-age=60", expected: "max-age=60, private"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			app := fiber.New()
			app.Use(jwtware.New(jwtware.Config{
				SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
				Extractor:  extractors.FromQuery("token"),
			}))
			app.Get("/ok", func(c fiber.Ctx) error {
				c.Set(fiber.HeaderCacheControl, test.policy)
				return c.SendString("OK")
			})

			resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/ok?token="+hamac[0].Token, nil))
			require.NoError(t, err)
			require.Equal(t, fiber.StatusOK, resp.StatusCode)
			require.Equal(t, test.expected, resp.Header.Get(fiber.HeaderCacheControl))
		})
	}
}

// TestQueryTokenKeepsEveryPolicyLine covers a policy on more than one line. The
// one of a net/http handler always is up to Fiber v3.8, which adds its lines after
// the one that is there already. Later versions replace that one.
func TestQueryTokenKeepsEveryPolicyLine(t *testing.T) {
	t.Parallel()

	for expected, lines := range map[string][]string{
		"(private, )?no-store, max-age=60": {"no-store", "max-age=60"},
		"private, max-age=60":              {`ext="unterminated`, "public", "private, max-age=60"},
	} {
		app := fiber.New()
		app.Use(jwtware.New(jwtware.Config{
			SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
			Extractor:  extractors.FromQuery("token"),
		}))
		app.Get("/ok", func(w http.ResponseWriter, _ *http.Request) {
			w.Header()[fiber.HeaderCacheControl] = lines
		})

		resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/ok?token="+hamac[0].Token, nil))
		require.NoError(t, err)
		require.Len(t, resp.Header.Values(fiber.HeaderCacheControl), 1)
		require.Regexp(t, "^"+expected+"$", resp.Header.Get(fiber.HeaderCacheControl))
	}
}

// TestChainedQueryTokenMarksOnlyQueryRequests covers a chain that can read the
// query but did not: a token that never appeared in the URL leaves the
// response as cacheable as the application made it.
func TestChainedQueryTokenMarksOnlyQueryRequests(t *testing.T) {
	t.Parallel()

	newApp := func() *fiber.App {
		app := fiber.New()
		app.Use(jwtware.New(jwtware.Config{
			SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
			Extractor: extractors.Chain(
				extractors.FromCookie("token"),
				extractors.FromQuery("token"),
			),
		}))
		app.Get("/ok", func(c fiber.Ctx) error { return c.SendString("OK") })
		return app
	}

	t.Run("cookie is left alone", func(t *testing.T) {
		t.Parallel()

		req := httptest.NewRequest(http.MethodGet, "/ok", nil)
		req.AddCookie(&http.Cookie{Name: "token", Value: hamac[0].Token})
		resp, err := newApp().Test(req)
		require.NoError(t, err)

		require.Equal(t, fiber.StatusOK, resp.StatusCode)
		require.Empty(t, resp.Header.Get(fiber.HeaderCacheControl))
	})

	t.Run("query is marked private", func(t *testing.T) {
		t.Parallel()

		resp, err := newApp().Test(httptest.NewRequest(http.MethodGet, "/ok?token="+hamac[0].Token, nil))
		require.NoError(t, err)

		require.Equal(t, fiber.StatusOK, resp.StatusCode)
		require.Equal(t, "private", resp.Header.Get(fiber.HeaderCacheControl))
	})
}

// TestUnselectedURLCredentialIsPrivate covers a request whose URL carries a
// token the chain did not use. A shared cache keys on the URL, so storing this
// response would file one caller's body under another's credential and hand it
// to whoever presents that credential next; which extractor happened to win is
// beside the point.
func TestUnselectedURLCredentialIsPrivate(t *testing.T) {
	t.Parallel()

	app := fiber.New()
	app.Use(jwtware.New(jwtware.Config{
		SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
		Extractor: extractors.Chain(
			extractors.FromCookie("token"),
			extractors.FromQuery("token"),
		),
	}))
	app.Get("/ok", func(c fiber.Ctx) error {
		return c.SendString(jwtware.FromContext(c).Claims.(jwt.MapClaims)["name"].(string))
	})

	// The cookie wins the chain; the query string still holds someone else's.
	req := httptest.NewRequest(http.MethodGet, "/ok?token="+signWith(t, jwt.MapClaims{"name": "bob"}, nil), nil)
	req.AddCookie(&http.Cookie{Name: "token", Value: signWith(t, jwt.MapClaims{"name": "alice"}, nil)})

	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, fiber.StatusOK, resp.StatusCode)

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, "alice", string(body), "the cookie is what authenticated")
	require.Equal(t, "private", resp.Header.Get(fiber.HeaderCacheControl))
}

// TestUnverifiedURLCredentialIsPrivate covers a chain that goes on although this
// middleware accepted no token. Another credential may earn the response, and a
// cache still files it under the URL.
func TestUnverifiedURLCredentialIsPrivate(t *testing.T) {
	t.Parallel()

	for name, cfg := range map[string]jwtware.Config{
		"resumed by ErrorHandler": {ErrorHandler: func(c fiber.Ctx, _ error) error { return c.Next() }},
		"skipped by Next":         {Next: func(fiber.Ctx) bool { return true }},
	} {
		cfg.SigningKey = jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)}
		cfg.Extractor = extractors.FromQuery("token")

		app := fiber.New()
		app.Use(jwtware.New(cfg))
		app.Get("/ok", func(c fiber.Ctx) error {
			err := c.SendString(c.GetRespHeader(fiber.HeaderCacheControl))
			c.Set(fiber.HeaderCacheControl, "public, max-age=60")
			return err
		})

		for target, expected := range map[string][]string{
			"/ok?token=not-a-jwt": {"private", "max-age=60, private"},
			"/ok":                 {"", "public, max-age=60"},
		} {
			resp, err := app.Test(httptest.NewRequest(http.MethodGet, target, nil))
			require.NoError(t, err)
			seen, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, expected, []string{string(seen), resp.Header.Get(fiber.HeaderCacheControl)}, "%s, %s", name, target)
		}
	}
}

// TestPrivateIsSetBeforeTheHandlerRuns pins the ordering the directive depends
// on: a cache registered after this middleware reads the response as its own
// stack unwinds, so anything downstream has to be able to see the directive
// while it still matters.
func TestPrivateIsSetBeforeTheHandlerRuns(t *testing.T) {
	t.Parallel()

	var seen string
	app := fiber.New()
	app.Use(jwtware.New(jwtware.Config{
		SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
		Extractor:  extractors.FromQuery("token"),
	}))
	app.Get("/ok", func(c fiber.Ctx) error {
		seen = string(c.Response().Header.Peek(fiber.HeaderCacheControl))
		return c.SendString("OK")
	})

	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/ok?token="+hamac[0].Token, nil))
	require.NoError(t, err)
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Equal(t, "private", seen, "downstream code has to see it too, not just the client")
	require.Equal(t, "private", resp.Header.Get(fiber.HeaderCacheControl))
}

// TestMalformedCachePolicyIsReplaced covers a handler policy with an
// unterminated quoted string. Appending to one hides the appended directive
// inside the open quotes, so a policy no cache can parse is replaced instead.
func TestMalformedCachePolicyIsReplaced(t *testing.T) {
	t.Parallel()

	app := fiber.New()
	app.Use(jwtware.New(jwtware.Config{
		SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
		Extractor:  extractors.FromQuery("token"),
	}))
	app.Get("/ok", func(c fiber.Ctx) error {
		c.Set(fiber.HeaderCacheControl, `ext="unterminated`)
		return c.SendString("OK")
	})

	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/ok?token="+hamac[0].Token, nil))
	require.NoError(t, err)
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Equal(t, "private", resp.Header.Get(fiber.HeaderCacheControl))
}

// TestEmptyQueryValueIsNotACredential covers "?token=" alongside a cookie that
// authenticated. The parameter is named but holds nothing, which the extractors
// read as no credential, so there is nothing in the URL for a shared cache to
// leak and no reason to keep the response out of one.
func TestEmptyQueryValueIsNotACredential(t *testing.T) {
	t.Parallel()

	app := fiber.New()
	app.Use(jwtware.New(jwtware.Config{
		SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
		Extractor: extractors.Chain(
			extractors.FromCookie("token"),
			extractors.FromQuery("token"),
		),
	}))
	app.Get("/ok", func(c fiber.Ctx) error { return c.SendString("OK") })

	req := httptest.NewRequest(http.MethodGet, "/ok?token=", nil)
	req.AddCookie(&http.Cookie{Name: "token", Value: hamac[0].Token})

	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Empty(t, resp.Header.Get(fiber.HeaderCacheControl))
}

// TestQueryTokenWithProcessorIsPrivate covers a TokenProcessorFunc that turns
// the extracted value into something else: what the URL held is the extractor's
// answer, not the processor's, and that is what decides whether the response
// may be stored by a shared cache.
func TestQueryTokenWithProcessorIsPrivate(t *testing.T) {
	t.Parallel()

	app := fiber.New()
	app.Use(jwtware.New(jwtware.Config{
		SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
		Extractor:  extractors.FromQuery("token"),
		TokenProcessorFunc: func(token string) (string, error) {
			decoded, err := hex.DecodeString(token)
			return string(decoded), err
		},
	}))
	app.Get("/ok", func(c fiber.Ctx) error { return c.SendString("OK") })

	target := "/ok?token=" + hex.EncodeToString([]byte(hamac[0].Token))
	resp, err := app.Test(httptest.NewRequest(http.MethodGet, target, nil))
	require.NoError(t, err)

	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Equal(t, "private", resp.Header.Get(fiber.HeaderCacheControl))
}

// TestQueryTokenPrivateOverQuotedPolicy covers a Cache-Control value whose
// quoted field list contains an escaped quote, a comma and the word "private":
// none of that may hide a real "public" directive from the scan.
func TestQueryTokenPrivateOverQuotedPolicy(t *testing.T) {
	t.Parallel()

	policy := `ext="a\", private, b", public`

	app := fiber.New()
	app.Use(jwtware.New(jwtware.Config{
		SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
		Extractor:  extractors.FromQuery("token"),
	}))
	app.Get("/ok", func(c fiber.Ctx) error {
		c.Set(fiber.HeaderCacheControl, policy)
		return c.SendString("OK")
	})

	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/ok?token="+hamac[0].Token, nil))
	require.NoError(t, err)

	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Equal(t, `ext="a\", private, b", private`, resp.Header.Get(fiber.HeaderCacheControl))
}

// TestChallengeUsesReturnedErrorStatus covers an error handler that leaves the
// status to Fiber while an earlier middleware had already put a different one
// on the response: the challenge has to match the status the client will see.
func TestChallengeUsesReturnedErrorStatus(t *testing.T) {
	t.Parallel()

	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Status(fiber.StatusProxyAuthRequired)
		return c.Next()
	})
	app.Use(jwtware.New(jwtware.Config{
		SigningKey:   jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
		ErrorHandler: func(_ fiber.Ctx, _ error) error { return fiber.ErrUnauthorized },
	}))
	app.Get("/ok", func(c fiber.Ctx) error { return c.SendString("OK") })

	resp := doGet(t, app, "Bearer not-a-jwt")
	require.Equal(t, fiber.StatusUnauthorized, resp.StatusCode)
	require.Equal(t,
		`Bearer realm="Restricted", error="invalid_token", error_description="The access token is malformed"`,
		resp.Header.Get(fiber.HeaderWWWAuthenticate))
	require.Empty(t, resp.Header.Get(fiber.HeaderProxyAuthenticate))
}

// TestCyclicExtractorChain builds the extractor metadata a caller could hand
// over by aliasing a slice, which the walks over Chain must survive.
func TestCyclicExtractorChain(t *testing.T) {
	t.Parallel()

	chain := make([]extractors.Extractor, 1)
	cyclic := extractors.Extractor{
		Extract:    extractors.FromAuthHeader("Bearer").Extract,
		Key:        fiber.HeaderAuthorization,
		AuthScheme: "Bearer",
		Source:     extractors.SourceAuthHeader,
		Chain:      chain,
	}
	chain[0] = cyclic

	app := fiber.New()
	require.NotPanics(t, func() {
		app.Use(jwtware.New(jwtware.Config{
			SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
			Extractor:  cyclic,
		}))
	})
	app.Get("/ok", func(c fiber.Ctx) error { return c.SendString("OK") })

	resp := doGet(t, app, "Bearer "+hamac[0].Token)
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
}

// TestBranchingCyclicExtractorChain covers extractor metadata whose cycle
// branches: following every path through such a chain is exponential, so the
// walk has to visit each node once rather than merely bounding its depth.
func TestBranchingCyclicExtractorChain(t *testing.T) {
	t.Parallel()

	chain := make([]extractors.Extractor, 2)
	cyclic := extractors.Extractor{
		Extract:    extractors.FromAuthHeader("Bearer").Extract,
		Key:        fiber.HeaderAuthorization,
		AuthScheme: "Bearer",
		Source:     extractors.SourceAuthHeader,
		Chain:      chain,
	}
	chain[0] = cyclic
	chain[1] = cyclic

	built := make(chan fiber.Handler, 1)
	go func() {
		built <- jwtware.New(jwtware.Config{
			SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
			Extractor:  cyclic,
		})
	}()

	select {
	case handler := <-built:
		require.NotNil(t, handler)
	case <-time.After(10 * time.Second):
		t.Fatal("building the middleware did not finish: the chain walk is not visiting each node once")
	}
}

// TestQueryTokenPrivateOverArgumentedDirectives covers directives carrying an
// argument they are not defined to take: RFC 9111 Section 5.2.3 has a recipient
// ignore those, so they cannot be what keeps the response out of a shared cache.
func TestQueryTokenPrivateOverArgumentedDirectives(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		policy   string
		expected string
	}{
		{name: "argumented no-store", policy: "no-store=foo", expected: "no-store=foo, private"},
		{name: "bare no-store", policy: "no-store", expected: "no-store"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			app := fiber.New()
			app.Use(jwtware.New(jwtware.Config{
				SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
				Extractor:  extractors.FromQuery("token"),
			}))
			app.Get("/ok", func(c fiber.Ctx) error {
				c.Set(fiber.HeaderCacheControl, test.policy)
				return c.SendString("OK")
			})

			resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/ok?token="+hamac[0].Token, nil))
			require.NoError(t, err)
			require.Equal(t, fiber.StatusOK, resp.StatusCode)
			require.Equal(t, test.expected, resp.Header.Get(fiber.HeaderCacheControl))
		})
	}
}

// TestEmptyQueryParamTokenIsPrivate covers extractors.FromQuery(""), which reads
// the token from "/?=<jwt>": the URL carries it just the same.
func TestEmptyQueryParamTokenIsPrivate(t *testing.T) {
	t.Parallel()

	app := fiber.New()
	app.Use(jwtware.New(jwtware.Config{
		SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
		Extractor:  extractors.FromQuery(""),
	}))
	app.Get("/ok", func(c fiber.Ctx) error { return c.SendString("OK") })

	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/ok?="+hamac[0].Token, nil))
	require.NoError(t, err)

	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Equal(t, "private", resp.Header.Get(fiber.HeaderCacheControl))
}

// TestFormTokenFromQueryIsPrivate covers extractors.FromForm: Fiber's FormValue
// searches the query string before the request body, so a form parameter can
// carry the token in the URL just as a query parameter does - and when it comes
// from the body instead, the URL is clean and the response is left alone.
func TestFormTokenFromQueryIsPrivate(t *testing.T) {
	t.Parallel()

	newApp := func() *fiber.App {
		app := fiber.New()
		app.Use(jwtware.New(jwtware.Config{
			SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
			Extractor:  extractors.FromForm("token"),
		}))
		handler := func(c fiber.Ctx) error { return c.SendString("OK") }
		app.Get("/ok", handler)
		app.Post("/ok", handler)
		return app
	}

	t.Run("from the query string", func(t *testing.T) {
		t.Parallel()

		resp, err := newApp().Test(httptest.NewRequest(http.MethodGet, "/ok?token="+hamac[0].Token, nil))
		require.NoError(t, err)

		require.Equal(t, fiber.StatusOK, resp.StatusCode)
		require.Equal(t, "private", resp.Header.Get(fiber.HeaderCacheControl))
	})

	t.Run("from the request body", func(t *testing.T) {
		t.Parallel()

		req := httptest.NewRequest(http.MethodPost, "/ok", strings.NewReader("token="+hamac[0].Token))
		req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationForm)
		resp, err := newApp().Test(req)
		require.NoError(t, err)

		require.Equal(t, fiber.StatusOK, resp.StatusCode)
		require.Empty(t, resp.Header.Get(fiber.HeaderCacheControl), "the URL never held the token")
	})
}

// TestChallengeNamesEveryScheme covers a chain accepting more than one scheme:
// the challenge has to offer each of them, not only the first, or a client
// whose credential the later extractor took is told to retry with the wrong one.
func TestChallengeNamesEveryScheme(t *testing.T) {
	t.Parallel()

	app := protectedApp(jwtware.Config{
		SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
		Extractor: extractors.Chain(
			extractors.FromAuthHeader("Basic"),
			extractors.FromAuthHeader("Bearer"),
		),
	})

	resp := doGet(t, app, "Bearer not-a-jwt")
	require.Equal(t, fiber.StatusUnauthorized, resp.StatusCode)
	require.Equal(t,
		`Basic realm="Restricted", Bearer realm="Restricted", error="invalid_token", error_description="The access token is malformed"`,
		resp.Header.Get(fiber.HeaderWWWAuthenticate))
}

// TestTypedNilErrorFromHandler covers an error handler returning an interface
// holding a nil *fiber.Error, which errors.As matches without giving anything
// to dereference.
func TestTypedNilErrorFromHandler(t *testing.T) {
	t.Parallel()

	app := protectedApp(jwtware.Config{
		SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
		ErrorHandler: func(_ fiber.Ctx, _ error) error {
			var typedNil *fiber.Error
			return typedNil
		},
	})

	require.NotPanics(t, func() {
		resp := doGet(t, app, "Bearer not-a-jwt")
		require.NotNil(t, resp)
	})
}

// TestNilPointerFromHandler is the same with a type whose methods panic on nil.
// Fiber answers any nil pointer with 500.
func TestNilPointerFromHandler(t *testing.T) {
	t.Parallel()

	app := fiber.New()
	app.Use(recoverer.New(), jwtware.New(jwtware.Config{
		SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
		ErrorHandler: func(_ fiber.Ctx, _ error) error {
			var nilPointer *url.Error
			return nilPointer
		},
	}))

	resp := doGet(t, app, "Bearer not-a-jwt")
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, fiber.ErrInternalServerError.Message, string(body))
}

// TestTypedNilErrorReachesDefaultHandler is the same typed nil arriving at the
// default error handler, which reads a *fiber.Error's status the same way and
// so has to guard the same case. A token processor is one of the places a
// caller's own code hands the middleware an error.
func TestTypedNilErrorReachesDefaultHandler(t *testing.T) {
	t.Parallel()

	app := protectedApp(jwtware.Config{
		SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
		TokenProcessorFunc: func(string) (string, error) {
			var typedNil *fiber.Error
			return "", typedNil
		},
	})

	require.NotPanics(t, func() {
		resp := doGet(t, app, "Bearer "+hamac[0].Token)
		require.NotNil(t, resp)
	})
}

// TestNilPointerReachesDefaultHandler is the same with a type whose methods
// panic on nil: the token is refused like any other the processor fails on.
func TestNilPointerReachesDefaultHandler(t *testing.T) {
	t.Parallel()

	app := fiber.New()
	app.Use(recoverer.New(), jwtware.New(jwtware.Config{
		SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
		TokenProcessorFunc: func(string) (string, error) {
			var nilPointer *url.Error
			return "", nilPointer
		},
	}))

	resp := doGet(t, app, "Bearer "+hamac[0].Token)
	require.Equal(t, fiber.StatusUnauthorized, resp.StatusCode)
	require.Equal(t, `Bearer realm="Restricted", error="invalid_token"`, resp.Header.Get(fiber.HeaderWWWAuthenticate))
}

// TestPathParamTokenIsPrivate covers extractors.FromParam: a route parameter is
// part of the URL, so a token read from one is in every log and cache key the
// path reaches.
func TestPathParamTokenIsPrivate(t *testing.T) {
	t.Parallel()

	// A route parameter is only in scope for handlers on that route, so the
	// middleware goes on the route rather than on app.Use.
	app := fiber.New()
	app.Get("/auth/:token", jwtware.New(jwtware.Config{
		SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
		Extractor:  extractors.FromParam("token"),
	}), func(c fiber.Ctx) error { return c.SendString("OK") })

	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/auth/"+hamac[0].Token, nil))
	require.NoError(t, err)

	require.Equal(t, fiber.StatusOK, resp.StatusCode)
	require.Equal(t, "private", resp.Header.Get(fiber.HeaderCacheControl))
}

// TestHeaderTokenIsNotMarkedPrivate is the other side of it: the sources that
// never reach the URL leave the response's caching to the application.
func TestHeaderTokenIsNotMarkedPrivate(t *testing.T) {
	t.Parallel()

	for name, extractor := range map[string]extractors.Extractor{
		"auth header": extractors.FromAuthHeader("Bearer"),
		"header":      extractors.FromHeader("X-Token"),
		"cookie":      extractors.FromCookie("token"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			app := fiber.New()
			app.Use(jwtware.New(jwtware.Config{
				SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
				Extractor:  extractor,
			}))
			app.Get("/ok", func(c fiber.Ctx) error { return c.SendString("OK") })

			req := httptest.NewRequest(http.MethodGet, "/ok", nil)
			switch extractor.Source {
			case extractors.SourceCookie:
				req.AddCookie(&http.Cookie{Name: "token", Value: hamac[0].Token})
			case extractors.SourceAuthHeader:
				req.Header.Set(fiber.HeaderAuthorization, "Bearer "+hamac[0].Token)
			default:
				req.Header.Set("X-Token", hamac[0].Token)
			}

			resp, err := app.Test(req)
			require.NoError(t, err)
			require.Equal(t, fiber.StatusOK, resp.StatusCode)
			require.Empty(t, resp.Header.Get(fiber.HeaderCacheControl))
		})
	}
}

// TestQueryTokenLeavesTimedOutResponseAlone covers a handler the timeout
// middleware gave up on: the response on c is still the handler's.
func TestQueryTokenLeavesTimedOutResponseAlone(t *testing.T) {
	t.Parallel()

	answered := make(chan struct{})
	seen := make(chan string, 1)

	app := fiber.New()
	app.Use(jwtware.New(jwtware.Config{
		SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
		Extractor:  extractors.FromQuery("token"),
	}))
	app.Get("/ok", timeout.New(func(c fiber.Ctx) error {
		c.Set(fiber.HeaderCacheControl, "public, max-age=60")
		<-answered
		seen <- c.GetRespHeader(fiber.HeaderCacheControl)
		return c.SendString("OK")
	}, timeout.Config{Timeout: 20 * time.Millisecond}))

	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/ok?token="+hamac[0].Token, nil))
	require.NoError(t, err)
	require.Equal(t, fiber.StatusServiceUnavailable, resp.StatusCode)

	close(answered)
	require.Equal(t, "public, max-age=60", <-seen)
}

// TestRejectionLeavesTimedOutResponseAlone covers an ErrorHandler that resumes
// the chain into a handler the timeout middleware gave up on.
func TestRejectionLeavesTimedOutResponseAlone(t *testing.T) {
	t.Parallel()

	wrote := make(chan struct{})
	answered := make(chan struct{})
	seen := make(chan string, 1)

	app := fiber.New()
	app.Use(jwtware.New(jwtware.Config{
		SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
		ErrorHandler: func(c fiber.Ctx, _ error) error {
			return c.Next()
		},
	}))
	// Handles the error and returns nil, as the logging middlewares do.
	app.Use(func(c fiber.Ctx) error {
		if err := c.Next(); err != nil {
			_ = c.App().ErrorHandler(c, err)
		}
		<-wrote
		return nil
	})
	app.Get("/", timeout.New(func(c fiber.Ctx) error {
		<-c.Context().Done()
		c.Status(fiber.StatusUnauthorized)
		close(wrote)
		// Still writing its answer while jwt runs.
		_ = c.SendStatus(fiber.StatusUnauthorized)
		<-answered
		seen <- c.GetRespHeader(fiber.HeaderWWWAuthenticate)
		return nil
	}, timeout.Config{Timeout: 20 * time.Millisecond}))

	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/", nil))
	require.NoError(t, err)
	require.Equal(t, fiber.StatusServiceUnavailable, resp.StatusCode)

	close(answered)
	require.Empty(t, <-seen)
}

// TestTimeoutInAppRunByHand covers an app run with Handler() on the same
// RequestCtx: a timeout in it abandons its own Ctx, not the one jwt has, while
// the handler goes on with the response and the context of both.
func TestTimeoutInAppRunByHand(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		target, authorization string
		status                int
	}{
		"token in the URL":        {target: "/?token=" + hamac[0].Token, status: fiber.StatusOK},
		"token in a header":       {target: "/", authorization: "Bearer " + hamac[0].Token, status: fiber.StatusOK},
		"resumed after a refusal": {target: "/", status: fiber.StatusUnauthorized},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			wrote := make(chan struct{})
			answered := make(chan struct{})
			seen := make(chan []any, 1)

			inner := fiber.New()
			inner.Get("/", timeout.New(func(c fiber.Ctx) error {
				c.Status(test.status).Set(fiber.HeaderCacheControl, "public")
				close(wrote)
				<-answered
				seen <- []any{c.GetRespHeader(fiber.HeaderCacheControl), c.GetRespHeader(fiber.HeaderWWWAuthenticate), c.Context().Err()}
				return nil
			}, timeout.Config{Timeout: 20 * time.Millisecond}))

			app := fiber.New(fiber.Config{PassLocalsToContext: true})
			app.Use(jwtware.New(jwtware.Config{
				SigningKey:   jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
				Extractor:    extractors.Chain(extractors.FromAuthHeader("Bearer"), extractors.FromQuery("token")),
				ErrorHandler: func(c fiber.Ctx, _ error) error { return c.Next() },
			}))
			app.Use(func(c fiber.Ctx) error {
				inner.Handler()(c.RequestCtx())
				<-wrote
				return nil
			})

			req := httptest.NewRequest(http.MethodGet, test.target, nil)
			req.Header.Set(fiber.HeaderAuthorization, test.authorization)
			resp, err := app.Test(req)
			require.NoError(t, err)
			require.Equal(t, fiber.StatusServiceUnavailable, resp.StatusCode)

			close(answered)
			require.Equal(t, []any{"public", "", context.DeadlineExceeded}, <-seen)
		})
	}
}
