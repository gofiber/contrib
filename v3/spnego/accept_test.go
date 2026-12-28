package spnego

import (
	"bytes"
	"crypto/md5" //nolint:gosec // RFC 4121 section 4.1.1.2
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	golog "log"
	"math"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/jcmturner/gofork/encoding/asn1"
	"github.com/jcmturner/goidentity/v6"
	"github.com/jcmturner/gokrb5/v8/credentials"
	"github.com/jcmturner/gokrb5/v8/crypto"
	"github.com/jcmturner/gokrb5/v8/iana/addrtype"
	"github.com/jcmturner/gokrb5/v8/iana/adtype"
	"github.com/jcmturner/gokrb5/v8/iana/asnAppTag"
	"github.com/jcmturner/gokrb5/v8/iana/chksumtype"
	"github.com/jcmturner/gokrb5/v8/iana/errorcode"
	"github.com/jcmturner/gokrb5/v8/iana/etypeID"
	"github.com/jcmturner/gokrb5/v8/iana/flags"
	"github.com/jcmturner/gokrb5/v8/iana/keyusage"
	"github.com/jcmturner/gokrb5/v8/iana/msgtype"
	"github.com/jcmturner/gokrb5/v8/iana/nametype"
	"github.com/jcmturner/gokrb5/v8/keytab"
	"github.com/jcmturner/gokrb5/v8/messages"
	"github.com/jcmturner/gokrb5/v8/service"
	"github.com/jcmturner/gokrb5/v8/spnego"
	"github.com/jcmturner/gokrb5/v8/test/testdata"
	"github.com/jcmturner/gokrb5/v8/types"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

func requireAccepted(t *testing.T, ctx *fasthttp.RequestCtx, identity string) {
	t.Helper()
	require.Equal(t, fiber.StatusOK, ctx.Response.StatusCode())
	require.Equal(t, identity, string(ctx.Response.Body()))
}

func requireRejected(t *testing.T, ctx *fasthttp.RequestCtx) {
	t.Helper()
	require.Equal(t, fiber.StatusUnauthorized, ctx.Response.StatusCode())
	require.True(t, strings.HasPrefix(wwwAuthenticate(ctx), "Negotiate"),
		"RFC 9110 section 11.6.1: a 401 carries at least one challenge")
}

func wwwAuthenticate(ctx *fasthttp.RequestCtx) string {
	return string(ctx.Response.Header.Peek(fiber.HeaderWWWAuthenticate))
}

// negTokenResp decodes the SPNEGO reply the client was sent.
func negTokenResp(t *testing.T, ctx *fasthttp.RequestCtx) spnego.NegTokenResp {
	t.Helper()
	return negTokenRespIn(t, wwwAuthenticate(ctx))
}

func negTokenRespIn(t *testing.T, header string) spnego.NegTokenResp {
	t.Helper()
	encoded, ok := strings.CutPrefix(header, "Negotiate ")
	require.True(t, ok, "expected a reply token, got %q", header)
	raw, err := base64.StdEncoding.DecodeString(encoded)
	require.NoError(t, err)
	var resp spnego.NegTokenResp
	require.NoError(t, resp.Unmarshal(raw))
	return resp
}

// The body for a client without a ticket has not changed since the first release. It is text,
// so that no browser takes it for a page.
func TestA401IsPlainText(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	send := protectedApp(t, Config{KeytabLookup: kdc.lookup})
	for _, header := range []string{"", "Negotiate !!!!", kdc.forge(t, withUnknownKey(t)).header} {
		ctx := send(header, func(ctx *fasthttp.RequestCtx) {
			ctx.Response.Header.SetContentType("text/html") // set by a middleware before this one
		})
		requireRejected(t, ctx)
		require.Equal(t, "Unauthorised.\n\n", string(ctx.Response.Body()))
		require.Equal(t, "text/plain; charset=utf-8", string(ctx.Response.Header.ContentType()))
		require.Equal(t, "nosniff", string(ctx.Response.Header.Peek(fiber.HeaderXContentTypeOptions)))
	}
}

// replayIDOf returns the id under which a request is remembered.
func replayIDOf(t *testing.T, request forged) [sha256.Size]byte {
	t.Helper()
	req, err := parseAPReq(apReqBytes(t, request))
	require.NoError(t, err)
	return sha256.Sum256(req.authenticator.cipher)
}

// underAnotherName changes the service name in the ticket of a captured request, where it is
// in cleartext. The new name has the same length, so the DER lengths stay correct.
func underAnotherName(t *testing.T, captured forged) string {
	t.Helper()
	renamed := bytes.Replace(captured.token, []byte("sso.example.test"), []byte("www.example.test"), 1)
	require.NotEqual(t, captured.token, renamed)
	return negotiateHeader(renamed)
}

// The checks of RFC 4120 section 3.2.3, each with its error.
func TestRefusalsNameTheirReason(t *testing.T) {
	const generic, mismatch = errorcode.KRB_ERR_GENERIC, errorcode.KRB_AP_ERR_BADMATCH
	short, sealing := newTestKDC(t, testEtype), newKey(t, testEtype)
	short.keytab.Entries[0].Key.KeyValue = make([]byte, 5)
	try(t, map[string]trial{
		"another message type":     {mutate: func(f *forgery) { f.msgType = msgtype.KRB_AP_REP }, code: errorcode.KRB_AP_ERR_MSG_TYPE, opens: nothing},
		"another protocol version": {mutate: func(f *forgery) { f.version = 4 }, code: errorcode.KRB_AP_ERR_BADVERSION, opens: nothing},
		"another ticket version":   {mutate: func(f *forgery) { f.ticketVersion = 4 }, code: errorcode.KRB_AP_ERR_BADVERSION, opens: nothing},
		"a service key cut short": {
			cfg: Config{KeytabLookup: short.lookup}, code: generic, opens: nothing,
			reason: "the service key is unusable: 5-byte key where 32 are needed",
		},
		"a ticket that does not decode to its end": {mutate: func(f *forgery) {
			f.ticketPlain = withFields(t, asnAppTag.EncTicketPart, f.enc, explicit(t, 10, []byte{4, 0}))
		}, code: generic, opens: nothing, reason: "the ticket does not decode"},
		"a session key of an unknown type": {
			mutate: func(f *forgery) { f.enc.Key.KeyType, f.authenticatorKey = 9999, &sealing }, code: generic, opens: theTicket,
			reason: "the session key is unusable: encryption type 9999 is not supported",
		},
		"an authenticator by another": {mutate: func(f *forgery) { f.authenticatorKey = &sealing }, code: errorcode.KRB_AP_ERR_BAD_INTEGRITY, opens: theTicket},
		"an authenticator that does not decode to its end": {mutate: func(f *forgery) {
			f.authenticatorPlain = withFields(t, asnAppTag.Authenticator, f.authenticator, explicit(t, 8, []byte{4, 0}))
		}, code: generic, opens: theTicket, reason: "the authenticator does not decode"},
		"another authenticator version": {known: honest, mutate: func(f *forgery) { f.authenticator.AVNO = 4 }, code: errorcode.KRB_AP_ERR_BADVERSION},
		"a clock that is off":           {mutate: func(f *forgery) { f.authenticator.CTime = time.Now().Add(-6 * time.Minute) }, code: errorcode.KRB_AP_ERR_SKEW},
		"a ticket marked invalid":       {mutate: flagged(flags.Invalid), code: errorcode.KRB_AP_ERR_TKT_NYV},
		"a ticket from the future": {mutate: func(f *forgery) {
			f.enc.StartTime, f.enc.AuthTime = time.Time{}, time.Now().Add(10*time.Minute)
		}, code: errorcode.KRB_AP_ERR_TKT_NYV},
		"an expired ticket": {mutate: func(f *forgery) { f.enc.EndTime = time.Now().Add(-10 * time.Minute) }, code: errorcode.KRB_AP_ERR_TKT_EXPIRED},

		// Otherwise a client in a trusted realm could claim to be from another one.
		"another realm in the authenticator":    {mutate: func(f *forgery) { f.enc.CRealm = "example.test" }, code: mismatch},
		"half of the client's name":             {mutate: each(as("alice", "admin"), func(f *forgery) { f.authenticator.CName.NameString = []string{"alice", "root"} }), code: mismatch},
		"another client in the authenticator":   {mutate: posingAsAnother, code: mismatch},
		"no client in the authenticator":        {mutate: func(f *forgery) { f.authenticator.CName.NameString = nil }, code: mismatch},
		"a client that is only written as that": {mutate: each(as("alice", "admin"), func(f *forgery) { f.authenticator.CName.NameString = []string{"alice/admin"} }), code: mismatch},
	})

	// RFC 4120 does not limit the components of a name. Real names have two or three. One with
	// thousands costs far more memory than the bytes it arrives in.
	kdc, acceptor := newTestKDC(t, testEtype), newIsolatedAcceptor(Config{KeytabPrincipal: testSPN})
	parts := func(n int) string { return kdc.forge(t, toService(slices.Repeat([]string{"x"}, n)...)).header }
	require.NoError(t, kdc.asked(acceptor, parts(32)))
	requireCode(t, errorcode.KRB_AP_ERR_MSG_TYPE, kdc.asked(acceptor, parts(33)), "one more")
	for _, cusec := range []int{-1, 1_000_000} { // section 5.2.4 allows 0 to 999999
		krbErr := krbError(t, protectedApp(t, Config{KeytabLookup: kdc.lookup})(kdc.forge(t, askMutual, func(f *forgery) { f.authenticator.Cusec = cusec }).header))
		require.Equal(t, generic, krbErr.ErrorCode)
		require.Zero(t, krbErr.Cusec)
	}
}

func flagged(flag int) func(*forgery) {
	return func(f *forgery) { types.SetFlag(&f.enc.Flags, flag) }
}

// Requests that RFC 4120 has a service accept, or that MIT Kerberos accepts.
func TestAcceptsAnHonestTicket(t *testing.T) {
	trials := map[string]trial{
		// Section 6.2 calls the type of a name a hint and compares names without it.
		"names of other types": {mutate: func(f *forgery) {
			f.sname.NameType, f.authenticator.CName.NameType = nametype.KRB_NT_ENTERPRISE, nametype.KRB_NT_UNKNOWN
		}},
		// Sections 5.3 and 5.5.1 reserve bits for later. RFC 4121 section 4.1.1.1 has an
		// acceptor ignore flags that it does not know.
		"flags of all kinds": {mutate: func(f *forgery) {
			for flag := range 32 {
				if flag != flags.APOptionUseSessionKey && flag != flags.APOptionMutualRequired {
					f.apOptions = append(f.apOptions, flag)
				}
				if flag != flags.Invalid && flag != flagAnonymous {
					types.SetFlag(&f.enc.Flags, flag)
				}
			}
			f.gssFlags = ^uint32(gssDeleg | gssMutual)
		}},
		"a sequence number of zero": {mutate: numberedZero},
	}
	for _, etype := range allEtypes {
		tc := trial{etype: etype}
		if !isAES(etype) {
			tc.strict, tc.reason = errorcode.KRB_ERR_GENERIC, "the ticket is of encryption type "
		}
		trials[fmt.Sprint("a key of type ", etype)] = tc
	}
	try(t, trials)
}

// An application may take an identity without a name for no identity, and one without a realm
// for one of its own accounts. Anyone can get an anonymous ticket from a KDC that issues them,
// RFC 8062.
//
// RFC 6111 section 3 has names that "the application server MUST reject" as those of a client
// or a service unless it knows what they mean. The anonymous client is one of them, and its
// ticket need not have the flag for it.
func TestRefusesNamesThatAreNobodys(t *testing.T) {
	const generic, wellKnownPrincipal, wellKnownRealm, reservedPrincipal = errorcode.KRB_ERR_GENERIC, 82, 83, 84
	anyName := Config{KeytabPrincipal: testSPN}
	client := func(realm string, components ...string) func(*forgery) {
		return each(from(realm, ""), as(components...))
	}
	kdc := newTestKDC(t, testEtype)
	kdc.keytab.Entries = append(kdc.keytab.Entries, kdc.keytab.Entries[0])
	kdc.keytab.Entries[1].Principal.Realm = "WELLKNOWN:SOMETHING"
	inThatRealm := func(f *forgery) { f.srealm = "WELLKNOWN:SOMETHING" }
	try(t, map[string]trial{
		"no name":             {mutate: client(testRealm, ""), code: generic, reason: "without its client's name or realm"},
		"no realm":            {mutate: client("", "alice"), code: generic, reason: "without its client's name or realm"},
		"an anonymous ticket": {mutate: flagged(16), code: generic, reason: "an anonymous ticket does not say who its client is"},

		"one component is not reserved":     {mutate: client(testRealm, "WELLKNOWN"), client: "WELLKNOWN@" + testRealm},
		"nor is another than the first":     {mutate: client(testRealm, "alice", "WELLKNOWN"), client: "alice/WELLKNOWN@" + testRealm},
		"nor a realm that begins like them": {mutate: client("WELLKNOWN.TEST", "alice"), client: "alice@WELLKNOWN.TEST"},

		"the anonymous client":                   {mutate: client("WELLKNOWN:ANONYMOUS", "WELLKNOWN", "ANONYMOUS"), code: wellKnownPrincipal},
		"another well-known client":              {mutate: client(testRealm, "WELLKNOWN", "a", "b"), code: wellKnownPrincipal},
		"a client of a well-known realm":         {mutate: client("WELLKNOWN:SOMETHING", "alice"), code: wellKnownRealm},
		"a client with the name of such a realm": {mutate: client(testRealm, "krbtgt", "WELLKNOWN:SOMETHING"), code: reservedPrincipal},
		"a well-known service":                   {cfg: anyName, known: honest, mutate: toService("WELLKNOWN", "SOMETHING"), code: wellKnownPrincipal},
		"a service in a well-known realm":        {kdc: kdc, known: honest, mutate: inThatRealm, code: wellKnownRealm},
	})
}

// RFC 4120 section 2.7: a service has to check the realms that a ticket came through unless
// the KDC says that it has done so. In Active Directory the forest root may be outside the
// path between two of its domains, and Windows leaves it to the service to know that.
//
// RFC 6111 section 3.2 has a path through a well-known realm refused even if the KDC has
// checked it.
func TestVetsTheRealmsOnTheWay(t *testing.T) {
	const refused = errorcode.KRB_AP_PATH_NOT_ACCEPTED
	checked := flagged(flags.TransitedPolicyChecked)
	offPath, partner := from("CONTOSO.TEST", "FOREST.CORP"), "alice@CONTOSO.TEST"
	unreadable, long := from("CONTOSO.TEST", `FOREST.CORP\`), strings.Repeat("A", maxTransited)
	trials := map[string]trial{
		"no other":             {mutate: from("SALES.EXAMPLE.TEST", ""), client: "alice@SALES.EXAMPLE.TEST"},
		"one between the two":  {mutate: from("EU.SALES.EXAMPLE.TEST", "SALES.EXAMPLE.TEST"), client: "alice@EU.SALES.EXAMPLE.TEST"},
		"one that is not":      {mutate: offPath, code: refused, reason: `through the realm "FOREST.CORP", which is neither between "CONTOSO.TEST" and "EXAMPLE.TEST" nor in TransitedRealms`},
		"one, and the KDC saw": {mutate: each(offPath, checked), client: partner},
		"one, and back":        {mutate: from(testRealm, "FOREST.CORP"), code: refused},
		"one that is trusted":  {cfg: Config{TransitedRealms: []string{"OTHER.CORP", "FOREST.CORP"}}, mutate: offPath, client: partner},
		// AllowedRealms is about clients. It does not limit the realms that a ticket may come
		// through.
		"one whose clients may come in": {cfg: Config{AllowedRealms: []string{"CONTOSO.TEST", "FOREST.CORP"}}, mutate: offPath, code: refused},
		"an unknown encoding":           {mutate: each(offPath, func(f *forgery) { f.enc.Transited.TRType = 2 }), code: refused, reason: "encoding is of type 2"},
		"none that can be read":         {mutate: unreadable, code: refused},
		"the same, and the KDC saw":     {mutate: each(unreadable, checked), client: partner},
		"too many, and the KDC saw":     {mutate: each(from("CONTOSO.TEST", long), checked), client: partner},
	}
	for name, path := range map[string]string{
		"a reserved one": "WELLKNOWN:SOMETHING", "beside a gap": "FOREST.CORP,,WELLKNOWN:SOMETHING", "behind what cannot be read": "A.," + long + ",WELLKNOWN:SOMETHING",
		"with a stray quote": `WELLKNOWN:SOMETHING\`, "abbreviated": "FOREST.CORP,WELLKNOWN:SOMETHING.",
	} {
		reserved := trial{cfg: Config{TransitedRealms: []string{"WELLKNOWN:SOMETHING", "FOREST.CORP"}}, mutate: from("CONTOSO.TEST", path), code: 83}
		trials[name] = reserved
		reserved.mutate = each(reserved.mutate, checked)
		trials[name+", and the KDC saw"] = reserved
	}
	try(t, trials)
}

func address(kind int32, bytes ...byte) types.HostAddress {
	return types.HostAddress{AddrType: kind, Address: bytes}
}

func goodFor(addresses ...types.HostAddress) func(*forgery) {
	return func(f *forgery) { f.enc.CAddr = addresses }
}

var netBIOSName = address(addrtype.NetBios, []byte("DESKTOP-1      \x20")...)

// proxiedAddr is a peer's address from a listener that has learned it from a proxy.
type proxiedAddr string

func (proxiedAddr) Network() string { return "tcp" }

func (a proxiedAddr) String() string { return string(a) }

func TestHoldsATicketToItsAddresses(t *testing.T) {
	const refused = errorcode.KRB_AP_ERR_BADADDR
	required := Config{RequireHostAddress: true}
	here, elsewhere := address(addrtype.IPv4, 192, 0, 2, 7), address(addrtype.IPv4, 198, 51, 100, 1)
	v6, peer := net.ParseIP("2001:db8::7"), &net.TCPAddr{IP: net.IPv4(192, 0, 2, 7), Port: 40000}
	socket := func(name string) net.Addr { return &net.UnixAddr{Name: name, Net: "unix"} }
	try(t, map[string]trial{
		"the one it came from":         {cfg: required, peer: peer, mutate: goodFor(elsewhere, here)},
		"the same by IPv6":             {cfg: required, peer: &net.TCPAddr{IP: v6, Port: 40000}, mutate: goodFor(address(addrtype.IPv6, v6...))},
		"a mapped one, section 7.1":    {cfg: required, peer: proxiedAddr("[::ffff:192.0.2.7]:40000"), mutate: goodFor(here)},
		"another":                      {peer: peer, mutate: goodFor(elsewhere), code: refused, reason: "the ticket is not good for a connection from 192.0.2.7:40000"},
		"another kind":                 {peer: peer, mutate: goodFor(address(5 /* CHAOS */, 192, 0, 2, 7)), code: refused},
		"none where one is required":   {cfg: required, code: refused, reason: "the ticket names no address, and one is required"},
		"a socket's peer has none":     {peer: socket("/run/sso.sock")},
		"and may have a name like one": {peer: socket("192.0.2.7:40000"), mutate: goodFor(here), code: refused},
		"nor has what is unreadable":   {peer: proxiedAddr("not an address"), mutate: goodFor(address(addrtype.IPv6)), code: refused},
		// RFC 4120 section 5.1.3: an empty list means the same as a missing one.
		"an empty list": {mutate: func(f *forgery) {
			f.ticketPlain = withFields(t, asnAppTag.EncTicketPart, f.enc, explicit(t, 9, sequence(t)), explicit(t, 10, sequence(t)))
		}},
	})
}

// RFC 4121 section 4.1.1 defines its own checksum for the authenticator and requires a
// sequence number. Honest clients have left the checksum out, as Windows has, or sent one over
// no data, as Samba does.
func TestReadsTheChecksumOfTheAuthenticator(t *testing.T) {
	const unfit = errorcode.KRB_AP_ERR_INAPP_CKSUM
	checksum := func(kind int32, sum ...byte) func(*forgery) {
		return func(f *forgery) { f.checksum = &types.Checksum{CksumType: kind, Checksum: sum} }
	}
	try(t, map[string]trial{
		"none":                  {mutate: checksum(0), strict: unfit, reason: "the authenticator has no GSS-API checksum"},
		"one over nothing":      {mutate: checksumOverNothing, strict: unfit},
		"that does not verify":  {mutate: checksum(chksumtype.HMAC_SHA1_96_AES256, make([]byte, 12)...), code: errorcode.KRB_AP_ERR_MODIFIED, strict: unfit},
		"with nothing in it":    {mutate: checksum(chksumtype.HMAC_SHA1_96_AES256), code: errorcode.KRB_AP_ERR_MODIFIED, strict: unfit},
		"unfit for the key":     {mutate: checksum(chksumtype.RSA_MD5, append([]byte{16, 0, 0, 0}, make([]byte, 20)...)...), code: unfit},
		"cut short":             {mutate: checksum(chksumtype.GSSAPI, append([]byte{16, 0, 0, 0}, make([]byte, 19)...)...), code: unfit},
		"with a longer binding": {mutate: checksum(chksumtype.GSSAPI, append([]byte{17, 0, 0, 0}, make([]byte, 21)...)...), code: unfit},
		"and trailing octets":   {mutate: func(f *forgery) { f.extras = []byte("ext") }},

		"no sequence number":           {mutate: func(f *forgery) { f.authenticator.SeqNumber = 0 }, strict: errorcode.KRB_AP_ERR_BADSEQ},
		"a credential":                 {mutate: delegating(1, "cred")},
		"an empty credential":          {mutate: delegating(1, "")},
		"a credential that is not":     {mutate: delegating(2, "cred"), strict: unfit},
		"a credential that is missing": {mutate: func(f *forgery) { f.gssFlags |= gssDeleg }, strict: unfit},
		"a credential that is cut off": {mutate: func(f *forgery) { f.gssFlags, f.extras = f.gssFlags|gssDeleg, []byte("\x01\x00\x05\x00cred") }, strict: unfit},
	})
}

func checksumOverNothing(f *forgery) {
	sum, err := keyedChecksum(f.enc.Key, keyusage.AP_REQ_AUTHENTICATOR_CHKSUM)
	require.NoError(f.tb, err)
	f.checksum = &types.Checksum{CksumType: chksumtype.HMAC_SHA1_96_AES256, Checksum: sum}
}

func withPAC(build func(*forgery) []byte) func(*forgery) {
	return func(f *forgery) {
		f.enc.AuthorizationData = types.AuthorizationData{
			ifRelevant(f.tb, types.AuthorizationDataEntry{ADType: adtype.ADWin2KPAC, ADData: build(f)}),
		}
	}
}

// RFC 4120 section 5.2.6: authorization data restricts a ticket. A ticket with an element that
// this service does not understand is refused, unless the element "is encapsulated in an
// AD-IF-RELEVANT element".
func TestHonoursAuthorizationData(t *testing.T) {
	const refused, another = errorcode.KRB_ERR_GENERIC, errorcode.KRB_AP_ERR_BADMATCH
	kdc := newTestKDC(t, testEtype)
	other := kdc.addService(t, "HTTP", "other.example.test")
	element := func(kind int32, data []byte) types.AuthorizationDataEntry {
		return types.AuthorizationDataEntry{ADType: kind, ADData: data}
	}
	in := func(elements ...types.AuthorizationDataEntry) func(*forgery) {
		return func(f *forgery) { f.enc.AuthorizationData = elements }
	}
	// MIT krb5 1.20 and later put a PAC in every ticket that names the client and has no logon
	// information. A PAC outside AD-IF-RELEVANT counts as much as one inside.
	bare := func(client string) func(*forgery) {
		return func(f *forgery) {
			f.enc.AuthorizationData = append(f.enc.AuthorizationData, element(adtype.ADWin2KPAC, f.kdc.signedPAC(t, clientInfo(client, f.enc.AuthTime))))
		}
	}
	wrapped := func(client string) func(*forgery) {
		return each(bare(client), func(f *forgery) {
			last := &f.enc.AuthorizationData[len(f.enc.AuthorizationData)-1]
			*last = ifRelevant(t, *last)
		})
	}
	unknown, unread := element(9999, []byte("only on Tuesdays")), Config{DisablePACDecoding: true}
	const notUnderstood = "authorization data of type 9999 is not understood"
	try(t, map[string]trial{
		"unknown, behind another":  {mutate: in(ifRelevant(t), unknown), code: refused, reason: notUnderstood},
		"unknown, from the client": {mutate: func(f *forgery) { f.authenticator.AuthorizationData = types.AuthorizationData{unknown} }, code: refused, reason: notUnderstood},
		"unknown, and may be":      {mutate: in(ifRelevant(t, unknown))},
		"for local use":            {mutate: in(element(-1, nil)), code: refused},
		"AND-OR, section 5.2.6.3":  {mutate: in(element(adtype.ADAndOr, []byte{0x30, 0})), code: refused},
		"not to be decoded":        {mutate: in(element(adtype.ADIfRelevant, []byte("not DER"))), code: refused},
		"meant for the KDC":        {mutate: in(element(adtype.ADMandatoryForKDC, []byte("anything")))},
		"CAMMAC, RFC 7751":         {mutate: in(element(adCAMMAC, []byte("anything")))},
		// Section 5.2.6.2 protects what a KDC issues with a checksum. This service does not
		// verify it and so uses none of the content.
		"a PAC the KDC has issued": {mutate: each(withLogonInfo(t), func(f *forgery) { f.enc.AuthorizationData[0].ADType = adtype.ADKDCIssued })},
		"a PAC":                    {mutate: wrapped("alice")},
		"a PAC of another":         {mutate: wrapped("administrator"), code: another},
		"of another realm, too":    {mutate: each(from("PARTNER.TEST", ""), wrapped("administrator")), code: another},
		"a PAC under another key":  {kdc: kdc, mutate: each(sealedBy(other), wrapped("alice"))},
		"a PAC that stands alone":  {mutate: bare("alice")},
		"that of another":          {mutate: bare("administrator"), code: another},
		"the first of two PACs":    {mutate: each(wrapped("alice"), wrapped("administrator"))},
		"and it is another's":      {mutate: each(wrapped("administrator"), wrapped("alice")), code: another},
		// The client writes the authenticator itself. A PAC there would let it choose its own
		// groups.
		"a PAC from the client": {mutate: func(f *forgery) {
			f.authenticator.AuthorizationData = types.AuthorizationData{ifRelevant(t, element(adtype.ADWin2KPAC, []byte("mine")))}
		}},
		// DisablePACDecoding is how to accept a PAC that this service cannot verify.
		"a PAC left unread":                   {cfg: unread, mutate: withPAC(func(*forgery) []byte { return []byte("garbage") })},
		"a PAC left unread that stands alone": {cfg: unread, mutate: bare("alice"), code: refused, reason: "authorization data of type 128 is not understood"},
	})
}

// Anybody who has seen a request can change what is around its Kerberos token, so the request
// counts as used in any form.
func TestARequestInAnotherFormCountsAsUsed(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	offering := func(mechs ...asn1.ObjectIdentifier) func([]byte) []byte {
		return func(token []byte) []byte { return negTokenInit(t, mechs, token, nil) }
	}
	for name, form := range map[string]func(token []byte) []byte{
		"without SPNEGO":                     func(token []byte) []byte { return token },
		"in a negotiation that nobody began": func(token []byte) []byte { return clientResp(t, token, nil) },
		"in one that the client breaks off": func(token []byte) []byte {
			return explicit(t, 1, sequence(t, explicit(t, 0, []byte{asn1.TagEnum, 1, 2}), explicit(t, 2, marshal(t, token))))
		},
		"as another mechanism's":       offering(oidNTLM, oidKRB5),
		"as that of too long a list":   offering(append(slices.Repeat([]asn1.ObjectIdentifier{oidNTLM}, 100), oidKRB5)...),
		"without an offer of Kerberos": offering(oidNTLM),
	} {
		cfg := Config{StrictCompliance: name == "without SPNEGO", Storage: &sharedReplays{}} // accepted otherwise
		acceptor, request := newIsolatedAcceptor(cfg), kdc.forge(t)
		require.Nil(t, kdc.judgeAt(t, acceptor, time.Now(), negotiateHeader(form(request.mechToken))).identity, name)
		added, _ := acceptor.replays.add(replayIDOf(t, request), request.ctime, nil)
		require.False(t, added, name)
		cfg.Storage = &sharedReplays{fails: errors.New("connection refused")}
		require.ErrorIs(t, kdc.asked(newIsolatedAcceptor(cfg), negotiateHeader(form(kdc.forge(t).mechToken))), ErrStorageFailed, name)
	}
}

// krb5Message unwraps a KRB5 context token and checks its framing and TOK_ID.
func krb5Message(t *testing.T, token []byte, tokenID [2]byte) []byte {
	t.Helper()
	mech, inner := framedToken(t, token)
	require.Equal(t, oidKRB5, mech, "RFC 4121 section 4.1 frames every context token with the mechanism")
	require.Equal(t, tokenID[:], inner[:2])
	return inner[2:]
}

func framedToken(t *testing.T, token []byte) (mech asn1.ObjectIdentifier, inner []byte) {
	t.Helper()
	var framed asn1.RawValue
	rest, err := asn1.Unmarshal(token, &framed)
	require.NoError(t, err)
	require.Empty(t, rest)
	require.EqualValues(t, 0x60, token[0], "RFC 2743 section 3.1")
	inner, err = asn1.Unmarshal(framed.Bytes, &mech)
	require.NoError(t, err)
	return mech, inner
}

// krbError returns the KRB_ERROR sent to a refused client.
func krbError(t *testing.T, ctx *fasthttp.RequestCtx) messages.KRBError {
	t.Helper()
	var krbErr messages.KRBError
	require.NoError(t, krbErr.Unmarshal(krb5Message(t, negTokenResp(t, ctx).ResponseToken, [2]byte{0x03, 0x00})))
	return krbErr
}

// requireAPRep checks a KRB5 AP-REP token the way a client does and returns its content.
func requireAPRep(t *testing.T, token []byte, request forged) messages.EncAPRepPart {
	t.Helper()
	var rep messages.APRep
	require.NoError(t, rep.Unmarshal(krb5Message(t, token, [2]byte{0x02, 0x00})))
	require.Equal(t, 5, rep.PVNO)
	require.Equal(t, msgtype.KRB_AP_REP, rep.MsgType)
	plain, err := crypto.DecryptEncPart(rep.EncPart, request.sessionKey, keyusage.AP_REP_ENCPART)
	require.NoError(t, err)
	var part messages.EncAPRepPart
	require.NoError(t, part.Unmarshal(plain))
	require.True(t, part.CTime.Equal(request.ctime.Truncate(time.Second)), "the client's own ctime comes back")
	require.Equal(t, request.cusec, part.Cusec, "and its cusec")
	require.NotEqual(t, request.seqNumber, part.SequenceNumber, "each side has a sequence number of its own")
	require.True(t, part.Subkey.KeyValue == nil || len(part.Subkey.KeyValue) > 0, "a subkey that is none")
	return part
}

func TestAcceptsOneOfManyConcurrentReplays(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	send := protectedApp(t, Config{KeytabLookup: kdc.lookup})
	for range 20 {
		header := kdc.forge(t).header
		var accepted atomic.Int32
		atOnce(32, func(int) {
			if send(header).Response.StatusCode() == fiber.StatusOK {
				accepted.Add(1)
			}
		})
		require.EqualValues(t, 1, accepted.Load(), "an authenticator is good for one request")
	}
}

// The client asks for mutual authentication with a flag in the KRB_AP_REQ or with one in the
// checksum. Either is enough.
func TestProvesTheServerToAClientThatAsks(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	send := protectedApp(t, Config{KeytabLookup: kdc.lookup})
	for _, ask := range []func(*forgery){
		func(f *forgery) { f.apOptions = []int{flags.APOptionMutualRequired} },
		func(f *forgery) { f.gssFlags |= gssMutual },
	} {
		request := kdc.forge(t, ask)
		requireAPRep(t, negTokenResp(t, send(request.header)).ResponseToken, request)
	}
}

// Clocks may differ by up to the skew, RFC 4120 section 3.2.3, and the ticket's own times have
// the same tolerance. Section 8.2 recommends 5 minutes.
func TestAllowsForTheClockSkewInFull(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	now := time.Now().UTC().Truncate(time.Second)
	made := func(f *forgery, after time.Duration, cusec int) {
		f.authenticator.CTime, f.authenticator.Cusec = now.Add(after), cusec
	}
	for configured, skew := range map[time.Duration]time.Duration{0: 5 * time.Minute, 2 * time.Minute: 2 * time.Minute} {
		acceptor := newIsolatedAcceptor(Config{MaxClockSkew: configured})
		judge := func(off func(*forgery)) error {
			return kdc.judgeAt(t, acceptor, now, kdc.forge(t, off).header).reason
		}
		for name, tc := range map[string]struct {
			off  func(f *forgery, by time.Duration)
			code int32
		}{
			"a slow clock":              {func(f *forgery, by time.Duration) { made(f, -by, 0) }, errorcode.KRB_AP_ERR_SKEW},
			"a fast clock":              {func(f *forgery, by time.Duration) { made(f, by, 0) }, errorcode.KRB_AP_ERR_SKEW},
			"a ticket good from now on": {func(f *forgery, by time.Duration) { f.enc.StartTime = now.Add(by) }, errorcode.KRB_AP_ERR_TKT_NYV},
			"a ticket good until now":   {func(f *forgery, by time.Duration) { f.enc.EndTime = now.Add(-by) }, errorcode.KRB_AP_ERR_TKT_EXPIRED},
		} {
			require.NoError(t, judge(func(f *forgery) { tc.off(f, skew) }), "%s, %s off", name, skew)
			requireCode(t, tc.code, judge(func(f *forgery) { tc.off(f, skew+time.Second) }), name)
		}
		// The microseconds count as well.
		require.NoError(t, judge(func(f *forgery) { made(f, 0, 999_999) }))
		requireCode(t, errorcode.KRB_AP_ERR_SKEW, judge(func(f *forgery) { made(f, skew, 1) }), "one more")
	}
}

// RFC 4120 section 5.5.1: "The initial sequence number SHOULD be random and uniformly
// distributed across the full space of possible sequence numbers". Some implementations leave
// a zero out and read large numbers as negative, so only StrictCompliance uses the full space.
func TestSequencesStartAnywhere(t *testing.T) {
	for strict, highest := range map[bool]uint32{false: 1<<30 - 1, true: math.MaxUint32} {
		require.EqualValues(t, 1, sequenceStart(0, strict))
		require.Equal(t, highest, sequenceStart(math.MaxUint32, strict))
	}
	kdc := newTestKDC(t, testEtype)
	for strict, send := range map[bool]func(string, ...func(*fasthttp.RequestCtx)) *fasthttp.RequestCtx{
		false: protectedApp(t, Config{KeytabLookup: kdc.lookup}), true: protectedApp(t, strictly(Config{KeytabLookup: kdc.lookup})),
	} {
		seen, highest := make(map[int64]bool), int64(0)
		for range 20 {
			request := kdc.forge(t, askMutual)
			number := requireAPRep(t, negTokenResp(t, send(request.header)).ResponseToken, request).SequenceNumber
			seen[number], highest = true, max(highest, number)
		}
		require.Len(t, seen, 20)
		require.Equal(t, strict, highest >= 1<<30, "one chance in 2^40")
	}
}

// strictly returns a Config with StrictCompliance. Its replay cache has never lost a record.
// Otherwise the middleware would refuse everyone just after the start.
func strictly(cfg Config) Config {
	cfg.StrictCompliance, cfg.Storage = true, &lossyReplays{}
	return cfg
}

// numberedZero makes the client send a sequence number of zero, which gokrb5 leaves out.
func numberedZero(f *forgery) {
	f.authenticator.SeqNumber = 1
	f.authenticator.Cksum = types.Checksum{
		CksumType: chksumtype.GSSAPI, Checksum: append([]byte{md5.Size, 0, 0, 0}, make([]byte, md5.Size+4)...),
	}
	plain, err := f.authenticator.Marshal()
	require.NoError(f.tb, err)
	require.Equal(f.tb, []byte{0xA7, 3, 2, 1, 1}, plain[len(plain)-5:])
	plain[len(plain)-1] = 0
	f.authenticatorPlain = plain
}

// RFC 4120 section 3.2.3 has the replay cache compare the names and the time: "if a matching
// tuple is found, the KRB_AP_ERR_REPEAT error is returned", but "restricted to authenticators
// from the same principal to the same server".
func TestAClientHasOneRequestAMicrosecond(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	kdc.alias("HTTP", "sso.example.test", testRealm)
	partner := kdc.keytab.Entries[0]
	partner.Principal.Realm = "PARTNER.TEST"
	kdc.keytab.Entries = append(kdc.keytab.Entries, partner)

	now := time.Now().UTC()
	made, cusec := now.Truncate(time.Second), now.Nanosecond()/int(time.Microsecond)
	then := func(f *forgery) { f.authenticator.CTime, f.authenticator.Cusec = made, cusec }
	store := &lossyReplays{}
	server := func() *acceptor { return newIsolatedAcceptor(Config{Storage: store}) }
	first := server()
	// The client's name comes from the ticket, so nobody can use up another client's
	// microsecond in advance.
	for _, own := range []func(*forgery){
		func(f *forgery) { f.enc.CName.NameString = []string{"mallory"} }, func(f *forgery) { f.enc.CRealm = "MALLORY.TEST" },
	} {
		requireCode(t, errorcode.KRB_AP_ERR_BADMATCH, kdc.asked(first, kdc.forge(t, then, own).header), "posing as the client")
	}
	require.NoError(t, kdc.asked(first, kdc.forge(t, then).header))
	for name, differs := range map[string]func(*forgery){
		"microsecond": func(f *forgery) { f.authenticator.Cusec ^= 1 },
		"second":      func(f *forgery) { f.authenticator.CTime = made.Add(-time.Second) },
		"its realm":   func(f *forgery) { f.srealm = "PARTNER.TEST" },
		// Joined without separators, some of these names would be equal.
		"service":             toService("HTTP", "sso.example.test", testRealm),
		"client":              as(testRealm, "alice"),
		"client in two parts": as("al", "ice"),
		"client's realm":      from("OTHER.TEST", ""),
	} {
		require.NoError(t, kdc.asked(first, kdc.forge(t, then, differs).header), name)
	}
	for name, server := range map[string]*acceptor{"this server": first, "another one with the same cache": server()} {
		refused := kdc.forge(t, then)
		refusal := requireCode(t, errorcode.KRB_AP_ERR_REPEAT, kdc.asked(server, refused.header), name)
		require.Contains(t, refusal.EText, "in the same microsecond", name)
		refusal = requireCode(t, errorcode.KRB_AP_ERR_REPEAT, kdc.asked(server, underAnotherName(t, refused)), "in whose microsecond there was none")
		require.Contains(t, refusal.EText, "used before", name)
	}
}

func posingAsAnother(f *forgery) { f.authenticator.CName.NameString = []string{"root"} }

// A KRB_ERROR has to name the realm and the service, RFC 4120 section 5.9.1. If the request
// does not say them, they come from the keytab.
func TestStrictComplianceNamesTheServiceInEveryError(t *testing.T) {
	const directory = "ldap/sso.example.test"
	kdc := newTestKDC(t, testEtype, directory, testSPN, "HTTP/other.example.test")
	unnamed := func(cfg Config, by *testKDC, mutations ...func(*forgery)) (realm, name string) {
		krbErr := krbError(t, protectedApp(t, cfg)(by.forge(t, mutations...).header))
		return krbErr.Realm, krbErr.SName.PrincipalNameString()
	}
	for principal, wanted := range map[string]string{"": testSPN, "*": testSPN, testSPN: testSPN, directory: directory} {
		realm, name := unnamed(strictly(Config{KeytabLookup: kdc.lookup, KeytabPrincipal: principal}), kdc, ofUnknownType)
		require.Equal(t, []string{testRealm, wanted}, []string{realm, name}, principal)
	}
	// A name without its realm is not enough either, nor is the rest of a name that does not
	// decode.
	for what, mutate := range map[string]func(*forgery){
		"no realm": func(f *forgery) { f.srealm, f.version = "", 4 }, "no name": func(f *forgery) { f.sname.NameString, f.version = nil, 4 },
		"a name of too many parts": toService(slices.Repeat([]string{"x"}, maxNameParts+1)...),
	} {
		realm, name := unnamed(strictly(Config{KeytabLookup: kdc.lookup}), kdc, mutate)
		require.Equal(t, []string{testRealm, testSPN}, []string{realm, name}, what)
	}
	only := newTestKDC(t, testEtype, directory)
	for principal, wanted := range map[string]string{"": "", "*": directory} {
		_, name := unnamed(strictly(Config{KeytabLookup: only.lookup, KeytabPrincipal: principal}), only, ofUnknownType)
		require.Equal(t, wanted, name, "a keytab without an HTTP service")
	}
	// Without StrictCompliance the service does not tell which keys it has.
	realm, name := unnamed(Config{KeytabLookup: kdc.lookup}, kdc, ofUnknownType)
	require.Empty(t, realm+name)
	// A service without a keytab gets its realm from the session keys and its name from the
	// application.
	granting, own := ownTicket(t, testEtype)
	realm, name = unnamed(strictly(Config{UserToUserKeys: grants(own), KeytabPrincipal: "printer"}), granting, userToUser, ofUnknownType)
	require.Equal(t, []string{testRealm, "printer"}, []string{realm, name})
	realm, name = unnamed(strictly(Config{UserToUserKeys: grants(own)}), granting, userToUser, ofUnknownType)
	require.Equal(t, []string{testRealm, ""}, []string{realm, name})
	realm, _ = unnamed(strictly(Config{UserToUserKeys: grants()}), granting, userToUser, ofUnknownType)
	require.Empty(t, realm)
}

// These failures are the service's own. By default the client learns nothing more. With
// StrictCompliance it gets a KRB_ERROR: "If an error occurs while processing the application
// request, the KRB_ERROR message will be sent in response", RFC 4120 section 5.5.3. After a
// failed key lookup the same request can be sent again, because it has not been read yet.
func TestAFailureOfTheServiceIsNotTheClients(t *testing.T) {
	kdc, down, asked := newTestKDC(t, testEtype), errors.New("out of order"), 0
	granting, own := ownTicket(t, testEtype)
	noKeytab := func() (*keytab.Keytab, error) { return nil, down }
	for name, tc := range map[string]struct {
		cfg  Config
		kind error
	}{
		"no keytab":             {Config{KeytabLookup: noKeytab}, ErrLookupKeytabFailed},
		"nor any need of it":    {Config{KeytabLookup: noKeytab, UserToUserKeys: grants(own)}, ErrLookupKeytabFailed},
		"no record":             {Config{KeytabLookup: kdc.lookup, Storage: &sharedReplays{fails: down}}, ErrStorageFailed},
		"nor since when":        {Config{KeytabLookup: kdc.lookup, Storage: &lossyReplays{fails: down}}, ErrStorageFailed},
		"no user-to-user keys":  {Config{UserToUserKeys: func() ([]UserToUserKey, error) { asked++; return nil, down }}, ErrUserToUserKeysFailed},
		"nor for strict checks": {Config{RequireAES: true, UserToUserKeys: func() ([]UserToUserKey, error) { asked++; return nil, down }}, ErrUserToUserKeysFailed},
	} {
		for _, strict := range []bool{false, true} {
			cfg := tc.cfg
			var reported error
			cfg.OnError = func(_ fiber.Ctx, err error) { reported = err }
			cfg.OnReject = func(fiber.Ctx, error) { t.Error("the client has done nothing wrong") }
			if cfg.StrictCompliance = strict; strict && cfg.Storage == nil {
				cfg.Storage = &lossyReplays{}
			}
			request := kdc.forge(t, askMutual)
			if cfg.UserToUserKeys != nil {
				request, asked = granting.forge(t, userToUser, askMutual), 0
			}
			ctx := protectedApp(t, cfg)(request.header)
			require.Equal(t, fiber.StatusInternalServerError, ctx.Response.StatusCode(), name)
			require.Equal(t, "Internal Server Error", string(ctx.Response.Body()), name)
			require.ErrorIs(t, reported, tc.kind, name)
			require.ErrorIs(t, reported, down, name)
			require.LessOrEqual(t, asked, 1, "%s: that may have taken a while", name)
			if !strict {
				require.Empty(t, wwwAuthenticate(ctx), name)
				continue
			}
			krbErr := krbError(t, ctx)
			require.Equal(t, errorcode.KRB_ERR_GENERIC, krbErr.ErrorCode, name)
			require.Equal(t, "the service has failed", krbErr.EText, "and why is for the operator")
			require.Equal(t, request.sname.PrincipalNameString(), krbErr.SName.PrincipalNameString(), name)
		}
	}
	lost, request := down, kdc.forge(t).header
	send := protectedApp(t, Config{KeytabLookup: func() (*keytab.Keytab, error) { return kdc.keytab, lost }})
	require.Equal(t, fiber.StatusInternalServerError, send(request).Response.StatusCode())
	lost = nil
	requireAccepted(t, send(request), "alice@"+testRealm)
}

// The channel and the key are checked again when the client's last request comes. The key may
// have been replaced because somebody has stolen it. While the keytab cannot be loaded nobody
// gets in, and CheckTicket is not called for any of these.
func TestTheLastLegNeedsWhatTheTicketDid(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	granting, own := ownTicket(t, testEtype)
	replaced := newTestKDC(t, testEtype).keytab
	replaced.Entries[0].Key = newKey(t, testEtype)
	type held struct {
		keytab       *keytab.Keytab
		lost, silent error
		channel      string
		granted      []UserToUserKey
	}
	for name, tc := range map[string]struct {
		by     *testKDC
		kind   func(*forgery)
		change func(now *held)
		status int
	}{
		"nothing has changed":   {kdc, honest, func(*held) {}, fiber.StatusOK},
		"another channel":       {kdc, honest, func(now *held) { now.channel = "another" }, fiber.StatusUnauthorized},
		"another key":           {kdc, honest, func(now *held) { now.keytab = replaced }, fiber.StatusUnauthorized},
		"no keytab":             {kdc, honest, func(now *held) { now.lost = errors.New("permission denied") }, fiber.StatusInternalServerError},
		"no user-to-user key":   {granting, userToUser, func(now *held) { now.granted = nil }, fiber.StatusUnauthorized},
		"nor word of it":        {granting, userToUser, func(now *held) { now.silent = errors.New("no answer from the KDC") }, fiber.StatusInternalServerError},
		"no need of the keytab": {granting, userToUser, func(now *held) { now.lost = errors.New("permission denied") }, fiber.StatusInternalServerError},
	} {
		now, asked := held{keytab: kdc.keytab, channel: "tls", granted: []UserToUserKey{own}}, 0
		send := protectedApp(t, Config{
			KeytabLookup:    func() (*keytab.Keytab, error) { return now.keytab, now.lost },
			UserToUserKeys:  func() ([]UserToUserKey, error) { return now.granted, now.silent },
			ChannelBindings: func(fiber.Ctx) [][]byte { return [][]byte{[]byte(now.channel)} },
			CheckTicket:     func(fiber.Ctx, Ticket) error { asked++; return nil },
		})
		request := tc.by.forge(t, tc.kind, bound("tls"), ntlmFirst, askMutual)
		last := request.halfWay(t, func(header string) *fasthttp.RequestCtx { return send(header) })
		tc.change(&now)
		ctx := send(last)
		require.Equal(t, tc.status, ctx.Response.StatusCode(), name)
		require.Equal(t, tc.status == fiber.StatusOK, asked == 1, name)
		if name == "another channel" { // reported by Kerberos
			krbErr := krbError(t, ctx)
			require.Equal(t, errorcode.KRB_ERR_GENERIC, krbErr.ErrorCode)
			require.Equal(t, request.cusec, krbErr.Cusec)
			require.True(t, request.ctime.Truncate(time.Second).Equal(krbErr.CTime))
		}
	}
}

// If several things are wrong with a request, the client is told the first one in the order of
// RFC 4120 section 3.2.3. Checks that are not in that section come last.
func TestStrictComplianceReportsErrorsInTheirOrder(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	cfg := strictly(Config{KeytabLookup: kdc.lookup, ChannelBindings: func(fiber.Ctx) [][]byte { return [][]byte{[]byte("tls")} }})
	cfg.CheckTicket = func(fiber.Ctx, Ticket) error { return errors.New("no") }
	refuses := protectedApp(t, cfg)
	cfg.CheckTicket = nil
	send := protectedApp(t, cfg)
	used := kdc.forge(t, askMutual, bound("tls"))
	requireAccepted(t, send(used.header), "alice@"+testRealm)

	mutations := []func(*forgery){askMutual, bound("tls")}
	for _, tc := range []struct { // from the last to the first
		problem string
		code    int32
		text    string
		mutate  func(*forgery)
	}{
		{"an anonymous client", errorcode.KRB_ERR_GENERIC, "an anonymous ticket does not say who its client is", func(f *forgery) { types.SetFlag(&f.enc.Flags, flagAnonymous) }},
		{"another channel", errorcode.KRB_ERR_GENERIC, "the ticket's channel binding is none of this channel's; was the ticket relayed?", bound("another")},
		{"no checksum", errorcode.KRB_AP_ERR_INAPP_CKSUM, "", func(f *forgery) { f.checksum = &types.Checksum{} }},
		{"a subkey for RC4", errorcode.KRB_ERR_GENERIC, "the client's subkey is of encryption type 23, and RequireAES is set", func(f *forgery) {
			f.authenticator.SubKey = newKey(t, etypeID.RC4_HMAC)
		}},
		{"a reserved name", principalUnknown, "", func(f *forgery) {
			f.enc.CName.NameString = []string{wellKnown, "alice"}
			f.authenticator.CName = f.enc.CName
		}},
		{"an expired ticket", errorcode.KRB_AP_ERR_TKT_EXPIRED, "", func(f *forgery) { f.enc.EndTime = time.Now().Add(-time.Hour) }},
		{"a ticket of tomorrow", errorcode.KRB_AP_ERR_TKT_NYV, "", func(f *forgery) { f.enc.StartTime = time.Now().Add(24 * time.Hour) }},
		{"an invalid ticket", errorcode.KRB_AP_ERR_TKT_NYV, "", func(f *forgery) { types.SetFlag(&f.enc.Flags, flags.Invalid) }},
		{"the same moment", errorcode.KRB_AP_ERR_REPEAT, "", func(f *forgery) {
			f.enc.CName, f.authenticator.CName = types.NewPrincipalName(1, "alice"), types.NewPrincipalName(1, "alice")
			f.authenticator.CTime, f.authenticator.Cusec = used.ctime, used.cusec
		}},
		{"a slow clock", errorcode.KRB_AP_ERR_SKEW, "", func(f *forgery) { f.authenticator.CTime = time.Now().Add(-time.Hour) }},
		{"another address", errorcode.KRB_AP_ERR_BADADDR, "", func(f *forgery) { f.enc.CAddr = types.HostAddresses{netBIOSName} }},
		{"another's ticket", errorcode.KRB_AP_ERR_BADMATCH, "", posingAsAnother},
		{"an authenticator of another version", errorcode.KRB_AP_ERR_BADVERSION, "", func(f *forgery) { f.authenticator.AVNO = 4 }},
		{"another session key", errorcode.KRB_AP_ERR_BAD_INTEGRITY, "", func(f *forgery) {
			key := newKey(t, testEtype)
			f.authenticatorKey = &key
		}},
		{"a key version of the past", errorcode.KRB_AP_ERR_BADKEYVER, "", func(f *forgery) { f.kvno = testKVNO - 1 }},
		{"user-to-user", errorcode.KRB_AP_ERR_NO_TGT, "", func(f *forgery) { f.apOptions = append(f.apOptions, flags.APOptionUseSessionKey) }},
		{"another version", errorcode.KRB_AP_ERR_BADVERSION, "", func(f *forgery) { f.version = 4 }},
		{"another message", errorcode.KRB_AP_ERR_MSG_TYPE, "", func(f *forgery) { f.msgType = msgtype.KRB_AP_REP }},
	} {
		mutations = append(mutations, tc.mutate)
		krbErr := krbError(t, refuses(kdc.forge(t, mutations...).header))
		require.Equal(t, errorcode.Lookup(tc.code), errorcode.Lookup(krbErr.ErrorCode), tc.problem)
		if tc.text != "" {
			require.Equal(t, tc.text, krbErr.EText, tc.problem)
		}
	}
}

// RFC 4120 section 3.2.3: servers with one principal "MUST share this replay cache", and one
// that has lost records has to wait. With StrictCompliance New requires a shared Storage and
// trusts what it says. A Storage that cannot count atomically might accept a request twice.
func TestStrictComplianceTakesAReplayCacheToShare(t *testing.T) {
	kdc, now := newTestKDC(t, testEtype), time.Now()
	for wanted, cfg := range map[error]Config{
		ErrConfigInvalidOfStorageRequired:         {StrictCompliance: true},
		ErrConfigInvalidOfStorageWithoutIncrement: {Storage: struct{ fiber.Storage }{}},
		ErrConfigInvalidOfRequiredPAC:             {RequirePAC: true, DisablePACDecoding: true},
	} {
		cfg.KeytabLookup = kdc.lookup
		_, err := New(cfg)
		require.ErrorIs(t, err, wanted)
	}
	since := func(ago time.Duration) error {
		acceptor := newIsolatedAcceptor(Config{StrictCompliance: true, Storage: &lossyReplays{since: now.Add(-ago)}})
		return kdc.judgeAt(t, acceptor, now, kdc.madeAgo(t, now, 0)).reason
	}
	require.ErrorContains(t, since(time.Minute), "a replay cannot be ruled out until 10m0s after this service began")
	require.NoError(t, since(2*defaultClockSkew+time.Second))
}

// addService adds another service with its own key to the keytab and returns a KDC that issues
// tickets for it.
func (k *testKDC) addService(tb testing.TB, components ...string) *testKDC {
	tb.Helper()
	other := &testKDC{etype: k.etype, keytab: newTestKDC(tb, k.etype).keytab}
	other.keytab.Entries[0].Principal.Components = components
	other.keytab.Entries[0].Principal.NumComponents = int16(len(components))
	other.keytab.Entries[0].Key = newKey(tb, k.etype)
	k.keytab.Entries = append(k.keytab.Entries, other.keytab.Entries...)
	return other
}

func sealedBy(kdc *testKDC) func(*forgery) { return func(f *forgery) { f.kdc = kdc } }

// withUnknownKey encrypts a ticket with a key that this service does not have.
func withUnknownKey(tb testing.TB) func(*forgery) {
	tb.Helper()
	stranger := newTestKDC(tb, testEtype)
	stranger.keytab.Entries[0].Key = newKey(tb, testEtype)
	return sealedBy(stranger)
}

func toService(components ...string) func(*forgery) {
	return func(f *forgery) { f.sname.NameString = components }
}

// requireCode checks that a request is refused and with which code.
func requireCode(t *testing.T, code int32, reason error, name string) (krbErr messages.KRBError) {
	t.Helper()
	require.ErrorAs(t, reason, &krbErr, name)
	require.Equal(t, errorcode.Lookup(code), errorcode.Lookup(krbErr.ErrorCode), "%s: %s", name, krbErr.EText)
	return krbErr
}

// RFC 6806 section 6: "Services MUST NOT make distinctions based on which alias is in the
// issued ticket, because the service name in a ticket is not cryptographically protected and
// can be changed by parties other than the KDC."
func TestAnyNameOfAServiceWillDo(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	other := kdc.addService(t, "HTTP", "other.example.test")
	trials := map[string]trial{"yet another for a known ticket": {kdc: kdc, known: honest, mutate: toService("HTTP", "yet.another.test")}}
	for _, name := range [][]string{{"HTTP", "sso.example.test"}, {"HTTP", "other.example.test"}, {"HTTP", "www.example.test"}, {"host", "sso.example.test"}, {}} {
		trials[strings.Join(name, "/")] = trial{kdc: kdc, mutate: toService(name...)}
		trials[strings.Join(name, "/")+", another key"] = trial{kdc: kdc, mutate: each(sealedBy(other), toService(name...))}
	}
	try(t, trials)
}

// Of the other keys only those of the ticket's realm are tried, RFC 4120 section 3.2.3. Realm
// names are case sensitive, section 6.1. The realm that issued a ticket is in its cleartext.
// If two realms have the same key for a service, a ticket that was opened for one is new for
// the other.
func TestTheRealmOfATicketPicksItsKeys(t *testing.T) {
	const unfit, none = errorcode.KRB_AP_ERR_BAD_INTEGRITY, errorcode.KRB_AP_ERR_NOKEY
	kdc, both := newTestKDC(t, testEtype), newTestKDC(t, testEtype)
	partner := kdc.addService(t, "HTTP", "sso.example.test")
	kdc.keytab.Entries[1].Principal.Realm = "PARTNER.TEST"
	both.alias("HTTP", "sso.example.test")
	both.keytab.Entries[1].Principal.Realm = "PARTNER.TEST"
	of := func(realm string) func(*forgery) { return func(f *forgery) { f.srealm = realm } }
	// This realm lies between the client's realm and PARTNER.TEST, and is not on the path to
	// this service's realm.
	through := from("SALES."+testRealm, "TEST")
	try(t, map[string]trial{
		"its own":            {kdc: kdc, mutate: each(sealedBy(partner), of("PARTNER.TEST"))},
		"another realm's":    {kdc: kdc, mutate: of("PARTNER.TEST"), code: unfit, opens: nothing},
		"and the other's":    {kdc: kdc, mutate: sealedBy(partner), code: unfit, opens: nothing},
		"that has none":      {kdc: kdc, mutate: of("OTHER.TEST"), code: none, opens: nothing, reason: "@OTHER.TEST"},
		"that is lower case": {kdc: kdc, mutate: of("example.test"), code: none, opens: nothing},
		"for a known ticket": {kdc: kdc, known: honest, mutate: of("PARTNER.TEST"), code: unfit, opens: nothing},
		"the same key":       {kdc: both, known: each(through, of("PARTNER.TEST")), mutate: through, code: errorcode.KRB_AP_PATH_NOT_ACCEPTED},
	})
}

// KeytabPrincipal limits tickets to one of several services in a keytab, whatever name they
// carry.
func TestKeytabPrincipalNamesTheKey(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	other := kdc.addService(t, "HTTP", "other.example.test")
	trials := map[string]trial{"one that is not in the keytab": {
		cfg: Config{KeytabPrincipal: "HTTP/www.example.test"}, code: errorcode.KRB_AP_ERR_NOKEY, opens: nothing, reason: `"HTTP/www.example.test@EXAMPLE.TEST"`,
	}}
	for _, host := range []string{"sso.example.test", "www.example.test", "other.example.test"} {
		cfg, name := Config{KeytabPrincipal: testSPN}, toService("HTTP", host)
		trials[host] = trial{kdc: kdc, cfg: cfg, mutate: name}
		trials[host+", another key"] = trial{kdc: kdc, cfg: cfg, mutate: each(sealedBy(other), name), code: errorcode.KRB_AP_ERR_BAD_INTEGRITY, opens: nothing}
	}
	try(t, trials)
}

// RFC 4120 section 3.2.3 has a ticket opened with "the version of the server's key specified
// by the ticket". A keytab may know less about the version. The format from before MIT
// Kerberos 1.14 has only the low 8 bits, and an account whose password was changed often is
// past those. Many keytabs were made with version 0 because the real one was unknown.
func TestTheVersionOfATicketPicksItsKeys(t *testing.T) {
	trials := make(map[string]trial)
	for name, tc := range map[string]struct {
		held, wanted int
		fits         bool
	}{
		"the same":            {testKVNO, testKVNO, true},
		"an older one":        {testKVNO, testKVNO + 1, false},
		"a newer one":         {testKVNO, testKVNO - 1, false},
		"its low 8 bits":      {testKVNO, 256 + testKVNO, true},
		"another with those":  {256 + testKVNO, testKVNO, false},
		"another low 8 bits":  {testKVNO, 256 + testKVNO + 1, false},
		"0 in the keytab":     {0, testKVNO, true},
		"none in the ticket":  {testKVNO, 0, true},
		"256 is none of them": {testKVNO, 256, false},
	} {
		kdc := newTestKDC(t, testEtype)
		kdc.keytab.Entries[0].KVNO = uint32(tc.held)
		version := func(f *forgery) { f.kvno = tc.wanted }
		ours := trial{kdc: kdc, mutate: version}
		theirs := trial{kdc: kdc, mutate: each(withUnknownKey(t), version), code: errorcode.KRB_AP_ERR_BAD_INTEGRITY, opens: nothing}
		if !tc.fits {
			ours.code, ours.opens, theirs.code = errorcode.KRB_AP_ERR_BADKEYVER, nothing, errorcode.KRB_AP_ERR_BADKEYVER
		}
		trials[name], trials[name+", another key"] = ours, theirs
	}
	try(t, trials)
}

// RFC 4120 section 3.2.3 has a code for each reason why no key fits. Whether there is a key at
// all is checked before whether it may be used.
func TestSaysWhyNoKeyOpensATicket(t *testing.T) {
	const none = errorcode.KRB_AP_ERR_NOKEY
	kdc, legacy, stranger := newTestKDC(t, testEtype), newTestKDC(t, etypeID.RC4_HMAC), newTestKDC(t, testEtype)
	stranger.keytab.Entries[0].Key = newKey(t, testEtype)
	both := &testKDC{etype: testEtype, keytab: &keytab.Keytab{Entries: slices.Concat(kdc.keytab.Entries, legacy.keytab.Entries)}}
	www, version := toService("HTTP", "www.example.test"), func(f *forgery) { f.kvno = 9 }
	secure := Config{RequireAES: true}
	try(t, map[string]trial{
		"it does not fit":  {mutate: sealedBy(stranger), code: errorcode.KRB_AP_ERR_BAD_INTEGRITY, opens: nothing, reason: "is the keytab out of date?"},
		"another version":  {mutate: each(sealedBy(stranger), version), code: errorcode.KRB_AP_ERR_BADKEYVER, opens: nothing, reason: "version 9"},
		"another name":     {mutate: each(sealedBy(stranger), www), code: none, opens: nothing, reason: `no key for "HTTP/www.example.test@EXAMPLE.TEST" with version 3 and encryption type 18, and no other that opens the ticket`},
		"both":             {mutate: each(sealedBy(stranger), www, version), code: none, opens: nothing, reason: `no key for "HTTP/www.example.test@EXAMPLE.TEST" with version 9 and encryption type 18`},
		"another type":     {mutate: sealedBy(legacy), code: none, opens: nothing, reason: "encryption type 23"},
		"one not to use":   {cfg: secure, mutate: sealedBy(legacy), code: none, opens: nothing},
		"one of those two": {kdc: both, cfg: secure, mutate: sealedBy(legacy), code: errorcode.KRB_ERR_GENERIC, reason: "the ticket is of encryption type 23, and RequireAES is set"},
	})
}

// If one key cannot be used, the others are still tried.
func TestAnUnusableKeyIsPassedOver(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	other := kdc.addService(t, "HTTP", "other.example.test")
	keys := &testKDC{keytab: &keytab.Keytab{Entries: slices.Concat(kdc.keytab.Entries, kdc.keytab.Entries[:1])}}
	keys.keytab.Entries[0].Key.KeyValue = []byte("short")
	empty := newTestKDC(t, testEtype)
	empty.keytab.Entries[0].Key.KeyValue = nil
	cfg := Config{KeytabLookup: keys.lookup}
	try(t, map[string]trial{
		"of the service's name": {cfg: cfg},
		"of another":            {cfg: cfg, mutate: each(sealedBy(other), toService("HTTP", "www.example.test"))},
		"without a value":       {cfg: Config{KeytabLookup: empty.lookup}, code: errorcode.KRB_AP_ERR_NOKEY, opens: nothing},
	})
}

// RFC 4559 section 4.1: "the HTTP server will be using a principal name of the form of
// 'HTTP/hostname'". A ticket for another service with a key in the same keytab is refused,
// unless the application allows it. A keytab without any HTTP key counts as allowing it,
// except with StrictCompliance.
func TestUsesTheKeysOfHTTPServices(t *testing.T) {
	const none, foreign = errorcode.KRB_AP_ERR_NOKEY, "that is an HTTP service's: see KeytabPrincipal"
	only, all, one := newTestKDC(t, testEtype, "ldap/sso.example.test"), Config{KeytabPrincipal: "*"}, Config{KeytabPrincipal: "ldap/sso.example.test"}
	trials := map[string]trial{
		"no HTTP":         {kdc: only, strict: none, opens: nothing, reason: foreign},
		"no HTTP, by any": {kdc: only, cfg: all},
	}
	kdc := newTestKDC(t, testEtype)
	directory, lower, bare := kdc.addService(t, "ldap", "sso.example.test"), kdc.addService(t, "http", "www.example.test"), kdc.addService(t, "HTTP")
	// Anybody can change the name in a ticket, so it only affects the reason.
	for service, refusal := range map[string]int32{"HTTP": errorcode.KRB_AP_ERR_BAD_INTEGRITY, "ldap": none} {
		by := func(kdc *testKDC) func(*forgery) { return each(toService(service, "sso.example.test"), sealedBy(kdc)) }
		reason := map[string]string{"ldap": foreign}[service]
		trials[service] = trial{kdc: kdc, mutate: by(kdc)}
		trials[service+", http"] = trial{kdc: kdc, mutate: by(lower)}
		trials[service+", without a host"] = trial{kdc: kdc, mutate: by(bare), code: refusal, opens: nothing}
		trials[service+", ldap"] = trial{kdc: kdc, mutate: by(directory), code: refusal, opens: nothing, reason: reason}
		trials[service+", ldap by name"] = trial{kdc: kdc, cfg: one, mutate: by(directory)}
		trials[service+", ldap by any"] = trial{kdc: kdc, cfg: all, mutate: by(directory)}
	}
	// A key for HTTP counts for this even if its type, realm or version differs from the
	// ticket's.
	for name, change := range map[string]func(kt *keytab.Keytab){
		"type": func(kt *keytab.Keytab) { kt.Entries[0].Key = newKey(t, etypeID.RC4_HMAC) }, "realm": func(kt *keytab.Keytab) { kt.Entries[0].Principal.Realm = "PARTNER.TEST" },
		"version": func(kt *keytab.Keytab) { kt.Entries[0].KVNO++ },
	} {
		apart := newTestKDC(t, testEtype)
		directory := apart.addService(t, "ldap", "sso.example.test")
		change(apart.keytab)
		trials["HTTP for another "+name] = trial{kdc: apart, mutate: each(toService("ldap", "sso.example.test"), sealedBy(directory)), code: none, opens: nothing, reason: foreign}
	}
	try(t, trials)

	// It also makes no difference that the ticket was accepted before such a key was added.
	acceptor, before := newIsolatedAcceptor(Config{}), only.forge(t)
	require.NoError(t, only.asked(acceptor, before.header))
	only.addService(t, "HTTP", "sso.example.test")
	requireCode(t, none, only.asked(acceptor, only.forge(t, before.again).header), "a known ticket")
}

// ownTicket is a ticket-granting ticket of the service for user-to-user authentication. Its
// KDC encrypts tickets with the session key.
func ownTicket(tb testing.TB, etype int32) (*testKDC, UserToUserKey) {
	tb.Helper()
	kdc := newTestKDC(tb, etype)
	kdc.keytab.Entries[0].Key = newKey(tb, etype)
	return kdc, UserToUserKey{Realm: testRealm, Key: kdc.serviceKey(tb)}
}

// userToUser turns a request into a user-to-user one. Its ticket is for a user and names no
// key version.
func userToUser(f *forgery) {
	f.apOptions, f.kvno = append(f.apOptions, flags.APOptionUseSessionKey), 0
	f.sname = types.NewPrincipalName(nametype.KRB_NT_PRINCIPAL, "printer")
}

func grants(keys ...UserToUserKey) func() ([]UserToUserKey, error) {
	return func() ([]UserToUserKey, error) { return keys, nil }
}

// RFC 4120 section 3.7: "User-to-User authentication provides a method to perform
// authentication when the verifier does not have a access to long-term service key." Section
// 8.1 has every implementation support it.
//
// In section 3.2.3 a flag says which kind of key a ticket is under. It is not protected, so
// neither kind of key opens tickets of the other. Section 5.2.9 has a version only for
// long-term keys. The realm of a ticket is only the client's claim unless it is tied to the
// key.
func TestUserToUserTickets(t *testing.T) {
	const none, unfit = errorcode.KRB_AP_ERR_NO_TGT, errorcode.KRB_AP_ERR_BAD_INTEGRITY
	kdc := newTestKDC(t, testEtype)
	granting, own := ownTicket(t, testEtype)
	_, older := ownTicket(t, testEtype)
	_, oldest := ownTicket(t, testEtype)
	_, legacy := ownTicket(t, etypeID.RC4_HMAC)
	elsewhere, lower := UserToUserKey{Realm: "PARTNER.TEST", Key: own.Key}, UserToUserKey{Realm: "example.test", Key: own.Key}
	of := func(keys ...UserToUserKey) Config { return Config{UserToUserKeys: grants(keys...)} }
	// KeytabPrincipal only applies to the keytab. A user-to-user ticket carries the name of a
	// user, and anybody with the session key can open it.
	both := Config{UserToUserKeys: grants(own), KeytabLookup: kdc.lookup, KeytabPrincipal: testSPN}
	trials := map[string]trial{
		"its own among others":    {kdc: granting, cfg: of(legacy, elsewhere, older, own), mutate: userToUser},
		"its own before an older": {kdc: granting, cfg: of(own, older), mutate: userToUser},
		"its own after two older": {kdc: granting, cfg: of(oldest, older, own), mutate: userToUser},
		"its own, with a version": {kdc: granting, cfg: of(own), mutate: each(userToUser, func(f *forgery) { f.kvno = 7 })},
		"none":                    {kdc: granting, cfg: of(), mutate: userToUser, code: none, opens: nothing},
		"another realm's":         {kdc: granting, cfg: of(elsewhere), mutate: userToUser, code: none, opens: nothing},
		"a realm in lower case":   {kdc: granting, cfg: of(lower), mutate: userToUser, code: none, opens: nothing},
		"another type":            {kdc: granting, cfg: of(legacy), mutate: userToUser, code: none, opens: nothing},
		"another one's":           {kdc: granting, cfg: of(older), mutate: userToUser, code: unfit, opens: nothing},
		"for another realm":       {kdc: granting, cfg: of(own), mutate: each(userToUser, func(f *forgery) { f.srealm = "PARTNER.TEST" }), code: none, opens: nothing},
		"for an ordinary ticket":  {cfg: of(own), code: errorcode.KRB_AP_ERR_USER_TO_USER_REQUIRED, opens: nothing},
		"no keys, no keytab":      {cfg: of(), code: errorcode.KRB_AP_ERR_USER_TO_USER_REQUIRED, opens: nothing},

		"an ordinary one beside them":       {kdc: kdc, cfg: both},
		"with a keytab beside them":         {kdc: granting, cfg: both, mutate: userToUser},
		"under the keytab's key":            {kdc: kdc, cfg: both, mutate: userToUser, code: unfit, opens: nothing},
		"under the session key":             {kdc: granting, cfg: both, code: unfit, opens: nothing},
		"under the keytab's key, and known": {kdc: kdc, cfg: both, known: honest, mutate: userToUser, code: unfit, opens: nothing},
		"under the session key, and known":  {kdc: granting, cfg: both, known: userToUser, code: unfit, opens: nothing},
	}
	for _, etype := range allEtypes {
		// The KDC signs a PAC with the key that encrypts the ticket.
		kdc, own := ownTicket(t, etype)
		tc := trial{kdc: kdc, cfg: of(own), mutate: each(userToUser, inGroups(t, "alice.account", 512)), client: "alice.account@" + testRealm}
		if !isAES(etype) {
			tc.strict = errorcode.KRB_ERR_GENERIC
		}
		trials[fmt.Sprint("a key of type ", etype)] = tc
	}
	try(t, trials)
}

// The application may have to fetch its keys, so it is asked at most once per request, and
// only for a user-to-user ticket.
func TestUserToUserKeysAreAskedForOnce(t *testing.T) {
	kdc, asked := newTestKDC(t, testEtype), 0
	granting, own := ownTicket(t, testEtype)
	send := protectedApp(t, strictly(Config{KeytabLookup: kdc.lookup, UserToUserKeys: func() ([]UserToUserKey, error) {
		asked++
		return []UserToUserKey{own}, nil
	}}))
	known := granting.forge(t, userToUser)
	nameless := granting.forge(t, userToUser, func(f *forgery) { f.srealm, f.sname.NameString = "", nil }) // the answer needs the service's realm
	for _, request := range []struct {
		header string
		times  int
	}{{kdc.forge(t).header, 0}, {known.header, 1}, {granting.forge(t, known.again, userToUser).header, 1}, {nameless.header, 1}} {
		asked = 0
		send(request.header)
		require.Equal(t, request.times, asked)
	}
}

// from puts the client in another realm. The ticket came through the given realms, and no KDC
// has checked the path.
func from(realm, through string) func(*forgery) {
	return func(f *forgery) {
		f.enc.CRealm, f.authenticator.CRealm = realm, realm
		f.enc.Transited = messages.TransitedEncoding{TRType: transitedDomainX500, Contents: []byte(through)}
	}
}

// RFC 9110 section 11.4: "A server that receives valid credentials that are not adequate to
// gain access ought to respond with the 403 (Forbidden) status code".
func TestAllowedRealms(t *testing.T) {
	const refused = errorcode.KRB_AP_PATH_NOT_ACCEPTED
	allowed := func(realms ...string) Config { return Config{AllowedRealms: realms} }
	partner := from("PARTNER.TEST", "")
	try(t, map[string]trial{
		"another realm by default":       {mutate: partner, client: "alice@PARTNER.TEST"},
		"a realm on the list":            {cfg: allowed(testRealm, "PARTNER.TEST"), mutate: partner, client: "alice@PARTNER.TEST"},
		"a realm that is not":            {cfg: allowed(testRealm), mutate: partner, code: refused, forbidden: true, reason: "PARTNER.TEST"},
		"this realm when not on it":      {cfg: allowed("PARTNER.TEST"), code: refused, forbidden: true, reason: testRealm},
		"realms differ in case, too":     {cfg: allowed(testRealm), mutate: from("example.test", ""), code: refused, forbidden: true},
		"a realm below one on the list":  {cfg: allowed(testRealm), mutate: from("SALES.EXAMPLE.TEST", ""), code: refused, forbidden: true},
		"an empty list, which is no one": {cfg: Config{AllowedRealms: []string{}}, code: refused, forbidden: true},
	})

	// The client fails on the last of several requests as well, and CheckTicket is not called
	// for it.
	kdc, cfg := newTestKDC(t, testEtype), allowed(testRealm)
	cfg.KeytabLookup, cfg.CheckTicket = kdc.lookup, func(fiber.Ctx, Ticket) error { t.Error("asked"); return nil }
	app, alice := protectedApp(t, cfg), fromAddress("192.0.2.7")
	send := func(header string) *fasthttp.RequestCtx { return app(header, alice) }
	require.Equal(t, fiber.StatusForbidden, send(kdc.forge(t, partner, ntlmFirst, askMutual).halfWay(t, send)).Response.StatusCode())
}

// The policy is what New was given. Changing the lists later has no effect.
func TestRealmListsAreCopied(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	allowed, transited := []string{"PARTNER.TEST"}, []string{"ROOT.TEST"}
	send := protectedApp(t, Config{KeytabLookup: kdc.lookup, AllowedRealms: allowed, TransitedRealms: transited})
	clear(allowed)
	clear(transited)
	requireAccepted(t, send(kdc.forge(t, from("PARTNER.TEST", "ROOT.TEST")).header), "alice@PARTNER.TEST")
}

// A client may choose a subkey of another type than the session key's and sign the channel
// binding with it.
func TestRequireAES(t *testing.T) {
	const refused = errorcode.KRB_ERR_GENERIC
	secure, bindings := Config{RequireAES: true}, Config{RequireAES: true, ChannelBindings: over("tls")}
	session := func(etype int32) func(*forgery) { return func(f *forgery) { f.enc.Key = newKey(t, etype) } }
	subkey := func(etype int32, binding func(*forgery)) func(*forgery) {
		return each(func(f *forgery) { f.authenticator.SubKey = newKey(t, etype) }, binding)
	}
	try(t, map[string]trial{
		"AES with SHA-1":              {etype: etypeID.AES256_CTS_HMAC_SHA1_96, cfg: secure, mutate: session(etypeID.AES128_CTS_HMAC_SHA1_96)},
		"AES with SHA-2":              {etype: etypeID.AES128_CTS_HMAC_SHA256_128, cfg: secure, mutate: session(etypeID.AES256_CTS_HMAC_SHA384_192)},
		"a ticket under RC4":          {etype: etypeID.RC4_HMAC, cfg: secure, mutate: session(testEtype), code: refused, reason: "the ticket is of encryption type 23, and RequireAES is set"},
		"a session key for RC4":       {cfg: secure, mutate: session(etypeID.RC4_HMAC), code: refused, reason: "the session key is of encryption type 23, and RequireAES is set"},
		"no subkey":                   {cfg: bindings, mutate: each(bound("tls"), withoutSubKey)},
		"a subkey for AES":            {cfg: bindings, known: bound("tls"), mutate: subkey(etypeID.AES128_CTS_HMAC_SHA256_128, agile("tls"))},
		"a subkey for triple DES":     {cfg: bindings, known: bound("tls"), mutate: subkey(etypeID.DES3_CBC_SHA1_KD, bound("tls")), code: refused, reason: "the client's subkey is of encryption type 16"},
		"a subkey for RC4 that signs": {cfg: bindings, known: bound("tls"), mutate: subkey(etypeID.RC4_HMAC, agile("tls")), code: refused, reason: "the client's subkey is of encryption type 23"},
	})
}

// posingAs puts another name in the ticket. Active Directory does that for an account whose
// userPrincipalName has been changed.
func posingAs(name string) func(*forgery) {
	return func(f *forgery) {
		f.enc.CName = types.NewPrincipalName(nametype.KRB_NT_ENTERPRISE, name)
		f.authenticator.CName = f.enc.CName
	}
}

// nameless removes the account name from a KERB_VALIDATION_INFO. It is the first of the
// strings, after the headers and six time fields.
func nameless(tb testing.TB) []byte {
	tb.Helper()
	info := unhex(tb, testdata.MarshaledPAC_Kerb_Validation_Info)
	name := bytes.Index(info, []byte("t\x00e\x00s\x00t\x00u\x00s\x00e\x00r\x001\x00"))
	require.Positive(tb, name)
	clear(info[68:76])
	return slices.Delete(info, name-12, name+20)
}

func TestRequirePAC(t *testing.T) {
	const missing = "RequirePAC"
	issuedByMIT := withPAC(func(f *forgery) []byte { return f.kdc.signedPAC(t, clientInfo("Administrator", f.enc.AuthTime)) })
	trials := make(map[string]trial)
	for name, tc := range map[string]struct {
		pac   func(*forgery)
		named bool
	}{
		"the account in the PAC":    {withLogonInfo(t), true},
		"no PAC":                    {honest, false},
		"a PAC without an account":  {issuedByMIT, false},
		"an account without a name": {withLogonInfoOf(t, nameless(t)), false},
	} {
		optional := trial{mutate: each(posingAs("Administrator"), tc.pac), client: "Administrator@" + testRealm}
		if tc.named {
			optional.client = "testuser1@" + testRealm
		}
		required := optional
		required.cfg.RequirePAC = true
		if !tc.named {
			required.code, required.forbidden, required.reason = errorcode.KRB_ERR_GENERIC, true, missing
		}
		trials[name], trials[name+", required"] = optional, required
	}
	trials["another realm's client, required"] = trial{cfg: Config{RequirePAC: true}, mutate: from("PARTNER.TEST", ""), code: errorcode.KRB_ERR_GENERIC, forbidden: true, reason: missing}
	try(t, trials)
}

// Sessions can outlive a restart, after which other rules may apply.
func TestRulesHoldForSessions(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	for name, tc := range map[string]struct {
		rule     Config
		mutate   func(*forgery)
		client   string
		accepted bool
	}{
		"a realm on the list":   {Config{AllowedRealms: []string{testRealm, "PARTNER.TEST"}}, from("PARTNER.TEST", ""), "alice@PARTNER.TEST", true},
		"a realm that is not":   {Config{AllowedRealms: []string{testRealm}}, from("PARTNER.TEST", ""), "alice@PARTNER.TEST", false},
		"an account from a PAC": {Config{RequirePAC: true}, withLogonInfo(t), "testuser1@" + testRealm, true},
		"no account":            {Config{RequirePAC: true}, honest, "alice@" + testRealm, false},
	} {
		sessions := &recordingSessionManager{}
		before := protectedApp(t, Config{KeytabLookup: kdc.lookup, SessionManager: sessions})
		requireAccepted(t, before(kdc.forge(t, tc.mutate).header), tc.client)
		requireAccepted(t, before(""), tc.client)
		tc.rule.KeytabLookup, tc.rule.SessionManager = kdc.lookup, sessions
		if ctx := protectedApp(t, tc.rule)(""); tc.accepted {
			requireAccepted(t, ctx, tc.client)
		} else {
			require.Equal(t, fiber.StatusUnauthorized, ctx.Response.StatusCode(), name)
		}
	}
}

// withLogonInfo puts a PAC with a user's groups in the ticket, as Active Directory does. The
// user is always testuser1, whatever the ticket says.
func withLogonInfo(tb testing.TB) func(*forgery) {
	tb.Helper()
	return withLogonInfoOf(tb, unhex(tb, testdata.MarshaledPAC_Kerb_Validation_Info))
}

func withLogonInfoOf(tb testing.TB, info []byte) func(*forgery) {
	tb.Helper()
	return withPAC(func(f *forgery) []byte {
		return f.kdc.signedPAC(tb, clientInfo(f.enc.CName.PrincipalNameString(), f.enc.AuthTime), pacBuffer{pacLogonInfo, info})
	})
}

// inGroups returns the logon information of an account in the domain S-1-5-21-1-2-3 that is in
// the given groups.
func inGroups(tb testing.TB, account string, rids ...uint32) func(*forgery) {
	tb.Helper()
	info := &logonInfo{groups: rids, domain: []uint32{21, 1, 2, 3}}
	info.names[0] = &account
	return withLogonInfoOf(tb, info.marshal())
}

// Changes that one request makes to its identity do not affect other requests.
func TestIdentitiesFromOneTicketAreSeparate(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	send := protectedApp(t, Config{KeytabLookup: kdc.lookup, OnSuccess: func(_ fiber.Ctx, identity goidentity.Identity) {
		creds := identity.(*credentials.Credentials)
		require.Equal(t, "testuser1", creds.UserName())
		require.Equal(t, []string{"alice"}, creds.CName().NameString)
		require.False(t, creds.Authorized("wheel"))
		ad := creds.GetADCredentials()
		require.Len(t, ad.GroupMembershipSIDs, 7)
		require.NotContains(t, ad.GroupMembershipSIDs, "wheel")

		ad.GroupMembershipSIDs[0] = "wheel"
		creds.CName().NameString[0] = "root"
		creds.AddAuthzAttribute("wheel")
		creds.SetUserName("root")
	}})
	request := kdc.forge(t, withLogonInfo(t))
	send(request.header)
	for range 2 {
		requireAccepted(t, send(kdc.forge(t, request.again).header), "root@"+testRealm)
	}
}

// With a known ticket, everything else in a request is still checked.
func TestAKnownTicketProvesNothingByItself(t *testing.T) {
	kdc, stranger := newTestKDC(t, testEtype), newKey(t, testEtype)
	trials := map[string]trial{
		"nothing is missing": {mutate: honest},
		"a checksum": {mutate: func(f *forgery) {
			f.checksum = &types.Checksum{CksumType: chksumtype.HMAC_SHA1_96_AES256, Checksum: make([]byte, 12)}
		}, code: errorcode.KRB_AP_ERR_MODIFIED, strict: errorcode.KRB_AP_ERR_INAPP_CKSUM},
		"its channel": {mutate: bound("another"), code: errorcode.KRB_ERR_GENERIC},
		"nothing that is not understood": {mutate: func(f *forgery) {
			f.authenticator.AuthorizationData = types.AuthorizationData{{ADType: 4711}}
		}, code: errorcode.KRB_ERR_GENERIC},
		"the session key":      {mutate: func(f *forgery) { f.authenticatorKey = &stranger }, code: errorcode.KRB_AP_ERR_BAD_INTEGRITY, opens: theTicket},
		"the name in it":       {mutate: posingAsAnother, code: errorcode.KRB_AP_ERR_BADMATCH},
		"a good clock":         {mutate: func(f *forgery) { f.authenticator.CTime = f.authenticator.CTime.Add(-time.Hour) }, code: errorcode.KRB_AP_ERR_SKEW},
		"nothing user-to-user": {mutate: userToUser, code: errorcode.KRB_AP_ERR_NO_TGT, opens: nothing},
	}
	home := goodFor(address(addrtype.IPv4, 192, 0, 2, 7))
	for name, tc := range trials {
		tc.kdc, tc.known, tc.mutate = kdc, each(home, bound("tls")), each(bound("tls"), tc.mutate)
		tc.cfg, tc.peer = Config{ChannelBindings: over("tls")}, &net.TCPAddr{IP: net.IPv4(192, 0, 2, 7)}
		trials[name] = tc
	}
	try(t, trials)

	send, request := protectedApp(t, Config{KeytabLookup: kdc.lookup}), kdc.forge(t, home)
	requireAccepted(t, send(request.header, fromAddress("192.0.2.7")), "alice@"+testRealm)
	requireRejected(t, send(kdc.forge(t, request.again).header, fromAddress("192.0.2.8")))
}

// Removing a key from the keytab ends the tickets under it, and so does replacing it.
func TestAKnownTicketNeedsItsKey(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	current := kdc.keytab
	send := protectedApp(t, Config{KeytabLookup: func() (*keytab.Keytab, error) { return current, nil }})
	request := kdc.forge(t)
	requireAccepted(t, send(request.header), "alice@"+testRealm)
	current = keytab.New()
	requireRejected(t, send(kdc.forge(t, request.again).header))
	current = kdc.keytab
	requireAccepted(t, send(kdc.forge(t, request.again).header), "alice@"+testRealm)
	copy(current.Entries[0].Key.KeyValue, newKey(t, testEtype).KeyValue)
	requireRejected(t, send(kdc.forge(t, request.again).header))
}

func TestAKnownTicketExpires(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	acceptor := newIsolatedAcceptor(Config{})
	request := kdc.forge(t)
	require.NoError(t, kdc.judgeAt(t, acceptor, time.Now(), request.header).reason)
	later := time.Now().Add(2 * time.Hour)
	result := kdc.judgeAt(t, acceptor, later, kdc.forge(t, request.again, func(f *forgery) {
		f.authenticator.CTime = later.UTC().Truncate(time.Second)
	}).header)
	require.ErrorContains(t, result.reason, "good until")
	require.Nil(t, result.identity)
}

// RFC 4120 section 8.1: "When a postdated ticket is decoded by a server, all implementations
// SHALL make the presence of the postdated flag visible to the calling server", and
// "Implementations MUST make the contents of any authorization data subfields available to the
// server when a ticket is used".
func TestTheApplicationSeesTheTicket(t *testing.T) {
	kdc, now, atHome := newTestKDC(t, testEtype), time.Now().UTC().Truncate(time.Second), fromAddress("192.0.2.7")
	data := func(text string) (data types.AuthorizationData) {
		for _, more := range []string{"", ", continued"} {
			data = append(data, ifRelevant(t, types.AuthorizationDataEntry{ADType: 512, ADData: []byte(text + more)}))
		}
		return data
	}
	want := Ticket{
		Realm: testRealm, ClientRealm: "PARTNER.ORG",
		AuthTime: now.Add(-72 * time.Hour), StartTime: now.Add(-time.Minute), EndTime: now.Add(time.Hour), RenewTill: now.Add(24 * time.Hour),
		Addresses:         types.HostAddresses{address(addrtype.IPv4, 192, 0, 2, 7)},
		AuthorizationData: data("the ticket's"), AuthenticatorData: data("the request's"),
		transitedType: transitedDomainX500, transited: ",ROOT.TEST",
	}
	forge := func(mutations ...func(*forgery)) forged {
		return kdc.forge(t, from("PARTNER.ORG", ",ROOT.TEST"), flagged(flags.PostDated), func(f *forgery) {
			f.enc.AuthTime, f.enc.StartTime, f.enc.EndTime, f.enc.RenewTill = want.AuthTime, want.StartTime, want.EndTime, want.RenewTill
			f.enc.CAddr, f.enc.AuthorizationData, f.authenticator.AuthorizationData = want.Addresses, want.AuthorizationData, want.AuthenticatorData
		}, each(mutations...))
	}
	first, asked := forge(), 0
	want.Service, want.Client = first.sname, first.enc.CName
	send := protectedApp(t, Config{KeytabLookup: kdc.lookup, TransitedRealms: []string{"ROOT.TEST"}, CheckTicket: func(_ fiber.Ctx, ticket Ticket) error {
		asked++
		require.True(t, ticket.HasFlag(flags.PostDated))
		for _, unset := range []int{flags.Forwarded, 32 + flags.PostDated, -1} {
			require.False(t, ticket.HasFlag(unset))
		}
		through, err := ticket.Transited()
		require.NoError(t, err)
		require.Equal(t, []string{"ORG", "TEST", "ROOT.TEST"}, through)
		want.flags = ticket.flags
		require.Equal(t, want, ticket)

		// The application may modify what it is given.
		ticket.Client.NameString[0], ticket.Service.NameString[0] = "root", "host"
		clear(ticket.Addresses[0].Address)
		clear(ticket.AuthorizationData[0].ADData)
		return nil
	}})
	last := forge(first.again, ntlmFirst, askMutual).halfWay(t, func(header string) *fasthttp.RequestCtx { return send(header, atHome) })
	require.Zero(t, asked, "before the client's last leg")
	for i, header := range []string{first.header, forge(first.again).header, last} {
		requireAccepted(t, send(header, atHome), "alice@PARTNER.ORG")
		require.Equal(t, i+1, asked)
	}

	// In RFC 4120 section 5.3 a ticket without a start time is valid from when its client
	// signed in.
	send = protectedApp(t, Config{KeytabLookup: kdc.lookup, CheckTicket: func(_ fiber.Ctx, ticket Ticket) error {
		require.False(t, ticket.AuthTime.IsZero())
		require.Equal(t, ticket.AuthTime, ticket.StartTime)
		require.True(t, ticket.RenewTill.IsZero())
		return nil
	}})
	requireAccepted(t, send(kdc.forge(t, func(f *forgery) { f.enc.StartTime = time.Time{} }).header), "alice@"+testRealm)

	// A path that the KDC has vouched for need not be readable.
	through, err := Ticket{}.Transited()
	require.NoError(t, err)
	require.Empty(t, through)
	for _, unread := range []Ticket{
		{transitedType: 2, transited: "ROOT.TEST"}, {transitedType: transitedDomainX500, transited: "\\"},
		{transitedType: transitedDomainX500, transited: strings.Repeat("A,", maxTransited)},
	} {
		through, err := unread.Transited()
		require.Error(t, err)
		require.Empty(t, through)
	}
}

// RFC 4120 section 2.4: "Some services MAY choose to reject postdated tickets, or they may
// only accept them within a certain period after the original authentication." A ticket
// refused for this must not begin a session, which would get around the rule.
func TestTheApplicationRefusesATicket(t *testing.T) {
	errPostdated, asked, postdated := errors.New("this one has been lying around"), 0, flagged(flags.PostDated)
	cfg := Config{CheckTicket: func(_ fiber.Ctx, ticket Ticket) error {
		asked++
		if ticket.HasFlag(flags.PostDated) {
			return errPostdated
		}
		return nil
	}}
	try(t, map[string]trial{
		"not postdated": {cfg: cfg},
		"postdated":     {cfg: cfg, mutate: postdated, code: errorcode.KRB_ERR_GENERIC, forbidden: true, reason: "the application refuses the ticket"},
	})

	// The negotiation has succeeded, however many requests it took, and the client is told so.
	errPostdated = errors.New("this one has been\nlying around")
	var reason error
	var log bytes.Buffer
	kdc, alice := newTestKDC(t, testEtype), fromAddress("192.0.2.7")
	cfg.KeytabLookup, cfg.SessionManager, cfg.Log = kdc.lookup, &cookieSessions{}, golog.New(&log, "", 0)
	cfg.OnReject = func(_ fiber.Ctx, err error) { reason = err }
	send := protectedApp(t, cfg)
	talk := func(header string) *fasthttp.RequestCtx { return send(header, alice) }
	invited, unprotected := kdc.forge(t, postdated, ntlmFirst, signed), kdc.forge(t, postdated, ntlmFirst, func(f *forgery) { f.gssFlags &^= gssInteg })
	lastLeg := kdc.forge(t, postdated, ntlmFirst, askMutual).halfWay(t, talk)
	for name, request := range map[string]struct {
		opening, last string
		answered      bool // as for a request that gets in
	}{
		"at once":              {"", kdc.forge(t, postdated).header, true},
		"with a MIC":           {"", kdc.forge(t, postdated, signed).header, true},
		"invited":              {invited.opening(t), invited.follow(t), true},
		"invited, without one": {unprotected.opening(t), unprotected.follow(t), true},
		"without SPNEGO":       {"", negotiateHeader(kdc.forge(t, postdated).mechToken), false},
		"by its last leg":      {"", lastLeg, false},
	} {
		if request.opening != "" {
			requireContinue(t, talk(request.opening), spnego.NegStateRequestMIC, oidKRB5)
		}
		log.Reset()
		ctx := talk(request.last)
		require.Equal(t, fiber.StatusForbidden, ctx.Response.StatusCode(), name)
		require.Empty(t, sessionStarted(t, ctx), name)
		if require.Equal(t, request.answered, wwwAuthenticate(ctx) != "", name); request.answered {
			require.EqualValues(t, spnego.NegStateAcceptCompleted, negTokenResp(t, ctx).NegState, name)
		}
		require.ErrorIs(t, reason, errPostdated, name)
		require.Equal(t, 1, strings.Count(log.String(), "\n"), log.String())
	}

	// CheckTicket is called after everything else has been checked.
	first := kdc.forge(t)
	ctx := send(first.header, alice)
	requireAccepted(t, ctx, "alice@"+testRealm)
	asked = 0
	requireRejected(t, send(first.header, alice))
	require.Error(t, attempt{acceptor: newIsolatedAcceptor(cfg)}.consult(&exchange{ticket: &ticket{}}), "nor about one that does not open again")
	require.Zero(t, asked)

	// The session goes on, and its client may be waiting for the end of the negotiation.
	session := inSession(sessionStarted(t, ctx))
	ctx = send(kdc.forge(t, postdated).header, alice, session)
	requireAccepted(t, ctx, "alice@"+testRealm)
	require.Equal(t, spnegoAccepted, wwwAuthenticate(ctx))
	ctx = protectedApp(t, strictly(cfg))(kdc.forge(t, postdated).header, alice, session)
	require.Equal(t, fiber.StatusForbidden, ctx.Response.StatusCode())
}

// RFC 4120 section 3.3.3.2, with its examples. "A null subfield preceding or following a ','
// indicates that all realms between the previous realm and the next realm have been
// traversed."
func TestDecodesTheTransitedField(t *testing.T) {
	for _, tc := range []struct{ client, server, encoded, realms string }{
		{"CLIENT.TEST", "SERVER.TEST", "EDU,MIT.,ATHENA.,WASHINGTON.EDU,CS.", "EDU MIT.EDU ATHENA.MIT.EDU WASHINGTON.EDU CS.WASHINGTON.EDU"},
		{"CLIENT.TEST", "SERVER.TEST", "/COM,/HP,/APOLLO, /COM/DEC", "/COM /COM/HP /COM/HP/APOLLO /COM/DEC"},
		{"CLIENT.TEST", "SERVER.TEST", `A\,B,C\\D,E\.`, `A,B C\D E.`}, // quoted
		{"CLIENT.TEST", "SERVER.TEST", "EDU\x00", "EDU"},              // MIT has sent C strings
		{"A.B.TEST", "C.D.TEST", ",TEST,", "B.TEST TEST D.TEST"},
		{"SUB.TEST", "TEST", ",", ""},
		{"A.B.TEST", "C.D.TEST", ",TEST", "B.TEST TEST"}, // the empty name does not stand for realms behind the next name
		// Without a shared parent, each hierarchy is climbed to its top.
		{"ATHENA.MIT.EDU", "/COM/HP/APOLLO", ",EDU, /COM,", "MIT.EDU EDU /COM /COM/HP"},
		{"C=US/O=HP/OU=APOLLO", "C=US/O=example.org", ",", "C=US/O=HP C=US"},
		// Here the thing that an escape or an abbreviation refers to is missing. A name of
		// another form has no hierarchy.
		{"CLIENT.TEST", "SERVER.TEST", `A\`, "unreadable"},
		{"CLIENT.TEST", "SERVER.TEST", "A.,B", "unreadable"},
		{"CLIENT.TEST", "SERVER.TEST", "PLACE:rest/of.name=any,", "unreadable"},
		{"CLIENT.TEST", "SERVER.TEST", ",PLACE:rest/of.name=any", "unreadable"},
	} {
		var realms []string
		for realm, err := range transitedRealms(tc.client, tc.server, tc.encoded) {
			if err != nil {
				realms = []string{"unreadable"}
				break
			}
			realms = append(realms, realm)
		}
		require.ElementsMatch(t, strings.Fields(tc.realms), realms, "%+v", tc)
	}
}

func TestVetsTransitedRealms(t *testing.T) {
	for _, tc := range []struct{ name, client, server, encoded, extra, refused string }{
		{"the parent of both", "A.CORP.TEST", "B.CORP.TEST", "CORP.TEST", "", ""},
		{"above the shared parent", "A.CORP.TEST", "B.CORP.TEST", "TEST", "", "TEST"},
		{"above the server", "SALES.CORP.TEST", "CORP.TEST", "TEST", "", "TEST"},
		{"below the server", "A.CORP.TEST", "B.CORP.TEST", "C.B.CORP.TEST", "", "C.B.CORP.TEST"},
		{"a name that only ends alike", "A.CORP.TEST", "B.CORP.TEST", "EVILCORP.TEST", "", "EVILCORP.TEST"},
		{"realms differ in case", "A.CORP.TEST", "B.CORP.TEST", "corp.test", "", "corp.test"},
		{"one bad among good", "A.CORP.TEST", "B.CORP.TEST", "CORP.TEST,ROGUE.TEST", "", "ROGUE.TEST"},
		{"one bad in a gap", "A.CORP.TEST", "B.CORP.TEST", "ROOT.ORG,,CORP.TEST", "ROOT.ORG", "ORG"},
		{"a forest root, listed", "CONTOSO.TEST", "FABRIKAM.EXAMPLE", "ROOT.CORP", "ROOT.CORP", ""},
		{"a name of another form has no parents", "PLACE:A.ROGUE.TEST", "B.CORP.TEST", "ROGUE.TEST", "", "ROGUE.TEST"},
		{"X.500 parents of both", "/COM/HP/APOLLO", "/COM/DEC", "/COM,/HP", "", ""},
		{"up in one form and down in another", "A.CORP.TEST", "C=US/O=CORP", "TEST,C=US", "", ""},
		{"one bad in an X.500 gap", "/COM/HP/APOLLO", "/COM/DEC", "/ROOT/ORG,, /COM", "/ROOT/ORG", "/ROOT"},
	} {
		realm, err := vetTransited(tc.client, tc.server, tc.encoded, []string{tc.extra})
		require.NoError(t, err, tc.name)
		require.Equal(t, tc.refused, realm, tc.name)
	}

	// Any trusted realm can write this field, and it must not keep the service busy. Names
	// that abbreviate each other can grow to the square of their length.
	client, encoded := strings.Repeat("A.", 254)+"TEST", "TEST"+strings.Repeat(",,A.", 127)
	require.Len(t, client+encoded, maxTransited)
	_, err := vetTransited(client, "TEST", encoded, nil)
	require.NoError(t, err)
	_, err = vetTransited(client, "TEST", encoded+",", nil)
	require.ErrorIs(t, err, errTransitedEncoding)
}

// bindings encodes the channel bindings that a client hashes, RFC 4121 section 4.1.1.2. The
// addresses are left out but still have a type.
func bindings(addressType uint32, data string) (message []byte) {
	for _, field := range []uint32{addressType, 0, addressType, 0, uint32(len(data))} {
		message = binary.LittleEndian.AppendUint32(message, field)
	}
	return append(message, data...)
}

// bound makes the client bind its request to a TLS channel.
func bound(data string) func(*forgery) {
	return func(f *forgery) { f.bindings = md5.Sum(bindings(0, data)) }
}

// boundInJava is like bound for a client that leaves the addresses out as RFC 2744 section
// 3.11 recommends: with the type GSS_C_AF_NULLADDR.
func boundInJava(data string) func(*forgery) {
	return func(f *forgery) { f.bindings = md5.Sum(bindings(255, data)) }
}

// bindingAware is a client that says it sends a binding whenever it is on a TLS channel, as
// Windows and MIT Kerberos do, MS-KILE section 3.2.5.8.
func bindingAware(f *forgery) { withAPOptions(binary.LittleEndian.AppendUint32(nil, 0x4000))(f) }

func withAPOptions(options []byte) func(*forgery) {
	return func(f *forgery) {
		f.authenticator.AuthorizationData = append(f.authenticator.AuthorizationData, ifRelevant(f.tb,
			types.AuthorizationDataEntry{ADType: 141, ADData: []byte("something else")},
			types.AuthorizationDataEntry{ADType: 143, ADData: options}))
	}
}

// over makes requests come over a channel with these bindings.
func over(bindings ...string) func(fiber.Ctx) [][]byte {
	return func(fiber.Ctx) (data [][]byte) {
		for _, binding := range bindings {
			data = append(data, []byte(binding))
		}
		return data
	}
}

// RFC 4121 section 4.1.1.2 lets a service ignore the client's bindings only if it has none
// itself.
func TestChannelBindings(t *testing.T) {
	const mine, renewed, other = "tls-server-end-point:mine", "tls-server-end-point:renewed", "tls-server-end-point:other"
	const refused, missing, foreign, unbound = errorcode.KRB_ERR_GENERIC, "has no channel binding", "is none of this channel's", "the request's channel has none"
	const unfit, twice = errorcode.KRB_AP_ERR_INAPP_CKSUM, "more than one channel binding extension"
	checked, optional := Config{ChannelBindings: over(mine, renewed)}, Config{ChannelBindings: over(mine), OptionalChannelBinding: true}
	nowhere, optionalNowhere := Config{ChannelBindings: over()}, Config{ChannelBindings: over(), OptionalChannelBinding: true}
	cut := func(f *forgery) { f.extras = f.extras[:len(f.extras)-1] }
	half := func(f *forgery) { f.extras = append([]byte{0, 0, 0, 0, 0, 0, 0, 6}, f.extras[8:14]...) }
	try(t, map[string]trial{
		"this endpoint's":                   {cfg: checked, mutate: bound(mine)},
		"this endpoint's other certificate": {cfg: checked, mutate: bound(renewed)},
		"this endpoint's, in Java":          {cfg: checked, mutate: boundInJava(mine)},
		"another endpoint's":                {cfg: checked, mutate: bound(other), code: refused, reason: foreign},
		"one that differs at the end":       {cfg: checked, mutate: each(bound(mine), func(f *forgery) { f.bindings[md5.Size-1] ^= 1 }), code: refused, reason: foreign},
		"none":                              {cfg: checked, code: refused, reason: missing},
		"any, on a channel that has none":   {cfg: nowhere, mutate: bound(mine), code: refused, reason: foreign},
		"none, on a channel that has none":  {cfg: nowhere, code: refused, reason: unbound},
		"any, when nobody checks":           {mutate: each(bound(other), bindingAware)},

		"optional: another endpoint's":                     {cfg: optional, mutate: bound(other), code: refused, reason: foreign},
		"optional: none":                                   {cfg: optional, strict: refused, reason: missing},
		"optional: none, without a GSS-API checksum":       {cfg: optional, mutate: func(f *forgery) { f.checksum = &types.Checksum{} }, strict: unfit},
		"optional: none, from a client that knows of them": {cfg: optional, mutate: bindingAware, code: refused, reason: missing},
		"optional: none, with other options":               {cfg: optional, mutate: withAPOptions([]byte{0, 0x80, 0, 0}), strict: refused, reason: missing},
		"optional: none, with options cut short":           {cfg: optional, mutate: withAPOptions([]byte{0, 0x40}), strict: refused, reason: missing},
		"optional: none, on a channel that has none":       {cfg: optionalNowhere, mutate: bindingAware, strict: refused, reason: unbound},

		// RFC 6542 also defines an extension for the binding, and that one takes precedence.
		"by it":                              {cfg: checked, mutate: each(withoutMD5, agile(mine))},
		"by it, a key for RC4":               {etype: etypeID.RC4_HMAC, cfg: checked, mutate: each(withoutMD5, agile(mine)), strict: refused},
		"by it and the session key":          {cfg: checked, mutate: each(withoutSubKey, withoutMD5, agile(mine))},
		"by it, in Java":                     {cfg: checked, mutate: each(withoutMD5, agileWith(255, mine))},
		"by it, among others":                {cfg: checked, mutate: each(withoutMD5, withExtension(1, nil), agile(mine), withExtension(1024, []byte("?")))},
		"by it, behind a credential":         {cfg: checked, mutate: each(withoutMD5, delegating(1, "credential"), agile(mine))},
		"by MD5, and it is cut short":        {cfg: checked, mutate: each(bound(mine), agile(mine), cut)},
		"by MD5, and it is empty":            {cfg: checked, mutate: each(bound(mine), withExtension(0, nil))},
		"another's by it, without MD5":       {cfg: checked, mutate: agile(other), code: refused, reason: foreign},
		"another's by it, whatever MD5 says": {cfg: checked, mutate: each(bound(mine), agile(other)), code: refused, reason: foreign},
		"without MD5, and it is cut short":   {cfg: checked, mutate: each(withoutMD5, agile(mine), cut), code: refused, reason: foreign},
		"without MD5, and it is half of one": {cfg: checked, mutate: each(withoutMD5, agile(mine), half), code: refused, reason: foreign},
		"without MD5, and it is empty":       {cfg: checked, mutate: each(withoutMD5, withExtension(0, nil)), code: refused, reason: foreign},
		"this endpoint's and another's":      {cfg: checked, mutate: each(withoutMD5, agile(mine), agile(other)), code: unfit, reason: twice},
		"another's and this endpoint's":      {cfg: checked, mutate: each(withoutMD5, agile(other), agile(mine)), code: unfit, reason: twice},
	})
}

// agile adds the extension of RFC 6542: the binding signed with the client's key, for services
// that do not rely on MD5.
func agile(data string) func(*forgery) { return agileWith(0, data) }

func agileWith(addressType uint32, data string) func(*forgery) {
	return func(f *forgery) {
		key := f.authenticator.SubKey
		if len(key.KeyValue) == 0 {
			key = f.enc.Key
		}
		et, err := crypto.GetEtype(key.KeyType)
		require.NoError(f.tb, err)
		mic, err := et.GetChecksumHash(key.KeyValue, bindings(addressType, data), 43)
		require.NoError(f.tb, err)
		withExtension(0, mic)(f)
	}
}

func withExtension(kind uint32, data []byte) func(*forgery) {
	return func(f *forgery) {
		f.extras = binary.BigEndian.AppendUint32(f.extras, kind)
		f.extras = binary.BigEndian.AppendUint32(f.extras, uint32(len(data)))
		f.extras = append(f.extras, data...)
	}
}

// withoutMD5 is how a client says that only the extension counts.
func withoutMD5(f *forgery) { f.bindings = [16]byte(bytes.Repeat([]byte{0xFF}, 16)) }

// withoutSubKey makes a client use only the session key, which RFC 4121 section 2 allows.
func withoutSubKey(f *forgery) { f.authenticator.SubKey = types.EncryptionKey{} }

// delegating puts a delegated credential, or data in its place, before the extensions.
func delegating(option uint16, credential string) func(*forgery) {
	return func(f *forgery) {
		f.gssFlags |= 1
		f.extras = binary.LittleEndian.AppendUint16(f.extras, option)
		f.extras = binary.LittleEndian.AppendUint16(f.extras, uint16(len(credential)))
		f.extras = append(f.extras, credential...)
	}
}

// apReqBytes returns the bare KRB_AP_REQ of a forged request.
func apReqBytes(t *testing.T, request forged) []byte {
	t.Helper()
	var framed asn1.RawValue
	_, err := asn1.Unmarshal(request.mechToken, &framed)
	require.NoError(t, err)
	var mech asn1.ObjectIdentifier
	inner, err := asn1.Unmarshal(framed.Bytes, &mech)
	require.NoError(t, err)
	return inner[2:]
}

// openForged decrypts both halves of a request with the production code.
func openForged(t *testing.T, kdc *testKDC, request forged) (req apReq, ticket, authenticator []byte) {
	t.Helper()
	req, err := parseAPReq(apReqBytes(t, request))
	require.NoError(t, err)
	ticket, err = unseal(kdc.serviceKey(t), keyusage.KDC_REP_TICKET, req.ticket.cipher)
	require.NoError(t, err)
	authenticator, err = unseal(request.sessionKey, keyusage.AP_REQ_AUTHENTICATOR, req.authenticator.cipher)
	require.NoError(t, err)
	return req, ticket, authenticator
}

// RFC 4120 section 1.5.1: a request MUST NOT be declined because of a field added to a message
// or to a structure inside it.
func TestIgnoresFieldsItDoesNotKnow(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	request := kdc.forge(t, func(f *forgery) {
		data := types.AuthorizationData{{ADType: adtype.ADIfRelevant, ADData: sequence(t)}}
		f.enc.Transited = messages.TransitedEncoding{TRType: 1, Contents: []byte("ROOT.TEST")}
		f.enc.CAddr = types.HostAddresses{{AddrType: addrtype.IPv4, Address: []byte{192, 0, 2, 1}}}
		f.enc.AuthorizationData, f.authenticator.AuthorizationData = data, data
	})
	_, ticket, auth := openForged(t, kdc, request)
	for name, tc := range map[string]struct {
		message    []byte
		structures int
		next       int // the first number that is free
		parse      func([]byte) (any, error)
	}{
		"KRB_AP_REQ":    {apReqBytes(t, request), 5, 5, func(b []byte) (any, error) { return parseAPReq(b) }},
		"EncTicketPart": {ticket, 6, 11, func(b []byte) (any, error) { return parseTicketPart(b) }},
		"Authenticator": {auth, 5, 9, func(b []byte) (any, error) { return parseAuthenticator(b) }},
	} {
		want, err := tc.parse(tc.message)
		require.NoError(t, err, name)
		fields := explicit(t, tc.next, marshal(t, 1))
		fields = append(fields, explicit(t, 31, marshal(t, 1))...) // a tag of two bytes
		for _, class := range []int{asn1.ClassUniversal, asn1.ClassApplication, asn1.ClassPrivate} {
			fields = append(fields, marshal(t, asn1.RawValue{Class: class, Tag: 1, IsCompound: class != asn1.ClassUniversal, Bytes: []byte{0xFF}})...)
		}
		all := withAdded(t, tc.message, fields, false)
		require.Len(t, all, tc.structures, name)
		for _, message := range all {
			got, err := tc.parse(message)
			require.NoError(t, err, "%s: %x", name, message)
			require.Equal(t, want, got, name)
		}
		// Placed before the last field, they hide that one, and it may be what restricts the
		// ticket.
		for _, message := range append(withAdded(t, tc.message, fields, true), withAdded(t, tc.message, []byte{0xFF}, true)...) {
			_, err := tc.parse(message)
			require.ErrorContains(t, err, "does not decode", "%s: %x", name, message)
		}
	}
	_, err := parseAPReq(append(apReqBytes(t, request), 0))
	require.ErrorContains(t, err, "does not decode", "what is behind the message is no field of it")
}

// withAdded returns copies of a message with extra fields. Each copy has them at the end of
// another one of its structures, or before the last field there.
func withAdded(t *testing.T, message, added []byte, inFront bool) (all [][]byte) {
	t.Helper()
	var whole asn1.RawValue
	_, err := asn1.Unmarshal(message, &whole)
	require.NoError(t, err)
	if !whole.IsCompound {
		return nil
	}
	keep := func(contents ...[]byte) {
		all = append(all, marshal(t, asn1.RawValue{Class: whole.Class, Tag: whole.Tag, IsCompound: true, Bytes: slices.Concat(contents...)}))
	}
	var part asn1.RawValue
	for rest := whole.Bytes; len(rest) > 0; {
		before := whole.Bytes[:len(whole.Bytes)-len(rest)]
		rest, err = asn1.Unmarshal(rest, &part)
		require.NoError(t, err)
		for _, longer := range withAdded(t, part.FullBytes, added, inFront) {
			keep(before, longer, rest)
		}
	}
	if part.Class == asn1.ClassContextSpecific && whole.Class == asn1.ClassUniversal {
		end := len(whole.Bytes)
		if inFront {
			end -= len(part.FullBytes)
		}
		keep(whole.Bytes[:end], added, whole.Bytes[end:])
	}
	return all
}

// withFields returns a message with fields added after its own.
func withFields(t *testing.T, tag int, message any, fields ...[]byte) []byte {
	t.Helper()
	var own asn1.RawValue
	_, err := asn1.Unmarshal(marshal(t, message), &own)
	require.NoError(t, err)
	return application(t, tag, sequence(t, append([][]byte{own.Bytes}, fields...)...))
}

func application(t *testing.T, tag int, content []byte) []byte {
	t.Helper()
	return marshal(t, asn1.RawValue{Class: asn1.ClassApplication, Tag: tag, IsCompound: true, Bytes: content})
}

// Anyone may send a token. Whatever is in it, the answer has to be a 401: a panic would give a
// 500, and nobody can come up with a valid ticket by accident.
func FuzzToken(f *testing.F) {
	kdc := newTestKDC(f, testEtype)
	stranger := newTestKDC(f, testEtype)
	stranger.keytab.Entries[0].Key = newKey(f, testEtype)
	for _, mutate := range []func(*forgery){
		func(*forgery) {},
		askMutual,
		ntlmFirst,
		func(f *forgery) { f.raw = true },
		tokenless,
		func(f *forgery) { f.mechListMIC = []byte("mic") },
	} {
		f.Add(stranger.forge(f, mutate).token)
	}
	f.Add(clientResp(f, []byte("token"), []byte("mic")))
	f.Add(negTokenInit(f, []asn1.ObjectIdentifier{}, nil, nil))
	f.Add([]byte("NTLMSSP\x00"))
	handler := protectedHandler(f, Config{KeytabLookup: kdc.lookup})
	f.Fuzz(func(t *testing.T, token []byte) {
		require.Equal(t, fiber.StatusUnauthorized, benchmarkRequest(&fasthttp.RequestCtx{}, handler, negotiateHeader(token)))
	})
}

// Anyone with a ticket can write what they like into the authenticator.
func FuzzAuthenticator(f *testing.F) {
	kdc := newTestKDC(f, testEtype)
	for _, mutate := range []func(*forgery){
		func(*forgery) {},
		func(f *forgery) { f.checksum = &types.Checksum{} },
		bindingAware,
	} {
		var plain []byte
		kdc.forge(f, mutate, func(f *forgery) {
			var err error
			plain, err = f.authenticator.Marshal()
			require.NoError(f.tb, err)
		})
		f.Add(plain)
	}
	handler := protectedHandler(f, Config{
		KeytabLookup:           kdc.lookup,
		ChannelBindings:        func(fiber.Ctx) [][]byte { return [][]byte{[]byte("tls-server-end-point:mine")} },
		OptionalChannelBinding: true,
	})
	f.Fuzz(func(t *testing.T, plain []byte) {
		header := kdc.forge(t, askMutual, func(f *forgery) { f.authenticatorPlain = plain }).header
		require.NotEqual(t, fiber.StatusInternalServerError, benchmarkRequest(&fasthttp.RequestCtx{}, handler, header))
	})
}

// The KDC makes the ticket, so it is less likely to be hostile. It is parsed with the same
// care.
func FuzzTicket(f *testing.F) {
	kdc := newTestKDC(f, testEtype)
	key := kdc.serviceKey(f)
	client := types.NewPrincipalName(nametype.KRB_NT_PRINCIPAL, "alice")
	issued := time.Unix(1_800_000_000, 0)
	pac := kdc.signedPAC(f, clientInfo("alice", issued))
	f.Add([]byte{}, pac, "EDU,MIT.,ATHENA.,WASHINGTON.EDU,CS.")
	f.Add([]byte{0x63, 0x80}, pac[:40], "/COM/HP,/APOLLO,, \\/A,")
	f.Fuzz(func(_ *testing.T, plain, pac []byte, transited string) {
		_, _ = parseTicketPart(plain)
		if buffers, ok := splitPAC(pac); ok {
			_, _, _ = pacSignature(buffers[pacServerChecksum], key.KeyType)
			_ = pacIsFor(buffers[pacClientInfo], client, issued)
		}
		_, _ = readPAC(pac, key, client, issued)
		_, _ = vetTransited("DEV.EXAMPLE.TEST", testRealm, transited, nil)
	})
}

func benchmarkRequest(ctx *fasthttp.RequestCtx, handler fasthttp.RequestHandler, header string) (status int) {
	ctx.Request.Reset()
	ctx.Response.Reset()
	ctx.Request.SetRequestURI("/authenticate")
	if header != "" {
		ctx.Request.Header.Set(fiber.HeaderAuthorization, header)
	}
	handler(ctx)
	return ctx.Response.StatusCode()
}

type fixedSession []byte

func (s fixedSession) New(http.ResponseWriter, *http.Request, string, []byte) error { return nil }

func (s fixedSession) Get(*http.Request, string) ([]byte, error) { return s, nil }

// BenchmarkRequest measures what one request costs. With -cpu 1,4 it shows whether requests
// slow each other down.
func BenchmarkRequest(b *testing.B) {
	kdc, other, groups := newTestKDC(b, testEtype), newTestKDC(b, testEtype), withLogonInfo(b)
	other.keytab.Entries[0].Key = newKey(b, testEtype)
	invented, known := other.forge(b).header, kdc.forge(b, groups)
	alice := credentials.New("alice", testRealm)
	alice.SetAuthenticated(true)
	alice.SetValidUntil(time.Now().Add(time.Hour))
	session, err := alice.Marshal()
	require.NoError(b, err)

	for _, tc := range []struct {
		name     string
		header   func() string
		status   int
		sessions service.SessionMgr
	}{
		// The first request of every client that does not send a token at once.
		{"Challenge", func() string { return "" }, fiber.StatusUnauthorized, nil},
		// The most work that somebody without a ticket can cause.
		{"Rejected", func() string { return invented }, fiber.StatusUnauthorized, nil},
		{"Authenticated", func() string { return kdc.forge(b).header }, fiber.StatusOK, nil},
		{"Mutual", func() string { return kdc.forge(b, askMutual).header }, fiber.StatusOK, nil},
		// Active Directory puts the user's groups in every ticket, and a browser sends the
		// same ticket with one request after another.
		{"NewTicket", func() string { return kdc.forge(b, groups).header }, fiber.StatusOK, nil},
		{"SameTicket", func() string { return kdc.forge(b, known.again).header }, fiber.StatusOK, nil},
		{"Session", func() string { return "" }, fiber.StatusOK, fixedSession(session)},
	} {
		b.Run(tc.name, func(b *testing.B) {
			handler := protectedHandler(b, Config{KeytabLookup: kdc.lookup, SessionManager: tc.sessions})
			headers := make(chan string, b.N)
			for range b.N { // each authenticator is good for one request
				headers <- tc.header()
			}
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				ctx := &fasthttp.RequestCtx{}
				for pb.Next() {
					if status := benchmarkRequest(ctx, handler, <-headers); status != tc.status {
						b.Error(status)
						return
					}
				}
			})
		})
	}
}
