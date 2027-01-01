package pasetoware

import (
	"crypto"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"aidanwoods.dev/go-paseto"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/extractors"
	o1eglpaseto "github.com/o1egl/paseto"
	"golang.org/x/crypto/chacha20poly1305"
)

// Config defines the config for PASETO middleware
type Config struct {
	// Next defines a function to skip this middleware when returned true.
	//
	// Optional. Default: nil
	Next func(fiber.Ctx) bool

	// SuccessHandler defines a function which is executed for a valid token.
	// Optional. Default: c.Next()
	SuccessHandler fiber.Handler

	// ErrorHandler defines a function which is executed for an invalid token.
	// It may be used to define a custom PASETO error.
	//
	// The default sends a fixed text for the errors of this package, the message
	// but not the code of a *fiber.Error, and the text below for any other error.
	//
	// Optional. Default: 401 Invalid or expired PASETO
	ErrorHandler fiber.ErrorHandler

	// Validate defines a function to validate if payload is valid
	// Optional. In case payload used is created using CreateToken function
	// If token is created using another function, this function must be provided
	//
	// The middleware only decrypts or verifies the token before calling
	// Validate; it checks no time claims. A custom Validate must reject
	// expired tokens itself, otherwise they are accepted, unless
	// CheckTimeClaims is set.
	Validate PayloadValidator

	// CheckTimeClaims makes the middleware check the registered `exp` and
	// `nbf` claims of the payload before it calls Validate, whatever the
	// validator. A token whose `exp` has passed is refused with
	// ErrExpiredToken, and one whose `nbf` is still ahead with
	// ErrTokenNotYetValid. A claim that is absent is not checked. The payload
	// must then be a JSON object, and a malformed `exp` or `nbf` is refused
	// with ErrDataUnmarshal.
	//
	// Optional. Default: false
	CheckTimeClaims bool

	// SymmetricKey to validate local tokens.
	// If it's set the middleware will use local tokens
	//
	// Required if PrivateKey and PublicKey are not set
	SymmetricKey []byte

	// PrivateKey to sign public tokens
	//
	// If it's set the middleware will use public tokens
	// Required if SymmetricKey is not set (Version2 only)
	PrivateKey ed25519.PrivateKey

	// PublicKey to verify public tokens
	//
	// If it's set the middleware will use public tokens
	// Required if SymmetricKey is not set
	PublicKey crypto.PublicKey

	// Extractor defines a function to extract the token from the request.
	// Optional. Default: FromAuthHeader("Bearer").
	Extractor extractors.Extractor

	// Version defines the PASETO protocol version to validate (Version2, Version3, or Version4).
	// Optional. Default: Version2
	Version Version

	// Implicit defines optional implicit assertion bytes for PASETO v3/v4 tokens.
	// Optional. Default: nil
	Implicit []byte

	// Pre-converted keys populated by configDefault for v3/v4 so invalid keys fail at startup.
	v3SymKey paseto.V3SymmetricKey
	v4SymKey paseto.V4SymmetricKey
	v3PubKey paseto.V3AsymmetricPublicKey
	v4PubKey paseto.V4AsymmetricPublicKey
}

// ConfigDefault is the default config
var ConfigDefault = Config{
	SuccessHandler: nil,
	ErrorHandler:   nil,
	Validate:       nil,
	SymmetricKey:   nil,
	Extractor:      extractors.FromAuthHeader("Bearer"),
	Version:        Version2,
}

func defaultErrorHandler(c fiber.Ctx, err error) error {
	// RFC 6750 Section 3.1: a token that fails for any reason is a 401
	errorStatus := fiber.StatusUnauthorized
	if errors.Is(err, ErrMissingToken) {
		errorStatus = fiber.StatusBadRequest
	}
	// The response may have another type from an earlier handler
	c.Set(fiber.HeaderContentType, fiber.MIMETextPlainCharsetUTF8)
	return c.Status(errorStatus).SendString(errorText(err))
}

// errorText returns what the client may read about err. Any other text can
// quote the token or name internals of the application.
func errorText(err error) string {
	if fiberErr, ok := errors.AsType[*fiber.Error](err); ok && fiberErr != nil {
		return fiberErr.Message
	}
	for _, known := range []error{ErrMissingToken, ErrExpiredToken, ErrTokenNotYetValid, ErrDataUnmarshal} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	return "Invalid or expired PASETO"
}

// authChallenge returns the WWW-Authenticate challenge RFC 9110 Section 15.5.2 and
// RFC 6750 Section 3 require, for the first scheme the extractor accepts or Bearer.
func authChallenge(e extractors.Extractor) string {
	scheme := "Bearer"
	e.Walk(func(candidate extractors.Extractor) bool {
		if candidate.AuthScheme == "" {
			return true
		}
		scheme = candidate.AuthScheme
		return false
	})
	return scheme + ` realm="Restricted"`
}

func defaultValidateFunc(data []byte) (any, error) {
	var payload o1eglpaseto.JSONToken
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, ErrDataUnmarshal
	}

	if time.Now().After(payload.Expiration) {
		return nil, ErrExpiredToken
	}
	if err := payload.Validate(
		o1eglpaseto.ValidAt(time.Now()), o1eglpaseto.Subject(pasetoTokenSubject),
		o1eglpaseto.ForAudience(pasetoTokenAudience),
	); err != nil {
		return "", err
	}

	return payload.Get(pasetoTokenField), nil
}

// Helper function to set default values
func configDefault(authConfigs ...Config) Config {
	// Return default authConfigs if nothing provided

	config := ConfigDefault
	if len(authConfigs) > 0 {
		// Override default authConfigs
		config = authConfigs[0]
	}

	// Set default values
	if config.SuccessHandler == nil {
		config.SuccessHandler = func(c fiber.Ctx) error {
			return c.Next()
		}
	}

	if config.ErrorHandler == nil {
		config.ErrorHandler = defaultErrorHandler
	}

	if config.Validate == nil {
		config.Validate = defaultValidateFunc
	}

	if config.Extractor.Extract == nil {
		config.Extractor = extractors.FromAuthHeader("Bearer")
	}

	if config.Version == 0 {
		config.Version = Version2
	}

	switch config.Version {
	case Version2, Version3, Version4:
	default:
		panic(fmt.Sprintf("Fiber: PASETO middleware: unsupported PASETO version %d", config.Version))
	}

	if config.Version == Version2 && len(config.Implicit) > 0 {
		panic("Fiber: PASETO middleware: implicit assertions are not supported in PASETO v2")
	}

	if config.SymmetricKey != nil {
		if len(config.SymmetricKey) != chacha20poly1305.KeySize {
			panic(
				fmt.Sprintf(
					"Fiber: PASETO middleware requires a symmetric key with size %d",
					chacha20poly1305.KeySize,
				),
			)
		}

		if config.PublicKey != nil || config.PrivateKey != nil {
			panic("Fiber: PASETO middleware: can't use PublicKey or PrivateKey with SymmetricKey")
		}

		switch config.Version {
		case Version3:
			symKey, err := paseto.V3SymmetricKeyFromBytes(config.SymmetricKey)
			if err != nil {
				panic(fmt.Sprintf("Fiber: PASETO middleware: invalid v3 symmetric key: %v", err))
			}
			config.v3SymKey = symKey
		case Version4:
			symKey, err := paseto.V4SymmetricKeyFromBytes(config.SymmetricKey)
			if err != nil {
				panic(fmt.Sprintf("Fiber: PASETO middleware: invalid v4 symmetric key: %v", err))
			}
			config.v4SymKey = symKey
		}
	} else if config.Version == Version2 {
		if config.PublicKey == nil || config.PrivateKey == nil {
			panic("Fiber: PASETO middleware: need both PublicKey and PrivateKey")
		}
		if err := validatePublicKey(config.PublicKey); err != nil {
			panic("Fiber: PASETO middleware: invalid PublicKey: " + err.Error())
		}
	} else {
		if config.PublicKey == nil {
			panic("Fiber: PASETO middleware: need PublicKey")
		}

		switch config.Version {
		case Version3:
			pubKey, err := toV3PublicKey(config.PublicKey)
			if err != nil {
				panic(fmt.Sprintf("Fiber: PASETO middleware: invalid v3 public key: %v", err))
			}
			config.v3PubKey = pubKey
		case Version4:
			pubKey, err := toV4PublicKey(config.PublicKey)
			if err != nil {
				panic(fmt.Sprintf("Fiber: PASETO middleware: invalid v4 public key: %v", err))
			}
			config.v4PubKey = pubKey
		}
	}

	return config
}
