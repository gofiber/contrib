package pasetoware

import (
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/o1egl/paseto"
)

const (
	pasetoTokenAudience = "gofiber.gophers"
	pasetoTokenSubject  = "user-token"
	pasetoTokenField    = "data"
)

// NewPayload generates a new paseto.JSONToken and returns it and a error that can be caused by uuid.
// It returns ErrInvalidUTF8 if userToken is not valid UTF-8.
func NewPayload(userToken string, duration time.Duration) (*paseto.JSONToken, error) {
	// encoding/json would replace the invalid bytes, and the token would carry another value
	if !utf8.ValidString(userToken) {
		return nil, ErrInvalidUTF8
	}
	tokenID, err := uuid.NewRandom()
	if err != nil {
		return nil, err
	}
	timeNow := time.Now()
	payload := &paseto.JSONToken{
		Audience:   pasetoTokenAudience,
		Jti:        tokenID.String(),
		Subject:    pasetoTokenSubject,
		IssuedAt:   timeNow,
		Expiration: timeNow.Add(duration),
		NotBefore:  timeNow,
	}

	payload.Set(pasetoTokenField, userToken)
	return payload, nil
}
