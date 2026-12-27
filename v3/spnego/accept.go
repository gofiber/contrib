package spnego

import (
	"bytes"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/md5" //nolint:gosec // RFC 4121 section 4.1.1.2 fixes MD5 for channel bindings
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/jcmturner/gokrb5/v8/credentials"
	"github.com/jcmturner/gokrb5/v8/crypto"
	"github.com/jcmturner/gokrb5/v8/iana"
	"github.com/jcmturner/gokrb5/v8/iana/addrtype"
	"github.com/jcmturner/gokrb5/v8/iana/adtype"
	"github.com/jcmturner/gokrb5/v8/iana/asnAppTag"
	"github.com/jcmturner/gokrb5/v8/iana/chksumtype"
	"github.com/jcmturner/gokrb5/v8/iana/errorcode"
	"github.com/jcmturner/gokrb5/v8/iana/flags"
	"github.com/jcmturner/gokrb5/v8/iana/keyusage"
	"github.com/jcmturner/gokrb5/v8/iana/msgtype"
	"github.com/jcmturner/gokrb5/v8/keytab"
	"github.com/jcmturner/gokrb5/v8/types"
	cryptoasn1 "golang.org/x/crypto/cryptobyte/asn1"
)

const (
	// defaultClockSkew is the recommendation of RFC 4120 section 8.2.
	defaultClockSkew = 5 * time.Minute
	// maxClockSkew caps Config.MaxClockSkew. Three times this still fits in a time.Duration.
	maxClockSkew = 90 * 365 * 24 * time.Hour
	// flagAnonymous marks an anonymous ticket, RFC 8062 section 3. Old Heimdal KDCs call the
	// anonymous client plain "anonymous", which could also be an account, so for their tickets
	// the flag is the only sign.
	flagAnonymous = 16
	// adCAMMAC is an authorization data type of RFC 7751. A service may ignore it.
	adCAMMAC = 96
	// adAPOptions holds options that a client puts in its authenticator. optionCBT says that
	// it supports channel bindings, MS-KILE section 3.2.5.8.
	adAPOptions = 143
	optionCBT   = 0x4000
	// The flags of RFC 4121 section 4.1.1.1 that matter here.
	gssDeleg  = 1
	gssMutual = 2
	gssInteg  = 32
	// Offsets of the fields in RFC 4121 section 4.1.1, after the length of the binding.
	gssBindingAt = 4
	gssFlagsAt   = gssBindingAt + md5.Size
	gssFieldsEnd = gssFlagsAt + 4
	// usageBindingMIC is the key usage of RFC 6542 section 3.2.
	usageBindingMIC = 43
	// maxTickets is the minimum number of opened tickets to remember. A ticket takes 1 to 2
	// KB, plus 64 bytes for each group its client is in. A client can have its KDC add a list
	// of addresses, which grows that to 24 KB with headers of 8 KB. As many clients can be
	// waiting to send a MIC, and each of those holds its ticket and, if CheckTicket is set,
	// the ticket as it was sent: 30 KB in all.
	maxTickets = 512
)

// acceptor validates credentials. It holds the configuration and what requests share.
type acceptor struct {
	cfg  Config
	skew time.Duration
	// principal selects the key for every ticket. If it is nil, the ticket's service name
	// does.
	principal *types.PrincipalName
	replays   *replayMemory
	// counters is the Storage.
	counters fiber.IncrementStorage
	openings recent[connection, opening]
	unsigned recent[connection, unsigned]
	tickets  recent[ticketID, *ticket]
}

// attempt is the validation of one request's credentials.
type attempt struct {
	*acceptor
	ctx fiber.Ctx
	// keytab is nil if there is none, or if the lookup failed for the reason in lost.
	keytab *keytab.Keytab
	lost   *fault
	// now is when the request came, and before is a clock reading taken just ahead of it. Each
	// holds the wall clock and the monotonic clock, and the process may be suspended between
	// reading the two. The age of a request uses the wall clock, and the age of the records
	// uses the monotonic one. With a single reading the records could seem to go back further
	// than they do.
	before, now time.Time
	// Test seam for later readings of the clock.
	nowFn func() time.Time
}

// ticketID is the SHA-256 of a ticket's ciphertext.
type ticketID [sha256.Size]byte

// ticket is a ticket that this service has decrypted. Accepted tickets are cached, so a client
// pays for the decryption and the PAC only once. A cached ticket is shared between requests
// and must not be modified.
type ticket struct {
	// Ticket lacks the service's name and the other fields that belong to one request.
	Ticket
	// key is the session key. serviceKey is the service's key that decrypted the ticket.
	key, serviceKey types.EncryptionKey
	// ad is the PAC's logon information, nil if there is none.
	ad *credentials.ADCredentials
}

// channel describes the TLS channel that the client says it is using.
type channel struct {
	// binding comes from the authenticator's checksum, RFC 4121 section 4.1.1. All zeros means
	// none.
	binding [md5.Size]byte
	// mic is the same binding signed with key, which RFC 6542 adds because MD5 is weak. It
	// takes precedence if the client sends it.
	mic []byte
	key types.EncryptionKey
	// aware is set if the client says that it sends a binding whenever it has a channel.
	aware bool
}

func (c channel) bound() bool { return c.mic != nil || c.binding != [md5.Size]byte{} }

func (c channel) boundTo(data []byte) bool {
	return slices.ContainsFunc([]uint32{addressUnspecified, addressNull}, func(addressType uint32) bool {
		message := bindingMessage(addressType, data)
		if c.mic == nil {
			return md5.Sum(message) == c.binding //nolint:gosec // see the import
		}
		want, err := keyedChecksum(c.key, usageBindingMIC, message)
		return err == nil && hmac.Equal(want, c.mic)
	})
}

// exchange is one KRB_AP_REQ, filled in as it is verified.
type exchange struct {
	req apReq
	// sessionKeys returns the application's user-to-user keys. It is nil until they are
	// needed.
	sessionKeys func() ([]UserToUserKey, error)
	// ticket and auth are nil until they have been decrypted.
	ticket *ticket
	auth   *authenticator
	// id identifies the ticket. known is set if the ticket has been accepted before.
	id    ticketID
	known bool
	// stale is why the authenticator is not fresh, nil if it is.
	stale   error
	channel channel
	// gssFlags are from the authenticator's checksum, RFC 4121 section 4.1.1.
	gssFlags uint32
	// subkey is the key that this service asserts, empty if it uses the client's.
	subkey types.EncryptionKey
	// seqNumber is the first sequence number that this service signs with.
	seqNumber uint32
}

// verifications run in the order of RFC 4120 section 3.2.3, followed by the rules that go
// beyond it. The rules on who may sign in run later, in admit.
var verifications = [...]func(attempt, *exchange) error{
	attempt.openTicket,
	attempt.openAuthenticator,
	attempt.checkAddress,
	attempt.checkFreshness,
	attempt.checkValidity,
	attempt.checkNames,
	attempt.checkKeyTypes,
	attempt.checkChecksum,
	attempt.checkBinding,
	attempt.vet,
}

// accept validates a KRB_AP_REQ. It returns the exchange with a refusal too, because the reply
// to the client depends on it.
func (a attempt) accept(message []byte) (*exchange, error) {
	x := &exchange{}
	var err error
	if x.req, err = parseAPReq(message); err != nil {
		return x, err
	}
	for _, verify := range verifications {
		if err = verify(a, x); err != nil {
			return x, err
		}
	}
	if !x.known {
		x.ticket.AuthorizationData = nil // already read, and most of the ticket's size
		a.tickets.put(x.id, x.ticket)
	}
	return x, nil
}

func (a attempt) openTicket(x *exchange) error {
	if a.lost != nil {
		return a.lost
	}
	var room [4]types.EncryptionKey
	x.id = sha256.Sum256(x.req.ticket.cipher)
	if t, ok := a.tickets.get(x.id); ok && t.Realm == x.req.realm {
		if ring, err := a.keysFor(x, &t.serviceKey, room[:0]); err == nil && len(ring.keys) > 0 {
			x.ticket, x.known = t, true
			return nil
		}
	}
	ring, err := a.keysFor(x, nil, room[:0])
	if err != nil {
		return err
	}
	t, err := ring.open(&x.req)
	if err != nil {
		return err
	}
	t.serviceKey.KeyValue = bytes.Clone(t.serviceKey.KeyValue) // the slice belongs to the application
	x.ticket = new(t)
	return nil
}

func sameKey(a, b types.EncryptionKey) bool {
	return a.KeyType == b.KeyType && bytes.Equal(a.KeyValue, b.KeyValue)
}

func (a attempt) openAuthenticator(x *exchange) error {
	plaintext, err := unseal(x.ticket.key, keyusage.AP_REQ_AUTHENTICATOR, x.req.authenticator.cipher)
	switch {
	case errors.Is(err, errIntegrity):
		return refuse(errorcode.KRB_AP_ERR_BAD_INTEGRITY, "the session key does not open the authenticator")
	case err != nil:
		return refuse(errorcode.KRB_ERR_GENERIC, "the session key is unusable: %v", err)
	}
	auth, err := parseAuthenticator(plaintext)
	if err != nil {
		return err
	}
	x.auth, x.seqNumber = &auth, auth.seqNumber
	if fields := auth.gssFields(); fields != nil {
		x.gssFlags = binary.LittleEndian.Uint32(fields[gssFlagsAt:])
	}
	// From here on the authenticator counts as used, whatever else is wrong with the request.
	// Otherwise a request refused here could be sent to a server whose rules it passes.
	x.stale = a.use(x)
	failure, failed := errors.AsType[*fault](x.stale)
	switch {
	case failed:
		return failure
	case auth.version != iana.PVNO:
		return refuse(errorcode.KRB_AP_ERR_BADVERSION, "authenticator version %d", auth.version)
	case !auth.cname.Equal(x.ticket.Client) || auth.crealm != x.ticket.ClientRealm:
		return refuse(errorcode.KRB_AP_ERR_BADMATCH, "the ticket was not issued to the client that sent it")
	default:
		return nil
	}
}

// checkNames refuses reserved names, such as that of the anonymous client. RFC 6111 section 3
// requires this of a service that does not know what the name means.
func (attempt) checkNames(x *exchange) error {
	for _, party := range [...]struct {
		is, realm string
		name      types.PrincipalName
	}{
		{"client", x.ticket.ClientRealm, x.ticket.Client},
		{"service", x.req.realm, x.req.sname},
	} {
		if len(party.name.NameString) > 1 && party.name.NameString[0] == wellKnown {
			return refuse(principalUnknown, "the %s %q is a well-known principal, and none is supported", party.is, party.name.PrincipalNameString())
		}
		if slices.ContainsFunc(party.name.NameString, reservedRealm) {
			return refuse(principalReserved, "the %s %q has a well-known realm in its name, and none is supported", party.is, party.name.PrincipalNameString())
		}
		if reservedRealm(party.realm) {
			return refuse(realmUnknown, "the %s's realm %q is a well-known one, and none is supported", party.is, party.realm)
		}
	}
	return nil
}

// checkKeyTypes applies RequireAES to all keys of an exchange.
func (a attempt) checkKeyTypes(x *exchange) error {
	if !a.cfg.RequireAES {
		return nil
	}
	for _, key := range [...]struct {
		what  string
		etype int32
	}{
		{"the ticket", x.ticket.serviceKey.KeyType},
		{"the session key", x.ticket.key.KeyType},
		{"the client's subkey", x.messageKey().KeyType},
	} {
		if !isAES(key.etype) {
			return refuse(errorcode.KRB_ERR_GENERIC, "%s is of encryption type %d, and RequireAES is set", key.what, key.etype)
		}
	}
	return nil
}

// checkChecksum reads the GSS-API fields from the authenticator's checksum. RFC 4121 section
// 4.1.1 requires those and a sequence number. Some clients leave the checksum out, and others
// send a real one that covers no data.
func (a attempt) checkChecksum(x *exchange) error {
	strict, checksum := a.cfg.StrictCompliance, x.auth.checksum
	switch missing := checksum == nil || checksum.CksumType != chksumtype.GSSAPI; {
	case strict && missing:
		return refuse(errorcode.KRB_AP_ERR_INAPP_CKSUM, "the authenticator has no GSS-API checksum, and StrictCompliance is set")
	case strict && !x.auth.numbered:
		return refuse(errorcode.KRB_AP_ERR_BADSEQ, "the authenticator has no sequence number, and StrictCompliance is set")
	case checksum == nil:
		return nil
	case missing:
		return x.verifyChecksum(checksum)
	}
	fields := x.auth.gssFields()
	if fields == nil {
		return refuse(errorcode.KRB_AP_ERR_INAPP_CKSUM, "the authenticator's GSS-API checksum does not decode")
	}
	rest := fields[gssFieldsEnd:]
	if x.gssFlags&gssDeleg != 0 {
		var whole bool
		if rest, whole = skipCredential(rest); strict && !whole {
			return refuse(errorcode.KRB_AP_ERR_INAPP_CKSUM, "the authenticator's GSS-API checksum speaks of a credential that is not there, and StrictCompliance is set")
		}
	}
	mic, err := bindingExtension(rest)
	if err != nil {
		return refuse(errorcode.KRB_AP_ERR_INAPP_CKSUM, "%v", err)
	}
	x.channel = channel{
		binding: [md5.Size]byte(fields[gssBindingAt:gssFlagsAt]),
		mic:     bytes.Clone(mic),
		key:     x.messageKey().EncryptionKey,
	}
	return nil
}

func (x *exchange) verifyChecksum(checksum *types.Checksum) error {
	et, err := crypto.GetEtype(x.ticket.key.KeyType)
	if err != nil || et.GetHashID() != checksum.CksumType {
		return refuse(errorcode.KRB_AP_ERR_INAPP_CKSUM, "the authenticator's checksum is of type %d", checksum.CksumType)
	}
	want, err := keyedChecksum(x.ticket.key, keyusage.AP_REQ_AUTHENTICATOR_CHKSUM)
	if err != nil || !hmac.Equal(want, checksum.Checksum) {
		return refuse(errorcode.KRB_AP_ERR_MODIFIED, "the authenticator's checksum does not verify")
	}
	return nil
}

// checkAddress compares the addresses in a ticket, if it has any, with the connection's peer.
func (a attempt) checkAddress(x *exchange) error {
	if len(x.ticket.Addresses) == 0 {
		if a.cfg.RequireHostAddress {
			return refuse(errorcode.KRB_AP_ERR_BADADDR, "the ticket names no address, and one is required")
		}
		return nil
	}
	peer := a.ctx.RequestCtx().RemoteAddr()
	if address, ok := hostAddress(peer); !ok || !slices.ContainsFunc(x.ticket.Addresses, address.Equal) {
		return refuse(errorcode.KRB_AP_ERR_BADADDR, "the ticket is not good for a connection from %s", printableName(peer.String()))
	}
	return nil
}

// hostAddress returns the address of a peer. A Unix socket has none, although its file name
// may look like one.
func hostAddress(peer net.Addr) (address types.HostAddress, ok bool) {
	endpoint, err := netip.ParseAddrPort(peer.String())
	if err != nil || strings.HasPrefix(peer.Network(), "unix") {
		return address, false
	}
	ip := endpoint.Addr().Unmap()
	address = types.HostAddress{AddrType: addrtype.IPv6, Address: ip.AsSlice()}
	if ip.Is4() {
		address.AddrType = addrtype.IPv4
	}
	return address, true
}

// use records the authenticator of a request that comes in time, and returns why it is not
// fresh if it is not. RFC 4120 section 3.2.3 requires recording "any authenticator presented".
func (a attempt) use(x *exchange) error {
	if !x.auth.timed() {
		return refuse(errorcode.KRB_ERR_GENERIC, "the authenticator was made %d microseconds into a second", x.auth.cusec)
	}
	made := x.auth.made()
	if off := made.Sub(a.now); off.Abs() > a.skew {
		return refuse(errorcode.KRB_AP_ERR_SKEW, "the client's clock read %s, %s from this one",
			made.Format(time.RFC3339), off.Round(time.Second))
	}
	// The ciphertext identifies the authenticator. Nobody without the key can write the same
	// authenticator differently, but anyone can change the service name next to it.
	if err := a.record(sha256.Sum256(x.req.authenticator.cipher), made, "the authenticator has been used before"); err != nil {
		return err
	}
	return a.record(x.moment(), made, "the client made another request in the same microsecond")
}

// checkFreshness checks the clock skew and that the authenticator has not been used.
func (a attempt) checkFreshness(x *exchange) error {
	if x.stale != nil {
		return x.stale
	}
	// Asked after recording the authenticator, because a Storage may only find out then
	// that it has lost records.
	remembers, err := a.remembers()
	if err != nil {
		return err
	}
	made := x.auth.made()
	age := a.now.Sub(made)
	if age > remembers {
		return refuse(errorcode.KRB_AP_ERR_SKEW, "the client's clock read %s, before this service began to remember requests, and a replay cannot be ruled out",
			made.Format(time.RFC3339))
	}
	// A replay cannot be ruled out either if the client's clock is ahead, by up to the skew.
	// Another middleware may have accepted a request that this one would have refused.
	wait := a.widestSkew() + max(age, 0)
	if a.cfg.Storage != nil {
		wait += a.widestSkew() // the clock of the server that accepted it may have been ahead by as much
	}
	if a.cfg.StrictReplayProtection && wait > remembers {
		return refuse(errorcode.KRB_AP_ERR_SKEW, "the client's clock read %s, and a replay cannot be ruled out until %s after this service began to remember requests",
			made.Format(time.RFC3339), wait.Round(time.Second))
	}
	return nil
}

// widestSkew is the widest clock skew of any service that shares the records, as far as this
// process knows. With a Storage it covers the middlewares of this process that have one,
// and assumes the default for other processes.
func (a *acceptor) widestSkew() time.Duration {
	if a.cfg.Storage == nil {
		return a.replays.widest.get()
	}
	return max(a.replays.shared.get(), defaultClockSkew)
}

// record remembers an authenticator by one of its identifiers. If that has been seen before,
// it refuses the request with the given reason.
func (a attempt) record(id [sha256.Size]byte, made time.Time, seen string) error {
	added, known := a.replays.add(id, made, a.nowFn)
	if a.cfg.Storage != nil && (added || !known) {
		var err error
		widest := a.widestSkew()
		if added, err = a.share(id, made, widest); err != nil {
			return err
		}
		switch {
		case added && a.widestSkew() > widest:
			// This record expires too early for the middleware that has just started. A
			// Storage does not extend a record when asked again, so the client is refused.
			if _, err = a.share(id, made, a.widestSkew()); err != nil {
				return err
			}
			return refuse(errorcode.KRB_AP_ERR_SKEW, "records are now kept for a wider MaxClockSkew than when this request was recorded, and a replay cannot be ruled out")
		case added && !nowOr(a.nowFn).Before(made.Add(max(a.skew, defaultClockSkew)+replayMargin)):
			// An earlier record may have expired by now. The server that made it may know of
			// no wider skew than this middleware's or the default, and its clock may have been
			// ahead by as much.
			return refuse(errorcode.KRB_AP_ERR_SKEW, "the request was held up, and a replay cannot be ruled out")
		}
	}
	if !added {
		return refuse(errorcode.KRB_AP_ERR_REPEAT, "%s", seen)
	}
	return nil
}

// share records an authenticator in the Storage for as long as any server with that clock skew
// might accept it. The first count means that it is new.
func (a attempt) share(id [sha256.Size]byte, made time.Time, skew time.Duration) (added bool, err error) {
	// A Storage returns an error for an expiry in the past. A request that is held up for that
	// long is refused by record.
	left := max(made.Add(2*skew+replayMargin).Sub(nowOr(a.nowFn)), time.Millisecond)
	count, _, err := a.counters.IncrementWithContext(requestContext(a.ctx), replayPrefix+hex.EncodeToString(id[:]), 1, left)
	if err != nil {
		return false, &fault{kind: ErrStorageFailed, cause: err}
	}
	return count == 1, nil
}

// moment identifies all authenticators that a client makes for a service in the same
// microsecond. RFC 4120 section 3.2.3 allows one.
func (x *exchange) moment() [sha256.Size]byte {
	id := strconv.AppendInt(make([]byte, 0, 256), x.auth.made().UnixMicro(), 10)
	for _, names := range [...][]string{{x.req.realm}, x.req.sname.NameString, {x.ticket.ClientRealm}, x.ticket.Client.NameString} {
		id = append(id, ' ')
		for _, name := range names {
			id = strconv.AppendQuote(id, name)
		}
	}
	return sha256.Sum256(id)
}

// remembers returns for how long every accepted request has been recorded. The built-in memory
// measures this with the monotonic clock, so setting the wall clock back locks nobody out.
func (a attempt) remembers() (time.Duration, error) {
	since := a.replays.since()
	if history, ok := a.cfg.Storage.(ReplayHistory); ok {
		var err error
		if since, err = history.Since(requestContext(a.ctx)); err != nil {
			return 0, &fault{kind: ErrStorageFailed, cause: err}
		}
	} else if a.cfg.Storage != nil && !a.cfg.StrictReplayProtection {
		return math.MaxInt64, nil // taken on trust
	}
	return a.before.Sub(since), nil
}

// checkValidity checks the ticket's start and end times.
func (a attempt) checkValidity(x *exchange) error {
	switch start := x.ticket.StartTime; {
	case x.ticket.flags.has(flags.Invalid):
		return refuse(errorcode.KRB_AP_ERR_TKT_NYV, "the ticket was postdated and has not been validated")
	case start.Sub(a.now) > a.skew:
		return refuse(errorcode.KRB_AP_ERR_TKT_NYV, "the ticket is good from %s", start)
	case a.now.Sub(x.ticket.EndTime) > a.skew:
		return refuse(errorcode.KRB_AP_ERR_TKT_EXPIRED, "the ticket was good until %s", x.ticket.EndTime)
	default:
		return nil
	}
}

// checkBinding compares the ticket with the TLS channel it came over. It also reads the
// options next to the binding, which can only restrict the ticket further.
func (a attempt) checkBinding(x *exchange) error {
	found, err := readAuthorizationData(x.auth.authData, adAPOptions, true)
	if err != nil {
		return err
	}
	x.channel.aware = slices.ContainsFunc(found, func(options []byte) bool {
		return len(options) >= 4 && binary.LittleEndian.Uint32(options)&optionCBT != 0
	})
	return a.checkChannel(x.channel)
}

// checkChannel compares the client's channel with the one that this request came over, if the
// application says what that is.
func (a attempt) checkChannel(client channel) error {
	if a.cfg.ChannelBindings == nil {
		return nil
	}
	own := a.cfg.ChannelBindings(a.ctx)
	switch {
	case slices.ContainsFunc(own, client.boundTo):
		return nil
	case client.bound():
		return refuse(errorcode.KRB_ERR_GENERIC, "the ticket's channel binding is none of this channel's; was the ticket relayed?")
	case a.cfg.OptionalChannelBinding && (len(own) == 0 || !client.aware):
		return nil
	case len(own) == 0:
		return refuse(errorcode.KRB_ERR_GENERIC, "a channel binding is required, and the request's channel has none")
	default:
		return refuse(errorcode.KRB_ERR_GENERIC, "the ticket has no channel binding, where one is due")
	}
}

// vet applies the rules whose result stays the same for as long as a ticket lives.
func (a attempt) vet(x *exchange) error {
	if x.known {
		return nil
	}
	t := x.ticket
	if t.flags.has(flagAnonymous) {
		return refuse(errorcode.KRB_ERR_GENERIC, "an anonymous ticket does not say who its client is")
	}
	if t.Client.PrincipalNameString() == "" || t.ClientRealm == "" {
		return refuse(errorcode.KRB_ERR_GENERIC, "the ticket is without its client's name or realm")
	}
	if err := a.vetTransited(x); err != nil {
		return err
	}
	pacs, err := readAuthorizationData(t.AuthorizationData, adtype.ADWin2KPAC, !a.cfg.DisablePACDecoding)
	if err == nil && len(pacs) > 0 { // only the first one counts
		t.ad, err = readPAC(pacs[0], t.serviceKey, t.Client, t.AuthTime)
	}
	return err
}

// vetTransited checks the realms that a ticket came through, RFC 4120 section 2.7, unless the
// KDC says that it has done so. A well-known realm among them is refused in any case, RFC 6111
// section 3.2.
func (a attempt) vetTransited(x *exchange) error {
	t := x.ticket
	checked, readable := t.flags.has(flags.TransitedPolicyChecked), t.transitedType == transitedDomainX500
	if readable {
		if realm := reservedOnPath(t.transited); realm != "" {
			return refuse(realmUnknown, "the ticket came through %q, a well-known realm, and none is supported", realm)
		}
	}
	if t.transited == "" || checked {
		return nil
	}
	if !readable {
		return refuse(errorcode.KRB_AP_PATH_NOT_ACCEPTED, "the ticket's transited encoding is of type %d", t.transitedType)
	}
	realm, err := vetTransited(t.ClientRealm, t.Realm, t.transited, a.cfg.TransitedRealms)
	if err != nil {
		return refuse(errorcode.KRB_AP_PATH_NOT_ACCEPTED, "%v", err)
	}
	if realm != "" {
		return refuse(errorcode.KRB_AP_PATH_NOT_ACCEPTED, "the ticket came through the realm %q, which is neither between %q and %q nor in TransitedRealms",
			realm, t.ClientRealm, t.Realm)
	}
	return nil
}

// readAuthorizationData returns the elements of one type, if they are wanted. Any other
// element restricts the ticket in a way that this service does not know. RFC 4120 section
// 5.2.6 has the ticket refused then, unless the element is marked as safe to ignore.
func readAuthorizationData(elements types.AuthorizationData, kind int32, wanted bool) (found [][]byte, err error) {
	for _, element := range elements {
		switch {
		case element.ADType == kind && wanted:
			found = append(found, element.ADData)
		case element.ADType == adtype.ADIfRelevant:
			d := newDER(element.ADData)
			for _, inner := range d.authorizationData() {
				if inner.ADType == kind && wanted {
					found = append(found, inner.ADData)
				}
			}
			if *d.bad {
				return nil, refuse(errorcode.KRB_ERR_GENERIC, "the authorization data does not decode")
			}
		case element.ADType == adtype.ADKDCIssued, element.ADType == adtype.ADMandatoryForKDC, element.ADType == adCAMMAC:
			// Meant for others, or safe to ignore.
		default:
			return nil, refuse(errorcode.KRB_ERR_GENERIC, "authorization data of type %d is not understood", element.ADType)
		}
	}
	return found, nil
}

// mutual reports whether the client waits for the server to prove its identity.
func (x *exchange) mutual() bool { return x.req.mutual || x.gssFlags&gssMutual != 0 }

// messageKey is the key of per-message tokens, RFC 4121 section 2.
func (x *exchange) messageKey() messageKey {
	switch {
	case len(x.subkey.KeyValue) > 0:
		return messageKey{x.subkey, micAcceptorSubkey}
	case len(x.auth.subKey.KeyValue) > 0:
		return messageKey{x.auth.subKey, 0}
	default:
		return messageKey{x.ticket.key, 0}
	}
}

// assertSubkey gives the exchange a message key of its own, whatever key the client has
// chosen. RFC 4120 section 3.2.6 recommends deriving it from the KDC's session key as well, in
// case the random number generator fails.
func (x *exchange) assertSubkey() (err error) {
	enctype, err := crypto.GetEtype(x.messageKey().KeyType)
	if err != nil || !isAES(enctype.GetETypeID()) {
		return errLegacyMIC
	}
	var salt [sha256.Size]byte
	rand.Read(salt[:])
	x.subkey.KeyType = enctype.GetETypeID()
	x.subkey.KeyValue, err = hkdf.Key(sha256.New, x.ticket.key.KeyValue, salt[:], "acceptor subkey", keySize(enctype))
	return err //nolint:wrapcheck // of a length that is never too great
}

// keep returns a copy of the exchange to remember, without references to the request.
func (a attempt) keep(x *exchange) *exchange {
	kept := *x
	kept.sessionKeys = nil // so that the application is asked again
	kept.req.ticket.cipher, kept.req.authenticator.cipher = nil, nil
	kept.auth = &authenticator{ctime: x.auth.ctime, cusec: x.auth.cusec}
	if a.cfg.CheckTicket != nil { // which has not been asked yet
		kept.req.ticket.cipher = bytes.Clone(x.req.ticket.cipher)
		kept.auth.authData = x.auth.authData
	}
	return &kept
}

// identity builds the identity that handlers get. It shares nothing with other requests.
func (t *ticket) identity(now time.Time) *credentials.Credentials {
	name := types.PrincipalName{NameType: t.Client.NameType, NameString: slices.Clone(t.Client.NameString)}
	identity := credentials.NewFromPrincipalName(name, t.ClientRealm)
	identity.SetAuthTime(now.UTC())
	identity.SetAuthenticated(true)
	identity.SetValidUntil(t.EndTime)
	if t.ad != nil {
		ad := *t.ad
		ad.GroupMembershipSIDs = slices.Clone(ad.GroupMembershipSIDs)
		identity.SetADCredentials(ad)
	}
	return identity
}

// apRep builds the KRB_AP_REP of RFC 4120 section 3.2.4. It returns the client's own time,
// encrypted with the session key. Only a holder of the service key can know that key.
func (a attempt) apRep(x *exchange) ([]byte, error) {
	var random [4]byte
	rand.Read(random[:])
	x.seqNumber = sequenceStart(binary.BigEndian.Uint32(random[:]), a.cfg.StrictCompliance)

	var subkey []byte
	if len(x.subkey.KeyValue) > 0 {
		subkey = element(contextTag(2), element(cryptoasn1.SEQUENCE,
			element(contextTag(0), integer(int64(x.subkey.KeyType))),
			element(contextTag(1), element(cryptoasn1.OCTET_STRING, x.subkey.KeyValue)),
		))
	}
	ciphertext, err := seal(x.ticket.key, keyusage.AP_REP_ENCPART, element(applicationTag(asnAppTag.EncAPRepPart), element(cryptoasn1.SEQUENCE,
		element(contextTag(0), kerberosTime(x.auth.ctime)),
		element(contextTag(1), integer(x.auth.cusec)),
		subkey,
		element(contextTag(3), integer(int64(x.seqNumber))),
	)))
	if err != nil {
		return nil, err
	}
	return element(applicationTag(asnAppTag.APREP), element(cryptoasn1.SEQUENCE,
		element(contextTag(0), integer(iana.PVNO)),
		element(contextTag(1), integer(msgtype.KRB_AP_REP)),
		element(contextTag(2), element(cryptoasn1.SEQUENCE,
			element(contextTag(0), integer(int64(x.ticket.key.KeyType))),
			element(contextTag(2), element(cryptoasn1.OCTET_STRING, ciphertext)),
		)),
	)), nil
}

// sequenceStart turns a random number into the first one of a sequence. RFC 4120 section 5.5.1
// allows all 32 bits. Zero is skipped, because some peers leave it out. Kerberos.NET and early
// versions of MIT Kerberos read the number as signed, which is why MIT, Heimdal and Java stop
// at 30 bits. This service does the same unless compliance is strict.
func sequenceStart(random uint32, strict bool) uint32 {
	if !strict {
		random >>= 2
	}
	return max(random, 1)
}

// krbError builds the KRB_ERROR token for a refusal, RFC 4120 section 5.9.1. It returns the
// client's time, as section 5.5.3 requires. The details are only logged. Unless compliance is
// strict, the token also omits the client's name, the description that section 7.5.9 wants
// with the generic code, and the service's name if the request does not say it. Anybody who
// has recorded a request can send it again and read the reply.
func (a attempt) krbError(x *exchange, mech mechanism, code int32, description string) []byte {
	var ctime, cusec, crealm, cname, text []byte
	if x.auth != nil {
		ctime = element(contextTag(2), kerberosTime(x.auth.ctime))
		if x.auth.timed() {
			cusec = element(contextTag(3), integer(x.auth.cusec))
		}
	}
	realm, sname := x.req.realm, x.req.sname
	if a.cfg.StrictCompliance {
		if x.ticket != nil {
			crealm = element(contextTag(7), generalString(x.ticket.ClientRealm))
			cname = element(contextTag(8), principalName(x.ticket.Client))
		}
		if realm == "" || len(sname.NameString) == 0 {
			realm, sname = a.ownName(x)
		}
		if code == errorcode.KRB_ERR_GENERIC { // the part after a colon is for the operator
			description, _, _ = strings.Cut(description, ": ")
			text = element(contextTag(11), generalString(description))
		}
	}
	return frameToken(mech, tokenKRBError, element(applicationTag(asnAppTag.KRBError), element(cryptoasn1.SEQUENCE,
		element(contextTag(0), integer(iana.PVNO)),
		element(contextTag(1), integer(msgtype.KRB_ERROR)),
		ctime,
		cusec,
		element(contextTag(4), kerberosTime(a.now)),
		element(contextTag(5), integer(int64(a.now.Nanosecond()/int(time.Microsecond)))),
		element(contextTag(6), integer(int64(code))),
		crealm,
		cname,
		element(contextTag(9), generalString(realm)),
		element(contextTag(10), principalName(sname)),
		text,
	)))
}
