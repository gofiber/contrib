package spnego

import (
	"bytes"
	"crypto/hmac"
	"encoding/binary"
	"math"
	"strings"
	"time"

	"github.com/jcmturner/gokrb5/v8/credentials"
	"github.com/jcmturner/gokrb5/v8/crypto"
	"github.com/jcmturner/gokrb5/v8/crypto/rfc4757"
	"github.com/jcmturner/gokrb5/v8/iana/chksumtype"
	"github.com/jcmturner/gokrb5/v8/iana/errorcode"
	"github.com/jcmturner/gokrb5/v8/iana/keyusage"
	"github.com/jcmturner/gokrb5/v8/types"
)

// The buffers of a Privilege Attribute Certificate that are used here, MS-PAC section 2.4.
const (
	pacLogonInfo      = 1
	pacServerChecksum = 6
	pacKDCChecksum    = 7
	pacClientInfo     = 10
)

// pacSignatureType is the size of the type at the start of a signature, MS-PAC section 2.8.
const pacSignatureType = 4

// pacBuffers maps the type of a buffer to its content.
type pacBuffers [pacClientInfo + 1][]byte

// readPAC verifies a PAC against the service key and the ticket that it came in, and returns
// the client's logon information. The result is nil for a PAC without any, which MIT Kerberos
// has put in every ticket since 1.20.
func readPAC(raw []byte, key types.EncryptionKey, client types.PrincipalName, authTime time.Time) (*credentials.ADCredentials, error) {
	// A copy, because the signatures were computed with the signature fields zeroed.
	signed := bytes.Clone(raw)
	buffers, ok := splitPAC(signed)
	if !ok {
		return nil, refuse(errorcode.KRB_ERR_GENERIC, "the PAC does not decode")
	}
	kind, signature, ok := pacSignature(buffers[pacServerChecksum], key.KeyType)
	if !ok {
		return nil, refuse(errorcode.KRB_AP_ERR_INAPP_CKSUM, "the PAC has no usable server signature")
	}
	if len(buffers[pacKDCChecksum]) < pacSignatureType {
		return nil, refuse(errorcode.KRB_AP_ERR_INAPP_CKSUM, "the PAC has no KDC signature")
	}
	signature = bytes.Clone(signature)
	// The types are left in place. The KDC's signature may have a type that is unknown here,
	// with the identifier of a read-only domain controller after it.
	clear(buffers[pacServerChecksum][pacSignatureType:])
	clear(buffers[pacKDCChecksum][pacSignatureType:])
	if want, err := pacChecksum(key, kind, signed); err != nil || !hmac.Equal(want, signature) {
		return nil, refuse(errorcode.KRB_AP_ERR_MODIFIED, "the PAC signature does not verify")
	}
	if !pacIsFor(buffers[pacClientInfo], client, authTime) {
		return nil, refuse(errorcode.KRB_AP_ERR_BADMATCH, "the PAC was not issued for this ticket")
	}
	if buffers[pacLogonInfo] == nil {
		return nil, nil //nolint:nilnil // documented above
	}
	ad, ok := parseLogonInfo(buffers[pacLogonInfo])
	if !ok {
		return nil, refuse(errorcode.KRB_ERR_GENERIC, "the PAC's logon information does not decode")
	}
	return ad, nil
}

// splitPAC finds the buffers in the PACTYPE layout of MS-PAC section 2.3. If there are two of
// a type, section 2.4 has the first one count. No KDC sends two, and they are refused here, as
// in MIT Kerberos: a KDC on the way may have checked only one of them, and this reader could
// pick the other.
func splitPAC(raw []byte) (buffers pacBuffers, ok bool) {
	const headerSize, entrySize = 8, 16
	if len(raw) < headerSize {
		return buffers, false
	}
	size := uint64(len(raw))
	count, version := binary.LittleEndian.Uint32(raw), binary.LittleEndian.Uint32(raw[4:])
	if version != 0 || uint64(count) > (size-headerSize)/entrySize {
		return buffers, false
	}
	for entries := raw[headerSize : headerSize+entrySize*int(count)]; len(entries) > 0; entries = entries[entrySize:] {
		length, offset := uint64(binary.LittleEndian.Uint32(entries[4:])), binary.LittleEndian.Uint64(entries[8:])
		if offset > size || length > size-offset {
			return buffers, false
		}
		switch kind := binary.LittleEndian.Uint32(entries); kind {
		case pacLogonInfo, pacServerChecksum, pacKDCChecksum, pacClientInfo:
			if buffers[kind] != nil {
				return buffers, false
			}
			buffers[kind] = raw[offset : offset+length]
		}
	}
	return buffers, true
}

// pacSignature splits a PAC_SIGNATURE_DATA, MS-PAC section 2.8. KDCs use
// KERB_CHECKSUM_HMAC_MD5 with keys of any type, and every other checksum only with keys of its
// own type. The type determines the length, because more data may follow.
func pacSignature(buffer []byte, keyType int32) (kind int32, value []byte, ok bool) {
	if len(buffer) < pacSignatureType {
		return 0, nil, false
	}
	kind = int32(binary.LittleEndian.Uint32(buffer)) //nolint:gosec // checksum types are signed
	et, err := crypto.GetChksumEtype(kind)
	if err != nil || kind != chksumtype.KERB_CHECKSUM_HMAC_MD5 && et.GetETypeID() != keyType {
		return 0, nil, false
	}
	size := et.GetHMACBitLength() / 8
	if len(buffer) < pacSignatureType+size {
		return 0, nil, false
	}
	return kind, buffer[pacSignatureType : pacSignatureType+size], true
}

// pacChecksum computes the signature as the KDC did.
func pacChecksum(key types.EncryptionKey, kind int32, message []byte) ([]byte, error) {
	if kind == chksumtype.KERB_CHECKSUM_HMAC_MD5 {
		return rfc4757.Checksum(key.KeyValue, keyusage.KERB_NON_KERB_CKSUM_SALT, message) //nolint:wrapcheck // reported as one failure
	}
	return keyedChecksum(key, keyusage.KERB_NON_KERB_CKSUM_SALT, message)
}

// pacIsFor compares PAC_CLIENT_INFO, MS-PAC section 2.7, with the ticket.
func pacIsFor(info []byte, client types.PrincipalName, authTime time.Time) bool {
	const headerSize = 10
	const ticksPerSecond, unixEpoch = 10_000_000, 11_644_473_600
	if len(info) < headerSize {
		return false
	}
	fileTime, size, name := binary.LittleEndian.Uint64(info), int(binary.LittleEndian.Uint16(info[8:])), info[headerSize:]
	if size > len(name) || fileTime > math.MaxInt64 || int64(fileTime/ticksPerSecond)-unixEpoch != authTime.Unix() {
		return false
	}
	written := decodeUTF16(name[:size])
	return written == client.PrincipalNameString() || written == quotedName(client)
}

// mitQuoting is how MIT's KDC escapes a component of a name, so that a separator inside it is
// not taken for the end. Other KDCs do not escape.
var mitQuoting = strings.NewReplacer("/", `\/`, `\`, `\\`, "\t", `\t`, "\n", `\n`, "\b", `\b`, "\x00", `\0`)

func quotedName(name types.PrincipalName) string {
	parts := make([]string, len(name.NameString))
	for i, part := range name.NameString {
		parts[i] = mitQuoting.Replace(part)
	}
	return strings.Join(parts, "/")
}
