package jwtware

import (
	"encoding/json"
	"errors"
	"fmt"
)

// jwkMembers are the JWK members keyfunc reads.
var jwkMembers = [...]string{"alg", "crv", "e", "k", "kid", "kty", "n", "use", "x", "y"}

// understoodKeys reduces a JWK Set to what keyfunc may use of it.
//
// keyfunc matches member names without regard to case, so that a member such
// as "Use" replaces "use", while RFC 7517 Section 4 has a member that is not
// understood ignored. It also does not look at "crv" in an OKP key, although
// RFC 8037 Section 3.2 forbids signatures with X25519 and X448, and of two keys
// with the same "kid" it keeps the last, even one for encryption.
func understoodKeys(body []byte) (json.RawMessage, error) {
	var set map[string]json.RawMessage
	if err := json.Unmarshal(body, &set); err != nil {
		return nil, fmt.Errorf("parse JWK Set: %w", err)
	}
	var keys []json.RawMessage
	if raw, ok := set["keys"]; ok {
		if err := json.Unmarshal(raw, &keys); err != nil {
			return nil, fmt.Errorf("parse JWK Set: %w", err)
		}
	}

	understood := make([]map[string]string, 0, len(keys))
	isSet := keys != nil && len(keys) == 0
	for _, raw := range keys {
		var key map[string]json.RawMessage
		if json.Unmarshal(raw, &key) != nil || key == nil {
			continue // not an object
		}
		isSet = true
		if jwk, ok := understoodKey(key); ok {
			understood = append(understood, jwk)
		}
	}
	if !isSet {
		// Taken for an empty set, an error page would drop every key at a refresh.
		return nil, errors.New(`parse JWK Set: no "keys" array of objects`)
	}
	return json.Marshal(map[string]any{"keys": understood})
}

// understoodKey picks the members keyfunc reads. It reports false for what is no
// key for signatures, which RFC 7517 Section 5 says to ignore.
func understoodKey(key map[string]json.RawMessage) (map[string]string, bool) {
	jwk := make(map[string]string, len(jwkMembers))
	for _, name := range jwkMembers {
		value, ok := key[name]
		if !ok {
			continue
		}
		var text *string
		if json.Unmarshal(value, &text) != nil {
			if name == "alg" || name == "use" {
				return nil, false // leaving out a restriction would lift it
			}
			continue // keyfunc ignores a key without a member it needs
		}
		if text != nil {
			jwk[name] = *text
		}
	}
	forSignatures := jwk["use"] == "" || jwk["use"] == "sig"
	return jwk, forSignatures && (jwk["kty"] != "OKP" || jwk["crv"] == "Ed25519")
}
