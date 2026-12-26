package spnego

import (
	"bytes"
	"crypto"
	"crypto/hmac"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/jcmturner/gokrb5/v8/iana/keyusage"
	"github.com/jcmturner/gokrb5/v8/types"
	cryptoasn1 "golang.org/x/crypto/cryptobyte/asn1"
)

// mechanism is the DER content of an object identifier, compared without decoding.
type mechanism string

const (
	mechSPNEGO mechanism = "\x2b\x06\x01\x05\x05\x02"
	mechKRB5   mechanism = "\x2a\x86\x48\x86\xf7\x12\x01\x02\x02"
	// mechMSKRB5 is KRB5 with one digit lost to a 16-bit overflow in Windows
	// 2000, which Windows still lists first.
	mechMSKRB5 mechanism = "\x2a\x86\x48\x82\xf7\x12\x01\x02\x02"
)

// kerberosMechanism returns the constant for a Kerberos mechanism, or "" for any other. A
// constant does not keep the request's buffer alive.
func kerberosMechanism(oid []byte) mechanism {
	switch mechanism(oid) {
	case mechKRB5:
		return mechKRB5
	case mechMSKRB5:
		return mechMSKRB5
	default:
		return ""
	}
}

// tokenID is the type of message in a KRB5 context token, RFC 4121 section 4.1.
type tokenID uint16

const (
	tokenAPReq    tokenID = 0x0100
	tokenAPRep    tokenID = 0x0200
	tokenKRBError tokenID = 0x0300
)

// frameToken applies the framing of RFC 2743 section 3.1 to a KRB5 message.
func frameToken(mech mechanism, id tokenID, message []byte) []byte {
	return element(applicationTag(0),
		element(cryptoasn1.OBJECT_IDENTIFIER, []byte(mech)),
		[]byte{byte(id >> 8), byte(id)},
		message,
	)
}

// MIC tokens, RFC 4121 section 4.2.6.1.
const (
	micHeaderSize     = 16
	micSentByAcceptor = 0x01
	micAcceptorSubkey = 0x04
	// micKnownFlags are the flags that RFC 4121 section 4.2.2 defines.
	micKnownFlags = 0x07
)

var (
	errBadMIC    = errors.New("the mechListMIC does not verify")
	errLegacyMIC = errors.New("the mechListMIC formats of RC4 and triple DES are not supported")

	errTwoBindings = errors.New("the authenticator's checksum has more than one channel binding extension")
)

// messageKey is the key for the MIC tokens of an exchange.
type messageKey struct {
	types.EncryptionKey
	// flags is micAcceptorSubkey if this service chose the key.
	flags byte
}

func micHeader(flags byte, seqNumber uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte{0x04, 0x04, flags, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}, seqNumber)
}

// signMIC is this acceptor's GSS_GetMIC.
func signMIC(key messageKey, seqNumber uint32, message []byte) ([]byte, error) {
	if !isAES(key.KeyType) {
		return nil, errLegacyMIC
	}
	header := micHeader(micSentByAcceptor|key.flags, uint64(seqNumber))
	sum, err := keyedChecksum(key.EncryptionKey, keyusage.GSSAPI_ACCEPTOR_SIGN, message, header)
	return append(header, sum...), err
}

// verifyMIC checks a MIC made by the client. It does not check the sequence number: a MIC in a
// request of its own is made with a key that is new for each exchange.
func verifyMIC(key messageKey, message, token []byte) error {
	if !isAES(key.KeyType) {
		return errLegacyMIC
	}
	if len(token) < micHeaderSize {
		return errBadMIC
	}
	header, sum := token[:micHeaderSize], token[micHeaderSize:]
	// The known flags have to be those of the key. Unknown flags are ignored.
	if !bytes.Equal(header[:8], micHeader(header[2]&^micKnownFlags|key.flags, 0)[:8]) {
		return errBadMIC
	}
	want, err := keyedChecksum(key.EncryptionKey, keyusage.GSSAPI_INITIATOR_SIGN, message, header)
	if err != nil || !hmac.Equal(want, sum) {
		return errBadMIC
	}
	return nil
}

// The address types that clients write if they leave the addresses out of a binding. Most
// write zero. Java writes GSS_C_AF_NULLADDR, as RFC 2744 section 3.11 recommends.
const (
	addressUnspecified = 0
	addressNull        = 255
)

// bindingMessage encodes a binding without addresses for hashing, RFC 4121 section 4.1.1.2.
func bindingMessage(addressType uint32, data []byte) []byte {
	message := make([]byte, 0, 20+len(data))
	for _, field := range [...]uint32{addressType, 0, addressType, 0, uint32(len(data))} { //nolint:gosec // a certificate hash
		message = binary.LittleEndian.AppendUint32(message, field)
	}
	return append(message, data...)
}

// skipCredential returns what follows the delegated credential in an authenticator's checksum,
// RFC 4121 section 4.1.1, and whether the credential is there and complete.
func skipCredential(fields []byte) (rest []byte, whole bool) {
	const header, delegation = 4, 1
	if len(fields) < header {
		return nil, false
	}
	size := header + int(binary.LittleEndian.Uint16(fields[2:]))
	if size > len(fields) {
		return nil, false
	}
	return fields[size:], binary.LittleEndian.Uint16(fields) == delegation
}

// bindingExtension finds the channel binding extension in an authenticator's checksum, after
// the flags or the delegated credential. RFC 6542 section 3.1 allows one. If it does not
// decode, it counts as missing. That is safe, because a client that relies on it fills the MD5
// field with a value that matches no channel.
func bindingExtension(rest []byte) (mic []byte, err error) {
	const extensionHeader, channelBinding = 8, 0
	for len(rest) >= extensionHeader {
		kind, size := binary.BigEndian.Uint32(rest), uint64(binary.BigEndian.Uint32(rest[4:]))
		rest = rest[extensionHeader:]
		if size > uint64(len(rest)) {
			break
		}
		if kind == channelBinding && size > 0 {
			if mic != nil {
				return nil, errTwoBindings
			}
			mic = rest[:size]
		}
		rest = rest[size:]
	}
	return mic, nil
}

// TLSServerEndPoint is the tls-server-end-point channel binding of RFC 5929 for
// the certificate a TLS endpoint presents, for use in Config.ChannelBindings.
// Behind a proxy that terminates TLS, that is the proxy's certificate.
func TLSServerEndPoint(cert *x509.Certificate) ([]byte, error) {
	var hash crypto.Hash
	switch cert.SignatureAlgorithm {
	case x509.MD5WithRSA, x509.SHA1WithRSA, x509.DSAWithSHA1, x509.ECDSAWithSHA1,
		x509.SHA256WithRSA, x509.SHA256WithRSAPSS, x509.DSAWithSHA256, x509.ECDSAWithSHA256:
		hash = crypto.SHA256
	case x509.SHA384WithRSA, x509.SHA384WithRSAPSS, x509.ECDSAWithSHA384:
		hash = crypto.SHA384
	case x509.SHA512WithRSA, x509.SHA512WithRSAPSS, x509.ECDSAWithSHA512:
		hash = crypto.SHA512
	default:
		return nil, fmt.Errorf("RFC 5929 defines no tls-server-end-point for a %s certificate", cert.SignatureAlgorithm)
	}
	h := hash.New()
	h.Write(cert.Raw)
	return h.Sum([]byte("tls-server-end-point:")), nil
}
