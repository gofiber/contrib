package pasetoware

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"aidanwoods.dev/go-paseto"
	"filippo.io/edwards25519"
	o1eglpaseto "github.com/o1egl/paseto"
)

type TokenPurpose int

const (
	PurposeLocal TokenPurpose = iota
	PurposePublic
)

// Version identifies the PASETO protocol version.
type Version int

const (
	Version2 Version = 2
	Version3 Version = 3
	Version4 Version = 4
)

var (
	ErrExpiredToken         = errors.New("token has expired")
	ErrTokenNotYetValid     = errors.New("token is not valid yet")
	ErrMissingToken         = errors.New("missing PASETO token")
	ErrDataUnmarshal        = errors.New("can't unmarshal token data to Payload type")
	ErrUnsupportedPublicKey = errors.New("unsupported public key type for PASETO version")
	ErrUnsupportedVersion   = errors.New("unsupported PASETO version")
	ErrImplicitNotSupported = errors.New("implicit assertions are not supported in PASETO v2")
	ErrInvalidUTF8          = errors.New("token data is not valid UTF-8")
	pasetoObject            = o1eglpaseto.NewV2()
)

// PayloadValidator Function that receives the decrypted payload and returns an interface and an error
// that's a result of validation logic
type PayloadValidator func(decrypted []byte) (any, error)

// PayloadCreator Signature of a function that generates a payload token
type PayloadCreator func(key []byte, dataInfo string, duration time.Duration, purpose TokenPurpose) (string, error)

// Public helper functions

// CreateToken Create a new v2 Token Payload that will be stored in PASETO.
// It returns ErrInvalidUTF8 if dataInfo is not valid UTF-8.
func CreateToken(key []byte, dataInfo string, duration time.Duration, purpose TokenPurpose) (string, error) {
	return CreateTokenWithVersion(key, dataInfo, duration, purpose, Version2, nil)
}

// CreateTokenWithVersion creates a new Token Payload for the specified PASETO version (Version2, Version3, or Version4).
// For Version3 PurposePublic, key may be raw P-384 scalar bytes (48 bytes) or PKCS#8 DER-encoded ECDSA private key bytes.
// For Version2, implicit must be empty or nil.
// It returns ErrInvalidUTF8 if dataInfo is not valid UTF-8.
func CreateTokenWithVersion(key []byte, dataInfo string, duration time.Duration, purpose TokenPurpose, version Version, implicit []byte) (string, error) {
	switch version {
	case Version2, Version3, Version4:
	default:
		return "", ErrUnsupportedVersion
	}

	if version == Version2 && len(implicit) > 0 {
		return "", ErrImplicitNotSupported
	}

	payload, err := NewPayload(dataInfo, duration)
	if err != nil {
		return "", err
	}

	if version == Version2 {
		switch purpose {
		case PurposeLocal:
			return pasetoObject.Encrypt(key, payload, nil)
		case PurposePublic:
			return pasetoObject.Sign(ed25519.PrivateKey(key), payload, nil)
		default:
			return pasetoObject.Encrypt(key, payload, nil)
		}
	}

	claimsJSON, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	tok, err := paseto.NewTokenFromClaimsJSON(claimsJSON, nil)
	if err != nil {
		return "", err
	}

	switch version {
	case Version3:
		if purpose == PurposePublic {
			sk, err := parseV3SecretKey(key)
			if err != nil {
				return "", err
			}
			return tok.V3Sign(sk, implicit), nil
		}
		symKey, err := paseto.V3SymmetricKeyFromBytes(key)
		if err != nil {
			return "", err
		}
		return tok.V3Encrypt(symKey, implicit), nil
	case Version4:
		if purpose == PurposePublic {
			sk, err := paseto.NewV4AsymmetricSecretKeyFromBytes(key)
			if err != nil {
				return "", err
			}
			return tok.V4Sign(sk, implicit), nil
		}
		symKey, err := paseto.V4SymmetricKeyFromBytes(key)
		if err != nil {
			return "", err
		}
		return tok.V4Encrypt(symKey, implicit), nil
	default:
		return "", ErrUnsupportedVersion
	}
}

func parseV3SecretKey(key []byte) (paseto.V3AsymmetricSecretKey, error) {
	if parsed, err := x509.ParsePKCS8PrivateKey(key); err == nil {
		ecdsaKey, ok := parsed.(*ecdsa.PrivateKey)
		if !ok || ecdsaKey.Curve != elliptic.P384() {
			return paseto.V3AsymmetricSecretKey{}, errors.New("PASETO v3 requires a P-384 ECDSA private key")
		}
		return paseto.NewV3AsymmetricSecretKeyFromEcdsa(*ecdsaKey)
	}
	if _, err := ecdsa.ParseRawPrivateKey(elliptic.P384(), key); err != nil {
		return paseto.V3AsymmetricSecretKey{}, err
	}
	return paseto.NewV3AsymmetricSecretKeyFromBytes(key)
}

func decryptToken(config Config, token string) ([]byte, error) {
	switch config.Version {
	case Version2:
		var outData []byte
		if err := pasetoObject.Decrypt(token, config.SymmetricKey, &outData, nil); err != nil {
			return nil, err
		}
		return outData, nil
	case Version3:
		tok, err := paseto.NewParserWithoutExpiryCheck().ParseV3Local(config.v3SymKey, token, config.Implicit)
		if err != nil {
			return nil, err
		}
		return tok.ClaimsJSON(), nil
	case Version4:
		tok, err := paseto.NewParserWithoutExpiryCheck().ParseV4Local(config.v4SymKey, token, config.Implicit)
		if err != nil {
			return nil, err
		}
		return tok.ClaimsJSON(), nil
	default:
		return nil, ErrUnsupportedVersion
	}
}

func verifyToken(config Config, token string) ([]byte, error) {
	switch config.Version {
	case Version2:
		var outData []byte
		if err := pasetoObject.Verify(token, config.PublicKey, &outData, nil); err != nil {
			return nil, err
		}
		return outData, nil
	case Version3:
		tok, err := paseto.NewParserWithoutExpiryCheck().ParseV3Public(config.v3PubKey, token, config.Implicit)
		if err != nil {
			return nil, err
		}
		return tok.ClaimsJSON(), nil
	case Version4:
		tok, err := paseto.NewParserWithoutExpiryCheck().ParseV4Public(config.v4PubKey, token, config.Implicit)
		if err != nil {
			return nil, err
		}
		return tok.ClaimsJSON(), nil
	default:
		return nil, ErrUnsupportedVersion
	}
}

func validateV3PublicKey(k paseto.V3AsymmetricPublicKey) (pub paseto.V3AsymmetricPublicKey, err error) {
	if k == (paseto.V3AsymmetricPublicKey{}) {
		return paseto.V3AsymmetricPublicKey{}, ErrUnsupportedPublicKey
	}
	defer func() {
		if recover() != nil {
			pub = paseto.V3AsymmetricPublicKey{}
			err = ErrUnsupportedPublicKey
		}
	}()
	raw := k.ExportBytes()
	if len(raw) == 0 {
		return paseto.V3AsymmetricPublicKey{}, ErrUnsupportedPublicKey
	}
	return paseto.NewV3AsymmetricPublicKeyFromBytes(raw)
}

func toV3PublicKey(key any) (paseto.V3AsymmetricPublicKey, error) {
	switch k := key.(type) {
	case paseto.V3AsymmetricPublicKey:
		return validateV3PublicKey(k)
	case *paseto.V3AsymmetricPublicKey:
		if k == nil {
			return paseto.V3AsymmetricPublicKey{}, ErrUnsupportedPublicKey
		}
		return validateV3PublicKey(*k)
	case *ecdsa.PublicKey:
		if k == nil {
			return paseto.V3AsymmetricPublicKey{}, ErrUnsupportedPublicKey
		}
		return toV3PublicKey(*k)
	case ecdsa.PublicKey:
		if k.Curve != elliptic.P384() || k.X == nil || k.Y == nil { //nolint:staticcheck // ECDH panics on nil coordinates
			return paseto.V3AsymmetricPublicKey{}, ErrUnsupportedPublicKey
		}
		if _, err := k.ECDH(); err != nil {
			return paseto.V3AsymmetricPublicKey{}, ErrUnsupportedPublicKey
		}
		return paseto.NewV3AsymmetricPublicKeyFromEcdsa(k)
	default:
		return paseto.V3AsymmetricPublicKey{}, ErrUnsupportedPublicKey
	}
}

func toV4PublicKey(key any) (paseto.V4AsymmetricPublicKey, error) {
	var raw []byte
	switch k := key.(type) {
	case paseto.V4AsymmetricPublicKey:
		raw = k.ExportBytes()
	case *paseto.V4AsymmetricPublicKey:
		if k == nil {
			return paseto.V4AsymmetricPublicKey{}, ErrUnsupportedPublicKey
		}
		raw = k.ExportBytes()
	case ed25519.PublicKey:
		raw = k
	case *ed25519.PublicKey:
		if k == nil {
			return paseto.V4AsymmetricPublicKey{}, ErrUnsupportedPublicKey
		}
		raw = *k
	default:
		return paseto.V4AsymmetricPublicKey{}, ErrUnsupportedPublicKey
	}
	// go-paseto only checks the length
	if err := checkEd25519PublicKey(raw); err != nil {
		return paseto.V4AsymmetricPublicKey{}, err
	}
	return paseto.NewV4AsymmetricPublicKeyFromBytes(raw)
}

func validatePublicKey(key crypto.PublicKey) error {
	pub, ok := key.(ed25519.PublicKey)
	if !ok {
		return fmt.Errorf("must be ed25519.PublicKey, got %T", key)
	}
	return checkEd25519PublicKey(pub)
}

// crypto/ed25519.Verify accepts small-order keys, and anyone can forge signatures for them.
func checkEd25519PublicKey(pub []byte) error {
	if len(pub) != ed25519.PublicKeySize {
		return fmt.Errorf("Ed25519 public key must be %d bytes, got %d", ed25519.PublicKeySize, len(pub))
	}
	p, err := new(edwards25519.Point).SetBytes(pub)
	if err != nil {
		return errors.New("not a valid Ed25519 point")
	}
	if new(edwards25519.Point).MultByCofactor(p).Equal(edwards25519.NewIdentityPoint()) == 1 {
		return errors.New("small-order Ed25519 public key")
	}
	return nil
}

// checkTimeClaims refuses a payload whose registered exp claim has passed or
// whose nbf claim is still ahead of now. A claim that is absent is not checked.
func checkTimeClaims(payload []byte, now time.Time) error {
	// A map, because a struct would also match `EXP` and let it replace `exp`.
	var claims map[string]json.RawMessage
	if err := json.Unmarshal(payload, &claims); err != nil || claims == nil {
		return ErrDataUnmarshal
	}

	if raw, ok := claims["exp"]; ok {
		exp, err := parseTimeClaim(raw)
		if err != nil {
			return err
		}
		if !now.Before(exp) {
			return ErrExpiredToken
		}
	}

	if raw, ok := claims["nbf"]; ok {
		nbf, err := parseTimeClaim(raw)
		if err != nil {
			return err
		}
		if now.Before(nbf) {
			return ErrTokenNotYetValid
		}
	}

	return nil
}

// parseTimeClaim parses a time claim, which PASETO encodes as an RFC 3339 string.
func parseTimeClaim(raw json.RawMessage) (time.Time, error) {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return time.Time{}, ErrDataUnmarshal
	}
	claim, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, ErrDataUnmarshal
	}
	return claim, nil
}
