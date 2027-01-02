package pasetoware

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"aidanwoods.dev/go-paseto"
	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
)

func readResponseBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return string(body)
}

func Test_PASETO_VersionNumbers(t *testing.T) {
	require.Equal(t, Version(2), Version2)
	require.Equal(t, Version(3), Version3)
	require.Equal(t, Version(4), Version4)

	t.Run("Zero-value Version defaults to Version2", func(t *testing.T) {
		cfg := configDefault(Config{SymmetricKey: []byte(symmetricKey)})
		require.Equal(t, Version2, cfg.Version)
	})

	t.Run("Explicit Version(2) selects v2 and accepts v2.local token", func(t *testing.T) {
		app := fiber.New()
		app.Use(New(Config{
			SymmetricKey: []byte(symmetricKey),
			Version:      Version(2),
		}))
		app.Get("/", func(c fiber.Ctx) error {
			return c.SendString(FromContext(c).(string))
		})

		token, err := CreateToken([]byte(symmetricKey), testMessage, durationTest, PurposeLocal)
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(token, "v2.local."), "expected v2.local. prefix, got %q", token)

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set(fiber.HeaderAuthorization, "Bearer "+token)
		resp, err := app.Test(req)
		require.NoError(t, err)
		require.Equal(t, fiber.StatusOK, resp.StatusCode)
		require.Equal(t, testMessage, readResponseBody(t, resp))
	})
}

func Test_PASETO_V4_LocalToken(t *testing.T) {
	t.Run("Valid v4 local token", func(t *testing.T) {
		app := fiber.New()
		app.Use(New(Config{
			SymmetricKey: []byte(symmetricKey),
			Version:      Version4,
		}))
		app.Get("/", func(c fiber.Ctx) error {
			return c.SendString(FromContext(c).(string))
		})

		token, err := CreateTokenWithVersion([]byte(symmetricKey), testMessage, durationTest, PurposeLocal, Version4, nil)
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(token, "v4.local."), "expected v4.local. prefix, got %q", token)

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set(fiber.HeaderAuthorization, "Bearer "+token)
		resp, err := app.Test(req)
		require.NoError(t, err)
		require.Equal(t, fiber.StatusOK, resp.StatusCode)
		require.Equal(t, testMessage, readResponseBody(t, resp))
	})

	t.Run("Expired v4 local token returns 401", func(t *testing.T) {
		app := fiber.New()
		app.Use(New(Config{
			SymmetricKey: []byte(symmetricKey),
			Version:      Version4,
		}))

		token, err := CreateTokenWithVersion([]byte(symmetricKey), testMessage, -time.Minute, PurposeLocal, Version4, nil)
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(token, "v4.local."))

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set(fiber.HeaderAuthorization, "Bearer "+token)
		resp, err := app.Test(req)
		require.NoError(t, err)
		require.Equal(t, fiber.StatusUnauthorized, resp.StatusCode)
	})

	t.Run("v4 local token with implicit assertion", func(t *testing.T) {
		implicit := []byte("tenant-42")
		app := fiber.New()
		app.Use(New(Config{
			SymmetricKey: []byte(symmetricKey),
			Version:      Version4,
			Implicit:     implicit,
		}))
		app.Get("/", func(c fiber.Ctx) error {
			return c.SendString(FromContext(c).(string))
		})

		goodToken, err := CreateTokenWithVersion([]byte(symmetricKey), testMessage, durationTest, PurposeLocal, Version4, implicit)
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(goodToken, "v4.local."))

		reqGood := httptest.NewRequest(http.MethodGet, "/", nil)
		reqGood.Header.Set(fiber.HeaderAuthorization, "Bearer "+goodToken)
		respGood, err := app.Test(reqGood)
		require.NoError(t, err)
		require.Equal(t, fiber.StatusOK, respGood.StatusCode)
		require.Equal(t, testMessage, readResponseBody(t, respGood))

		badToken, err := CreateTokenWithVersion([]byte(symmetricKey), testMessage, durationTest, PurposeLocal, Version4, []byte("other"))
		require.NoError(t, err)

		reqBad := httptest.NewRequest(http.MethodGet, "/", nil)
		reqBad.Header.Set(fiber.HeaderAuthorization, "Bearer "+badToken)
		respBad, err := app.Test(reqBad)
		require.NoError(t, err)
		require.Equal(t, fiber.StatusUnauthorized, respBad.StatusCode)
	})

	t.Run("v2 token rejected when Version4 configured", func(t *testing.T) {
		app := fiber.New()
		app.Use(New(Config{
			SymmetricKey: []byte(symmetricKey),
			Version:      Version4,
		}))

		v2Token, err := CreateToken([]byte(symmetricKey), testMessage, durationTest, PurposeLocal)
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(v2Token, "v2.local."))

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set(fiber.HeaderAuthorization, "Bearer "+v2Token)
		resp, err := app.Test(req)
		require.NoError(t, err)
		require.Equal(t, fiber.StatusUnauthorized, resp.StatusCode)
	})
}

func Test_PASETO_V4_PublicToken(t *testing.T) {
	privKey := getPrivateKey()
	pubKey := privKey.Public().(ed25519.PublicKey)

	t.Run("Valid v4 public token", func(t *testing.T) {
		app := fiber.New()
		app.Use(New(Config{
			PublicKey: pubKey,
			Version:   Version4,
		}))
		app.Get("/", func(c fiber.Ctx) error {
			return c.SendString(FromContext(c).(string))
		})

		token, err := CreateTokenWithVersion(privKey, testMessage, durationTest, PurposePublic, Version4, nil)
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(token, "v4.public."), "expected v4.public. prefix, got %q", token)

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set(fiber.HeaderAuthorization, "Bearer "+token)
		resp, err := app.Test(req)
		require.NoError(t, err)
		require.Equal(t, fiber.StatusOK, resp.StatusCode)
		require.Equal(t, testMessage, readResponseBody(t, resp))
	})

	t.Run("Valid v4 public token with implicit assertion", func(t *testing.T) {
		implicit := []byte("v4-public-context")
		app := fiber.New()
		app.Use(New(Config{
			PublicKey: pubKey,
			Version:   Version4,
			Implicit:  implicit,
		}))
		app.Get("/", func(c fiber.Ctx) error {
			return c.SendString(FromContext(c).(string))
		})

		goodToken, err := CreateTokenWithVersion(privKey, testMessage, durationTest, PurposePublic, Version4, implicit)
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(goodToken, "v4.public."))

		reqGood := httptest.NewRequest(http.MethodGet, "/", nil)
		reqGood.Header.Set(fiber.HeaderAuthorization, "Bearer "+goodToken)
		respGood, err := app.Test(reqGood)
		require.NoError(t, err)
		require.Equal(t, fiber.StatusOK, respGood.StatusCode)
		require.Equal(t, testMessage, readResponseBody(t, respGood))

		badToken, err := CreateTokenWithVersion(privKey, testMessage, durationTest, PurposePublic, Version4, []byte("wrong-context"))
		require.NoError(t, err)

		reqBad := httptest.NewRequest(http.MethodGet, "/", nil)
		reqBad.Header.Set(fiber.HeaderAuthorization, "Bearer "+badToken)
		respBad, err := app.Test(reqBad)
		require.NoError(t, err)
		require.Equal(t, fiber.StatusUnauthorized, respBad.StatusCode)
	})
}

func Test_PASETO_V3_LocalAndPublicTokens(t *testing.T) {
	t.Run("Valid v3 local token with implicit assertion", func(t *testing.T) {
		implicit := []byte("v3-context")
		app := fiber.New()
		app.Use(New(Config{
			SymmetricKey: []byte(symmetricKey),
			Version:      Version3,
			Implicit:     implicit,
		}))
		app.Get("/", func(c fiber.Ctx) error {
			return c.SendString(FromContext(c).(string))
		})

		token, err := CreateTokenWithVersion([]byte(symmetricKey), testMessage, durationTest, PurposeLocal, Version3, implicit)
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(token, "v3.local."), "expected v3.local. prefix, got %q", token)

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set(fiber.HeaderAuthorization, "Bearer "+token)
		resp, err := app.Test(req)
		require.NoError(t, err)
		require.Equal(t, fiber.StatusOK, resp.StatusCode)
		require.Equal(t, testMessage, readResponseBody(t, resp))
	})

	t.Run("Valid v3 public token with ECDSA P-384 key", func(t *testing.T) {
		ecdsaPriv, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
		require.NoError(t, err)
		pkcs8Priv, err := x509.MarshalPKCS8PrivateKey(ecdsaPriv)
		require.NoError(t, err)

		app := fiber.New()
		app.Use(New(Config{
			PublicKey: &ecdsaPriv.PublicKey,
			Version:   Version3,
		}))
		app.Get("/", func(c fiber.Ctx) error {
			return c.SendString(FromContext(c).(string))
		})

		token, err := CreateTokenWithVersion(pkcs8Priv, testMessage, durationTest, PurposePublic, Version3, nil)
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(token, "v3.public."), "expected v3.public. prefix, got %q", token)

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set(fiber.HeaderAuthorization, "Bearer "+token)
		resp, err := app.Test(req)
		require.NoError(t, err)
		require.Equal(t, fiber.StatusOK, resp.StatusCode)
		require.Equal(t, testMessage, readResponseBody(t, resp))
	})

	t.Run("Valid v3 public token with paseto.V3AsymmetricPublicKey and implicit assertion", func(t *testing.T) {
		sk := paseto.NewV3AsymmetricSecretKey()
		pk := sk.Public()
		implicit := []byte("v3-public-context")

		app := fiber.New()
		app.Use(New(Config{
			PublicKey: pk,
			Version:   Version3,
			Implicit:  implicit,
		}))
		app.Get("/", func(c fiber.Ctx) error {
			return c.SendString(FromContext(c).(string))
		})

		goodToken, err := CreateTokenWithVersion(sk.ExportBytes(), testMessage, durationTest, PurposePublic, Version3, implicit)
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(goodToken, "v3.public."))

		reqGood := httptest.NewRequest(http.MethodGet, "/", nil)
		reqGood.Header.Set(fiber.HeaderAuthorization, "Bearer "+goodToken)
		respGood, err := app.Test(reqGood)
		require.NoError(t, err)
		require.Equal(t, fiber.StatusOK, respGood.StatusCode)
		require.Equal(t, testMessage, readResponseBody(t, respGood))

		badToken, err := CreateTokenWithVersion(sk.ExportBytes(), testMessage, durationTest, PurposePublic, Version3, []byte("wrong-context"))
		require.NoError(t, err)

		reqBad := httptest.NewRequest(http.MethodGet, "/", nil)
		reqBad.Header.Set(fiber.HeaderAuthorization, "Bearer "+badToken)
		respBad, err := app.Test(reqBad)
		require.NoError(t, err)
		require.Equal(t, fiber.StatusUnauthorized, respBad.StatusCode)
	})

	t.Run("Non-P-384 PKCS#8 key returns error without panicking", func(t *testing.T) {
		p521Priv, err := ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
		require.NoError(t, err)
		pkcs8Priv, err := x509.MarshalPKCS8PrivateKey(p521Priv)
		require.NoError(t, err)

		require.NotPanics(t, func() {
			_, err = CreateTokenWithVersion(pkcs8Priv, testMessage, durationTest, PurposePublic, Version3, nil)
		})
		require.Error(t, err)
	})

	t.Run("Zero 48-byte raw key returns error without panicking", func(t *testing.T) {
		var err error
		require.NotPanics(t, func() {
			_, err = CreateTokenWithVersion(make([]byte, 48), testMessage, durationTest, PurposePublic, Version3, nil)
		})
		require.Error(t, err)
	})

	t.Run("Ed25519 PKCS#8 key returns error instead of raw P-384 fallback", func(t *testing.T) {
		_, edPriv, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)
		pkcs8Priv, err := x509.MarshalPKCS8PrivateKey(edPriv)
		require.NoError(t, err)

		_, err = CreateTokenWithVersion(pkcs8Priv, testMessage, durationTest, PurposePublic, Version3, nil)
		require.Error(t, err)
	})
}

func Test_PASETO_V2_ImplicitRejected(t *testing.T) {
	t.Run("configDefault panics when Implicit is set with Version2", func(t *testing.T) {
		require.Panics(t, func() {
			configDefault(Config{
				SymmetricKey: []byte(symmetricKey),
				Version:      Version2,
				Implicit:     []byte("tenant-A"),
			})
		})
	})

	t.Run("CreateTokenWithVersion returns error when implicit is set with Version2", func(t *testing.T) {
		_, err := CreateTokenWithVersion([]byte(symmetricKey), testMessage, durationTest, PurposeLocal, Version2, []byte("tenant-A"))
		require.ErrorIs(t, err, ErrImplicitNotSupported)
	})
}

func Test_PASETO_InvalidUTF8Rejected(t *testing.T) {
	// JSON would turn the first name into the second, which is valid itself
	names := map[string]error{"Jos\xff": ErrInvalidUTF8, "Jos\ufffd": nil}
	for _, version := range []Version{Version2, Version3, Version4} {
		for name, want := range names {
			_, err := CreateTokenWithVersion([]byte(symmetricKey), name, durationTest, PurposeLocal, version, nil)
			require.ErrorIs(t, err, want)
		}
	}
}

func Test_Config_StartupPanics(t *testing.T) {
	t.Run("Unsupported version panics", func(t *testing.T) {
		require.Panics(t, func() {
			configDefault(Config{
				SymmetricKey: []byte(symmetricKey),
				Version:      Version(99),
			})
		})
	})

	t.Run("ed25519.PublicKey under Version3 panics", func(t *testing.T) {
		pubKey := getPrivateKey().Public().(ed25519.PublicKey)
		require.Panics(t, func() {
			configDefault(Config{
				PublicKey: pubKey,
				Version:   Version3,
			})
		})
	})

	t.Run("P-256 ECDSA public key under Version3 panics", func(t *testing.T) {
		p256Priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		require.Panics(t, func() {
			configDefault(Config{
				PublicKey: &p256Priv.PublicKey,
				Version:   Version3,
			})
		})
	})

	t.Run("ECDSA public key with nil coordinates panics with config error", func(t *testing.T) {
		want := "Fiber: PASETO middleware: invalid v3 public key: " + ErrUnsupportedPublicKey.Error()
		require.PanicsWithValue(t, want, func() {
			configDefault(Config{
				PublicKey: &ecdsa.PublicKey{Curve: elliptic.P384()},
				Version:   Version3,
			})
		})
		require.PanicsWithValue(t, want, func() {
			configDefault(Config{
				PublicKey: ecdsa.PublicKey{Curve: elliptic.P384()},
				Version:   Version3,
			})
		})
	})

	t.Run("Zero-value paseto.V3AsymmetricPublicKey panics", func(t *testing.T) {
		require.Panics(t, func() {
			configDefault(Config{
				PublicKey: paseto.V3AsymmetricPublicKey{},
				Version:   Version3,
			})
		})
	})

	t.Run("Malformed paseto.V3AsymmetricPublicKey with nil coordinates panics", func(t *testing.T) {
		malformedV3, err := paseto.NewV3AsymmetricPublicKeyFromBytes(make([]byte, 49))
		require.NoError(t, err)
		require.Panics(t, func() {
			configDefault(Config{
				PublicKey: malformedV3,
				Version:   Version3,
			})
		})
		require.Panics(t, func() {
			configDefault(Config{
				PublicKey: &malformedV3,
				Version:   Version3,
			})
		})
	})

	t.Run("Raw []byte PublicKey under Version4 panics", func(t *testing.T) {
		require.Panics(t, func() {
			configDefault(Config{
				PublicKey: make([]byte, 32),
				Version:   Version4,
			})
		})
	})

	t.Run("Zero-value paseto.V4AsymmetricPublicKey panics", func(t *testing.T) {
		require.Panics(t, func() {
			configDefault(Config{
				PublicKey: paseto.V4AsymmetricPublicKey{},
				Version:   Version4,
			})
		})
	})

	t.Run("Small-order Ed25519 key under Version4 panics", func(t *testing.T) {
		order8, err := hex.DecodeString("c7176a703d4dd84fba3c0b760d10670f2a2053fa2c39ccc64ec7fd7792ac037a")
		require.NoError(t, err)
		zeroEd := ed25519.PublicKey(make([]byte, ed25519.PublicKeySize))
		zeroV4, err := paseto.NewV4AsymmetricPublicKeyFromBytes(zeroEd)
		require.NoError(t, err)
		want := "Fiber: PASETO middleware: invalid v4 public key: small-order Ed25519 public key"
		for _, key := range []any{zeroEd, &zeroEd, ed25519.PublicKey(order8), zeroV4, &zeroV4} {
			require.PanicsWithValue(t, want, func() {
				configDefault(Config{PublicKey: key, Version: Version4})
			})
		}
	})
}
