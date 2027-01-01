package pasetoware

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/extractors"
)

const (
	testMessage    = "fiber with PASETO middleware!!"
	invalidToken   = "We are gophers!"
	durationTest   = 10 * time.Minute
	symmetricKey   = "go+fiber=love;FiberWithPASETO<3!"
	privateKeySeed = "e9c67fe2433aa4110caf029eba70df2c822cad226b6300ead3dcae443ac3810f"
)

type customPayload struct {
	Data           string        `json:"data"`
	ExpirationTime time.Duration `json:"expiration_time"`
	CreatedAt      time.Time     `json:"created_at"`
}

func createCustomToken(key []byte, dataInfo string, duration time.Duration, purpose TokenPurpose) (string, error) {
	if purpose == PurposeLocal {
		return pasetoObject.Encrypt(key, customPayload{
			Data:           dataInfo,
			ExpirationTime: duration,
			CreatedAt:      time.Now(),
		}, nil)
	}

	return pasetoObject.Sign(ed25519.PrivateKey(key), customPayload{
		Data:           dataInfo,
		ExpirationTime: duration,
		CreatedAt:      time.Now(),
	}, nil)
}

func generateTokenRequest(
	targetRoute string, tokenGenerator PayloadCreator, duration time.Duration, purpose TokenPurpose,
	schemes ...string,
) (*http.Request, error) {
	var token string
	var err error
	if purpose == PurposeLocal {
		token, err = tokenGenerator([]byte(symmetricKey), testMessage, duration, purpose)
	} else {
		seed, _ := hex.DecodeString(privateKeySeed)
		privateKey := ed25519.NewKeyFromSeed(seed)

		token, err = tokenGenerator(privateKey, testMessage, duration, purpose)
	}

	if err != nil {
		return nil, err
	}
	request := httptest.NewRequest("GET", targetRoute, nil)
	scheme := "Bearer"
	if len(schemes) > 0 && schemes[0] != "" {
		scheme = schemes[0]
	}
	request.Header.Set(fiber.HeaderAuthorization, scheme+" "+token)
	return request, nil
}

func getPrivateKey() ed25519.PrivateKey {
	seed, _ := hex.DecodeString(privateKeySeed)

	return ed25519.NewKeyFromSeed(seed)
}

func assertErrorHandler(t *testing.T, toAssert error) fiber.ErrorHandler {
	t.Helper()
	return func(ctx fiber.Ctx, err error) error {
		assert.Equal(t, toAssert, err)
		assert.Equal(t, true, errors.Is(err, toAssert))
		return defaultErrorHandler(ctx, err)
	}
}

func Test_PASETO_LocalToken_MissingToken(t *testing.T) {
	app := fiber.New()
	app.Use(New(Config{
		SymmetricKey: []byte(symmetricKey),
		ErrorHandler: assertErrorHandler(t, ErrMissingToken),
	}))
	request := httptest.NewRequest("GET", "/", nil)
	resp, err := app.Test(request)
	if err == nil {
		assert.Equal(t, fiber.StatusBadRequest, resp.StatusCode)
	}
}

func Test_PASETO_PublicToken_MissingToken(t *testing.T) {
	privateKey := getPrivateKey()

	app := fiber.New()
	app.Use(New(Config{
		PrivateKey:   privateKey,
		PublicKey:    privateKey.Public(),
		ErrorHandler: assertErrorHandler(t, ErrMissingToken),
	}))

	request := httptest.NewRequest("GET", "/", nil)
	resp, err := app.Test(request)

	assert.Equal(t, nil, err)

	assert.Equal(t, fiber.StatusBadRequest, resp.StatusCode)
}

func Test_PASETO_LocalToken_ErrDataUnmarshal(t *testing.T) {
	app := fiber.New()
	app.Use(New(Config{
		SymmetricKey: []byte(symmetricKey),
		ErrorHandler: assertErrorHandler(t, ErrDataUnmarshal),
	}))
	request, err := generateTokenRequest("/", createCustomToken, durationTest, PurposeLocal)
	if err == nil {
		var resp *http.Response
		resp, err = app.Test(request)
		assert.Equal(t, nil, err)
		assert.Equal(t, fiber.StatusUnauthorized, resp.StatusCode)
	}
}

func Test_PASETO_PublicToken_ErrDataUnmarshal(t *testing.T) {
	privateKey := getPrivateKey()

	app := fiber.New()
	app.Use(New(Config{
		PrivateKey: privateKey,
		PublicKey:  privateKey.Public(),
	}))

	request, err := generateTokenRequest("/", createCustomToken, durationTest, PurposePublic)

	assert.Equal(t, nil, err)

	var resp *http.Response
	resp, err = app.Test(request)
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusUnauthorized, resp.StatusCode)
}

func Test_PASETO_LocalToken_ErrTokenExpired(t *testing.T) {
	app := fiber.New()
	app.Use(New(Config{
		SymmetricKey: []byte(symmetricKey),
		ErrorHandler: assertErrorHandler(t, ErrExpiredToken),
	}))
	request, err := generateTokenRequest("/", CreateToken, time.Nanosecond*-10, PurposeLocal)
	if err == nil {
		var resp *http.Response
		resp, err = app.Test(request)
		assert.Equal(t, nil, err)
		assert.Equal(t, fiber.StatusUnauthorized, resp.StatusCode)
	}
}

func Test_PASETO_PublicToken_ErrTokenExpired(t *testing.T) {
	privateKey := getPrivateKey()

	app := fiber.New()
	app.Use(New(Config{
		PrivateKey:   privateKey,
		PublicKey:    privateKey.Public(),
		ErrorHandler: assertErrorHandler(t, ErrExpiredToken),
	}))

	request, err := generateTokenRequest("/", CreateToken, time.Nanosecond*-10, PurposePublic)

	assert.Equal(t, nil, err)

	var resp *http.Response
	resp, err = app.Test(request)
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusUnauthorized, resp.StatusCode)
}

func Test_PASETO_LocalToken_Next(t *testing.T) {
	app := fiber.New()
	app.Use(New(Config{
		SymmetricKey: []byte(symmetricKey),
		Next: func(_ fiber.Ctx) bool {
			return true
		},
	}))

	request := httptest.NewRequest("GET", "/", nil)
	request.Header.Set(fiber.HeaderAuthorization, "Bearer "+invalidToken)
	resp, err := app.Test(request)
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusNotFound, resp.StatusCode)
}

func Test_PASETO_PublicToken_Next(t *testing.T) {
	privateKey := getPrivateKey()

	app := fiber.New()
	app.Use(New(Config{
		PrivateKey: privateKey,
		PublicKey:  privateKey.Public(),
		Next: func(_ fiber.Ctx) bool {
			return true
		},
	}))

	request := httptest.NewRequest("GET", "/", nil)
	request.Header.Set(fiber.HeaderAuthorization, "Bearer "+invalidToken)
	resp, err := app.Test(request)

	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusNotFound, resp.StatusCode)
}

func Test_PASETO_LocalTokenDecrypt(t *testing.T) {
	app := fiber.New()
	app.Use(New(Config{
		SymmetricKey: []byte(symmetricKey),
	}))
	app.Get("/", func(ctx fiber.Ctx) error {
		assert.Equal(t, testMessage, FromContext(ctx))
		return nil
	})
	request, err := generateTokenRequest("/", CreateToken, durationTest, PurposeLocal)
	if err == nil {
		var resp *http.Response
		resp, err = app.Test(request)
		assert.Equal(t, nil, err)
		assert.Equal(t, fiber.StatusOK, resp.StatusCode)
	}
}

func Test_PASETO_PublicTokenVerify(t *testing.T) {
	seed, _ := hex.DecodeString(privateKeySeed)
	privateKey := ed25519.NewKeyFromSeed(seed)

	app := fiber.New()
	app.Use(New(Config{
		PrivateKey: privateKey,
		PublicKey:  privateKey.Public(),
	}))
	app.Get("/", func(ctx fiber.Ctx) error {
		assert.Equal(t, testMessage, FromContext(ctx))
		return nil
	})
	request, err := generateTokenRequest("/", CreateToken, durationTest, PurposePublic)
	assert.Equal(t, nil, err)

	var resp *http.Response
	resp, err = app.Test(request)
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusOK, resp.StatusCode)
}

func Test_PASETO_LocalToken_IncorrectBearerToken(t *testing.T) {
	app := fiber.New()
	app.Use(New(Config{
		SymmetricKey: []byte(symmetricKey),
		Extractor:    extractors.FromAuthHeader("Gopher"),
	}))
	request := httptest.NewRequest("GET", "/", nil)
	request.Header.Set(fiber.HeaderAuthorization, "Bearer "+invalidToken)
	resp, err := app.Test(request)
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusBadRequest, resp.StatusCode)
}

func Test_PASETO_PublicToken_IncorrectBearerToken(t *testing.T) {
	privateKey := getPrivateKey()

	app := fiber.New()
	app.Use(New(Config{
		PrivateKey: privateKey,
		PublicKey:  privateKey.Public(),
		Extractor:  extractors.FromAuthHeader("Gopher"),
	}))

	request := httptest.NewRequest("GET", "/", nil)
	request.Header.Set(fiber.HeaderAuthorization, "Bearer "+invalidToken)
	resp, err := app.Test(request)

	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusBadRequest, resp.StatusCode)
}

func Test_PASETO_LocalToken_InvalidToken(t *testing.T) {
	app := fiber.New()
	app.Use(New(Config{
		SymmetricKey: []byte(symmetricKey),
	}))
	request := httptest.NewRequest("GET", "/", nil)
	request.Header.Set(fiber.HeaderAuthorization, "Bearer "+invalidToken)
	resp, err := app.Test(request)
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusBadRequest, resp.StatusCode)
}

func Test_PASETO_PublicToken_InvalidToken(t *testing.T) {
	privateKey := getPrivateKey()

	app := fiber.New()
	app.Use(New(Config{
		PrivateKey: privateKey,
		PublicKey:  privateKey.Public(),
	}))

	request := httptest.NewRequest("GET", "/", nil)
	request.Header.Set(fiber.HeaderAuthorization, "Bearer "+invalidToken)
	resp, err := app.Test(request)

	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusBadRequest, resp.StatusCode)
}

func Test_PASETO_LocalToken_CustomValidate(t *testing.T) {
	app := fiber.New()
	app.Use(New(Config{
		SymmetricKey: []byte(symmetricKey),
		Validate: func(data []byte) (interface{}, error) {
			var payload customPayload
			if err := json.Unmarshal(data, &payload); err != nil {
				return nil, ErrDataUnmarshal
			}

			if time.Now().After(payload.CreatedAt.Add(payload.ExpirationTime)) {
				return nil, ErrExpiredToken
			}
			return payload.Data, nil
		},
	}))

	app.Get("/", func(ctx fiber.Ctx) error {
		assert.Equal(t, testMessage, FromContext(ctx))
		return nil
	})

	token, _ := pasetoObject.Encrypt([]byte(symmetricKey), customPayload{
		Data:           testMessage,
		ExpirationTime: 10 * time.Minute,
		CreatedAt:      time.Now(),
	}, nil)
	request := httptest.NewRequest("GET", "/", nil)
	request.Header.Set(fiber.HeaderAuthorization, "Bearer "+token)
	resp, err := app.Test(request)
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusOK, resp.StatusCode)
}

func Test_PASETO_PublicToken_CustomValidate(t *testing.T) {
	privateKey := getPrivateKey()

	app := fiber.New()
	app.Use(New(Config{
		PrivateKey: privateKey,
		PublicKey:  privateKey.Public(),
		Validate: func(data []byte) (interface{}, error) {
			var payload customPayload
			if err := json.Unmarshal(data, &payload); err != nil {
				return nil, ErrDataUnmarshal
			}

			if time.Now().After(payload.CreatedAt.Add(payload.ExpirationTime)) {
				return nil, ErrExpiredToken
			}
			return payload.Data, nil
		},
	}))

	app.Get("/", func(ctx fiber.Ctx) error {
		assert.Equal(t, testMessage, FromContext(ctx))
		return nil
	})

	token, _ := pasetoObject.Sign(privateKey, customPayload{
		Data:           testMessage,
		ExpirationTime: 10 * time.Minute,
		CreatedAt:      time.Now(),
	}, nil)

	request := httptest.NewRequest("GET", "/", nil)
	request.Header.Set(fiber.HeaderAuthorization, "Bearer "+token)
	resp, err := app.Test(request)

	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusOK, resp.StatusCode)
}

// readmePayload and readmeValidate mirror the "SymmetricKey + Custom Validator
// callback" example in README.md. The middleware checks no time claims before
// calling a custom Validate, so the validator has to check the expiry itself.
type readmePayload struct {
	ExpiresAt time.Time `json:"expiresAt"`
	Name      string    `json:"name"`
}

func readmeValidate(decrypted []byte) (any, error) {
	var payload readmePayload
	if err := json.Unmarshal(decrypted, &payload); err != nil {
		return nil, ErrDataUnmarshal
	}
	if time.Now().After(payload.ExpiresAt) {
		return nil, ErrExpiredToken
	}
	return payload, nil
}

func Test_PASETO_CustomValidate_Expiry(t *testing.T) {
	key := []byte(symmetricKey)
	readmeToken := func(expiresIn time.Duration) func() (string, error) {
		return func() (string, error) {
			return pasetoObject.Encrypt(key, readmePayload{
				Name:      testMessage,
				ExpiresAt: time.Now().Add(expiresIn),
			}, nil)
		}
	}

	tests := []struct {
		name  string
		token func() (string, error)
		want  int
	}{
		{name: "valid", token: readmeToken(time.Hour), want: fiber.StatusOK},
		{name: "expired", token: readmeToken(-time.Hour), want: fiber.StatusUnauthorized},
		{
			name: "expired CreateToken payload without expiresAt",
			token: func() (string, error) {
				return CreateToken(key, testMessage, -time.Hour, PurposeLocal)
			},
			want: fiber.StatusUnauthorized,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := fiber.New()
			app.Use(New(Config{SymmetricKey: key, Validate: readmeValidate}))
			app.Get("/", func(ctx fiber.Ctx) error {
				payload, ok := FromContext(ctx).(readmePayload)
				assert.True(t, ok)
				return ctx.SendString(payload.Name)
			})

			token, err := tt.token()
			assert.NoError(t, err)
			request := httptest.NewRequest("GET", "/", nil)
			request.Header.Set(fiber.HeaderAuthorization, "Bearer "+token)
			resp, err := app.Test(request)
			assert.NoError(t, err)
			assert.Equal(t, tt.want, resp.StatusCode)
		})
	}
}

func Test_PASETO_CustomErrorHandler(t *testing.T) {
	app := fiber.New()

	customErrorCalled := false
	app.Use(New(Config{
		SymmetricKey: []byte(symmetricKey),
		ErrorHandler: func(ctx fiber.Ctx, err error) error {
			customErrorCalled = true
			return ctx.Status(fiber.StatusTeapot).SendString("Custom PASETO Error: " + err.Error())
		},
	}))

	app.Get("/protected", func(ctx fiber.Ctx) error {
		return ctx.SendString("OK")
	})

	request := httptest.NewRequest("GET", "/protected", nil)
	request.Header.Set(fiber.HeaderAuthorization, "Bearer "+invalidToken)
	resp, err := app.Test(request)

	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusTeapot, resp.StatusCode)
	assert.True(t, customErrorCalled)
}

func Test_PASETO_CustomSuccessHandler(t *testing.T) {
	app := fiber.New()

	customSuccessCalled := false
	app.Use(New(Config{
		SymmetricKey: []byte(symmetricKey),
		SuccessHandler: func(ctx fiber.Ctx) error {
			customSuccessCalled = true
			ctx.Locals("custom", "paseto-success")
			return ctx.Next()
		},
	}))

	app.Get("/protected", func(ctx fiber.Ctx) error {
		if ctx.Locals("custom") == "paseto-success" {
			return ctx.SendString("Custom Success Handler Worked")
		}
		return ctx.SendString("OK")
	})

	request, err := generateTokenRequest("/protected", CreateToken, durationTest, PurposeLocal)
	assert.Equal(t, nil, err)

	resp, err := app.Test(request)
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusOK, resp.StatusCode)
	assert.True(t, customSuccessCalled)
}

func Test_PASETO_InvalidSymmetricKey(t *testing.T) {
	defer func() {
		err := recover()
		assert.NotNil(t, err)
	}()

	app := fiber.New()
	app.Use(New(Config{
		SymmetricKey: []byte("invalid-key-length"), // Wrong length
	}))

	app.Get("/protected", func(ctx fiber.Ctx) error {
		return ctx.SendString("OK")
	})
}

func Test_PASETO_MissingPublicKey(t *testing.T) {
	defer func() {
		err := recover()
		assert.NotNil(t, err)
	}()

	privateKey := getPrivateKey()
	app := fiber.New()
	app.Use(New(Config{
		PrivateKey: privateKey,
		// Missing PublicKey
	}))

	app.Get("/protected", func(ctx fiber.Ctx) error {
		return ctx.SendString("OK")
	})
}

func Test_PASETO_MissingPrivateKey(t *testing.T) {
	defer func() {
		err := recover()
		assert.NotNil(t, err)
	}()

	app := fiber.New()
	app.Use(New(Config{
		PublicKey: getPrivateKey().Public(),
		// Missing PrivateKey
	}))

	app.Get("/protected", func(ctx fiber.Ctx) error {
		return ctx.SendString("OK")
	})
}

func Test_PASETO_BothKeysProvided(t *testing.T) {
	defer func() {
		err := recover()
		assert.NotNil(t, err)
	}()

	privateKey := getPrivateKey()
	app := fiber.New()
	app.Use(New(Config{
		SymmetricKey: []byte(symmetricKey),
		PrivateKey:   privateKey,
		PublicKey:    privateKey.Public(),
	}))

	app.Get("/protected", func(ctx fiber.Ctx) error {
		return ctx.SendString("OK")
	})
}

func Test_PASETO_FromContextWithoutToken(t *testing.T) {
	app := fiber.New()

	app.Get("/no-token", func(ctx fiber.Ctx) error {
		payload := FromContext(ctx)
		if payload == nil {
			return ctx.SendString("No payload as expected")
		}
		return ctx.SendString("Unexpected payload")
	})

	request := httptest.NewRequest("GET", "/no-token", nil)
	resp, err := app.Test(request)

	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusOK, resp.StatusCode)
}

func Test_PASETO_CustomValidateError(t *testing.T) {
	app := fiber.New()

	app.Use(New(Config{
		SymmetricKey: []byte(symmetricKey),
		Validate: func(data []byte) (interface{}, error) {
			return nil, fiber.NewError(fiber.StatusForbidden, "Custom validation failed")
		},
		ErrorHandler: func(ctx fiber.Ctx, err error) error {
			return ctx.Status(fiber.StatusForbidden).SendString("Validation failed")
		},
	}))

	app.Get("/protected", func(ctx fiber.Ctx) error {
		return ctx.SendString("OK")
	})

	request, err := generateTokenRequest("/protected", CreateToken, durationTest, PurposeLocal)
	assert.Equal(t, nil, err)

	resp, err := app.Test(request)
	assert.Equal(t, nil, err)
	assert.Equal(t, fiber.StatusForbidden, resp.StatusCode)
}

func Test_PASETO_FromContext_PassLocalsToContext(t *testing.T) {
	app := fiber.New(fiber.Config{PassLocalsToContext: true})

	app.Use(New(Config{SymmetricKey: []byte(symmetricKey)}))
	app.Get("/", func(ctx fiber.Ctx) error {
		payload := FromContext(ctx)
		payloadFromContext := FromContext(ctx.Context())
		if payload == nil || payloadFromContext == nil {
			return ctx.SendStatus(fiber.StatusUnauthorized)
		}
		return ctx.SendStatus(fiber.StatusOK)
	})

	request, err := generateTokenRequest("/", CreateToken, durationTest, PurposeLocal)
	assert.NoError(t, err)

	resp, err := app.Test(request)
	assert.NoError(t, err)
	assert.Equal(t, fiber.StatusOK, resp.StatusCode)
}

func Test_PASETO_CheckTimeClaims(t *testing.T) {
	key := []byte(symmetricKey)
	// acceptAll ignores the time claims, as a custom Validate often does.
	acceptAll := func(decrypted []byte) (any, error) {
		return string(decrypted), nil
	}
	claimsToken := func(claims map[string]string) func() (string, error) {
		return func() (string, error) {
			return pasetoObject.Encrypt(key, claims, nil)
		}
	}
	rfc3339 := func(d time.Duration) string {
		return time.Now().Add(d).UTC().Format(time.RFC3339)
	}

	tests := []struct {
		name  string
		check bool
		token func() (string, error)
		want  int
	}{
		{
			name:  "valid CreateToken token",
			check: true,
			token: func() (string, error) { return CreateToken(key, testMessage, time.Hour, PurposeLocal) },
			want:  fiber.StatusOK,
		},
		{
			name:  "expired CreateToken token",
			check: true,
			token: func() (string, error) { return CreateToken(key, testMessage, -time.Hour, PurposeLocal) },
			want:  fiber.StatusUnauthorized,
		},
		{
			name:  "expired token accepted when the option is off",
			check: false,
			token: func() (string, error) { return CreateToken(key, testMessage, -time.Hour, PurposeLocal) },
			want:  fiber.StatusOK,
		},
		{
			name:  "nbf in the future",
			check: true,
			token: claimsToken(map[string]string{"exp": rfc3339(2 * time.Hour), "nbf": rfc3339(time.Hour)}),
			want:  fiber.StatusUnauthorized,
		},
		{
			name:  "nbf in the past",
			check: true,
			token: claimsToken(map[string]string{"exp": rfc3339(time.Hour), "nbf": rfc3339(-time.Hour)}),
			want:  fiber.StatusOK,
		},
		{
			name:  "no time claims",
			check: true,
			token: claimsToken(map[string]string{"data": testMessage}),
			want:  fiber.StatusOK,
		},
		{
			name:  "malformed exp",
			check: true,
			token: claimsToken(map[string]string{"exp": "tomorrow"}),
			want:  fiber.StatusUnauthorized,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := fiber.New()
			app.Use(New(Config{SymmetricKey: key, Validate: acceptAll, CheckTimeClaims: tt.check}))
			app.Get("/", func(ctx fiber.Ctx) error {
				return ctx.SendStatus(fiber.StatusOK)
			})

			token, err := tt.token()
			assert.NoError(t, err)
			request := httptest.NewRequest("GET", "/", nil)
			request.Header.Set(fiber.HeaderAuthorization, "Bearer "+token)
			resp, err := app.Test(request)
			assert.NoError(t, err)
			assert.Equal(t, tt.want, resp.StatusCode)
			if tt.want == fiber.StatusUnauthorized {
				assert.Contains(t, resp.Header.Get(fiber.HeaderWWWAuthenticate), `error="invalid_token"`)
			}
		})
	}
}

func Test_checkTimeClaims(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name    string
		payload string
		want    error
	}{
		{name: "no claims", payload: `{"data":"x"}`, want: nil},
		{name: "exp ahead", payload: `{"exp":"2026-12-26T13:00:00Z"}`, want: nil},
		{name: "exp passed", payload: `{"exp":"2026-12-26T11:00:00Z"}`, want: ErrExpiredToken},
		{name: "exp now", payload: `{"exp":"2026-12-26T12:00:00Z"}`, want: ErrExpiredToken},
		{name: "exp with offset", payload: `{"exp":"2026-12-26T17:00:00+05:30"}`, want: ErrExpiredToken},
		{name: "nbf ahead", payload: `{"nbf":"2026-12-26T12:00:01Z"}`, want: ErrTokenNotYetValid},
		{name: "nbf now", payload: `{"nbf":"2026-12-26T12:00:00Z"}`, want: nil},
		{name: "malformed exp", payload: `{"exp":"soon"}`, want: ErrDataUnmarshal},
		{name: "malformed nbf", payload: `{"nbf":42}`, want: ErrDataUnmarshal},
		{name: "not an object", payload: `"just a string"`, want: ErrDataUnmarshal},
		{name: "null payload", payload: `null`, want: ErrDataUnmarshal},
		{name: "empty object", payload: `{}`, want: nil},
		{name: "null exp", payload: `{"exp":null}`, want: ErrDataUnmarshal},
		{name: "null nbf", payload: `{"nbf":null}`, want: ErrDataUnmarshal},
		{name: "other case does not replace exp", payload: `{"exp":"2026-12-26T11:00:00Z","EXP":"2026-12-26T13:00:00Z"}`, want: ErrExpiredToken},
		{name: "other case does not replace nbf", payload: `{"nbf":"2026-12-26T13:00:00Z","NBF":"2026-12-26T11:00:00Z"}`, want: ErrTokenNotYetValid},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkTimeClaims([]byte(tt.payload), now)
			if tt.want == nil {
				assert.NoError(t, err)
				return
			}
			assert.ErrorIs(t, err, tt.want)
		})
	}
}

// RFC 9110 Section 15.5.2 and RFC 6750 Section 3: a rejection carries a challenge.
func Test_PASETO_Challenge(t *testing.T) {
	const missing, invalid = `Bearer realm="Restricted"`, `Bearer realm="Restricted", error="invalid_token"`

	expired, err := CreateToken([]byte(symmetricKey), testMessage, -time.Hour, PurposeLocal)
	require.NoError(t, err)
	otherKey, err := CreateToken([]byte("another-symmetric-key-of-32-byte"), testMessage, time.Hour, PurposeLocal)
	require.NoError(t, err)

	returnError := func(fiber.Ctx, error) error { return fiber.ErrUnauthorized }
	chain := extractors.Chain(extractors.FromCookie("token"), extractors.FromAuthHeader("Token"))

	tests := []struct {
		name      string
		auth      string
		config    Config
		status    int
		challenge string
	}{
		{name: "missing", status: fiber.StatusBadRequest, challenge: missing},
		{name: "other scheme", auth: "Basic dXNlcjpwYXNz", status: fiber.StatusBadRequest, challenge: missing},
		{name: "expired", auth: "Bearer " + expired, status: fiber.StatusUnauthorized, challenge: invalid},
		{name: "wrong key", auth: "Bearer " + otherKey, status: fiber.StatusUnauthorized, challenge: invalid},
		{name: "not a token", auth: "Bearer abc", status: fiber.StatusUnauthorized, challenge: invalid},
		{
			name: "custom error handler", auth: "Bearer " + expired, config: Config{ErrorHandler: returnError},
			status: fiber.StatusUnauthorized, challenge: invalid,
		},
		{
			name: "custom scheme", config: Config{Extractor: chain},
			status: fiber.StatusBadRequest, challenge: `Token realm="Restricted"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.config.SymmetricKey = []byte(symmetricKey)
			app := fiber.New()
			app.Use(New(tt.config))

			req := httptest.NewRequest(fiber.MethodGet, "/", nil)
			if tt.auth != "" {
				req.Header.Set(fiber.HeaderAuthorization, tt.auth)
			}
			resp, err := app.Test(req)
			require.NoError(t, err)
			assert.Equal(t, tt.status, resp.StatusCode)
			assert.Equal(t, []string{tt.challenge}, resp.Header.Values(fiber.HeaderWWWAuthenticate))
		})
	}
}

func Test_PASETO_RefusalText(t *testing.T) {
	const fixed = "Invalid or expired PASETO"

	token, err := CreateTokenWithVersion([]byte(symmetricKey), testMessage, durationTest, PurposeLocal, Version4, nil)
	require.NoError(t, err)

	cause := errors.New("dial tcp 10.0.0.7:5432: connection refused")
	fail := func(err error) Config {
		return Config{Validate: func([]byte) (any, error) { return nil, err }}
	}
	sendError := func(_ fiber.Ctx, err error) error {
		return fiber.NewError(fiber.StatusUnauthorized, err.Error())
	}

	tests := []struct {
		name   string
		token  string
		config Config
		want   string
	}{
		{name: "wrong header", token: "<b>v4</b>.local.x", want: fixed},
		{name: "wrong header, custom handler", token: "<b>v4</b>.local.x", config: Config{ErrorHandler: sendError}, want: "incorrect token header"},
		{name: "error of Validate", token: token, config: fail(cause), want: fixed},
		{name: "known error with a cause", token: token, config: fail(fmt.Errorf("%w: %w", ErrExpiredToken, cause)), want: "token has expired"},
		{name: "fiber.Error", token: token, config: fail(fiber.NewError(fiber.StatusForbidden, "account disabled")), want: "account disabled"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.config.SymmetricKey = []byte(symmetricKey)
			tt.config.Version = Version4
			tt.config.Extractor = extractors.FromQuery("token")
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				c.Type("html") // the site's pages
				return c.Next()
			}, New(tt.config))

			resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/?token="+url.QueryEscape(tt.token), nil))
			require.NoError(t, err)
			assert.Equal(t, fiber.StatusUnauthorized, resp.StatusCode)
			assert.Equal(t, fiber.MIMETextPlainCharsetUTF8, resp.Header.Get(fiber.HeaderContentType))
			assert.Equal(t, tt.want, readResponseBody(t, resp))
		})
	}
}
