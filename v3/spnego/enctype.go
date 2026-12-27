package spnego

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/jcmturner/gokrb5/v8/crypto"
	"github.com/jcmturner/gokrb5/v8/crypto/etype"
	"github.com/jcmturner/gokrb5/v8/iana/etypeID"
	"github.com/jcmturner/gokrb5/v8/types"
)

// errIntegrity is the only error for a ciphertext that does not open, so that the sender does
// not learn what was wrong with it.
var errIntegrity = errors.New("integrity check failed")

// isAES reports whether an encryption type uses AES. RFC 8429 deprecates the others.
func isAES(id int32) bool {
	switch id {
	case etypeID.AES128_CTS_HMAC_SHA1_96, etypeID.AES256_CTS_HMAC_SHA1_96,
		etypeID.AES128_CTS_HMAC_SHA256_128, etypeID.AES256_CTS_HMAC_SHA384_192:
		return true
	default:
		return false
	}
}

// keySize returns the length of a key. For aes256-cts-hmac-sha384-192 gokrb5 returns the
// length of the checksum keys derived from it instead, RFC 8009 section 5.
func keySize(enctype etype.EType) int {
	if enctype.GetETypeID() == etypeID.AES256_CTS_HMAC_SHA384_192 {
		return 32
	}
	return enctype.GetKeyByteSize()
}

// enctypeOf returns the implementation for a key and checks the length of the key.
func enctypeOf(key types.EncryptionKey) (etype.EType, error) {
	enctype, err := crypto.GetEtype(key.KeyType)
	if err != nil {
		return nil, fmt.Errorf("encryption type %d is not supported", key.KeyType)
	}
	if size := keySize(enctype); len(key.KeyValue) != size {
		return nil, fmt.Errorf("%d-byte key where %d are needed", len(key.KeyValue), size)
	}
	return enctype, nil
}

// unseal decrypts a ciphertext and returns errIntegrity if it is not intact. Any other error
// is about the key.
func unseal(key types.EncryptionKey, usage uint32, ciphertext []byte) ([]byte, error) {
	enctype, err := enctypeOf(key)
	if err != nil {
		return nil, err
	}
	// gokrb5 slices the ciphertext without checking its length.
	if len(ciphertext) < enctype.GetHMACBitLength()/8+enctype.GetConfounderByteSize() {
		return nil, errIntegrity
	}
	plaintext, err := enctype.DecryptMessage(key.KeyValue, ciphertext, usage)
	if err != nil {
		return nil, errIntegrity
	}
	return plaintext, nil
}

// seal is the inverse of unseal.
func seal(key types.EncryptionKey, usage uint32, plaintext []byte) ([]byte, error) {
	enctype, err := enctypeOf(key)
	if err != nil {
		return nil, err
	}
	_, ciphertext, err := enctype.EncryptMessage(key.KeyValue, plaintext, usage)
	return ciphertext, err //nolint:wrapcheck // gokrb5's own context
}

// keyedChecksum computes the mandatory checksum of the key's encryption type.
func keyedChecksum(key types.EncryptionKey, usage uint32, parts ...[]byte) ([]byte, error) {
	enctype, err := enctypeOf(key)
	if err != nil {
		return nil, err
	}
	return enctype.GetChecksumHash(key.KeyValue, bytes.Join(parts, nil), usage) //nolint:wrapcheck // gokrb5's own context
}
