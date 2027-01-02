package jwtware

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/golang-jwt/jwt/v5"
)

// tokenGuard wraps a key function with what github.com/golang-jwt/jwt leaves
// out: that a token is made of UTF-8 encoded JSON objects with names in the
// right case (RFC 7519), and that its key and salt are what RFC 7518 allows with
// the algorithm.
func tokenGuard(next jwt.Keyfunc) jwt.Keyfunc {
	return func(token *jwt.Token) (any, error) {
		if err := checkTokenJSON(token); err != nil {
			return nil, err
		}
		key, err := next(token)
		if err != nil {
			return nil, err
		}
		if method, ok := token.Method.(*jwt.SigningMethodRSAPSS); ok {
			// Its VerifyOptions take a salt of any length, RFC 7518 Section 3.5
			// only one as long as the hash.
			strict := *method
			strict.VerifyOptions = nil
			token.Method = &strict
		}
		return checkKey(token.Method, key)
	}
}

// segmentBuffers reuses the buffers checkTokenJSON decodes into.
var segmentBuffers = sync.Pool{New: func() any { return new([]byte) }}

// checkTokenJSON covers RFC 7519 Section 7.2 steps 4 and 10: header and claims
// set are UTF-8 encoded JSON objects. encoding/json replaces invalid UTF-8 and
// takes null for an object, and with jwt.WithJSONNumber the parser stops
// reading where the claims end, which RFC 7515 Section 10.12 forbids.
func checkTokenJSON(token *jwt.Token) error {
	header, rest, _ := strings.Cut(token.Raw, ".")
	payload, _, _ := strings.Cut(rest, ".")

	buf, _ := segmentBuffers.Get().(*[]byte)
	defer segmentBuffers.Put(buf)

	decoded, err := decodeSegment((*buf)[:0], header)
	if err != nil || !utf8.Valid(decoded) {
		return fmt.Errorf("%w: the header is not UTF-8 encoded JSON", jwt.ErrTokenMalformed)
	}
	decoded, err = decodeSegment(decoded[:0], payload)
	*buf = decoded
	if err != nil || !utf8.Valid(decoded) || !json.Valid(decoded) || !bytes.HasPrefix(bytes.TrimLeft(decoded, " \t\r\n"), []byte("{")) {
		return fmt.Errorf("%w: the claims set is not a UTF-8 encoded JSON object", jwt.ErrTokenMalformed)
	}
	if reflect.Indirect(reflect.ValueOf(token.Claims)).Kind() == reflect.Struct {
		return checkClaimNames(decoded)
	}
	return nil
}

// registeredClaims are the names of RFC 7519 Section 4.1.
var registeredClaims = [...]string{"iss", "sub", "aud", "exp", "nbf", "iat", "jti"}

// checkClaimNames refuses a claim such as "Exp". encoding/json stores it in the
// struct field for "exp", while RFC 7519 Section 4 has a claim that is not
// understood ignored.
func checkClaimNames(claimsSet []byte) error {
	var claims map[string]ignoredValue
	if err := json.Unmarshal(claimsSet, &claims); err != nil {
		return fmt.Errorf("%w: %w", jwt.ErrTokenMalformed, err)
	}
	for name := range claims {
		for _, registered := range registeredClaims {
			if name != registered && strings.EqualFold(name, registered) {
				return fmt.Errorf("%w: claim %q is not %q", jwt.ErrTokenMalformed, name, registered)
			}
		}
	}
	return nil
}

// ignoredValue takes any JSON value and keeps nothing of it.
type ignoredValue struct{}

func (*ignoredValue) UnmarshalJSON([]byte) error { return nil }

// decodeSegment appends a decoded segment to dst. The parser has already
// accepted it, so padding is only there if jwt.WithPaddingAllowed allows it.
func decodeSegment(dst []byte, segment string) ([]byte, error) {
	return base64.RawURLEncoding.AppendDecode(dst, []byte(strings.TrimRight(segment, "=")))
}

// checkKey refuses a key RFC 7518 does not allow with the algorithm. In a key
// set only that key is left out.
func checkKey(method jwt.SigningMethod, key any) (any, error) {
	unfit := func(key jwt.VerificationKey) bool {
		_, small := undersized(method.Alg(), key)
		return small || !onCurve(method.Alg(), key)
	}
	if set, ok := key.(jwt.VerificationKeySet); ok {
		if slices.ContainsFunc(set.Keys, unfit) {
			// Cloned because requests may share the set.
			set.Keys = slices.DeleteFunc(slices.Clone(set.Keys), unfit)
			return set, nil
		}
		return key, nil
	}
	if unfit(key) {
		return nil, fmt.Errorf("%w: the key is too small or on the wrong curve for %s", jwt.ErrInvalidKey, method.Alg())
	}
	return key, nil
}

// undersized reports whether RFC 7518 Sections 3.2, 3.3 and 3.5 require a
// larger key, and of how many bits. With no algorithm it goes by the least any
// of them requires.
func undersized(alg string, key any) (required int, small bool) {
	size := 0
	switch key := key.(type) {
	case []byte:
		size = len(key) * 8
		switch alg {
		case HS256, "":
			required = 256
		case HS384:
			required = 384
		case HS512:
			required = 512
		}
	case *rsa.PublicKey:
		required = 2048
		if key != nil && key.N != nil {
			size = key.N.BitLen()
		}
	}
	return required, size < required
}

// panicIfUndersized refuses a configured key that is too small to be used.
func panicIfUndersized(key SigningKey) {
	keys := []jwt.VerificationKey{key.Key}
	if set, ok := key.Key.(jwt.VerificationKeySet); ok {
		keys = set.Keys
	}
	for _, k := range keys {
		if bits, small := undersized(key.JWTAlg, k); small {
			panic(fmt.Sprintf("Fiber: JWT middleware configuration: SigningKey.Key is too small: RFC 7518 requires at least %d bits", bits))
		}
	}
}

// ecdsaCurves are the curves RFC 7518 Section 3.4 ties the algorithms to.
var ecdsaCurves = map[string]string{ES256: P256, ES384: P384, ES512: P521}

// onCurve reports whether an ECDSA key is complete and for the curve of the algorithm.
func onCurve(alg string, key any) bool {
	curve, ok := ecdsaCurves[alg]
	if !ok {
		return true
	}
	public, ok := key.(*ecdsa.PublicKey)
	if !ok {
		return true
	}
	if public == nil || public.Curve == nil || public.X == nil || public.Y == nil { //nolint:staticcheck // Verify panics without them
		return false
	}
	return public.Params().Name == curve
}
