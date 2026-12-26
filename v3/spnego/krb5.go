package spnego

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"fmt"
	"strings"
	"time"

	"github.com/jcmturner/gokrb5/v8/iana"
	"github.com/jcmturner/gokrb5/v8/iana/asnAppTag"
	"github.com/jcmturner/gokrb5/v8/iana/chksumtype"
	"github.com/jcmturner/gokrb5/v8/iana/errorcode"
	"github.com/jcmturner/gokrb5/v8/iana/flags"
	"github.com/jcmturner/gokrb5/v8/iana/msgtype"
	"github.com/jcmturner/gokrb5/v8/messages"
	"github.com/jcmturner/gokrb5/v8/types"
	cryptoasn1 "golang.org/x/crypto/cryptobyte/asn1"
)

const (
	// maxNameParts limits the components in the name of a client or a service. Each one takes
	// far more memory than the two bytes that it can arrive in.
	maxNameParts = 32
	// wellKnown is the first part of the names that RFC 6111 section 3 reserves. The codes are
	// for an unsupported principal, an unsupported realm, and a principal with such a realm in
	// its name.
	wellKnown         = "WELLKNOWN"
	principalUnknown  = 82
	realmUnknown      = 83
	principalReserved = 84
)

// refuse returns the reason for refusing credentials, with the code of RFC 4120 section 7.5.9
// for the client. The text is for this service's own diagnostics.
func refuse(code int32, format string, args ...any) error {
	return messages.KRBError{
		PVNO:      iana.PVNO,
		MsgType:   msgtype.KRB_ERROR,
		ErrorCode: code,
		EText:     fmt.Sprintf(format, args...),
	}
}

// sealed is an EncryptedData, RFC 4120 section 5.2.9.
type sealed struct {
	etype int32
	// kvno is zero if the message names no version.
	kvno   uint32
	cipher []byte
}

func (d der) sealed() (s sealed) {
	seq := d.sequence()
	s.etype = seq.field(0).word()
	s.kvno = uint32(seq.optional(1).word()) //nolint:gosec // see word
	s.cipher = seq.field(2).octets()
	return s
}

func (d der) principal() (name types.PrincipalName) {
	seq := d.sequence()
	name.NameType = seq.field(0).word()
	for parts := seq.field(1).sequence(); parts.more(); {
		part := parts.next(cryptoasn1.GeneralString)
		name.NameString = append(name.NameString, string(part.rest))
		d.check(len(name.NameString) <= maxNameParts)
	}
	if *d.bad {
		return types.PrincipalName{}
	}
	return name
}

func principalName(name types.PrincipalName) []byte {
	parts := make([][]byte, len(name.NameString))
	for i, part := range name.NameString {
		parts[i] = generalString(part)
	}
	return element(cryptoasn1.SEQUENCE,
		element(contextTag(0), integer(int64(name.NameType))),
		element(contextTag(1), element(cryptoasn1.SEQUENCE, parts...)),
	)
}

func reservedRealm(realm string) bool { return strings.HasPrefix(realm, wellKnown+":") }

// encryptionKey copies the key, because it outlives the message.
func (d der) encryptionKey() (key types.EncryptionKey) {
	seq := d.sequence()
	key.KeyType = seq.field(0).word()
	key.KeyValue = bytes.Clone(seq.field(1).octets())
	return key
}

func (d der) checksum() *types.Checksum {
	seq := d.sequence()
	return &types.Checksum{CksumType: seq.field(0).word(), Checksum: seq.field(1).octets()}
}

// hostAddresses copies the addresses for the same reason.
func (d der) hostAddresses() (addresses []types.HostAddress) {
	for list := d.sequence(); list.more(); {
		seq := list.next(cryptoasn1.SEQUENCE)
		addresses = append(addresses, types.HostAddress{AddrType: seq.field(0).word(), Address: bytes.Clone(seq.field(1).octets())})
	}
	return addresses
}

func (d der) authorizationData() (elements types.AuthorizationData) {
	for list := d.sequence(); list.more(); {
		seq := list.next(cryptoasn1.SEQUENCE)
		elements = append(elements, types.AuthorizationDataEntry{ADType: seq.field(0).word(), ADData: seq.field(1).octets()})
	}
	return elements
}

// apReq is the cleartext of a KRB_AP_REQ and of the ticket in it, RFC 4120 sections 5.5.1 and
// 5.3. None of it has been verified.
type apReq struct {
	mutual        bool
	useSessionKey bool
	realm         string
	sname         types.PrincipalName
	ticket        sealed
	authenticator sealed
}

// parseAPReq reports a wrong message type first and a wrong version second, in the order of
// RFC 4120 section 3.2.3.
func parseAPReq(b []byte) (req apReq, err error) {
	d := newDER(b)
	seq := d.only(applicationTag(asnAppTag.APREQ)).sequence()
	version, msgType := seq.field(0).integer(), seq.field(1).integer()
	options := seq.field(2).flags()
	req.useSessionKey = options.has(flags.APOptionUseSessionKey)
	req.mutual = options.has(flags.APOptionMutualRequired)

	ticket := seq.field(3).only(applicationTag(asnAppTag.Ticket)).sequence()
	ticketVersion := ticket.field(0).integer()
	req.realm = ticket.field(1).text()
	req.sname = ticket.field(2).principal()
	req.ticket = ticket.field(3).sealed()

	req.authenticator = seq.field(4).sealed()
	switch {
	case *d.bad:
		return req, refuse(errorcode.KRB_AP_ERR_MSG_TYPE, "the request does not decode as a KRB_AP_REQ")
	case msgType != msgtype.KRB_AP_REQ:
		return req, refuse(errorcode.KRB_AP_ERR_MSG_TYPE, "message type %d", msgType)
	case version != iana.PVNO || ticketVersion != iana.PVNO:
		return req, refuse(errorcode.KRB_AP_ERR_BADVERSION, "protocol version %d, ticket version %d", version, ticketVersion)
	default:
		return req, nil
	}
}

// parseTicketPart decodes the encrypted part of a ticket, RFC 4120 section 5.3. It ignores
// bytes after the message, because triple DES adds padding.
func parseTicketPart(b []byte) (t ticket, err error) {
	d := newDER(b)
	seq := d.next(applicationTag(asnAppTag.EncTicketPart)).sequence()
	t.flags = seq.field(0).flags()
	t.key = seq.field(1).encryptionKey()
	t.ClientRealm = seq.field(2).text()
	t.Client = seq.field(3).principal()
	transited := seq.field(4).sequence()
	t.transitedType = transited.field(0).word()
	t.transited = string(transited.field(1).octets())
	t.AuthTime = seq.field(5).time()
	t.StartTime = cmp.Or(seq.optional(6).time(), t.AuthTime)
	t.EndTime = seq.field(7).time()
	t.RenewTill = seq.optional(8).time()
	t.Addresses = seq.optional(9).hostAddresses()
	t.AuthorizationData = seq.optional(10).authorizationData()
	seq.added(10)
	if *d.bad {
		return t, refuse(errorcode.KRB_ERR_GENERIC, "the ticket does not decode")
	}
	return t, nil
}

// authenticator is what the client encrypts to prove that it has the session key, RFC 4120
// section 5.5.1.
type authenticator struct {
	version int64
	crealm  string
	cname   types.PrincipalName
	// checksum is nil if the client sent none.
	checksum *types.Checksum
	cusec    int64
	ctime    time.Time
	// subKey is empty if the client chose none.
	subKey types.EncryptionKey
	// seqNumber is zero if the client sent none. numbered tells whether it did.
	seqNumber uint32
	numbered  bool
	authData  types.AuthorizationData
}

// timed reports whether cusec is in the range of 0 to 999999, RFC 4120 section 5.2.4.
func (a *authenticator) timed() bool {
	return a.cusec >= 0 && a.cusec < int64(time.Second/time.Microsecond)
}

// made is the time of the authenticator, by the client's clock.
func (a *authenticator) made() time.Time {
	return a.ctime.Add(time.Duration(a.cusec) * time.Microsecond)
}

// gssFields returns the fields that RFC 4121 section 4.1.1 puts in place of a checksum, or nil
// if they are missing.
func (a *authenticator) gssFields() []byte {
	if a.checksum == nil || a.checksum.CksumType != chksumtype.GSSAPI {
		return nil
	}
	fields := a.checksum.Checksum
	if len(fields) < gssFieldsEnd || binary.LittleEndian.Uint32(fields) != gssFlagsAt-gssBindingAt {
		return nil
	}
	return fields
}

func parseAuthenticator(b []byte) (auth authenticator, err error) {
	d := newDER(b)
	seq := d.next(applicationTag(asnAppTag.Authenticator)).sequence()
	auth.version = seq.field(0).integer()
	auth.crealm = seq.field(1).text()
	auth.cname = seq.field(2).principal()
	if checksum := seq.optional(3); checksum.bad != nil {
		auth.checksum = checksum.checksum()
	}
	auth.cusec = seq.field(4).integer()
	auth.ctime = seq.field(5).time()
	auth.subKey = seq.optional(6).encryptionKey()
	seqNumber := seq.optional(7)
	auth.seqNumber, auth.numbered = uint32(seqNumber.word()), seqNumber.bad != nil //nolint:gosec // see word
	auth.authData = seq.optional(8).authorizationData()
	seq.added(8)
	if *d.bad {
		return auth, refuse(errorcode.KRB_ERR_GENERIC, "the authenticator does not decode")
	}
	return auth, nil
}
