package pasetoware

import (
	"crypto"
	"crypto/ed25519"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/extractors"
)

func assertRecoveryPanic(t *testing.T) {
	err := recover()
	assert.Equal(t, true, err != nil)
}

func Test_Config_No_SymmetricKey(t *testing.T) {
	defer assertRecoveryPanic(t)
	config := configDefault()

	assert.Equal(t, "", config.SymmetricKey)
}

func Test_Config_Invalid_SymmetricKey(t *testing.T) {
	defer assertRecoveryPanic(t)
	config := configDefault()

	assert.Equal(t, symmetricKey+symmetricKey, config.SymmetricKey)
}

func Test_Config_Invalid_PublicKey(t *testing.T) {
	identity := make([]byte, ed25519.PublicKeySize)
	identity[0] = 1
	order8, _ := hex.DecodeString("c7176a703d4dd84fba3c0b760d10670f2a2053fa2c39ccc64ec7fd7792ac037a")
	offCurve := make([]byte, ed25519.PublicKeySize)
	offCurve[0] = 2
	cases := map[string]struct {
		key  crypto.PublicKey
		want string
	}{
		"all-zero key":   {ed25519.PublicKey(make([]byte, ed25519.PublicKeySize)), "small-order Ed25519 public key"},
		"identity point": {ed25519.PublicKey(identity), "small-order Ed25519 public key"},
		"order-8 point":  {ed25519.PublicKey(order8), "small-order Ed25519 public key"},
		"off-curve key":  {ed25519.PublicKey(offCurve), "not a valid Ed25519 point"},
		"short key":      {ed25519.PublicKey(make([]byte, 31)), "Ed25519 public key must be 32 bytes, got 31"},
		"wrong type":     {[]byte(getPrivateKey().Public().(ed25519.PublicKey)), "must be ed25519.PublicKey, got []uint8"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			assert.PanicsWithValue(t, "Fiber: PASETO middleware: invalid PublicKey: "+tc.want, func() {
				configDefault(Config{PublicKey: tc.key, PrivateKey: getPrivateKey()})
			})
		})
	}
}

func Test_ConfigDefault(t *testing.T) {
	config := configDefault(Config{
		SymmetricKey: []byte(symmetricKey),
	})

	assert.Equal(t, extractors.SourceAuthHeader, config.Extractor.Source)
	assert.Equal(t, fiber.HeaderAuthorization, config.Extractor.Key)
	assert.Equal(t, "Bearer", config.Extractor.AuthScheme)
	assert.Empty(t, config.Extractor.Chain)

	assert.NotNil(t, config.Validate)
}

func Test_ConfigCustomLookup(t *testing.T) {
	config := configDefault(Config{
		SymmetricKey: []byte(symmetricKey),
		Extractor:    extractors.FromHeader("Custom-Header"),
	})
	assert.Equal(t, extractors.SourceHeader, config.Extractor.Source)
	assert.Equal(t, "Custom-Header", config.Extractor.Key)
	assert.Equal(t, "", config.Extractor.AuthScheme)

	config = configDefault(Config{
		SymmetricKey: []byte(symmetricKey),
		Extractor:    extractors.FromQuery("token"),
	})
	assert.Equal(t, extractors.SourceQuery, config.Extractor.Source)
	assert.Equal(t, "token", config.Extractor.Key)
	assert.Equal(t, "", config.Extractor.AuthScheme)
}
