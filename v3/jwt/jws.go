package jwtware

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/golang-jwt/jwt/v5"
)

// tokenGuard wraps a key function with the validation steps of RFC 7515 and
// RFC 7519 that github.com/golang-jwt/jwt leaves out.
func tokenGuard(next jwt.Keyfunc) jwt.Keyfunc {
	return func(token *jwt.Token) (any, error) {
		if err := checkTokenJSON(token.Raw); err != nil {
			return nil, err
		}
		key, err := next(token)
		if err != nil {
			return nil, err
		}
		return checkKey(token.Method, key)
	}
}

// segmentBuffers keeps the buffers checkTokenJSON decodes into off the heap.
var segmentBuffers = sync.Pool{New: func() any { return new([]byte) }}

// checkTokenJSON covers RFC 7519 Section 7.2 steps 4 and 10: header and claims
// set are UTF-8 encoded JSON objects. encoding/json replaces invalid UTF-8 and
// takes null for an object, and with jwt.WithJSONNumber the parser stops
// reading where the claims end, which RFC 7515 Section 10.12 forbids.
func checkTokenJSON(raw string) error {
	header, rest, _ := strings.Cut(raw, ".")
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
	return nil
}

// decodeSegment appends a decoded segment to dst. The parser has already
// accepted it, so padding is only there if jwt.WithPaddingAllowed allows it.
func decodeSegment(dst []byte, segment string) ([]byte, error) {
	return base64.RawURLEncoding.AppendDecode(dst, []byte(strings.TrimRight(segment, "=")))
}

// checkKey refuses a key RFC 7518 does not allow with the algorithm. In a key
// set only that key is left out.
func checkKey(method jwt.SigningMethod, key any) (any, error) {
	unfit := func(key jwt.VerificationKey) bool {
		return requiredKeySize(method.Alg(), key) > 0 || !onCurve(method, key)
	}
	if set, ok := key.(jwt.VerificationKeySet); ok {
		if slices.ContainsFunc(set.Keys, unfit) {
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

// requiredKeySize returns the size in bits RFC 7518 Sections 3.2, 3.3 and 3.5
// require of the key when it is smaller than that, and 0 when it is not. With
// no algorithm it goes by the least any of them requires.
func requiredKeySize(alg string, key any) int {
	var size, required int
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
		if key != nil && key.N != nil {
			size = key.N.BitLen()
		}
		switch alg {
		case RS256, RS384, RS512, PS256, PS384, PS512, "":
			required = 2048
		}
	}
	if size < required {
		return required
	}
	return 0
}

// requireKeySize panics when a configured key is too small to be used.
func requireKeySize(key SigningKey) {
	keys := []jwt.VerificationKey{key.Key}
	if set, ok := key.Key.(jwt.VerificationKeySet); ok {
		keys = set.Keys
	}
	for _, k := range keys {
		if bits := requiredKeySize(key.JWTAlg, k); bits > 0 {
			panic(fmt.Sprintf("Fiber: JWT middleware configuration: SigningKey.Key is too small: RFC 7518 requires at least %d bits", bits))
		}
	}
}

// onCurve reports whether an ECDSA key is on the curve RFC 7518 Section 3.4
// ties the algorithm to.
func onCurve(method jwt.SigningMethod, key any) bool {
	ecdsaMethod, ok := method.(*jwt.SigningMethodECDSA)
	if !ok {
		return true
	}
	public, ok := key.(*ecdsa.PublicKey)
	return !ok || (public != nil && public.Curve != nil && public.Curve.Params().BitSize == ecdsaMethod.CurveBits)
}

// jwkMembers are the JWK members keyfunc reads.
var jwkMembers = [...]string{"alg", "crv", "e", "k", "kid", "kty", "n", "use", "x", "y"}

// understoodKeys reduces a JWK Set to what keyfunc may use of it.
//
// keyfunc matches member names without regard to case, so that a member such
// as "Use" replaces "use", while RFC 7517 Section 4 has a member that is not
// understood ignored. It also does not look at "crv" in an OKP key, although
// RFC 8037 Section 3.2 forbids signatures with X25519 and X448.
func understoodKeys(body []byte) (json.RawMessage, error) {
	var set map[string]json.RawMessage
	if err := json.Unmarshal(body, &set); err != nil {
		return nil, fmt.Errorf("parse JWK Set: %w", err)
	}
	var keys []map[string]json.RawMessage
	if raw, ok := set["keys"]; ok {
		if err := json.Unmarshal(raw, &keys); err != nil {
			return nil, fmt.Errorf("parse JWK Set: %w", err)
		}
	}

	understood := make([]map[string]string, 0, len(keys))
	for _, key := range keys {
		if jwk, ok := understoodKey(key); ok {
			understood = append(understood, jwk)
		}
	}
	return json.Marshal(map[string]any{"keys": understood})
}

// understoodKey picks the members keyfunc reads. It reports false for a key
// that cannot be used, which RFC 7517 Section 5 says to ignore.
func understoodKey(key map[string]json.RawMessage) (map[string]string, bool) {
	jwk := make(map[string]string, len(jwkMembers))
	for _, name := range jwkMembers {
		raw, ok := key[name]
		if !ok {
			continue
		}
		var text *string
		if err := json.Unmarshal(raw, &text); err != nil {
			return nil, false
		}
		if text != nil {
			jwk[name] = *text
		}
	}
	return jwk, jwk["kty"] != "OKP" || jwk["crv"] == "Ed25519"
}
