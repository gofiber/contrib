package pasetoware

import (
	"errors"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/extractors"
)

// The contextKey type is unexported to prevent collisions with context keys defined in
// other packages.
type contextKey int

// The following contextKey values are defined to store values in context.
const (
	payloadKey contextKey = iota
)

// New PASETO middleware returns a handler that takes a token in the selected lookup param and,
// when valid, stores the decrypted payload via fiber.StoreInContext (locals + context when enabled).
// See Config for more configuration options.
func New(authConfigs ...Config) fiber.Handler {
	// Set default authConfig
	config := configDefault(authConfigs...)

	// RFC 6750 Section 3.1: no error code when the request came without a token
	missingChallenge := authChallenge(config.Extractor)
	invalidChallenge := missingChallenge + `, error="invalid_token"`

	// The challenge goes on first, so that an ErrorHandler can replace it
	reject := func(c fiber.Ctx, challenge string, err error) error {
		c.Append(fiber.HeaderWWWAuthenticate, challenge)
		return config.ErrorHandler(c, err)
	}

	// Return middleware handler
	return func(c fiber.Ctx) error {
		// Filter request to skip middleware
		if config.Next != nil && config.Next(c) {
			return c.Next()
		}

		token, err := config.Extractor.Extract(c)
		if err != nil {
			if errors.Is(err, extractors.ErrNotFound) {
				return reject(c, missingChallenge, ErrMissingToken)
			}
			return reject(c, missingChallenge, err)
		}

		var outData []byte
		if config.SymmetricKey != nil {
			outData, err = decryptToken(config, token)
		} else {
			outData, err = verifyToken(config, token)
		}
		if err != nil {
			return reject(c, invalidChallenge, err)
		}

		if config.CheckTimeClaims {
			if err := checkTimeClaims(outData, time.Now()); err != nil {
				return reject(c, invalidChallenge, err)
			}
		}

		payload, err := config.Validate(outData)
		if err == nil {
			// Store user information from token into context.
			fiber.StoreInContext(c, payloadKey, payload)

			return config.SuccessHandler(c)
		}

		return reject(c, invalidChallenge, err)
	}
}

// FromContext returns the payload from the context.
// It accepts fiber.CustomCtx, fiber.Ctx, *fasthttp.RequestCtx, and context.Context.
func FromContext(ctx any) any {
	payload, _ := fiber.ValueFromContext[any](ctx, payloadKey)
	return payload
}
