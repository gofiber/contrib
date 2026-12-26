package spnego

import (
	"bytes"
	"crypto/rc4"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/jcmturner/gofork/encoding/asn1"
	"github.com/jcmturner/gokrb5/v8/crypto/rfc4757"
	"github.com/jcmturner/gokrb5/v8/gssapi"
	"github.com/jcmturner/gokrb5/v8/iana/etypeID"
	"github.com/jcmturner/gokrb5/v8/iana/keyusage"
	"github.com/jcmturner/gokrb5/v8/types"
	"github.com/stretchr/testify/require"
	cryptoasn1 "golang.org/x/crypto/cryptobyte/asn1"
)

var allEtypes = []int32{
	etypeID.AES128_CTS_HMAC_SHA1_96,
	etypeID.AES256_CTS_HMAC_SHA1_96,
	etypeID.AES128_CTS_HMAC_SHA256_128,
	etypeID.AES256_CTS_HMAC_SHA384_192,
	etypeID.DES3_CBC_SHA1_KD,
	etypeID.RC4_HMAC,
}

func unhex(tb testing.TB, s string) []byte {
	tb.Helper()
	b, err := hex.DecodeString(strings.Join(strings.Fields(s), ""))
	require.NoError(tb, err)
	return b
}

// The caller chooses every ciphertext here, before anything has been authenticated.
func TestUnsealRefusesAlteredAndTruncatedCiphertext(t *testing.T) {
	for _, etype := range allEtypes {
		key := newKey(t, etype)
		sealed, err := seal(key, 2, []byte("sixteen byte msg"))
		require.NoError(t, err)
		before := slices.Clone(sealed)
		_, err = unseal(key, 2, sealed)
		require.NoError(t, err)
		require.Equal(t, before, sealed, "etype %d: what is opened belongs to the request", etype)
		for i := range sealed {
			altered := slices.Clone(sealed)
			altered[i] ^= 1
			_, err = unseal(key, 2, altered)
			require.ErrorIs(t, err, errIntegrity, "etype %d byte %d", etype, i)
			_, err = unseal(key, 2, sealed[:i])
			require.ErrorIs(t, err, errIntegrity, "etype %d length %d", etype, i)
		}
	}
}

// A client has the session key and can encrypt messages that no honest client would. gokrb5
// removes the confounder without checking that there is one.
func TestUnsealRefusesAMessageShorterThanItsConfounder(t *testing.T) {
	key := newKey(t, etypeID.RC4_HMAC)
	k1 := rfc4757.HMAC(key.KeyValue, rfc4757.UsageToMSMsgType(keyusage.AP_REQ_AUTHENTICATOR))
	for _, length := range []int{0, 7, 8} {
		message := make([]byte, length)
		sum := rfc4757.HMAC(k1, message)
		stream, err := rc4.NewCipher(rfc4757.HMAC(k1, sum))
		require.NoError(t, err)
		stream.XORKeyStream(message, message)
		_, err = unseal(key, keyusage.AP_REQ_AUTHENTICATOR, append(sum, message...))
		require.Equal(t, length < 8, errors.Is(err, errIntegrity), "%d bytes: %v", length, err)
	}
}

func TestUnusableKeysAreRefused(t *testing.T) {
	keys := map[string]types.EncryptionKey{"encryption type 3 is not supported": {KeyType: 3, KeyValue: make([]byte, 8)}}
	for _, etype := range allEtypes {
		right := len(newKey(t, etype).KeyValue)
		for _, size := range []int{0, 16, 24, 32, 33} { // three of these are valid for AES
			if size != right {
				keys[fmt.Sprintf("%d-byte key where %d are needed", size, right)] = types.EncryptionKey{KeyType: etype, KeyValue: make([]byte, size)}
			}
		}
	}
	for reason, key := range keys {
		_, err := unseal(key, 2, make([]byte, 100))
		require.ErrorContains(t, err, reason)
		_, err = seal(key, 2, nil)
		require.ErrorContains(t, err, reason)
		_, err = keyedChecksum(key, 2)
		require.ErrorContains(t, err, reason)
	}
}

// clientMIC is a mechListMIC made by gokrb5.
func clientMIC(tb testing.TB, key types.EncryptionKey, message []byte) []byte {
	tb.Helper()
	token := gssapi.MICToken{SndSeqNum: 7, Payload: message}
	require.NoError(tb, token.SetChecksum(key, keyusage.GSSAPI_INITIATOR_SIGN))
	b, err := token.Marshal()
	require.NoError(tb, err)
	return b
}

// requireServerMIC checks a mechListMIC the way a client does. The client expects the sequence
// number that the server has announced.
func requireServerMIC(tb testing.TB, key messageKey, seqNumber int64, message, mic []byte) {
	tb.Helper()
	var token gssapi.MICToken
	require.NoError(tb, token.Unmarshal(mic, true))
	require.Equal(tb, key.flags, token.Flags&gssapi.MICTokenFlagAcceptorSubkey)
	require.EqualValues(tb, seqNumber, token.SndSeqNum)
	token.Payload = message
	ok, err := token.Verify(key.EncryptionKey, keyusage.GSSAPI_ACCEPTOR_SIGN)
	require.NoError(tb, err)
	require.True(tb, ok)
}

// A client's MIC is only accepted if it is over this message, by this key, and has the right
// header, RFC 4121 section 4.2.6.1. Section 4.2.2: "The receiver MUST ignore unknown flags."
func TestRefusesAWrongMIC(t *testing.T) {
	message := []byte("the mechanism list")
	made := func(key types.EncryptionKey, header []byte) []byte {
		sum, err := keyedChecksum(key, keyusage.GSSAPI_INITIATOR_SIGN, message, header)
		require.NoError(t, err)
		return append(header, sum...)
	}
	for _, own := range []byte{0, micAcceptorSubkey} {
		key := messageKey{newKey(t, testEtype), own}
		good := made(key.EncryptionKey, micHeader(own, 7))
		require.NoError(t, verifyMIC(key, message, good))
		require.NoError(t, verifyMIC(key, message, made(key.EncryptionKey, micHeader(own|0xF8, 7))), "unknown flags")
		require.ErrorIs(t, verifyMIC(messageKey{newKey(t, testEtype), own}, message, good), errBadMIC, "another key")
		stub := types.EncryptionKey{KeyType: key.KeyType, KeyValue: key.KeyValue[:5]}
		require.ErrorIs(t, verifyMIC(messageKey{stub, own}, message, good), errBadMIC, "a key cut short")
		require.ErrorIs(t, verifyMIC(key, []byte("a shorter list"), good), errBadMIC, "another message")
		reflected, err := signMIC(key, 7, message)
		require.NoError(t, err)
		require.ErrorIs(t, verifyMIC(key, message, reflected), errBadMIC, "this service's own MIC sent back")
		for _, flag := range []byte{gssapi.MICTokenFlagSentByAcceptor, gssapi.MICTokenFlagSealed, gssapi.MICTokenFlagAcceptorSubkey} {
			require.ErrorIs(t, verifyMIC(key, message, made(key.EncryptionKey, micHeader(own^flag, 7))), errBadMIC, "flag %d", flag)
		}
		for _, i := range []int{0, 1, 3, 7} { // the token type and the filler
			header := micHeader(own, 7)
			header[i] ^= 0x80
			require.ErrorIs(t, verifyMIC(key, message, made(key.EncryptionKey, header)), errBadMIC, "byte %d of the header", i)
		}
		for length := range good {
			require.ErrorIs(t, verifyMIC(key, message, good[:length]), errBadMIC, "length %d", length)
		}
		require.ErrorIs(t, verifyMIC(key, message, append(good, 0)), errBadMIC, "with something behind it")
	}
	// The formats of RFC 1964 and RFC 4757 are not to be implemented, RFC 8429 section 7.
	for _, etype := range []int32{etypeID.RC4_HMAC, etypeID.DES3_CBC_SHA1_KD} {
		key := messageKey{EncryptionKey: newKey(t, etype)}
		require.ErrorIs(t, verifyMIC(key, message, clientMIC(t, key.EncryptionKey, message)), errLegacyMIC)
		_, err := signMIC(key, 0, message)
		require.ErrorIs(t, err, errLegacyMIC)
	}
}

// flaggedMIC returns a client's MIC with the given flags.
func flaggedMIC(t *testing.T, key types.EncryptionKey, message []byte, flags byte) []byte {
	t.Helper()
	header := micHeader(flags, 7)
	sum, err := keyedChecksum(key, keyusage.GSSAPI_INITIATOR_SIGN, message, header)
	require.NoError(t, err)
	return append(header, sum...)
}

// RFC 5929 section 4.1: the hash of the certificate's signature, but SHA-256 for "either MD5
// or SHA-1". crypto/x509 no longer signs with those two.
func TestTLSServerEndPoint(t *testing.T) {
	sha256Of := func(b []byte) []byte { h := sha256.Sum256(b); return h[:] }
	sha384Of := func(b []byte) []byte { h := sha512.Sum384(b); return h[:] }
	sha512Of := func(b []byte) []byte { h := sha512.Sum512(b); return h[:] }
	for algorithm, hash := range map[x509.SignatureAlgorithm]func([]byte) []byte{
		x509.MD5WithRSA: sha256Of, x509.SHA1WithRSA: sha256Of, x509.ECDSAWithSHA1: sha256Of, x509.DSAWithSHA1: sha256Of,
		x509.SHA256WithRSA: sha256Of, x509.SHA256WithRSAPSS: sha256Of, x509.ECDSAWithSHA256: sha256Of, x509.DSAWithSHA256: sha256Of,
		x509.SHA384WithRSA: sha384Of, x509.SHA384WithRSAPSS: sha384Of, x509.ECDSAWithSHA384: sha384Of,
		x509.SHA512WithRSA: sha512Of, x509.SHA512WithRSAPSS: sha512Of, x509.ECDSAWithSHA512: sha512Of,
	} {
		binding, err := TLSServerEndPoint(&x509.Certificate{Raw: []byte("der"), SignatureAlgorithm: algorithm})
		require.NoError(t, err, algorithm)
		require.Equal(t, append([]byte("tls-server-end-point:"), hash([]byte("der"))...), binding, algorithm)
	}
	_, err := TLSServerEndPoint(&x509.Certificate{Raw: []byte("der"), SignatureAlgorithm: x509.PureEd25519})
	require.ErrorContains(t, err, "Ed25519", "RFC 5929 leaves an algorithm without a single hash undefined")
}

func TestBuildsWhatEncodingASN1Does(t *testing.T) {
	for _, size := range []int{0, 1, 0x7F, 0x80, 0xFF, 0x100, 0xFFFF, 0x10000} {
		contents := make([]byte, size)
		want := marshal(t, contents)
		require.Equal(t, want, element(cryptoasn1.OCTET_STRING, contents[:size/3], contents[size/3:]), "%d bytes in two", size)
		require.Equal(t, explicit(t, 3, want), element(contextTag(3), want))
	}
	for _, v := range []int64{0, 1, -1, 0x7F, 0x80, -0x80, -0x81, 0x7FFF, 0x8000, 999_999, math.MaxInt32, math.MaxInt64, math.MinInt64} {
		require.Equal(t, marshal(t, v), integer(v), "%d", v)
	}
}

// No data may follow a single element.
func TestReadsOneElementAndNoMore(t *testing.T) {
	for name, tc := range map[string]struct {
		encoded []byte
		read    func(der)
	}{
		"a sequence": {sequence(t), func(d der) { d.sequence() }},
		"octets":     {marshal(t, []byte("octets")), func(d der) { d.octets() }},
		"text":       {element(cryptoasn1.GeneralString, []byte(testRealm)), func(d der) { d.text() }},
		"a number":   {marshal(t, 5), func(d der) { d.integer() }},
		"flags":      {marshal(t, asn1.BitString{Bytes: []byte{0x80}, BitLength: 8}), func(d der) { d.flags() }},
		"a time":     {element(cryptoasn1.GeneralizedTime, []byte("20260101000000Z")), func(d der) { d.time() }},
	} {
		readable := func(encoded []byte) bool {
			d := newDER(encoded)
			tc.read(d)
			return !*d.bad
		}
		require.True(t, readable(tc.encoded), name)
		require.False(t, readable(append(bytes.Clone(tc.encoded), 0)), "%s with something after it", name)
		require.False(t, readable(tc.encoded[:len(tc.encoded)-1]), "%s cut short", name)
		require.False(t, readable(nil), "%s left out", name)
	}

	d := newDER(element(cryptoasn1.GeneralizedTime, []byte("20260101010000+0100")))
	d.time()
	require.True(t, *d.bad, "a time that is not in UTC")
}

// Clients disagree on whether the unsigned 32-bit fields have a sign. RFC 4120 section 5.2.8
// allows more than 32 flags, and the missing ones of a short set are zero.
func TestReadsNumbersAndFlags(t *testing.T) {
	for v, want := range map[int64]int32{0: 0, -1: -1, math.MaxInt32 + 1: math.MinInt32, math.MaxUint32: -1, math.MinInt32: math.MinInt32} {
		d := newDER(integer(v))
		require.Equal(t, want, d.word())
		require.False(t, *d.bad, "%d", v)
	}
	for _, v := range []int64{math.MinInt32 - 1, math.MaxUint32 + 1} {
		d := newDER(integer(v))
		d.word()
		require.True(t, *d.bad, "%d", v)
	}
	for _, tc := range []struct {
		bits []byte
		size int
		set  []int
	}{{[]byte{0x80, 0, 0, 0x01}, 32, []int{0, 31}}, {[]byte{0x40}, 2, []int{1}}, {[]byte{0, 0, 0, 0x02, 0xFF}, 40, []int{30}}} {
		d := newDER(marshal(t, asn1.BitString{Bytes: tc.bits, BitLength: tc.size}))
		read := d.flags()
		require.False(t, *d.bad)
		for flag := range 32 {
			require.Equal(t, slices.Contains(tc.set, flag), read.has(flag), "flag %d of %x", flag, tc.bits)
		}
	}
}
