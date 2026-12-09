package pasetoware

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"aidanwoods.dev/go-paseto"
	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
)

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

		token, err := CreateTokenWithVersion([]byte(symmetricKey), testMessage, durationTest, PurposeLocal, Version4)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set(fiber.HeaderAuthorization, "Bearer "+token)
		resp, err := app.Test(req)
		require.NoError(t, err)
		require.Equal(t, fiber.StatusOK, resp.StatusCode)
	})

	t.Run("Expired v4 local token returns 401", func(t *testing.T) {
		app := fiber.New()
		app.Use(New(Config{
			SymmetricKey: []byte(symmetricKey),
			Version:      Version4,
		}))

		token, err := CreateTokenWithVersion([]byte(symmetricKey), testMessage, -time.Minute, PurposeLocal, Version4)
		require.NoError(t, err)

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
		app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })

		goodToken, err := CreateTokenWithVersion([]byte(symmetricKey), testMessage, durationTest, PurposeLocal, Version4, implicit)
		require.NoError(t, err)

		reqGood := httptest.NewRequest(http.MethodGet, "/", nil)
		reqGood.Header.Set(fiber.HeaderAuthorization, "Bearer "+goodToken)
		respGood, err := app.Test(reqGood)
		require.NoError(t, err)
		require.Equal(t, fiber.StatusOK, respGood.StatusCode)

		badToken, err := CreateTokenWithVersion([]byte(symmetricKey), testMessage, durationTest, PurposeLocal, Version4, []byte("other"))
		require.NoError(t, err)

		reqBad := httptest.NewRequest(http.MethodGet, "/", nil)
		reqBad.Header.Set(fiber.HeaderAuthorization, "Bearer "+badToken)
		respBad, err := app.Test(reqBad)
		require.NoError(t, err)
		require.Equal(t, fiber.StatusBadRequest, respBad.StatusCode)
	})

	t.Run("v2 token rejected when Version4 configured", func(t *testing.T) {
		app := fiber.New()
		app.Use(New(Config{
			SymmetricKey: []byte(symmetricKey),
			Version:      Version4,
		}))

		v2Token, err := CreateToken([]byte(symmetricKey), testMessage, durationTest, PurposeLocal)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set(fiber.HeaderAuthorization, "Bearer "+v2Token)
		resp, err := app.Test(req)
		require.NoError(t, err)
		require.Equal(t, fiber.StatusBadRequest, resp.StatusCode)
	})
}

func Test_PASETO_V4_PublicToken(t *testing.T) {
	privKey := getPrivateKey()
	pubKey := privKey.Public().(ed25519.PublicKey)

	app := fiber.New()
	app.Use(New(Config{
		PublicKey: pubKey,
		Version:   Version4,
	}))
	app.Get("/", func(c fiber.Ctx) error {
		return c.SendString(FromContext(c).(string))
	})

	token, err := CreateTokenWithVersion(privKey, testMessage, durationTest, PurposePublic, Version4)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(fiber.HeaderAuthorization, "Bearer "+token)
	resp, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, fiber.StatusOK, resp.StatusCode)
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

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set(fiber.HeaderAuthorization, "Bearer "+token)
		resp, err := app.Test(req)
		require.NoError(t, err)
		require.Equal(t, fiber.StatusOK, resp.StatusCode)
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

		token, err := CreateTokenWithVersion(pkcs8Priv, testMessage, durationTest, PurposePublic, Version3)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set(fiber.HeaderAuthorization, "Bearer "+token)
		resp, err := app.Test(req)
		require.NoError(t, err)
		require.Equal(t, fiber.StatusOK, resp.StatusCode)
	})

	t.Run("Valid v3 public token with paseto.V3AsymmetricPublicKey", func(t *testing.T) {
		sk := paseto.NewV3AsymmetricSecretKey()
		pk := sk.Public()

		app := fiber.New()
		app.Use(New(Config{
			PublicKey: pk,
			Version:   Version3,
		}))
		app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })

		token, err := CreateTokenWithVersion(sk.ExportBytes(), testMessage, durationTest, PurposePublic, Version3)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set(fiber.HeaderAuthorization, "Bearer "+token)
		resp, err := app.Test(req)
		require.NoError(t, err)
		require.Equal(t, fiber.StatusOK, resp.StatusCode)
	})
	t.Run("Non-P-384 PKCS#8 key returns error without panicking", func(t *testing.T) {
		p521Priv, err := ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
		require.NoError(t, err)
		pkcs8Priv, err := x509.MarshalPKCS8PrivateKey(p521Priv)
		require.NoError(t, err)

		require.NotPanics(t, func() {
			_, err = CreateTokenWithVersion(pkcs8Priv, testMessage, durationTest, PurposePublic, Version3)
		})
		require.Error(t, err)
	})

	t.Run("Zero 48-byte raw key returns error without panicking", func(t *testing.T) {
		var err error
		require.NotPanics(t, func() {
			_, err = CreateTokenWithVersion(make([]byte, 48), testMessage, durationTest, PurposePublic, Version3)
		})
		require.Error(t, err)
	})
	t.Run("Ed25519 PKCS#8 key returns error instead of raw P-384 fallback", func(t *testing.T) {
		_, edPriv, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)
		pkcs8Priv, err := x509.MarshalPKCS8PrivateKey(edPriv)
		require.NoError(t, err)

		_, err = CreateTokenWithVersion(pkcs8Priv, testMessage, durationTest, PurposePublic, Version3)
		require.Error(t, err)
	})
}

func Test_Config_UnsupportedVersion(t *testing.T) {
	require.Panics(t, func() {
		configDefault(Config{
			SymmetricKey: []byte(symmetricKey),
			Version:      Version(99),
		})
	})
}
