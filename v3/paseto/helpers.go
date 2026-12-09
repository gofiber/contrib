package pasetoware

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/x509"
	"errors"
	"time"

	"aidanwoods.dev/go-paseto"
	"github.com/google/uuid"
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
	Version2 Version = iota
	Version3
	Version4
)

var (
	ErrExpiredToken         = errors.New("token has expired")
	ErrMissingToken         = errors.New("missing PASETO token")
	ErrDataUnmarshal        = errors.New("can't unmarshal token data to Payload type")
	ErrUnsupportedPublicKey = errors.New("unsupported public key type for PASETO version")
	ErrUnsupportedVersion   = errors.New("unsupported PASETO version")
	pasetoObject            = o1eglpaseto.NewV2()
)

// PayloadValidator Function that receives the decrypted payload and returns an interface and an error
// that's a result of validation logic
type PayloadValidator func(decrypted []byte) (any, error)

// PayloadCreator Signature of a function that generates a payload token
type PayloadCreator func(key []byte, dataInfo string, duration time.Duration, purpose TokenPurpose) (string, error)

// Public helper functions

// CreateToken Create a new v2 Token Payload that will be stored in PASETO
func CreateToken(key []byte, dataInfo string, duration time.Duration, purpose TokenPurpose) (string, error) {
	return CreateTokenWithVersion(key, dataInfo, duration, purpose, Version2)
}

// CreateTokenWithVersion creates a new Token Payload for the specified PASETO version (Version2, Version3, or Version4).
// For Version3 PurposePublic, key may be raw P-384 scalar bytes (48 bytes) or PKCS#8 DER-encoded ECDSA private key bytes.
func CreateTokenWithVersion(key []byte, dataInfo string, duration time.Duration, purpose TokenPurpose, version Version, implicit ...[]byte) (string, error) {
	if version == Version2 {
		payload, err := NewPayload(dataInfo, duration)
		if err != nil {
			return "", err
		}

		switch purpose {
		case PurposeLocal:
			return pasetoObject.Encrypt(key, payload, nil)
		case PurposePublic:
			return pasetoObject.Sign(ed25519.PrivateKey(key), payload, nil)
		default:
			return pasetoObject.Encrypt(key, payload, nil)
		}
	}

	tokenID, err := uuid.NewRandom()
	if err != nil {
		return "", err
	}
	timeNow := time.Now()
	tok := paseto.NewToken()
	tok.SetAudience(pasetoTokenAudience)
	tok.SetJti(tokenID.String())
	tok.SetSubject(pasetoTokenSubject)
	tok.SetIssuedAt(timeNow)
	tok.SetExpiration(timeNow.Add(duration))
	tok.SetNotBefore(timeNow)
	tok.SetString(pasetoTokenField, dataInfo)

	var imp []byte
	if len(implicit) > 0 {
		imp = implicit[0]
	}

	switch version {
	case Version3:
		if purpose == PurposePublic {
			sk, err := parseV3SecretKey(key)
			if err != nil {
				return "", err
			}
			return tok.V3Sign(sk, imp), nil
		}
		symKey, err := paseto.V3SymmetricKeyFromBytes(key)
		if err != nil {
			return "", err
		}
		return tok.V3Encrypt(symKey, imp), nil
	case Version4:
		if purpose == PurposePublic {
			sk, err := paseto.NewV4AsymmetricSecretKeyFromBytes(key)
			if err != nil {
				return "", err
			}
			return tok.V4Sign(sk, imp), nil
		}
		symKey, err := paseto.V4SymmetricKeyFromBytes(key)
		if err != nil {
			return "", err
		}
		return tok.V4Encrypt(symKey, imp), nil
	default:
		return "", ErrUnsupportedVersion
	}
}

func parseV3SecretKey(key []byte) (paseto.V3AsymmetricSecretKey, error) {
	if parsed, err := x509.ParsePKCS8PrivateKey(key); err == nil {
		if ecdsaKey, ok := parsed.(*ecdsa.PrivateKey); ok {
			if ecdsaKey.Curve != elliptic.P384() {
				return paseto.V3AsymmetricSecretKey{}, errors.New("PASETO v3 requires a P-384 ECDSA private key")
			}
			return paseto.NewV3AsymmetricSecretKeyFromEcdsa(*ecdsaKey)
		}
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
		symKey, err := paseto.V3SymmetricKeyFromBytes(config.SymmetricKey)
		if err != nil {
			return nil, err
		}
		tok, err := paseto.NewParserWithoutExpiryCheck().ParseV3Local(symKey, token, config.Implicit)
		if err != nil {
			return nil, err
		}
		return tok.ClaimsJSON(), nil
	case Version4:
		symKey, err := paseto.V4SymmetricKeyFromBytes(config.SymmetricKey)
		if err != nil {
			return nil, err
		}
		tok, err := paseto.NewParserWithoutExpiryCheck().ParseV4Local(symKey, token, config.Implicit)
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
		pubKey, err := toV3PublicKey(config.PublicKey)
		if err != nil {
			return nil, err
		}
		tok, err := paseto.NewParserWithoutExpiryCheck().ParseV3Public(pubKey, token, config.Implicit)
		if err != nil {
			return nil, err
		}
		return tok.ClaimsJSON(), nil
	case Version4:
		pubKey, err := toV4PublicKey(config.PublicKey)
		if err != nil {
			return nil, err
		}
		tok, err := paseto.NewParserWithoutExpiryCheck().ParseV4Public(pubKey, token, config.Implicit)
		if err != nil {
			return nil, err
		}
		return tok.ClaimsJSON(), nil
	default:
		return nil, ErrUnsupportedVersion
	}
}

func toV3PublicKey(key any) (paseto.V3AsymmetricPublicKey, error) {
	switch k := key.(type) {
	case paseto.V3AsymmetricPublicKey:
		return k, nil
	case *ecdsa.PublicKey:
		if k == nil {
			return paseto.V3AsymmetricPublicKey{}, ErrUnsupportedPublicKey
		}
		return paseto.NewV3AsymmetricPublicKeyFromEcdsa(*k)
	case ecdsa.PublicKey:
		return paseto.NewV3AsymmetricPublicKeyFromEcdsa(k)
	default:
		return paseto.V3AsymmetricPublicKey{}, ErrUnsupportedPublicKey
	}
}

func toV4PublicKey(key any) (paseto.V4AsymmetricPublicKey, error) {
	switch k := key.(type) {
	case paseto.V4AsymmetricPublicKey:
		return k, nil
	case ed25519.PublicKey:
		return paseto.NewV4AsymmetricPublicKeyFromEd25519(k)
	case *ed25519.PublicKey:
		if k == nil {
			return paseto.V4AsymmetricPublicKey{}, ErrUnsupportedPublicKey
		}
		return paseto.NewV4AsymmetricPublicKeyFromEd25519(*k)
	default:
		return paseto.V4AsymmetricPublicKey{}, ErrUnsupportedPublicKey
	}
}
