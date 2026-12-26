package spnego

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	golog "log"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/gofiber/fiber/v3"
	"github.com/jcmturner/gofork/encoding/asn1"
	"github.com/jcmturner/gokrb5/v8/asn1tools"
	"github.com/jcmturner/gokrb5/v8/crypto"
	"github.com/jcmturner/gokrb5/v8/gssapi"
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
	"github.com/jcmturner/gokrb5/v8/spnego"
	"github.com/jcmturner/gokrb5/v8/types"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttputil"
)

const (
	testRealm = "EXAMPLE.TEST"
	testSPN   = "HTTP/sso.example.test"
	testKVNO  = 3
)

// The WWW-Authenticate values that carry no Kerberos token.
const (
	spnegoBareChallenge  = "Negotiate"
	spnegoContinueNeeded = "Negotiate oRQwEqADCgEBoQsGCSqGSIb3EgECAg=="
	spnegoAccepted       = "Negotiate oRQwEqADCgEAoQsGCSqGSIb3EgECAg=="
	spnegoRejected       = "Negotiate oQcwBaADCgEC"
)

// GSS context flags, RFC 4121 section 4.1.1.1.
const (
	gssReplay   = 4
	gssSequence = 8
)

var (
	oidKRB5   = gssapi.OIDKRB5.OID()
	oidMSKRB5 = gssapi.OIDMSLegacyKRB5.OID()
	oidSPNEGO = gssapi.OIDSPNEGO.OID()
	oidNTLM   = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 311, 2, 2, 10}
)

// testKDC issues tickets for its services as a KDC would. Tests can run whole sign-ins without
// a real KDC, including hostile and malformed requests.
type testKDC struct {
	etype  int32
	keytab *keytab.Keytab
}

func newTestKDC(tb testing.TB, etype int32, spns ...string) *testKDC {
	tb.Helper()
	if len(spns) == 0 {
		spns = []string{testSPN}
	}
	kt := keytab.New()
	for _, spn := range spns {
		require.NoError(tb, kt.AddEntry(spn, testRealm, "service password", time.Now(), testKVNO, etype))
	}
	return &testKDC{etype: etype, keytab: kt}
}

// alias adds a second name for the first service's key, like the SPNs of one Active Directory
// account.
func (k *testKDC) alias(components ...string) {
	entry := k.keytab.Entries[0]
	entry.Principal.Components = components
	entry.Principal.NumComponents = int16(len(components))
	k.keytab.Entries = append(k.keytab.Entries, entry)
}

func (k *testKDC) lookup() (*keytab.Keytab, error) { return k.keytab, nil }

func (k *testKDC) serviceKey(tb testing.TB) types.EncryptionKey {
	tb.Helper()
	return k.keytab.Entries[0].Key
}

// forgery is one client request before encryption. Unchanged, it is what an honest client
// sends. A test changes the field that it is about.
type forgery struct {
	tb  testing.TB
	kdc *testKDC

	// The ticket's cleartext part, which nothing protects.
	ticketVersion int
	sname         types.PrincipalName
	srealm        string
	kvno          int

	enc           messages.EncTicketPart
	authenticator types.Authenticator
	// These two replace the encrypted content, whatever the fields above say.
	ticketPlain        []byte
	authenticatorPlain []byte
	// ticket is one from an earlier request, to be sent again.
	ticket *types.EncryptedData
	// authenticatorKey encrypts the authenticator in place of the session key.
	authenticatorKey *types.EncryptionKey

	version   int
	msgType   int
	apOptions []int

	gssFlags uint32
	bindings [16]byte
	// extras follow the flags: a delegated credential, or extensions.
	extras []byte
	// checksum replaces the RFC 4121 checksum built from the fields above.
	checksum *types.Checksum

	mechTypes   []asn1.ObjectIdentifier
	mechOID     asn1.ObjectIdentifier
	mechTokenID [2]byte
	mechListMIC []byte
	noMechToken bool
	raw         bool
}

// forged is a finished request, with what a client would need to check the reply.
type forged struct {
	*forgery
	header     string
	token      []byte
	mechToken  []byte
	mechTypes  []byte
	sessionKey types.EncryptionKey
	subKey     types.EncryptionKey
	ctime      time.Time
	cusec      int
	seqNumber  int64
}

var lastClientTime atomic.Int64

// clientTime returns the time by a client's clock. On Windows the clock may stand still for
// longer than it takes to make a request, so a client counts on from the last value, as RFC
// 4120 section 3.2.3 describes. The result is never earlier than anything before the request,
// and never later than anything after it, even by such a clock.
func clientTime() (made time.Time, cusec int) {
	for {
		last, next := lastClientTime.Load(), time.Now().Add(time.Microsecond-1).UnixMicro()
		if ahead := last - next; ahead >= 0 && ahead < time.Second.Microseconds() { // unless a test has set the clock
			next = last + 1
		}
		if lastClientTime.CompareAndSwap(last, next) {
			made = time.UnixMicro(next).UTC()
			break
		}
	}
	for !time.Now().After(made) {
		time.Sleep(time.Microsecond)
	}
	return made, made.Nanosecond() / 1000
}

// forge builds a request. Each mutation can change it before it is encrypted.
func (k *testKDC) forge(tb testing.TB, mutations ...func(*forgery)) forged {
	tb.Helper()
	sessionKey := newKey(tb, k.etype)
	subKey := newKey(tb, k.etype)

	client := types.NewPrincipalName(nametype.KRB_NT_PRINCIPAL, "alice")
	now := time.Now().UTC().Truncate(time.Second)
	authenticator, err := types.NewAuthenticator(testRealm, client)
	require.NoError(tb, err)
	authenticator.CTime, authenticator.Cusec = clientTime()
	authenticator.SubKey = subKey

	ticketFlags := types.NewKrbFlags()
	types.SetFlags(&ticketFlags, []int{flags.Initial, flags.PreAuthent})
	f := &forgery{
		tb:            tb,
		kdc:           k,
		ticketVersion: 5,
		sname: types.PrincipalName{
			NameType:   nametype.KRB_NT_SRV_INST,
			NameString: slices.Clone(k.keytab.Entries[0].Principal.Components),
		},
		srealm: testRealm,
		kvno:   testKVNO,
		enc: messages.EncTicketPart{
			Flags:     ticketFlags,
			Key:       sessionKey,
			CRealm:    testRealm,
			CName:     client,
			AuthTime:  now.Add(-time.Minute),
			StartTime: now.Add(-time.Minute),
			EndTime:   now.Add(time.Hour),
		},
		authenticator: authenticator,
		version:       5,
		msgType:       msgtype.KRB_AP_REQ,
		gssFlags:      gssReplay | gssSequence | gssInteg,
		mechTypes:     []asn1.ObjectIdentifier{oidKRB5},
		mechOID:       oidKRB5,
		mechTokenID:   [2]byte{0x01, 0x00},
	}
	for _, mutate := range mutations {
		mutate(f)
	}
	// RFC 4120 section 5.2.3 only has UTC, and gokrb5 writes a time in whatever zone it has.
	for _, at := range []*time.Time{&f.enc.AuthTime, &f.enc.StartTime, &f.enc.EndTime, &f.enc.RenewTill, &f.authenticator.CTime} {
		*at = at.UTC()
	}
	return f.seal()
}

// again sends the ticket of an earlier request with a new authenticator, as a client does for
// as long as the ticket is valid.
func (f forged) again(next *forgery) {
	next.ticket, next.enc.Key = f.ticket, f.sessionKey
}

// askMutual makes the client ask for mutual authentication.
func askMutual(f *forgery) {
	f.apOptions = append(f.apOptions, flags.APOptionMutualRequired)
	f.gssFlags |= gssMutual
}

func honest(*forgery) {}

// each applies several mutations in order.
func each(mutations ...func(*forgery)) func(*forgery) {
	return func(f *forgery) {
		for _, mutate := range mutations {
			mutate(f)
		}
	}
}

func (f *forgery) seal() forged {
	f.tb.Helper()
	out := forged{
		forgery:    f,
		sessionKey: f.enc.Key,
		subKey:     f.authenticator.SubKey,
		ctime:      f.authenticator.CTime,
		cusec:      f.authenticator.Cusec,
		seqNumber:  f.authenticator.SeqNumber,
		mechTypes:  marshal(f.tb, f.mechTypes),
	}
	if f.ticket == nil {
		if f.ticketPlain == nil {
			f.ticketPlain = asn1tools.AddASNAppTag(marshal(f.tb, f.enc), asnAppTag.EncTicketPart)
		}
		ticket := encrypt(f.tb, f.ticketPlain, f.kdc.serviceKey(f.tb), keyusage.KDC_REP_TICKET, f.kvno)
		f.ticket = &ticket
	}
	out.mechToken = gssToken(f.tb, f.mechOID, append(f.mechTokenID[:], f.sealAPReq()...))
	if f.raw {
		out.token = out.mechToken
	} else {
		mechToken := out.mechToken
		if f.noMechToken {
			mechToken = nil
		}
		out.token = negTokenInit(f.tb, f.mechTypes, mechToken, f.mechListMIC)
	}
	out.header = negotiateHeader(out.token)
	return out
}

func (f *forgery) sealAPReq() []byte {
	f.tb.Helper()
	ticket := messages.Ticket{TktVNO: f.ticketVersion, Realm: f.srealm, SName: f.sname, EncPart: *f.ticket}

	if f.checksum != nil {
		f.authenticator.Cksum = *f.checksum
	} else {
		value := binary.LittleEndian.AppendUint32(nil, uint32(len(f.bindings)))
		value = append(value, f.bindings[:]...)
		value = binary.LittleEndian.AppendUint32(value, f.gssFlags)
		value = append(value, f.extras...)
		f.authenticator.Cksum = types.Checksum{CksumType: chksumtype.GSSAPI, Checksum: value}
	}
	if f.authenticatorPlain == nil {
		var err error
		f.authenticatorPlain, err = f.authenticator.Marshal()
		require.NoError(f.tb, err)
	}

	options := types.NewKrbFlags()
	types.SetFlags(&options, f.apOptions)
	authenticatorKey := f.enc.Key
	if f.authenticatorKey != nil {
		authenticatorKey = *f.authenticatorKey
	}
	req := messages.APReq{
		PVNO:                   f.version,
		MsgType:                f.msgType,
		APOptions:              options,
		Ticket:                 ticket,
		EncryptedAuthenticator: encrypt(f.tb, f.authenticatorPlain, authenticatorKey, keyusage.AP_REQ_AUTHENTICATOR, 0),
	}
	b, err := req.Marshal()
	require.NoError(f.tb, err)
	return b
}

// newKey makes a random key. types.GenerateEncryptionKey does not work here, because it makes
// an aes256-cts-hmac-sha384-192 key of 24 bytes instead of 32.
func newKey(tb testing.TB, etype int32) types.EncryptionKey {
	tb.Helper()
	et, err := crypto.GetEtype(etype)
	require.NoError(tb, err)
	size := et.GetKeyByteSize()
	if etype == etypeID.AES256_CTS_HMAC_SHA384_192 {
		size = 32
	}
	key := make([]byte, size)
	_, err = rand.Read(key)
	require.NoError(tb, err)
	return types.EncryptionKey{KeyType: etype, KeyValue: key}
}

func marshal(tb testing.TB, v any) []byte {
	tb.Helper()
	b, err := asn1.Marshal(v)
	require.NoError(tb, err)
	return b
}

func encrypt(tb testing.TB, plain []byte, key types.EncryptionKey, usage uint32, kvno int) types.EncryptedData {
	tb.Helper()
	ed, err := crypto.GetEncryptedData(plain, key, usage, kvno)
	require.NoError(tb, err)
	return ed
}

// gssToken applies the initial-token framing of RFC 2743 section 3.1.
func gssToken(tb testing.TB, mech asn1.ObjectIdentifier, inner []byte) []byte {
	tb.Helper()
	return marshal(tb, asn1.RawValue{
		Class: asn1.ClassApplication, Tag: 0, IsCompound: true,
		Bytes: append(marshal(tb, mech), inner...),
	})
}

func explicit(tb testing.TB, tag int, content []byte) []byte {
	tb.Helper()
	return marshal(tb, asn1.RawValue{
		Class: asn1.ClassContextSpecific, Tag: tag, IsCompound: true, Bytes: content,
	})
}

func sequence(tb testing.TB, elements ...[]byte) []byte {
	tb.Helper()
	return marshal(tb, asn1.RawValue{Tag: asn1.TagSequence, IsCompound: true, Bytes: bytes.Join(elements, nil)})
}

// negTokenInit builds an initial SPNEGO token. A nil mechToken or MIC is left out.
func negTokenInit(tb testing.TB, mechs []asn1.ObjectIdentifier, mechToken, mic []byte) []byte {
	tb.Helper()
	fields := [][]byte{explicit(tb, 0, marshal(tb, mechs))}
	if mechToken != nil {
		fields = append(fields, explicit(tb, 2, marshal(tb, mechToken)))
	}
	if mic != nil {
		fields = append(fields, explicit(tb, 3, marshal(tb, mic)))
	}
	return gssToken(tb, oidSPNEGO, explicit(tb, 0, sequence(tb, fields...)))
}

// negotiateHeader returns an Authorization header with the given token.
func negotiateHeader(token []byte) string {
	return "Negotiate " + base64.StdEncoding.EncodeToString(token)
}

// clientResp builds a client's follow-up token, a NegTokenResp. Nil fields are left out.
func clientResp(tb testing.TB, responseToken, mic []byte) []byte {
	tb.Helper()
	var fields [][]byte
	if responseToken != nil {
		fields = append(fields, explicit(tb, 2, marshal(tb, responseToken)))
	}
	if mic != nil {
		fields = append(fields, explicit(tb, 3, marshal(tb, mic)))
	}
	return explicit(tb, 1, sequence(tb, fields...))
}

type pacBuffer struct {
	kind uint32
	data []byte
}

// layOutPAC assembles buffers into a PAC and returns their offsets.
func layOutPAC(buffers ...pacBuffer) (pac []byte, offsets []int) {
	pac = binary.LittleEndian.AppendUint32(nil, uint32(len(buffers)))
	pac = binary.LittleEndian.AppendUint32(pac, 0)
	var body []byte
	for _, b := range buffers {
		offset := 8 + 16*len(buffers) + len(body)
		offsets = append(offsets, offset)
		pac = binary.LittleEndian.AppendUint32(pac, b.kind)
		pac = binary.LittleEndian.AppendUint32(pac, uint32(len(b.data)))
		pac = binary.LittleEndian.AppendUint64(pac, uint64(offset))
		body = append(body, b.data...)
		for len(body)%8 != 0 {
			body = append(body, 0)
		}
	}
	return append(pac, body...), offsets
}

// byAnyKDC is a placeholder for the signature that only the KDC can check.
var byAnyKDC = append([]byte{byte(chksumtype.HMAC_SHA1_96_AES256), 0, 0, 0}, bytes.Repeat([]byte{0xAA}, 12)...)

// signedPAC builds a PAC and signs it with the service key, as a KDC does.
func (k *testKDC) signedPAC(tb testing.TB, buffers ...pacBuffer) []byte {
	tb.Helper()
	return signPAC(tb, k.serviceKey(tb), byAnyKDC, buffers...)
}

func signPAC(tb testing.TB, key types.EncryptionKey, byKDC []byte, buffers ...pacBuffer) []byte {
	tb.Helper()
	et, err := crypto.GetEtype(key.KeyType)
	require.NoError(tb, err)
	return signPACWith(et.GetHashID(), func(message []byte) []byte {
		sum, err := et.GetChecksumHash(key.KeyValue, message, keyusage.KERB_NON_KERB_CKSUM_SALT)
		require.NoError(tb, err)
		return sum
	}, byKDC, buffers...)
}

// signPACWith adds the two signatures after the buffers. Everything in them except their types
// is zero while the service's signature is computed.
func signPACWith(kind int32, sign func(message []byte) []byte, byKDC []byte, buffers ...pacBuffer) []byte {
	byService := binary.LittleEndian.AppendUint32(nil, uint32(kind))
	byService = append(byService, make([]byte, len(sign(nil)))...)
	blank := make([]byte, len(byKDC))
	copy(blank, byKDC[:min(4, len(byKDC))])
	pac, offsets := layOutPAC(append(slices.Clone(buffers),
		pacBuffer{pacServerChecksum, byService}, pacBuffer{pacKDCChecksum, blank})...)
	copy(pac[offsets[len(buffers)]+4:], sign(pac))
	copy(pac[offsets[len(buffers)+1]:], byKDC)
	return pac
}

// clientInfo builds the PAC_CLIENT_INFO that names the client of the PAC.
func clientInfo(name string, authTime time.Time) pacBuffer {
	fileTime := uint64(authTime.Unix()+11644473600) * 10_000_000
	data := binary.LittleEndian.AppendUint64(nil, fileTime)
	encoded := utf16.Encode([]rune(name))
	data = binary.LittleEndian.AppendUint16(data, uint16(2*len(encoded)))
	for _, unit := range encoded {
		data = binary.LittleEndian.AppendUint16(data, unit)
	}
	return pacBuffer{pacClientInfo, data}
}

// ifRelevant wraps authorization data the way a KDC delivers a PAC.
func ifRelevant(tb testing.TB, elements ...types.AuthorizationDataEntry) types.AuthorizationDataEntry {
	tb.Helper()
	return types.AuthorizationDataEntry{
		ADType: adtype.ADIfRelevant,
		ADData: marshal(tb, types.AuthorizationData(elements)),
	}
}

// protectedHandler puts the middleware in front of one route, which answers with the identity
// that it was given.
func protectedHandler(tb testing.TB, cfg Config) fasthttp.RequestHandler {
	tb.Helper()
	middleware, err := New(cfg)
	require.NoError(tb, err)
	app := fiber.New()
	app.Get("/*", middleware, func(c fiber.Ctx) error {
		identity, ok := GetAuthenticatedIdentityFromContext(c)
		if !ok {
			return c.SendString("no identity")
		}
		return c.SendString(identity.UserName() + "@" + identity.Domain())
	})
	return app.Handler()
}

// protectedApp returns a function that sends one request with the given Authorization header.
func protectedApp(tb testing.TB, cfg Config) func(header string, decorate ...func(*fasthttp.RequestCtx)) *fasthttp.RequestCtx {
	tb.Helper()
	handler := protectedHandler(tb, cfg)
	return func(header string, decorate ...func(*fasthttp.RequestCtx)) *fasthttp.RequestCtx {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.Header.SetMethod(fiber.MethodGet)
		ctx.Request.SetRequestURI("/authenticate")
		if header != "" {
			ctx.Request.Header.Set(fiber.HeaderAuthorization, header)
		}
		for _, d := range decorate {
			d(ctx)
		}
		handler(ctx)
		return ctx
	}
}

// madeAgo returns a header whose authenticator was made that long ago by the client's clock.
func (k *testKDC) madeAgo(tb testing.TB, now time.Time, age time.Duration) string {
	tb.Helper()
	made := now.Add(-age).UTC()
	return k.forge(tb, func(f *forgery) {
		f.enc.AuthTime, f.enc.StartTime = made.Add(-time.Minute), made.Add(-time.Minute)
		f.authenticator.CTime, f.authenticator.Cusec = made, made.Nanosecond()/1000
	}).header
}

// newIsolatedAcceptor is for tests that set the time. The replay memory that all middlewares
// share would take that for a jump of the clock.
func newIsolatedAcceptor(cfg Config) *acceptor {
	return newAcceptor(cfg, new(replayMemory))
}

// judgeAt validates credentials with the acceptor's clock at now.
func (k *testKDC) judgeAt(tb testing.TB, acceptor *acceptor, now time.Time, header string) verdict {
	tb.Helper()
	result, failure := k.judge(attempt{acceptor: acceptor, before: now, now: now, nowFn: func() time.Time { return now }}, header)
	require.Nil(tb, failure)
	return result
}

// judge validates a request with an attempt.
func (k *testKDC) judge(attempt attempt, header string) (verdict, *fault) {
	attempt.ctx, attempt.keytab = fiber.New().AcquireCtx(&fasthttp.RequestCtx{}), k.keytab
	attempt.ctx.Request().Header.Set(fiber.HeaderAuthorization, header)
	return attempt.judge()
}

// asked returns a process's answer to a request, nil if it accepts it.
func (k *testKDC) asked(acceptor *acceptor, header string) error {
	now := time.Now()
	result, failure := k.judge(attempt{acceptor: acceptor, before: now, now: now}, header)
	if failure != nil {
		return failure
	}
	return result.reason
}

// oneClient is a listener that reports the same address for every connection. That can happen
// with one client port and two listeners of a server.
type oneClient struct{ net.Listener }

func (l oneClient) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	return oneClientConn{conn}, err
}

type oneClientConn struct{ net.Conn }

func (oneClientConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(192, 0, 2, 7), Port: 40000}
}

// protectedServer is protectedApp over real connections, which a negotiation of several
// requests is bound to. Each call to connect opens another one.
func protectedServer(tb testing.TB, cfg Config) (connect func() func(header string) *fasthttp.RequestCtx) {
	tb.Helper()
	listener := fasthttputil.NewInmemoryListener()
	server := &fasthttp.Server{Handler: protectedHandler(tb, cfg)}
	served := make(chan error, 1)
	go func() { served <- server.Serve(oneClient{listener}) }()
	tb.Cleanup(func() {
		require.NoError(tb, listener.Close())
		require.NoError(tb, <-served)
	})
	return func() func(string) *fasthttp.RequestCtx {
		client := &fasthttp.HostClient{
			Addr:     "sso.example.test",
			Dial:     func(string) (net.Conn, error) { return listener.Dial() },
			MaxConns: 1,
		}
		return func(header string) *fasthttp.RequestCtx {
			tb.Helper()
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.SetRequestURI("http://sso.example.test/authenticate")
			if header != "" {
				ctx.Request.Header.Set(fiber.HeaderAuthorization, header)
			}
			require.NoError(tb, client.DoTimeout(&ctx.Request, &ctx.Response, 10*time.Second))
			return ctx
		}
	}
}

const testEtype = etypeID.AES256_CTS_HMAC_SHA1_96

// How much of a request a service can decrypt. The request counts as used if that is
// everything.
const (
	everything = iota
	theTicket
	nothing
)

// trial is a request that differs from an honest one in a single way, and the expected result.
type trial struct {
	kdc    *testKDC // of the service that is asked, or
	etype  int32    // of one with a key of this type
	cfg    Config
	mutate func(*forgery)
	peer   net.Addr
	known  func(*forgery) // how the ticket was accepted before, if it was

	client    string // the client that gets in, if not alice
	code      int32  // or the code of the refusal
	strict    int32  // the same with StrictCompliance, if that differs
	forbidden bool   // with a 403
	reason    string // part of what the application is told
	opens     int
}

// try sends each request to two middlewares, one of them with StrictCompliance. Each gets
// every ticket twice, because accepted tickets are remembered.
func try(t *testing.T, trials map[string]trial) {
	t.Helper()
	for name, tc := range trials {
		t.Run(name, func(t *testing.T) { tc.run(t, false) })
		t.Run(name+", strictly", func(t *testing.T) { tc.run(t, true) })
	}
}

func (tc trial) run(t *testing.T, strict bool) {
	t.Helper()
	if tc.kdc == nil {
		tc.kdc = newTestKDC(t, cmp.Or(tc.etype, testEtype))
	}
	if tc.cfg.KeytabLookup == nil && tc.cfg.UserToUserKeys == nil {
		tc.cfg.KeytabLookup = tc.kdc.lookup
	}
	if tc.mutate == nil {
		tc.mutate = honest
	}
	if strict {
		if tc.code != 0 && tc.strict != 0 {
			tc.reason = "" // belongs to the other code
		}
		tc.cfg, tc.code = strictly(tc.cfg), cmp.Or(tc.strict, tc.code)
	}
	var log bytes.Buffer
	var reason, failure error
	tc.cfg.Log = golog.New(&log, "", 0)
	tc.cfg.OnReject = func(_ fiber.Ctx, err error) { reason = err }
	tc.cfg.OnError = func(_ fiber.Ctx, err error) { failure = err }
	over := func(ctx *fasthttp.RequestCtx) {
		if tc.peer != nil {
			ctx.SetRemoteAddr(tc.peer)
		}
	}
	send := protectedApp(t, tc.cfg)
	if tc.known != nil {
		before := tc.kdc.forge(t, tc.known)
		requireAccepted(t, send(before.header, over), before.enc.CName.PrincipalNameString()+"@"+before.enc.CRealm)
		tc.mutate = each(before.again, tc.mutate)
	}
	// RFC 4120 section 3.2.3 has a server "remember any authenticator presented within the
	// allowable clock skew", which includes requests that it refuses. Otherwise anybody who
	// has seen a request could try it on a server that shares the key and has other rules.
	used := tc.code == 0 || tc.opens == everything && tc.code != errorcode.KRB_AP_ERR_SKEW

	first := tc.kdc.forge(t, tc.mutate, askMutual)
	completes := func(ctx *fasthttp.RequestCtx, request forged) {
		if request.header != first.header {
			require.Equal(t, spnegoAccepted, wwwAuthenticate(ctx))
			return
		}
		resp := negTokenResp(t, ctx)
		require.EqualValues(t, spnego.NegStateAcceptCompleted, resp.NegState)
		requireAPRep(t, resp.ResponseToken, request)
	}
	for _, request := range []forged{first, tc.kdc.forge(t, first.again, tc.mutate, first.again)} {
		mutual := request.header == first.header
		log.Reset()
		sent := time.Now().Truncate(time.Second)
		ctx := send(request.header, over)
		if tc.code == 0 {
			requireAccepted(t, ctx, cmp.Or(tc.client, "alice@"+testRealm))
			completes(ctx, request)
			requireRejected(t, send(request.header, over))
			requireCode(t, errorcode.KRB_AP_ERR_REPEAT, reason, "the same request again")
			continue
		}
		status, body := fiber.StatusUnauthorized, unauthorizedBody
		if tc.forbidden {
			status, body = fiber.StatusForbidden, forbiddenBody
		}
		refusal := requireCode(t, tc.code, reason, "")
		require.Contains(t, refusal.EText, tc.reason)
		require.Equal(t, status, ctx.Response.StatusCode())
		require.Equal(t, body, string(ctx.Response.Body()))
		require.Contains(t, log.String(), " - SPNEGO validation error: "+reason.Error()+"\n")
		require.Equal(t, 1, strings.Count(log.String(), "\n"), log.String())
		if tc.opens == everything {
			added, known := processReplays.add(replayIDOf(t, request), request.ctime, nil)
			require.Equal(t, used, known && !added, "whether it counts as used")
		}
		if tc.forbidden { // from HTTP, because clients treat a response with an error here as forged
			completes(ctx, request)
			continue
		}
		if !mutual && !strict { // nobody waits for the reason, and MIT Kerberos does not send it either
			require.Equal(t, spnegoRejected, wwwAuthenticate(ctx))
			continue
		}

		// RFC 4120 section 5.9.1 has an error name the service, and the client if it is known.
		// Anybody who has recorded a request can send it again, so by default the client is
		// not named. There is no text either, because the details are for the operator.
		krbErr, resp := krbError(t, ctx), negTokenResp(t, ctx)
		require.EqualValues(t, spnego.NegStateReject, resp.NegState)
		require.Equal(t, oidKRB5, resp.SupportedMech)
		require.Equal(t, tc.code, krbErr.ErrorCode)
		require.Equal(t, request.sname.PrincipalNameString()+"@"+request.srealm, krbErr.SName.PrincipalNameString()+"@"+krbErr.Realm)
		require.WithinRange(t, krbErr.STime, sent, time.Now(), "a client whose clock is off corrects it from this")
		require.Less(t, krbErr.Susec, 1_000_000)
		client, text, made, cusec := "@", "", time.Time{}, 0
		if strict && tc.opens != nothing {
			client = first.enc.CName.PrincipalNameString() + "@" + first.enc.CRealm
		}
		if strict && tc.code == errorcode.KRB_ERR_GENERIC { // section 7.5.9 puts the description there
			text, _, _ = strings.Cut(refusal.EText, ": ")
		}
		if tc.opens == everything {
			made, cusec = request.ctime.Truncate(time.Second), request.cusec
		}
		require.Equal(t, client, krbErr.CName.PrincipalNameString()+"@"+krbErr.CRealm)
		require.Equal(t, text, krbErr.EText)
		require.True(t, made.Equal(krbErr.CTime), krbErr.CTime)
		require.Equal(t, cusec, krbErr.Cusec)
	}

	// The operator has to learn that a request cannot be remembered.
	tc.cfg.ReplayCache = &sharedReplays{fails: errors.New("connection refused")}
	ctx := protectedApp(t, tc.cfg)(tc.kdc.forge(t, tc.mutate).header, over)
	if !used {
		requireRejected(t, ctx)
		return
	}
	require.Equal(t, fiber.StatusInternalServerError, ctx.Response.StatusCode())
	require.ErrorIs(t, failure, ErrReplayCacheFailed)
}
