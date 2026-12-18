package pasetoware

import (
	"crypto"
	"crypto/ed25519"
	"errors"
	"fmt"
	"time"

	"filippo.io/edwards25519"
	"github.com/o1egl/paseto"
)

type TokenPurpose int

const (
	PurposeLocal TokenPurpose = iota
	PurposePublic
)

var (
	ErrExpiredToken  = errors.New("token has expired")
	ErrMissingToken  = errors.New("missing PASETO token")
	ErrDataUnmarshal = errors.New("can't unmarshal token data to Payload type")
	pasetoObject     = paseto.NewV2()
)

// PayloadValidator Function that receives the decrypted payload and returns an interface and an error
// that's a result of validation logic
type PayloadValidator func(decrypted []byte) (any, error)

// PayloadCreator Signature of a function that generates a payload token
type PayloadCreator func(key []byte, dataInfo string, duration time.Duration, purpose TokenPurpose) (string, error)

// Public helper functions

// CreateToken Create a new Token Payload that will be stored in PASETO
func CreateToken(key []byte, dataInfo string, duration time.Duration, purpose TokenPurpose) (string, error) {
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
