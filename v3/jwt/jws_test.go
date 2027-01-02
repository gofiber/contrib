package jwtware_test

import (
	stdecdsa "crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	stdrsa "crypto/rsa"
	"crypto/sha512"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"

	jwtware "github.com/gofiber/contrib/v3/jwt"
)

// signRaw signs a header and a payload exactly as given.
func signRaw(tb testing.TB, method jwt.SigningMethod, key any, header, payload string) string {
	tb.Helper()

	text := base64.RawURLEncoding.EncodeToString([]byte(header)) + "." +
		base64.RawURLEncoding.EncodeToString([]byte(payload))
	sig, err := method.Sign(text, key)
	require.NoError(tb, err)
	return text + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// TestTokenJSONIsValidated covers RFC 7519 Section 7.2 steps 4 and 10 and
// RFC 7515 Section 10.12: the header and the claims set have to be UTF-8, and
// the claims set one complete JSON object with nothing after it. By RFC 7519
// Section 4 a claim such as "Exp" is unknown and never read as "exp".
func TestTokenJSONIsValidated(t *testing.T) {
	t.Parallel()

	const header = `{"alg":"HS256"}`
	for _, tc := range []struct {
		name, header, payload string
		claims                jwt.Claims
		options               []jwt.ParserOption
		status                int
	}{
		{name: "object", header: header, payload: " {\"name\":\"é\"}\n", status: fiber.StatusOK},
		{name: "null claims", header: header, payload: `null`, status: fiber.StatusUnauthorized},
		{name: "claims not UTF-8", header: header, payload: "{\"name\":\"\xff\"}", status: fiber.StatusUnauthorized},
		{name: "header not UTF-8", header: "{\"alg\":\"HS256\",\"x\":\"\xff\"}", payload: `{}`, status: fiber.StatusUnauthorized},
		{
			name: "data after the claims", header: header, payload: `{"name":"a"}ABCD`,
			options: []jwt.ParserOption{jwt.WithJSONNumber()}, status: fiber.StatusUnauthorized,
		},
		{name: "unknown claim", header: header, payload: `{"Exp":1}`, status: fiber.StatusOK},
		{
			name: "unknown claim over a known one", header: header, payload: `{"exp":1,"Exp":9999999999}`,
			claims: &customClaims{}, status: fiber.StatusUnauthorized,
		},
		{name: "unknown claim a struct has a field for", header: header, payload: `{"ſub":"a"}`, claims: &customClaims{}, status: fiber.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			app := protectedApp(jwtware.Config{
				SigningKey:    jwtware.SigningKey{JWTAlg: jwtware.HS256, Key: []byte(defaultSigningKey)},
				Claims:        tc.claims,
				ParserOptions: tc.options,
			})
			token := signRaw(t, jwt.SigningMethodHS256, []byte(defaultSigningKey), tc.header, tc.payload)
			resp := doGet(t, app, "Bearer "+token)
			require.Equal(t, tc.status, resp.StatusCode)
			if tc.status != fiber.StatusOK {
				require.Contains(t, resp.Header.Get(fiber.HeaderWWWAuthenticate), "The access token is malformed")
			}
		})
	}
}

// TestUndersizedKeys covers RFC 7518 Sections 3.2, 3.3 and 3.5: an HMAC key is
// at least as long as the hash output, and an RSA key has at least 2048 bits.
func TestUndersizedKeys(t *testing.T) {
	t.Parallel()

	small, err := stdrsa.GenerateKey(rand.Reader, 1024)
	require.NoError(t, err)
	large, err := stdrsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	for _, tc := range []struct {
		method   jwt.SigningMethod
		sign     any
		verify   any
		status   int
		unpinned bool // too small for the other algorithms of its kind as well
	}{
		{method: jwt.SigningMethodHS256, sign: make([]byte, 31), verify: make([]byte, 31), status: 401, unpinned: true},
		{method: jwt.SigningMethodHS256, sign: make([]byte, 32), verify: make([]byte, 32), status: 200},
		{method: jwt.SigningMethodHS384, sign: make([]byte, 47), verify: make([]byte, 47), status: 401},
		{method: jwt.SigningMethodHS384, sign: make([]byte, 48), verify: make([]byte, 48), status: 200},
		{method: jwt.SigningMethodHS512, sign: make([]byte, 63), verify: make([]byte, 63), status: 401},
		{method: jwt.SigningMethodHS512, sign: make([]byte, 64), verify: make([]byte, 64), status: 200},
		{method: jwt.SigningMethodRS256, sign: small, verify: &small.PublicKey, status: 401, unpinned: true},
		{method: jwt.SigningMethodRS256, sign: large, verify: &large.PublicKey, status: 200},
		{method: jwt.SigningMethodPS256, sign: small, verify: &small.PublicKey, status: 401, unpinned: true},
		{method: jwt.SigningMethodRS256, sign: large, verify: &stdrsa.PublicKey{}, status: 401, unpinned: true},
		{method: jwt.SigningMethodRS256, sign: large, verify: (*stdrsa.PublicKey)(nil), status: 401, unpinned: true},
	} {
		alg := tc.method.Alg()
		token := "Bearer " + signRaw(t, tc.method, tc.sign, `{"alg":"`+alg+`","kid":"k"}`, `{}`)

		// A key that only turns up with a request, as one from a JWK Set does.
		app := protectedApp(jwtware.Config{KeyFunc: func(*jwt.Token) (any, error) { return tc.verify, nil }})
		require.Equal(t, tc.status, doGet(t, app, token).StatusCode, alg)

		for _, key := range []jwtware.SigningKey{{JWTAlg: alg, Key: tc.verify}, {Key: tc.verify}} {
			for _, cfg := range []jwtware.Config{
				{SigningKey: key},
				{SigningKeys: map[string]jwtware.SigningKey{"k": key}},
			} {
				if tc.unpinned || (tc.status == 401 && key.JWTAlg != "") {
					require.Panics(t, func() { jwtware.New(cfg) }, alg)
					continue
				}
				require.Equal(t, tc.status, doGet(t, protectedApp(cfg), token).StatusCode, alg)
			}
		}
	}

	require.Panics(t, func() {
		jwtware.New(jwtware.Config{SigningKey: jwtware.SigningKey{Key: jwt.VerificationKeySet{
			Keys: []jwt.VerificationKey{&large.PublicKey, &small.PublicKey},
		}}})
	})

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"keys":[{"kty":"oct","kid":"k","k":"c2VjcmV0"}]}`)
	}))
	defer server.Close()
	token := signRaw(t, jwt.SigningMethodHS256, []byte("secret"), `{"alg":"HS256","kid":"k"}`, `{}`)
	app := protectedApp(jwtware.Config{JWKSetURLs: []string{server.URL}})
	require.Equal(t, fiber.StatusUnauthorized, doGet(t, app, "Bearer "+token).StatusCode)
}

// TestPSSSaltLength covers RFC 7518 Section 3.5: the salt is as long as the hash.
func TestPSSSaltLength(t *testing.T) {
	t.Parallel()

	key, err := stdrsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	app := protectedApp(jwtware.Config{SigningKey: jwtware.SigningKey{JWTAlg: jwtware.PS256, Key: &key.PublicKey}})
	for salt, status := range map[int]int{32: fiber.StatusOK, 20: fiber.StatusUnauthorized, stdrsa.PSSSaltLengthAuto: fiber.StatusUnauthorized} {
		method := *jwt.SigningMethodPS256
		method.Options = &stdrsa.PSSOptions{SaltLength: salt}
		token := signRaw(t, &method, key, `{"alg":"PS256"}`, `{}`)
		require.Equal(t, status, doGet(t, app, "Bearer "+token).StatusCode, "salt length %d", salt)
	}
}

// TestECDSACurveMatchesAlgorithm covers RFC 7518 Section 3.4: ES512 is ECDSA
// using P-521, so a signature made with a P-256 key is not one.
func TestECDSACurveMatchesAlgorithm(t *testing.T) {
	t.Parallel()

	small, err := stdecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	right, err := stdecdsa.GenerateKey(elliptic.P521(), rand.Reader)
	require.NoError(t, err)

	// The jwt package refuses to sign this, so it is put together by hand.
	text := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"ES512"}`)) + "." +
		base64.RawURLEncoding.EncodeToString([]byte(`{}`))
	digest := sha512.Sum512([]byte(text))
	r, s, err := stdecdsa.Sign(rand.Reader, small, digest[:])
	require.NoError(t, err)
	sig := make([]byte, 132)
	r.FillBytes(sig[:66])
	s.FillBytes(sig[66:])
	mismatched := "Bearer " + text + "." + base64.RawURLEncoding.EncodeToString(sig)

	app := protectedApp(jwtware.Config{SigningKey: jwtware.SigningKey{JWTAlg: jwtware.ES512, Key: &small.PublicKey}})
	require.Equal(t, fiber.StatusUnauthorized, doGet(t, app, mismatched).StatusCode)

	// Another curve of the same size is not the right one either.
	other := *elliptic.P256().Params()
	other.Name = "other"
	app = protectedApp(jwtware.Config{SigningKey: jwtware.SigningKey{Key: &stdecdsa.PublicKey{Curve: &other, X: small.X, Y: small.Y}}})
	es256 := signRaw(t, jwt.SigningMethodES256, small, `{"alg":"ES256"}`, `{}`)
	require.Equal(t, fiber.StatusUnauthorized, doGet(t, app, "Bearer "+es256).StatusCode)

	// In a key set only the keys that are not on the curve, or no keys at all, are left out.
	app = protectedApp(jwtware.Config{SigningKey: jwtware.SigningKey{Key: jwt.VerificationKeySet{
		Keys: []jwt.VerificationKey{
			&small.PublicKey, &stdecdsa.PublicKey{Curve: elliptic.P521()}, &stdecdsa.PublicKey{}, (*stdecdsa.PublicKey)(nil), &right.PublicKey,
		},
	}}})
	require.Equal(t, fiber.StatusUnauthorized, doGet(t, app, mismatched).StatusCode)
	valid := signRaw(t, jwt.SigningMethodES512, right, `{"alg":"ES512"}`, `{}`)
	require.Equal(t, fiber.StatusOK, doGet(t, app, "Bearer "+valid).StatusCode)
}

// TestJWKSetMembers covers RFC 8037 Section 3.2, whose key agreement subtypes
// must not be used for signing, and RFC 7517 Sections 4 and 5, by which a member
// that is not understood is ignored, and so is a key that cannot be used.
func TestJWKSetMembers(t *testing.T) {
	t.Parallel()

	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	token := "Bearer " + signRaw(t, jwt.SigningMethodEdDSA, private, `{"alg":"EdDSA","kid":"k"}`, `{}`)

	for _, tc := range []struct {
		name, members, beside string // beside is another entry of the set, after the key
		status                int
	}{
		{name: "signature subtype", members: `"crv":"Ed25519","alg":null`, status: fiber.StatusOK},
		{name: "key agreement subtype", members: `"crv":"X25519"`, status: fiber.StatusUnauthorized},
		{name: "no subtype", members: `"use":"sig"`, status: fiber.StatusUnauthorized},
		{name: "unknown Alg", members: `"crv":"Ed25519","Alg":"private"`, status: fiber.StatusOK},
		{name: "unknown number out of range", members: `"crv":"Ed25519","ext":1e400`, status: fiber.StatusOK},
		{name: "unknown Use beside use", members: `"crv":"Ed25519","use":"enc","Use":"sig"`, status: fiber.StatusUnauthorized},
		{name: "use of another type", members: `"crv":"Ed25519","use":1`, status: fiber.StatusUnauthorized},
		{name: "member of another key type", members: `"crv":"Ed25519","n":1`, status: fiber.StatusOK},
		{name: "entry that is no key", members: `"crv":"Ed25519"`, beside: `,"x"`, status: fiber.StatusOK},
		{
			name: "encryption key with the same kid", members: `"crv":"Ed25519"`,
			beside: `,{"kty":"oct","kid":"k","use":"enc","k":"AAAA"}`, status: fiber.StatusOK,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			set := `{"keys":[{"kty":"OKP","kid":"k","x":"` +
				base64.RawURLEncoding.EncodeToString(public) + `",` + tc.members + `}` + tc.beside + `]}`
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, set)
			}))
			defer server.Close()

			app := protectedApp(jwtware.Config{JWKSetURLs: []string{server.URL}})
			require.Equal(t, tc.status, doGet(t, app, token).StatusCode)
		})
	}

	// Without a "keys" array of objects it is no JWK Set, and not an empty one either.
	for _, body := range []string{`{"Keys":[]}`, `{"keys":[null]}`} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, body)
		}))
		defer server.Close()
		require.Panics(t, func() { jwtware.New(jwtware.Config{JWKSetURLs: []string{server.URL}}) }, body)
	}
}
