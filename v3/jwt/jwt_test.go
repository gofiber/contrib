package jwtware_test

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/valyala/fasthttp"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/extractors"
	"github.com/golang-jwt/jwt/v5"

	jwtware "github.com/gofiber/contrib/v3/jwt"
)

type TestToken struct {
	SigningMethod string
	Token         string
}

var (
	hamac = []TestToken{
		{
			SigningMethod: jwtware.HS256,
			Token:         "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIiwibmFtZSI6IkpvaG4gRG9lIiwiaWF0IjoxNTE2MjM5MDIyfQ.XbPfbIHMI6arZ3Y922BhjWgQzWXcXNrz0ogtVhfEd2o",
		},
		{
			SigningMethod: jwtware.HS384,
			Token:         "eyJhbGciOiJIUzM4NCIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIiwibmFtZSI6IkpvaG4gRG9lIiwiaWF0IjoxNTE2MjM5MDIyfQ.hO2sthNQUSfvI9ylUdMKDxcrm8jB3KL6Rtkd3FOskL-jVqYh2CK1es8FKCQO8_tW",
		},
		{
			SigningMethod: jwtware.HS512,
			Token:         "eyJhbGciOiJIUzUxMiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIiwibmFtZSI6IkpvaG4gRG9lIiwiaWF0IjoxNTE2MjM5MDIyfQ.wUVS6tazE2N98_J4SH_djkEe1igXPu0qILAvVXCiO6O20gdf5vZ2sYFWX3c-Hy6L4TD47b3DSAAO9XjSqpJfag",
		},
	}

	rsa = []TestToken{
		{
			SigningMethod: jwtware.RS256,
			Token:         "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCIsImtpZCI6ImdvZmliZXItcnNhIn0.eyJzdWIiOiIxMjM0NTY3ODkwIiwibmFtZSI6IkpvaG4gRG9lIiwiYWRtaW4iOnRydWUsImlhdCI6MTUxNjIzOTAyMn0.gvWLzl1sYUXdYqAPqFYLEJYtqPce8YxrV6LPiyWX2147llj1YfquFySnC8KOUTykCAxZHe6tFkyyZOp35HOqV3P-jxW2rw05mpNhld79f-O2sAFEzV7qxJXuYi4TL-Qn1gaLWP7i9B6B9c-0xLzYUmtLdrmlM2pxfPkXwG0oSao",
		},
		{
			SigningMethod: jwtware.RS384,
			Token:         "eyJhbGciOiJSUzM4NCIsInR5cCI6IkpXVCIsImtpZCI6ImdvZmliZXItcnNhIn0.eyJzdWIiOiIxMjM0NTY3ODkwIiwibmFtZSI6IkpvaG4gRG9lIiwiYWRtaW4iOnRydWUsImlhdCI6MTUxNjIzOTAyMn0.IIFu5jNRT5fIe91we3ARLTpE8hGu4tK6gsWtrJ1lAWzCxUYsVE02yOi3ya9RJsh-37GN8LdfVw74ZQzr4dwuq8SorycVatA2bc_OfkWpioOoPCqGMBFgsEdue0qtL1taflA-YSNG-Qntpqx_ciCGfI1DhiqikLaL-LSe8H9YOWk",
		},
		{
			SigningMethod: jwtware.RS512,
			Token:         "eyJhbGciOiJSUzUxMiIsInR5cCI6IkpXVCIsImtpZCI6ImdvZmliZXItcnNhIn0.eyJzdWIiOiIxMjM0NTY3ODkwIiwibmFtZSI6IkpvaG4gRG9lIiwiYWRtaW4iOnRydWUsImlhdCI6MTUxNjIzOTAyMn0.DKY-VXa6JJUZpupEUcmXETwaV2jfLydyeBfhSP8pIEW9g52fQ3g5hrHCNstxG2yy9yU68yrFqrBDetDX_yJ6qSHAOInwGWYot8W4D0lJvqsHJe0W0IPi03xiaWjwKO26xENCUzNNLvSPKPox5DPcg31gzCFBrIUgVX-TkpajuSE",
		},
	}

	ecdsa = []TestToken{
		{
			SigningMethod: jwtware.ES256,
			Token:         "eyJhbGciOiJFUzI1NiIsInR5cCI6IkpXVCIsImtpZCI6ImdvZmliZXItcC0yNTYifQ.eyJzdWIiOiIxMjM0NTY3ODkwIiwibmFtZSI6IkpvaG4gRG9lIiwiYWRtaW4iOnRydWUsImlhdCI6MTUxNjIzOTAyMn0.n6iJptkq2i6Y6gbuc92f2ExT9oXbg7hdMlR5MvkCZjayxBAyfpIGGoQAjMriwEs4rjF5F-DSU8T6eUcDxNhonA",
		},
		{
			SigningMethod: jwtware.ES384,
			Token:         "eyJhbGciOiJFUzM4NCIsInR5cCI6IkpXVCIsImtpZCI6ImdvZmliZXItcC0zODQifQ.eyJzdWIiOiIxMjM0NTY3ODkwIiwibmFtZSI6IkpvaG4gRG9lIiwiYWRtaW4iOnRydWUsImlhdCI6MTUxNjIzOTAyMn0.WYGFC6NTSzD1E3Zv7Lyy3m_1l0zoF2tZqvDBxQBXqJN-bStTBzNYnpWZDMN6XMI7OqFbPGlh_Jff4Z4dlf0bieEfenURdtpoLIQI1zPNXoIfaY7TH8BTAXQKtoBk89Ed",
		},
		{
			SigningMethod: jwtware.ES512,
			Token:         "eyJhbGciOiJFUzUxMiIsInR5cCI6IkpXVCIsImtpZCI6ImdvZmliZXItcC01MjEifQ.eyJzdWIiOiIxMjM0NTY3ODkwIiwibmFtZSI6IkpvaG4gRG9lIiwiYWRtaW4iOnRydWUsImlhdCI6MTUxNjIzOTAyMn0.ADwlteggILiCM_oCkxsyJTRK6BpQyH2FBQD_Tw_ph0vpLPRrpAkyh_CZIY9uZqqpb3J_eohscCzj5Vo9jrhP9DFRAdvLZCgehLj6N8P9aro2uy9jAl7kowxe0nEErv1SrD9qlyLWJh80jJVHRBVHXXysQ2WUD0KiRBq4x1p8jdEw5vHy",
		},
	}

	expiredToken = TestToken{
		SigningMethod: jwtware.HS256,
		Token:         "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIiwibmFtZSI6IkpvaG4gRG9lIiwiZXhwIjoxMjU3MTk0MDAwLCJhZG1pbiI6dHJ1ZSwiaWF0IjoxNTE2MjM5MDIyfQ.oBrtoSSaiLZvI2KfnahRb7NoJ7DZqLIGqEJ3AU7mxFo",
	}
)

const (
	defaultSigningKey = "secret"
	defaultKeySet     = `
{
   "keys":[
	   {
			"e": "AQAB",
			"kid": "gofiber-rsa",
			"kty": "RSA",
			"n": "2IPZysef6KVySrb_RPopuwWy1C7KRfE96zQ9jIRwPghlvs0yfj9VK4rqeYbuHp5k9ghbjm1Bn2LMLR-JzqYWbchxzVrV58ay4nRHYUSjyzdbNcG0J4W-NxHnVqK0UUOl59uikRDqGHh3eRen_jVO_B8lvhqM57HQhA-czHbsmeU"
		},
		{
			"crv": "P-256",
			"kid": "gofiber-p-256",
			"kty": "EC",
			"x": "nLZJMz-8B6p2A1-owmTrCZqZx87_Y5soNPW74dQ8EDw",
			"y": "RvuLyi0tS-Tcx35IMy6aL_ID0K-cJFXmkFR8t9XJ4pc"
		},
		{
			"crv": "P-384",
			"kid": "gofiber-p-384",
			"kty": "EC",
			"x": "wvSt-v7az1qbz493ToTSvNcXgdIGqTtlcLzW7B1Ko3QWVgmtBYWQr_Q311_QX9DY",
			"y": "DvvBgCVjsDyttGAF8cmTP5maV46PrxACZFLvC1OEiZh-Ul0obSGXqG2xu8ulINPy"
		},
		{
			"crv": "P-521",
			"kid": "gofiber-p-521",
			"kty": "EC",
			"x": "AZhzdsnk9Dx5fLdPDnYJOI3ClkghbyFvpSq2ExzyPNgjZz_7iBUjyyLtr6QDn9BAaeFvSQFHvhZUylIQZ9wdIinq",
			"y": "AC2Me0tRqydVv7d23_0xdjiDndGuk0XpSZL5jeDWQ1_Tuty28-pJrFx38QQmWnosC0lBEdOUjxq-71YP7e4TzRMR"
		}
	]
}
`
)

func TestJwtTokenProcessorFunc(t *testing.T) {
	t.Parallel()

	defer func() {
		// Assert
		if err := recover(); err != nil {
			t.Fatalf("Middleware should not panic")
		}
	}()

	for _, test := range hamac {
		// Arrange
		app := fiber.New()

		app.Use(jwtware.New(jwtware.Config{
			SigningKey: jwtware.SigningKey{
				JWTAlg: test.SigningMethod,
				Key:    []byte(defaultSigningKey),
			},
			TokenProcessorFunc: func(token string) (string, error) {
				decodedToken, err := hex.DecodeString(token)
				return string(decodedToken), err
			},
		}))

		app.Get("/ok", func(c fiber.Ctx) error {
			return c.SendString("OK")
		})

		req := httptest.NewRequest("GET", "/ok", nil)
		req.Header.Add("Authorization", "Bearer "+hex.EncodeToString([]byte(test.Token)))

		// Act
		resp, err := app.Test(req)

		// Assert
		assert.Equal(t, nil, err)
		assert.Equal(t, 200, resp.StatusCode)
	}
}

func TestJwtFromHeader(t *testing.T) {
	t.Parallel()

	defer func() {
		// Assert
		if err := recover(); err != nil {
			t.Fatalf("Middleware should not panic")
		}
	}()

	t.Run("regular", func(t *testing.T) {
		for _, test := range hamac {
			// Arrange
			app := fiber.New()

			app.Use(jwtware.New(jwtware.Config{
				SigningKey: jwtware.SigningKey{
					JWTAlg: test.SigningMethod,
					Key:    []byte(defaultSigningKey),
				},
			}))

			app.Get("/ok", func(c fiber.Ctx) error {
				return c.SendString("OK")
			})

			req := httptest.NewRequest("GET", "/ok", nil)
			req.Header.Add("Authorization", "Bearer "+test.Token)

			// Act
			resp, err := app.Test(req)

			// Assert
			assert.Equal(t, nil, err)
			assert.Equal(t, 200, resp.StatusCode)
		}
	})

	t.Run("custom", func(t *testing.T) {
		for _, test := range hamac {
			// Arrange
			app := fiber.New()

			app.Use(jwtware.New(jwtware.Config{
				SigningKey: jwtware.SigningKey{
					JWTAlg: test.SigningMethod,
					Key:    []byte(defaultSigningKey),
				},
				Extractor: extractors.FromHeader("X-Token"),
			}))

			app.Get("/ok", func(c fiber.Ctx) error {
				return c.SendString("OK")
			})

			req := httptest.NewRequest("GET", "/ok", nil)
			req.Header.Set("X-Token", test.Token)

			// Act
			resp, err := app.Test(req)

			// Assert
			assert.Equal(t, nil, err)
			assert.Equal(t, 200, resp.StatusCode)
		}
	})

	t.Run("malformed header", func(t *testing.T) {
		for _, test := range hamac {
			// Arrange
			app := fiber.New()

			app.Use(jwtware.New(jwtware.Config{
				SigningKey: jwtware.SigningKey{
					JWTAlg: test.SigningMethod,
					Key:    []byte(defaultSigningKey),
				},
			}))

			app.Get("/ok", func(c fiber.Ctx) error {
				return c.SendString("OK")
			})

			req := httptest.NewRequest("GET", "/ok", nil)
			req.Header.Add("Authorization", "Bearer"+test.Token)

			// Act
			resp, err := app.Test(req)

			// Assert
			assert.Equal(t, nil, err)
			assert.Equal(t, 400, resp.StatusCode)
		}
	})
}

type customClaims struct {
	Name string `json:"name"`
	jwt.RegisteredClaims
}

func TestJwtNonPointerClaimsConfigDoesNotPanic(t *testing.T) {
	t.Parallel()

	app := fiber.New()
	app.Use(jwtware.New(jwtware.Config{
		SigningKey: jwtware.SigningKey{
			JWTAlg: jwtware.HS256,
			Key:    []byte(defaultSigningKey),
		},
		Claims: customClaims{},
	}))

	app.Get("/ok", func(c fiber.Ctx) error {
		return c.SendString("OK")
	})

	req := httptest.NewRequest(http.MethodGet, "/ok", nil)
	req.Header.Set("Authorization", "Bearer not-a-valid-token")

	resp, err := app.Test(req)
	assert.NoError(t, err)
	assert.Equal(t, fiber.StatusUnauthorized, resp.StatusCode)
}

func TestStoredTokenOutlivesTheRequest(t *testing.T) {
	t.Parallel()

	var processed, keyed string
	var stored *jwt.Token
	app := fiber.New()
	app.Use(jwtware.New(jwtware.Config{
		TokenProcessorFunc: func(token string) (string, error) {
			processed = token
			return token, nil
		},
		KeyFunc: func(token *jwt.Token) (any, error) {
			keyed = token.Raw
			return []byte(defaultSigningKey), nil
		},
	}))
	app.Get("/", func(c fiber.Ctx) error {
		stored = jwtware.FromContext(c)
		return nil
	})

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.SetRequestURI("/")
	ctx.Request.Header.Set(fiber.HeaderAuthorization, "Bearer "+hamac[0].Token)
	app.Handler()(ctx)
	assert.Equal(t, fiber.StatusOK, ctx.Response.StatusCode())

	// The next request on the connection reuses the header buffer.
	ctx.Request.Header.Set(fiber.HeaderAuthorization, "Bearer "+strings.Repeat("x", len(hamac[0].Token)))
	assert.Equal(t, hamac[0].Token, stored.Raw)
	assert.Equal(t, hamac[0].Token, processed)
	assert.Equal(t, hamac[0].Token, keyed)
}

func TestJwtFromCookie(t *testing.T) {
	t.Parallel()

	defer func() {
		// Assert
		if err := recover(); err != nil {
			t.Fatalf("Middleware should not panic")
		}
	}()

	for _, test := range hamac {
		// Arrange
		app := fiber.New()

		app.Use(jwtware.New(jwtware.Config{
			SigningKey: jwtware.SigningKey{
				JWTAlg: test.SigningMethod,
				Key:    []byte(defaultSigningKey),
			},
			Extractor: extractors.FromCookie("Token"),
		}))

		app.Get("/ok", func(c fiber.Ctx) error {
			return c.SendString("OK")
		})

		req := httptest.NewRequest("GET", "/ok", nil)
		cookie := &http.Cookie{
			Name:  "Token",
			Value: test.Token,
		}
		req.AddCookie(cookie)

		// Act
		resp, err := app.Test(req)

		// Assert
		assert.Equal(t, nil, err)
		assert.Equal(t, 200, resp.StatusCode)
	}
}

// TestJWKs performs a table test on the JWKs code.
// deprecated
func TestJwkFromServer(t *testing.T) {
	// Could add a test with an invalid JWKs endpoint.
	// Create a temporary directory to serve the JWKs from.
	tempDir, err := os.MkdirTemp("", "*")
	if err != nil {
		t.Errorf("Failed to create a temporary directory.\nError:%s\n", err.Error())
		t.FailNow()
	}
	defer func() {
		if err = os.RemoveAll(tempDir); err != nil {
			t.Errorf("Failed to remove temporary directory.\nError:%s\n", err.Error())
			t.FailNow()
		}
	}()

	// Create the JWKs file path.
	jwksFile := filepath.Join(tempDir, "jwks.json")

	// Write the empty JWKs.
	if err = os.WriteFile(jwksFile, []byte(defaultKeySet), 0600); err != nil {
		t.Errorf("Failed to write JWKs file to temporary directory.\nError:%s\n", err.Error())
		t.FailNow()
	}

	// Create the HTTP test server.
	server := httptest.NewServer(http.FileServer(http.Dir(tempDir)))
	defer server.Close()

	// Iterate through the test cases.
	for _, test := range append(rsa, ecdsa...) {
		// Arrange
		app := fiber.New()

		app.Use(jwtware.New(jwtware.Config{
			JWKSetURLs: []string{server.URL + "/jwks.json"},
		}))

		app.Get("/ok", func(c fiber.Ctx) error {
			return c.SendString("OK")
		})

		req := httptest.NewRequest("GET", "/ok", nil)
		req.Header.Add("Authorization", "Bearer "+test.Token)

		// Act
		resp, err := app.Test(req)

		// Assert
		assert.Equal(t, nil, err)
		assert.Equal(t, 200, resp.StatusCode)
	}
}

// TestJWKs performs a table test on the JWKs code.
func TestJwkFromServers(t *testing.T) {
	// Could add a test with an invalid JWKs endpoint.
	// Create a temporary directory to serve the JWKs from.
	tempDir, err := os.MkdirTemp("", "*")
	if err != nil {
		t.Errorf("Failed to create a temporary directory.\nError:%s\n", err.Error())
		t.FailNow()
	}
	defer func() {
		if err = os.RemoveAll(tempDir); err != nil {
			t.Errorf("Failed to remove temporary directory.\nError:%s\n", err.Error())
			t.FailNow()
		}
	}()

	// Create the JWKs file path.
	jwksFile := filepath.Join(tempDir, "jwks.json")
	jwksFile2 := filepath.Join(tempDir, "jwks2.json")

	// Write the empty JWKs.
	if err = os.WriteFile(jwksFile, []byte(defaultKeySet), 0600); err != nil {
		t.Errorf("Failed to write JWKs file to temporary directory.\nError:%s\n", err.Error())
		t.FailNow()
	}

	// Write the empty JWKs 2.
	if err = os.WriteFile(jwksFile2, []byte(defaultKeySet), 0600); err != nil {
		t.Errorf("Failed to write JWKs file to temporary directory.\nError:%s\n", err.Error())
		t.FailNow()
	}

	// Create the HTTP test server.
	server := httptest.NewServer(http.FileServer(http.Dir(tempDir)))
	defer server.Close()

	// Iterate through the test cases.
	for _, test := range append(rsa, ecdsa...) {
		// Arrange
		app := fiber.New()

		app.Use(jwtware.New(jwtware.Config{
			JWKSetURLs: []string{server.URL + "/jwks.json", server.URL + "/jwks2.json"},
		}))

		app.Get("/ok", func(c fiber.Ctx) error {
			return c.SendString("OK")
		})

		req := httptest.NewRequest("GET", "/ok", nil)
		req.Header.Add("Authorization", "Bearer "+test.Token)

		// Act
		resp, err := app.Test(req)

		// Assert
		assert.Equal(t, nil, err)
		assert.Equal(t, 200, resp.StatusCode)
	}
}

func TestCustomKeyfunc(t *testing.T) {
	t.Parallel()

	defer func() {
		// Assert
		if err := recover(); err != nil {
			t.Fatalf("Middleware should not panic")
		}
	}()

	test := hamac[0]
	// Arrange
	app := fiber.New()

	app.Use(jwtware.New(jwtware.Config{
		KeyFunc: customKeyfunc(),
	}))

	app.Get("/ok", func(c fiber.Ctx) error {
		return c.SendString("OK")
	})

	req := httptest.NewRequest("GET", "/ok", nil)
	req.Header.Add("Authorization", "Bearer "+test.Token)

	// Act
	resp, err := app.Test(req)

	// Assert
	assert.Equal(t, nil, err)
	assert.Equal(t, 200, resp.StatusCode)
}

func TestMultiKeys(t *testing.T) {
	t.Parallel()

	defer func() {
		// Assert
		if err := recover(); err != nil {
			t.Fatalf("Middleware should not panic")
		}
	}()

	signMethod := jwt.SigningMethodHS512

	keys := map[string]jwtware.SigningKey{
		"1": {
			JWTAlg: signMethod.Name,
			Key:    []byte("aaa"),
		},
		"2": {
			JWTAlg: signMethod.Name,
			Key:    []byte("bbb"),
		},
	}

	testTokens := make(map[string]string)
	for kid, key := range keys {
		token := jwt.New(signMethod)
		token.Header["kid"] = kid
		tokenStr, err := token.SignedString(key.Key)
		if err != nil {
			t.Error(err)
			return
		}
		testTokens[kid] = tokenStr
	}

	// Arrange
	app := fiber.New()

	app.Use(jwtware.New(jwtware.Config{
		SigningKeys: keys,
	}))

	app.Get("/ok", func(c fiber.Ctx) error {
		return c.SendString("OK")
	})

	for _, tokenStr := range testTokens {
		req := httptest.NewRequest("GET", "/ok", nil)
		req.Header.Add("Authorization", "Bearer "+tokenStr)

		// Act
		resp, err := app.Test(req)

		// Assert
		assert.Equal(t, nil, err)
		assert.Equal(t, 200, resp.StatusCode)
	}
}

// Configured keys keep their JWTAlg and their precedence when JWKSetURLs is set too.
func TestMultiKeysWithJWKSetURLs(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"keys":[` +
			`{"kty":"oct","kid":"remote","k":"cmVtb3RlLXNlY3JldA"},` +
			`{"kty":"oct","kid":"both","k":"cmVtb3RlLXNlY3JldA"}]}`))
	}))
	defer server.Close()

	sign := func(method jwt.SigningMethod, kid, secret string) string {
		token := jwt.New(method)
		token.Header["kid"] = kid
		tokenStr, err := token.SignedString([]byte(secret))
		assert.Equal(t, nil, err)
		return tokenStr
	}

	tests := []struct {
		name       string
		token      string
		status     int
		remoteOnly bool
	}{
		{name: "pinned algorithm", token: sign(jwt.SigningMethodHS512, "local", "aaa"), status: 200},
		{name: "other algorithm", token: sign(jwt.SigningMethodHS256, "local", "aaa"), status: 401},
		{name: "configured key of a published kid", token: sign(jwt.SigningMethodHS512, "both", "aaa"), status: 200},
		{name: "published key of a configured kid", token: sign(jwt.SigningMethodHS512, "both", "remote-secret"), status: 401},
		{name: "published key", token: sign(jwt.SigningMethodHS256, "remote", "remote-secret"), status: 200, remoteOnly: true},
		{name: "unknown kid", token: sign(jwt.SigningMethodHS512, "unknown", "aaa"), status: 401},
	}

	for _, urls := range [][]string{nil, {server.URL}} {
		// Arrange
		app := fiber.New()

		app.Use(jwtware.New(jwtware.Config{
			SigningKeys: map[string]jwtware.SigningKey{
				"local": {JWTAlg: jwtware.HS512, Key: []byte("aaa")},
				"both":  {JWTAlg: jwtware.HS512, Key: []byte("aaa")},
			},
			JWKSetURLs: urls,
		}))

		app.Get("/ok", func(c fiber.Ctx) error {
			return c.SendString("OK")
		})

		for _, test := range tests {
			if test.remoteOnly && urls == nil {
				continue
			}
			req := httptest.NewRequest("GET", "/ok", nil)
			req.Header.Add("Authorization", "Bearer "+test.token)

			// Act
			resp, err := app.Test(req)

			// Assert
			assert.Equal(t, nil, err)
			assert.Equal(t, test.status, resp.StatusCode, "%s, JWKSetURLs: %v", test.name, urls)
		}
	}
}

// TestJWKSetFailureHidesTheURL covers credentials in a JWK Set URL. The errors of
// net/http repeat it, and so does a server that redirects to a broken address.
// It is not parallel, as it redirects the standard logger.
func TestJWKSetFailureHidesTheURL(t *testing.T) {
	var logged bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&logged)

	var failing atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failing.Load() && r.URL.RawQuery != "" {
			w.Header().Set(fiber.HeaderLocation, "http://%zz"+r.RequestURI)
			w.WriteHeader(http.StatusFound)
			return
		}
		_, _ = io.WriteString(w, `{"keys":[]}`)
	}))
	defer server.Close()
	withSecret := strings.Replace(server.URL, "://", "://user:secret@", 1) + "/jwks?token=secret"

	app := protectedApp(jwtware.Config{JWKSetURLs: []string{server.URL, withSecret}})
	failing.Store(true)
	doGet(t, app, "Bearer "+signWith(t, jwt.MapClaims{}, map[string]any{"kid": "unknown"}))

	messages := []string{logged.String()}
	for _, url := range []string{withSecret, "user:secret@example.com", "http://user:secret/@example.com"} {
		func() {
			defer func() { messages = append(messages, fmt.Sprint(recover())) }()
			jwtware.New(jwtware.Config{JWKSetURLs: []string{server.URL, url}})
		}()
	}
	for _, message := range messages {
		assert.Contains(t, message, "JWKSetURLs[1]")
		assert.NotContains(t, message, "secret")
	}
	assert.Contains(t, messages[0], "failed to parse Location header")
}

// TestJWKSetMaxAge covers a set whose first refresh fails, next to one that is fine.
func TestJWKSetMaxAge(t *testing.T) {
	t.Parallel()

	key := base64.RawURLEncoding.EncodeToString([]byte(defaultSigningKey))
	for maxAge, status := range map[time.Duration]int{0: fiber.StatusOK, 1: fiber.StatusUnauthorized, -1: fiber.StatusOK} {
		var failing atomic.Bool
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if failing.Load() && r.URL.Path == "/first" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = io.WriteString(w, `{"keys":[{"kty":"oct","kid":"`+r.URL.Path+`","k":"`+key+`"}]}`)
		}))
		app := protectedApp(jwtware.Config{
			JWKSetURLs:   []string{server.URL + "/first", server.URL + "/second"},
			JWKSetMaxAge: maxAge,
		})
		get := func(kid string) int {
			return doGet(t, app, "Bearer "+signWith(t, jwt.MapClaims{}, map[string]any{"kid": kid})).StatusCode
		}

		failing.Store(true)
		assert.Equal(t, fiber.StatusOK, get("/second"), "not in the first set, which is refreshed")
		assert.Equal(t, status, get("/first"), "JWKSetMaxAge: %d", maxAge)
		server.Close()
	}
}

func customKeyfunc() jwt.Keyfunc {
	return func(t *jwt.Token) (interface{}, error) {
		// Always check the signing method
		if t.Method.Alg() != jwtware.HS256 {
			return nil, fmt.Errorf("Unexpected jwt signing method=%v", t.Header["alg"])
		}

		return []byte(defaultSigningKey), nil
	}
}

func TestFromContext(t *testing.T) {
	t.Parallel()

	defer func() {
		// Assert
		if err := recover(); err != nil {
			t.Fatalf("Middleware should not panic")
		}
	}()

	for _, test := range hamac {
		// Arrange
		app := fiber.New()

		app.Use(jwtware.New(jwtware.Config{
			SigningKey: jwtware.SigningKey{
				JWTAlg: test.SigningMethod,
				Key:    []byte(defaultSigningKey),
			},
		}))

		app.Get("/ok", func(c fiber.Ctx) error {
			token := jwtware.FromContext(c)
			if token == nil {
				return c.SendStatus(fiber.StatusUnauthorized)
			}
			return c.SendString("OK")
		})

		req := httptest.NewRequest("GET", "/ok", nil)
		req.Header.Add("Authorization", "Bearer "+test.Token)

		// Act
		resp, err := app.Test(req)

		// Assert
		assert.NoError(t, err)
		assert.Equal(t, 200, resp.StatusCode)
	}
}

func TestCustomErrorHandler(t *testing.T) {
	t.Parallel()

	// Arrange
	app := fiber.New()

	customErrorCalled := false
	app.Use(jwtware.New(jwtware.Config{
		SigningKey: jwtware.SigningKey{Key: []byte(defaultSigningKey)},
		ErrorHandler: func(c fiber.Ctx, err error) error {
			customErrorCalled = true
			return c.Status(fiber.StatusTeapot).SendString("Custom Error: " + err.Error())
		},
	}))

	app.Get("/protected", func(c fiber.Ctx) error {
		return c.SendString("OK")
	})

	req := httptest.NewRequest("GET", "/protected", nil)
	req.Header.Add("Authorization", "Bearer invalid.token.here")

	// Act
	resp, err := app.Test(req)

	// Assert
	assert.NoError(t, err)
	assert.Equal(t, fiber.StatusTeapot, resp.StatusCode)
	b, _ := io.ReadAll(resp.Body)
	assert.Contains(t, string(b), "Custom Error:")
	assert.True(t, customErrorCalled)
}

func TestCustomSuccessHandler(t *testing.T) {
	t.Parallel()

	// Arrange
	app := fiber.New()

	customSuccessCalled := false
	app.Use(jwtware.New(jwtware.Config{
		SigningKey: jwtware.SigningKey{Key: []byte(defaultSigningKey)},
		SuccessHandler: func(c fiber.Ctx) error {
			customSuccessCalled = true
			c.Locals("custom", "success")
			return c.Next()
		},
	}))

	app.Get("/protected", func(c fiber.Ctx) error {
		if c.Locals("custom") == "success" {
			return c.SendString("Custom Success Handler Worked")
		}
		return c.SendString("OK")
	})

	req := httptest.NewRequest("GET", "/protected", nil)
	req.Header.Add("Authorization", "Bearer "+hamac[0].Token)

	// Act
	resp, err := app.Test(req)

	// Assert
	assert.NoError(t, err)
	assert.Equal(t, 200, resp.StatusCode)
	b, _ := io.ReadAll(resp.Body)
	assert.Equal(t, "Custom Success Handler Worked", string(b))
	assert.True(t, customSuccessCalled)
}

func TestNextFunction(t *testing.T) {
	t.Parallel()

	// Arrange
	app := fiber.New()

	app.Use(jwtware.New(jwtware.Config{
		SigningKey: jwtware.SigningKey{Key: []byte(defaultSigningKey)},
		Next: func(c fiber.Ctx) bool {
			return c.Get("Skip-JWT") == "true"
		},
	}))

	app.Get("/protected", func(c fiber.Ctx) error {
		return c.SendString("Should not reach here")
	})

	app.Get("/skipped", func(c fiber.Ctx) error {
		return c.SendString("Skipped JWT")
	})

	// Test skipping JWT
	req := httptest.NewRequest("GET", "/skipped", nil)
	req.Header.Add("Skip-JWT", "true")
	resp, err := app.Test(req)
	assert.NoError(t, err)
	assert.Equal(t, 200, resp.StatusCode)
	body, _ := io.ReadAll(resp.Body)
	assert.Equal(t, "Skipped JWT", string(body))

	// Test not skipping JWT (should fail without token)
	req2 := httptest.NewRequest("GET", "/protected", nil)
	resp2, err2 := app.Test(req2)
	assert.NoError(t, err2)
	assert.Equal(t, 400, resp2.StatusCode)
}

func TestInvalidSigningKey(t *testing.T) {
	t.Parallel()

	assert.Panics(t, func() {
		app := fiber.New()
		app.Use(jwtware.New(jwtware.Config{
			SigningKey: jwtware.SigningKey{Key: nil}, // Invalid key
		}))
	}, "Middleware should panic on invalid signing key")
}

func TestFromContextWithoutToken(t *testing.T) {
	t.Parallel()

	// Arrange
	app := fiber.New()

	app.Get("/no-jwt", func(c fiber.Ctx) error {
		token := jwtware.FromContext(c)
		if token == nil {
			return c.SendString("No token as expected")
		}
		return c.SendString("Unexpected token")
	})

	req := httptest.NewRequest("GET", "/no-jwt", nil)

	// Act
	resp, err := app.Test(req)

	// Assert
	assert.NoError(t, err)
	assert.Equal(t, 200, resp.StatusCode)
}

func TestMalformedToken(t *testing.T) {
	t.Parallel()

	// Arrange
	app := fiber.New()

	app.Use(jwtware.New(jwtware.Config{
		SigningKey: jwtware.SigningKey{Key: []byte(defaultSigningKey)},
	}))

	app.Get("/protected", func(c fiber.Ctx) error {
		return c.SendString("OK")
	})

	req := httptest.NewRequest("GET", "/protected", nil)
	req.Header.Add("Authorization", "Bearer not.a.jwt.token")

	// Act
	resp, err := app.Test(req)

	// Assert
	assert.NoError(t, err)
	assert.Equal(t, 401, resp.StatusCode)
}

func TestTokenProcessorFuncError(t *testing.T) {
	t.Parallel()

	// Arrange
	app := fiber.New()

	app.Use(jwtware.New(jwtware.Config{
		SigningKey: jwtware.SigningKey{Key: []byte(defaultSigningKey)},
		TokenProcessorFunc: func(token string) (string, error) {
			return "", fiber.NewError(fiber.StatusBadRequest, "Token processing failed")
		},
	}))

	app.Get("/protected", func(c fiber.Ctx) error {
		return c.SendString("OK")
	})

	req := httptest.NewRequest("GET", "/protected", nil)
	req.Header.Add("Authorization", "Bearer "+hamac[0].Token)

	// Act
	resp, err := app.Test(req)

	// Assert
	assert.NoError(t, err)
	assert.Equal(t, 400, resp.StatusCode)
}

func TestFromContext_PassLocalsToContext(t *testing.T) {
	t.Parallel()

	app := fiber.New(fiber.Config{PassLocalsToContext: true})

	app.Use(jwtware.New(jwtware.Config{
		SigningKey: jwtware.SigningKey{Key: []byte(defaultSigningKey)},
	}))

	app.Get("/ok", func(c fiber.Ctx) error {
		tokenFromCtx := jwtware.FromContext(c)
		tokenFromStdCtx := jwtware.FromContext(c.Context())
		if tokenFromCtx == nil || tokenFromStdCtx == nil {
			return c.SendStatus(fiber.StatusUnauthorized)
		}
		return c.SendStatus(fiber.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/ok", nil)
	req.Header.Add("Authorization", "Bearer "+hamac[0].Token)

	resp, err := app.Test(req)
	assert.NoError(t, err)
	assert.Equal(t, fiber.StatusOK, resp.StatusCode)
}

func TestParserOptionsWithoutClaimsValidationSuccess(t *testing.T) {
	t.Parallel()
	// Arrange
	app := fiber.New()

	app.Use(jwtware.New(jwtware.Config{
		SigningKey: jwtware.SigningKey{Key: []byte(defaultSigningKey)},
		ParserOptions: []jwt.ParserOption{
			jwt.WithoutClaimsValidation(),
		},
	}))

	app.Get("/ok", func(c fiber.Ctx) error {
		return c.SendString("OK")
	})

	req := httptest.NewRequest("GET", "/ok", nil)
	req.Header.Add("Authorization", "Bearer "+expiredToken.Token)
	// Act
	resp, err := app.Test(req)

	// Assert
	assert.NoError(t, err)
	assert.Equal(t, 200, resp.StatusCode)
}

func TestParserOptions(t *testing.T) {
	t.Parallel()
	// Arrange
	app := fiber.New()

	app.Use(jwtware.New(jwtware.Config{
		SigningKey: jwtware.SigningKey{Key: []byte(defaultSigningKey)},
	}))

	app.Get("/ok", func(c fiber.Ctx) error {
		return c.SendString("OK")
	})

	req := httptest.NewRequest("GET", "/ok", nil)
	req.Header.Add("Authorization", "Bearer "+expiredToken.Token)
	// Act
	resp, err := app.Test(req)

	// Assert
	assert.NoError(t, err)
	assert.Equal(t, 401, resp.StatusCode)
}

// TestConcurrentRequests exercises the parser and the claims factory that the
// middleware builds once and then shares between requests.
func TestConcurrentRequests(t *testing.T) {
	t.Parallel()

	app := fiber.New()
	app.Use(jwtware.New(jwtware.Config{
		SigningKey: jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
		Claims:     &customClaims{},
	}))
	app.Get("/ok", func(c fiber.Ctx) error {
		claims, ok := jwtware.FromContext(c).Claims.(*customClaims)
		if !ok || claims.Name != "John Doe" {
			return c.SendStatus(fiber.StatusInternalServerError)
		}
		return c.SendString("OK")
	})

	handler := app.Handler()

	const workers, requests = 8, 50
	statuses := make([][]int, workers)

	var wg sync.WaitGroup
	for worker := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()

			statuses[worker] = make([]int, requests)
			for i := range requests {
				fctx := &fasthttp.RequestCtx{}
				fctx.Request.Header.SetMethod(fiber.MethodGet)
				fctx.Request.SetRequestURI("/ok")
				fctx.Request.Header.Set(fiber.HeaderAuthorization, "Bearer "+hamac[0].Token)

				handler(fctx)
				statuses[worker][i] = fctx.Response.StatusCode()
			}
		}()
	}
	wg.Wait()

	for _, worker := range statuses {
		for _, status := range worker {
			assert.Equal(t, fiber.StatusOK, status)
		}
	}
}
