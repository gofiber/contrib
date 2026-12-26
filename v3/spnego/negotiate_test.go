package spnego

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/cryptotest"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
	"github.com/jcmturner/gofork/encoding/asn1"
	"github.com/jcmturner/gokrb5/v8/gssapi"
	"github.com/jcmturner/gokrb5/v8/iana/errorcode"
	"github.com/jcmturner/gokrb5/v8/iana/etypeID"
	"github.com/jcmturner/gokrb5/v8/spnego"
	"github.com/jcmturner/gokrb5/v8/types"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

var oidNegoEx = asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 311, 2, 2, 30}

// ntlmFirst is a client that prefers NTLM. Its Kerberos token has to wait until the server
// asks for it.
func ntlmFirst(f *forgery) {
	f.mechTypes = []asn1.ObjectIdentifier{oidNTLM, oidKRB5}
}

// opening returns the client's first token, with another mechanism's token in it.
func (f forged) opening(t *testing.T) string {
	t.Helper()
	var mechs []asn1.ObjectIdentifier
	_, err := asn1.Unmarshal(f.mechTypes, &mechs)
	require.NoError(t, err)
	return negotiateHeader(negTokenInit(t, mechs, []byte("NTLMSSP\x00"), nil))
}

// requireContinue checks a response that asks the client to continue.
func requireContinue(t *testing.T, ctx *fasthttp.RequestCtx, state spnego.NegState, mech asn1.ObjectIdentifier) spnego.NegTokenResp {
	t.Helper()
	requireRejected(t, ctx)
	resp := negTokenResp(t, ctx)
	require.Equal(t, state, spnego.NegState(resp.NegState))
	require.Equal(t, mech, resp.SupportedMech)
	return resp
}

// ownKey is the client's own signing key, RFC 4121 section 2: its subkey, or else the session
// key.
func (f *forgery) ownKey() types.EncryptionKey {
	if len(f.authenticator.SubKey.KeyValue) > 0 {
		return f.authenticator.SubKey
	}
	return f.enc.Key
}

// messageKey is the signing key of both sides once the client has the reply to its ticket: the
// subkey that the server asserts in the reply, or else the client's own key.
func (f forged) messageKey(t *testing.T, reply spnego.NegTokenResp) messageKey {
	t.Helper()
	if f.gssFlags&gssMutual != 0 {
		if part := requireAPRep(t, reply.ResponseToken, f); len(part.Subkey.KeyValue) > 0 {
			return messageKey{part.Subkey, gssapi.MICTokenFlagAcceptorSubkey}
		}
	}
	return messageKey{f.ownKey(), 0}
}

// lastLeg returns the client's last token after the server's reply to its ticket, which only
// has its MIC.
func (f forged) lastLeg(t *testing.T, reply spnego.NegTokenResp) string {
	t.Helper()
	key := f.messageKey(t, reply)
	return negotiateHeader(clientResp(t, nil, flaggedMIC(t, key.EncryptionKey, f.mechTypes, key.flags)))
}

// signed makes the client send a MIC over its mechanism list together with its ticket.
func signed(f *forgery) { signedOver(marshal(f.tb, f.mechTypes))(f) }

func signedOver(list []byte) func(*forgery) {
	return func(f *forgery) { f.mechListMIC = clientMIC(f.tb, f.ownKey(), list) }
}

// ofUnknownType is a Kerberos token of an undefined type.
func ofUnknownType(f *forgery) { f.mechTokenID = [2]byte{0x07, 0x07} }

// tokenless makes the client leave out its ticket and wait to be asked for it.
func tokenless(f *forgery) { f.noMechToken = true }

// follow returns the ticket of a client that has already begun a negotiation.
func (f forged) follow(t *testing.T) string {
	t.Helper()
	return negotiateHeader(clientResp(t, f.mechToken, f.mechListMIC))
}

// halfWay runs a negotiation with a client that prefers NTLM and asks for mutual
// authentication, up to the last request, and returns that one.
func (f forged) halfWay(t *testing.T, send func(string) *fasthttp.RequestCtx) string {
	t.Helper()
	requireContinue(t, send(f.opening(t)), spnego.NegStateRequestMIC, oidKRB5)
	return f.lastLeg(t, requireContinue(t, send(f.follow(t)), spnego.NegStateAcceptIncomplete, nil))
}

// RFC 4178 section 5: if Kerberos was not the client's first choice, both sides have to prove
// that nobody has shortened the list on the way. The client's MIC comes with its ticket, or by
// itself after the server has proved its identity. If Kerberos was the first choice, a MIC is
// optional, and it is checked and answered if there is one.
//
// RFC 4121 section 2 leaves it to the server whether to assert a subkey. This one does if the
// client's MIC is still to come, and uses the type that the client chose.
func TestSignsTheMechanismList(t *testing.T) {
	withoutIntegrity := func(f *forgery) { f.gssFlags &^= gssInteg }
	longer := marshal(t, []asn1.ObjectIdentifier{oidNegoEx, oidNTLM, oidKRB5})
	type client struct {
		etype  int32
		mutate func(*forgery)
		reason error
	}
	clients := map[string]client{
		"with the ticket":                  {mutate: each(ntlmFirst, signed)},
		"by the session key":               {mutate: each(ntlmFirst, withoutSubKey, signed)},
		"by a client without a number":     {testEtype, each(ntlmFirst, signed, func(f *forgery) { f.authenticator.SeqNumber = 0 }), nil},
		"after the proof":                  {mutate: each(ntlmFirst, askMutual)},
		"after it, without a subkey":       {mutate: each(ntlmFirst, askMutual, withoutSubKey)},
		"with the ticket, for a proof":     {mutate: each(ntlmFirst, askMutual, signed)},
		"no need for it":                   {mutate: honest},
		"no need for it, for a proof":      {mutate: askMutual},
		"no need for it, nor for a subkey": {mutate: each(askMutual, withoutSubKey)},
		"no need for it, and it is sent":   {mutate: signed},
		"the same, for a proof":            {mutate: each(askMutual, signed)},
		"no need for it, and it is wrong":  {mutate: signedOver([]byte("another list")), reason: errBadMIC},
		"another list":                     {mutate: each(ntlmFirst, signedOver(longer)), reason: errBadMIC},
		"left out though it was asked for": {mutate: ntlmFirst, reason: errMissingMIC},
		// "If the mechanism selected by the negotiation does not support integrity protection,
		// then no mechlistMIC token is used." The client says so in the flags of its
		// authenticator.
		"no integrity protection":              {mutate: each(ntlmFirst, withoutIntegrity)},
		"no integrity protection, for a proof": {mutate: each(ntlmFirst, askMutual, withoutIntegrity)},
		// RFC 8429 section 7 retires the MIC formats of RC4 and triple DES. With keys of those
		// types, Kerberos can only be the first choice.
		"RC4":                      {etypeID.RC4_HMAC, each(ntlmFirst, signed), errLegacyMIC},
		"RC4, before the proof":    {etypeID.RC4_HMAC, each(ntlmFirst, askMutual, signed), errLegacyMIC},
		"RC4, still to come":       {etypeID.RC4_HMAC, each(ntlmFirst, askMutual), errLegacyMIC},
		"RC4 as the first choice":  {etypeID.RC4_HMAC, askMutual, nil},
		"the same, and it is sent": {etypeID.RC4_HMAC, each(askMutual, signed), errLegacyMIC},
	}
	for _, etype := range allEtypes[:4] {
		clients[fmt.Sprint("after the proof, a subkey of type ", etype)] = client{mutate: each(ntlmFirst, askMutual, func(f *forgery) {
			f.authenticator.SubKey = newKey(t, etype)
		})}
	}
	asserted := make(map[string]bool)
	run := func(tc client, strict bool) func(*testing.T) {
		return func(t *testing.T) {
			kdc := newTestKDC(t, cmp.Or(tc.etype, testEtype))
			var reason error
			cfg := Config{KeytabLookup: kdc.lookup, OnReject: func(_ fiber.Ctx, err error) { reason = err }}
			if strict {
				cfg = strictly(cfg)
			}
			send := protectedServer(t, cfg)()
			request := kdc.forge(t, tc.mutate)
			second, mutual := len(request.forgery.mechTypes) > 1, request.gssFlags&gssMutual != 0
			owed := second && mutual && request.gssFlags&gssInteg != 0 && request.mechListMIC == nil
			header, named := request.header, oidKRB5
			if second {
				asked := requireContinue(t, send(request.opening(t)), spnego.NegStateRequestMIC, oidKRB5)
				require.Empty(t, asked.ResponseToken)
				require.Empty(t, asked.MechListMIC)
				header, named = request.follow(t), nil // RFC 4178 section 4.2.2: only in the first reply
			}
			ctx := send(header)
			reply := negTokenResp(t, ctx)
			if tc.reason != nil {
				requireRejected(t, ctx)
				require.EqualValues(t, spnego.NegStateReject, reply.NegState)
				require.ErrorIs(t, reason, tc.reason)
				return
			}
			if owed {
				requireContinue(t, ctx, spnego.NegStateAcceptIncomplete, nil)
			} else {
				requireAccepted(t, ctx, "alice@"+testRealm)
				require.EqualValues(t, spnego.NegStateAcceptCompleted, reply.NegState)
			}
			require.Equal(t, named, reply.SupportedMech)
			// Without mutual authentication the client does not learn the server's sequence
			// number. The server then uses the client's, as MIT Kerberos does.
			key, seqNumber := request.messageKey(t, reply), request.seqNumber
			if mutual {
				seqNumber = requireAPRep(t, reply.ResponseToken, request).SequenceNumber
			} else {
				require.Empty(t, reply.ResponseToken)
			}
			if owed || request.mechListMIC != nil {
				requireServerMIC(t, key, seqNumber, request.mechTypes, reply.MechListMIC)
			} else {
				require.Empty(t, reply.MechListMIC)
			}
			if !owed {
				require.Zero(t, key.flags, "nothing is left to sign")
				return
			}
			require.Equal(t, request.ownKey().KeyType, key.KeyType)
			require.Len(t, key.KeyValue, len(request.ownKey().KeyValue))
			require.False(t, asserted[string(key.KeyValue)], "a new one each time")
			asserted[string(key.KeyValue)] = true
			ctx = send(request.lastLeg(t, reply))
			requireAccepted(t, ctx, "alice@"+testRealm)
			require.Empty(t, wwwAuthenticate(ctx), "the client already has everything")
		}
	}
	for name, tc := range clients {
		t.Run(name, run(tc, false))
		if tc.etype == 0 { // RC4 and a missing sequence number are refused altogether
			t.Run(name+", strictly", run(tc, true))
		}
	}
	require.Len(t, asserted, 12)
}

// The last request has only a MIC, so everything depends on it being the right one, used once,
// on the connection that the ticket came over.
func TestTheLastLegProvesPossessionOfTheKey(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	connect := protectedServer(t, Config{KeytabLookup: kdc.lookup})
	begin := func(mutations ...func(*forgery)) (send func(string) *fasthttp.RequestCtx, mic string) {
		send = connect()
		return send, kdc.forge(t, ntlmFirst, askMutual, each(mutations...)).halfWay(t, send)
	}
	send, mic := begin()
	requireRejected(t, connect()(mic))
	requireRejected(t, send("")) // which changes nothing
	requireAccepted(t, send(mic), "alice@"+testRealm)
	requireRejected(t, send(mic))

	_, another := begin()
	for _, wrong := range []string{another, negotiateHeader(clientResp(t, nil, nil))} {
		send, mic = begin()
		requireRejected(t, send(wrong))
		requireRejected(t, send(mic))
	}

	// A MIC recorded in another exchange must not work either, and the replay cache only knows
	// authenticators. If a client has no subkey and always starts at the same sequence number,
	// its MICs from two exchanges are the same.
	always := each(kdc.forge(t).again, withoutSubKey, func(f *forgery) { f.authenticator.SeqNumber = 7 })
	send, recorded := begin(always)
	requireAccepted(t, send(recorded), "alice@"+testRealm)
	send, _ = begin(always)
	requireRejected(t, send(recorded))
}

// RFC 4178 section 4.2.1: the token is optional, and a client that leaves it out is asked for
// it.
func TestAsksForATokenThatWasLeftOut(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	connect := protectedServer(t, Config{KeytabLookup: kdc.lookup})
	send := connect()
	ctx := send(kdc.forge(t, tokenless).header)
	require.Equal(t, spnegoContinueNeeded, wwwAuthenticate(ctx))
	ctx = send(negotiateHeader(negTokenInit(t, []asn1.ObjectIdentifier{oidKRB5}, []byte{}, nil)))
	require.Equal(t, spnegoContinueNeeded, wwwAuthenticate(ctx), "an empty one is as good as none")

	request := kdc.forge(t, askMutual)
	ctx = send(negotiateHeader(clientResp(t, request.mechToken, nil)))
	requireAccepted(t, ctx, "alice@"+testRealm)
	resp := negTokenResp(t, ctx)
	require.EqualValues(t, spnego.NegStateAcceptCompleted, resp.NegState)
	require.Empty(t, resp.SupportedMech)
	requireAPRep(t, resp.ResponseToken, request)
	require.Empty(t, resp.MechListMIC, "neither side asked for one")
}

// Windows lists its misspelled Kerberos identifier first. RFC 4178 section 4.2.2: the answer
// names a mechanism from the list in the client's spelling.
func TestAnswersWithTheMechanismTheClientListed(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	send := protectedApp(t, Config{KeytabLookup: kdc.lookup})
	windows := func(f *forgery) { f.mechTypes = []asn1.ObjectIdentifier{oidMSKRB5, oidKRB5, oidNegoEx, oidNTLM} }
	ctx := send(kdc.forge(t, windows).header)
	requireAccepted(t, ctx, "alice@"+testRealm)
	require.Equal(t, oidMSKRB5, negTokenResp(t, ctx).SupportedMech)

	// The Kerberos messages have the same framing as the client's own token.
	for _, own := range []asn1.ObjectIdentifier{oidKRB5, oidMSKRB5} {
		ctx = send(kdc.forge(t, askMutual, windows, func(f *forgery) { f.mechOID = own }).header)
		requireAccepted(t, ctx, "alice@"+testRealm)
		mech, _ := framedToken(t, negTokenResp(t, ctx).ResponseToken)
		require.Equal(t, own, mech)
	}
}

// RFC 4121 section 4.1: a first token of an unknown type is answered with a KRB_ERROR, and the
// exchange goes on.
func TestAsksAgainAfterAnUnknownTokenID(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	var reason error
	connect := protectedServer(t, Config{KeytabLookup: kdc.lookup, OnReject: func(_ fiber.Ctx, err error) { reason = err }})
	send := connect()
	ctx := send(kdc.forge(t, ofUnknownType).header)
	requireContinue(t, ctx, spnego.NegStateAcceptIncomplete, oidKRB5)
	require.ErrorContains(t, reason, "the Kerberos token is of type 0x")
	require.Equal(t, errorcode.KRB_AP_ERR_MSG_TYPE, krbError(t, ctx).ErrorCode)
	requireAccepted(t, send(kdc.forge(t).follow(t)), "alice@"+testRealm)

	// What was agreed before still holds: a MIC is required, over the same list.
	for _, sent := range []bool{true, false} {
		send, request := connect(), kdc.forge(t, ntlmFirst, signed)
		send(request.opening(t))
		requireContinue(t, send(kdc.forge(t, ofUnknownType).follow(t)), spnego.NegStateAcceptIncomplete, nil)
		if sent {
			requireAccepted(t, send(request.follow(t)), "alice@"+testRealm)
			continue
		}
		request.mechListMIC = nil
		requireRejected(t, send(request.follow(t)))
	}
}

// A Kerberos token without SPNEGO is answered without SPNEGO, because its sender does not read
// that.
func TestAnswersARawKerberosTokenInKind(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	send := protectedApp(t, Config{KeytabLookup: kdc.lookup})
	raw, expired := func(f *forgery) { f.raw = true }, func(f *forgery) { f.enc.EndTime = time.Now().Add(-time.Hour) }
	token := func(ctx *fasthttp.RequestCtx) []byte {
		token, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(wwwAuthenticate(ctx), "Negotiate "))
		require.NoError(t, err)
		return token
	}
	ctx := send(kdc.forge(t, raw).header)
	requireAccepted(t, ctx, "alice@"+testRealm)
	require.Empty(t, wwwAuthenticate(ctx), "nothing is owed without mutual authentication")
	request := kdc.forge(t, raw, askMutual)
	ctx = send(request.header)
	requireAccepted(t, ctx, "alice@"+testRealm)
	requireAPRep(t, token(ctx), request)

	ctx = send(kdc.forge(t, raw, expired).header)
	requireRejected(t, ctx)
	require.Equal(t, spnegoBareChallenge, wwwAuthenticate(ctx))
	ctx = send(kdc.forge(t, raw, expired, askMutual).header)
	requireRejected(t, ctx)
	krb5Message(t, token(ctx), [2]byte{0x03, 0x00})
}

// net/http does not number its connections, so through Fiber's adaptor only the address
// distinguishes clients. On a Unix socket nothing does, and no client is mistaken for another.
func TestClientsBehindAnAdaptorStayApart(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	for network, finished := range map[string]int{"tcp": fiber.StatusOK, "unix": fiber.StatusUnauthorized} {
		address := "127.0.0.1:0"
		if network == "unix" {
			dir, err := os.MkdirTemp("", "") // the path of t.TempDir can be too long for a socket
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
			address = filepath.Join(dir, "http.sock")
		}
		listener, err := new(net.ListenConfig).Listen(t.Context(), network, address)
		require.NoError(t, err)
		middleware, err := New(Config{KeytabLookup: kdc.lookup})
		require.NoError(t, err)
		app := fiber.New()
		app.Use(middleware, func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })
		server := &http.Server{Handler: adaptor.FiberApp(app), ReadHeaderTimeout: time.Minute}
		go server.Serve(listener) //nolint:errcheck // it says that it was closed
		t.Cleanup(func() { server.Close() })

		connect := func() func(header string) int {
			client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return new(net.Dialer).DialContext(ctx, network, listener.Addr().String())
			}}}
			t.Cleanup(client.CloseIdleConnections)
			return func(header string) int {
				request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://sso.example.test/", nil)
				require.NoError(t, err)
				request.Header.Set(fiber.HeaderAuthorization, header)
				response, err := client.Do(request)
				require.NoError(t, err)
				_, err = io.Copy(io.Discard, response.Body) // otherwise the connection is not reused
				require.NoError(t, errors.Join(err, response.Body.Close()))
				return response.StatusCode
			}
		}
		next := func() string { return kdc.forge(t, ntlmFirst, signed).follow(t) }
		first, second := connect(), connect()
		require.Equal(t, fiber.StatusUnauthorized, first(kdc.forge(t, ntlmFirst).opening(t)))
		require.Equal(t, fiber.StatusUnauthorized, second(next()), "it has begun no negotiation")
		require.Equal(t, finished, first(next()), network)
		require.Equal(t, fiber.StatusOK, second(kdc.forge(t).header), "which takes no memory of the client")
	}
}

// RFC 4178 sections 4.2.1 and 4.2.2: reqFlags and fields from a future version of the protocol
// are ignored.
func TestIgnoresFieldsItHasNoUseFor(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	send := protectedApp(t, Config{KeytabLookup: kdc.lookup})
	future := explicit(t, 9, marshal(t, []byte("from the future")))
	request := kdc.forge(t)
	requireAccepted(t, send(negotiateHeader(gssToken(t, oidSPNEGO, explicit(t, 0, sequence(t,
		explicit(t, 0, request.mechTypes),
		explicit(t, 1, marshal(t, asn1.BitString{Bytes: []byte{0x40}, BitLength: 7})),
		explicit(t, 2, marshal(t, request.mechToken)),
		future,
	))))), "alice@"+testRealm)

	request = kdc.forge(t, tokenless)
	send(request.header)
	requireAccepted(t, send(negotiateHeader(explicit(t, 1, sequence(t,
		explicit(t, 0, marshal(t, asn1.Enumerated(spnego.NegStateAcceptIncomplete))),
		explicit(t, 1, marshal(t, oidKRB5)),
		explicit(t, 2, marshal(t, request.mechToken)),
		future,
	)))), "alice@"+testRealm)
}

// fromPort distinguishes clients on one host, as behind an adaptor.
func fromPort(port int) func(*fasthttp.RequestCtx) {
	return func(ctx *fasthttp.RequestCtx) {
		ctx.SetRemoteAddr(&net.TCPAddr{IP: net.IPv4(192, 0, 2, 7), Port: port})
	}
}

// Header fields without a valid ticket for this service, and the answers to them. RFC 4559
// section 4.1 has the first challenge without a token. RFC 9110 section 11.4 allows the scheme
// in either case, followed by one or more spaces. The token is in a list, RFC 4559 section
// 4.2, in which a recipient "MUST parse and ignore a reasonable number of empty list
// elements", RFC 9110 section 5.6.1.2.
//
// Tokens that are not SPNEGO make the client start over. RFC 4178 section 4.2.2 has an answer
// name "one of the mechanism(s) offered by the initiator", and an unreadable token offers
// none.
func TestAnswersWhatIsNoTicket(t *testing.T) {
	const challenge, rejected = spnegoBareChallenge, spnegoRejected
	kdc := newTestKDC(t, testEtype)
	request := kdc.forge(t)
	_, token, _ := strings.Cut(request.header, " ")
	offering := func(mechs ...asn1.ObjectIdentifier) string {
		return negotiateHeader(negTokenInit(t, mechs, []byte("NTLMSSP\x00"), nil))
	}
	within := func(token []byte) string {
		return negotiateHeader(negTokenInit(t, []asn1.ObjectIdentifier{oidKRB5}, token, nil))
	}
	endless := asn1.ObjectIdentifier{1, 3}
	for range 100 {
		endless = append(endless, 1<<20)
	}
	const none, unreadable, noBase64 = "the client offers no Kerberos, only ", "the token does not decode as SPNEGO or Kerberos", "the token does not decode: illegal base64"
	for name, tc := range map[string]struct{ field, answer, reason string }{
		"nothing":               {"", challenge, ""},
		"no token":              {"Negotiate", challenge, ""},
		"another scheme":        {"Basic YWxpY2U6c2VjcmV0", challenge, ""},
		"one just as long":      {"Kerberos5 " + token, challenge, ""},
		"no space":              {"Negotiate" + token, challenge, ""},
		"a tab for a space":     {"Negotiate\t" + token, challenge, ""},
		"an empty list":         {"Negotiate , ,", challenge, ""},
		"two tokens":            {"Negotiate " + token + ", " + token, challenge, noBase64},
		"base64 up to a point":  {request.header + "!", challenge, noBase64},
		"not a token":           {negotiateHeader([]byte("hello")), challenge, unreadable},
		"NTLM":                  {negotiateHeader([]byte("NTLMSSP\x00\x01\x00\x00\x00")), challenge, "the token is NTLM, which is not supported"},
		"another GSS mechanism": {negotiateHeader(gssToken(t, oidNTLM, []byte("hello"))), challenge, unreadable},
		"SPNEGO for another":    {negotiateHeader(bytes.Replace(request.token, []byte{5, 5, 2}, []byte{5, 5, 3}, 1)), challenge, unreadable},
		"no choice":             {negotiateHeader(gssToken(t, oidSPNEGO, nil)), challenge, unreadable},
		"cut short":             {negotiateHeader(request.token[:len(request.token)-1]), challenge, unreadable},
		"something behind it":   {negotiateHeader(append(slices.Clone(request.token), 0)), challenge, unreadable},
		"a follow-up of none":   {negotiateHeader(explicit(t, 1, []byte("hello"))), challenge, unreadable},

		"no Kerberos":       {offering(oidNTLM, oidNegoEx), rejected, none + "1.3.6.1.4.1.311.2.2.10, 1.3.6.1.4.1.311.2.2.30"},
		"a long identifier": {offering(endless, oidNTLM), rejected, none + "one of 301 bytes, 1.3.6.1.4.1.311.2.2.10"},
		"an empty offer":    {offering(), rejected, none + "nothing"},
		"a long one":        {offering(slices.Repeat([]asn1.ObjectIdentifier{oidNTLM}, 1000)...), rejected, none + strings.Repeat("1.3.6.1.4.1.311.2.2.10, ", 8) + "…"},
		"text for Kerberos": {within([]byte("hello")), rejected, errNotKerberos.Error()},
		"no Kerberos in it": {within(gssToken(t, oidKRB5, nil)), rejected, errNotKerberos.Error()},
		"SPNEGO in SPNEGO":  {within(request.token), rejected, errNotKerberos.Error()},
	} {
		for _, strict := range []bool{false, true} {
			refused, reason := false, error(nil)
			cfg := Config{
				KeytabLookup: kdc.lookup,
				Unauthorized: func(fiber.Ctx) error { refused = true; return nil }, // the status is already set
				OnReject:     func(_ fiber.Ctx, err error) { require.Error(t, err, name); reason = err },
			}
			if strict {
				cfg = strictly(cfg)
			}
			ctx := protectedApp(t, cfg)(tc.field)
			requireRejected(t, ctx)
			require.Equal(t, tc.answer, wwwAuthenticate(ctx), name)
			require.Equal(t, tc.answer == rejected, refused, name)
			if tc.reason == "" {
				require.NoError(t, reason, name)
			} else {
				require.ErrorContains(t, reason, tc.reason, name)
				require.Less(t, len(reason.Error()), 300, "what the log says is not for the client to blow up")
			}
		}
	}

	raw := kdc.forge(t, func(f *forgery) { f.raw = true })
	require.Equal(t, challenge, wwwAuthenticate(protectedApp(t, strictly(Config{KeytabLookup: kdc.lookup}))(raw.header)))
	for _, scheme := range []string{"negotiate ", "NEGOTIATE   ", "Negotiate ,, "} {
		_, token, _ := strings.Cut(kdc.forge(t).header, " ")
		requireAccepted(t, protectedApp(t, Config{KeytabLookup: kdc.lookup})(scheme+token+"\t,"), "alice@"+testRealm)
	}
}

// RFC 9110 section 11.6.2 allows one Authorization field in a request. With two, a proxy in
// front may have checked the other one. Fields for other schemes are ignored. Field names
// match in any case, section 5.1, and an application can have Fiber leave them as they were
// sent, which from HTTP/2 is in lower case.
func TestReadsTheAuthorizationField(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	var reason error
	send := protectedApp(t, Config{KeytabLookup: kdc.lookup, OnReject: func(_ fiber.Ctx, err error) { reason = err }})
	const token = "a new one"
	for name, tc := range map[string]struct {
		fields []string
		answer string
	}{
		"a token":                  {[]string{token}, spnegoAccepted},
		"others":                   {[]string{"Bearer abc", "Negotiate"}, spnegoBareChallenge},
		"a token behind another":   {[]string{"Bearer abc", token}, spnegoRejected},
		"a token before another":   {[]string{token, "Bearer abc"}, spnegoRejected},
		"a token before an empty":  {[]string{token, ""}, spnegoRejected},
		"a token behind two more":  {[]string{"Bearer abc", "Bearer def", token}, spnegoRejected},
		"a token behind an empty":  {[]string{"", token}, spnegoRejected},
		"an empty one and another": {[]string{"", "Bearer abc"}, spnegoBareChallenge},
	} {
		names := []string{"Authorization", "authorization", "AUTHORIZATION"}
		for from := range names {
			for _, asSent := range []bool{false, true} {
				reason = nil
				ctx := send("", func(ctx *fasthttp.RequestCtx) {
					if asSent {
						ctx.Request.Header.DisableNormalizing()
					}
					for i, field := range tc.fields {
						if field == token {
							field = kdc.forge(t).header
						}
						ctx.Request.Header.Add(names[(from+i)%len(names)], field)
					}
				})
				require.Equal(t, tc.answer, wwwAuthenticate(ctx), name)
				require.Equal(t, tc.answer == spnegoRejected, errors.Is(reason, errTwoCredentials), name)
			}
		}
	}
}

// RFC 4178 does not limit the length of the list. A list only uses memory while it is
// remembered between two requests, so the limit applies there.
func TestLimitsTheMechanismListItRemembers(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	many := func(size int, first ...asn1.ObjectIdentifier) func(*forgery) {
		return func(f *forgery) {
			f.mechTypes = first
			for len(marshal(t, f.mechTypes)) < size-20 {
				f.mechTypes = append(f.mechTypes, oidNegoEx)
			}
			filler := asn1.ObjectIdentifier{1, 3} // one byte long, after a tag and a length
			for left := size - len(marshal(t, f.mechTypes)) - 3; left > 0; left-- {
				filler = append(filler, 1)
			}
			f.mechTypes = append(f.mechTypes, filler)
			require.Len(t, marshal(t, f.mechTypes), size)
		}
	}
	send := protectedApp(t, Config{KeytabLookup: kdc.lookup})
	requireAccepted(t, send(kdc.forge(t, many(6000, oidKRB5), signed).header), "alice@"+testRealm)
	request := kdc.forge(t, many(maxMechList, oidNTLM, oidKRB5), signed)
	send(request.opening(t))
	requireAccepted(t, send(request.follow(t)), "alice@"+testRealm)
	for name, header := range map[string]string{
		"Kerberos as a second choice": kdc.forge(t, many(maxMechList+1, oidNTLM, oidKRB5)).opening(t),
		"a token of an unknown type":  kdc.forge(t, many(maxMechList+1, oidKRB5), ofUnknownType).header,
	} {
		acceptor := newIsolatedAcceptor(Config{})
		require.ErrorContains(t, kdc.asked(acceptor, header), "the client's mechanism list takes 1025 bytes", name)
		require.Empty(t, acceptor.openings.newer, name)
	}
}

// RFC 4178 section 4.2.2: with the state "reject", "the sender terminates the negotiation",
// whatever else is in the token and whatever the server is waiting for.
func TestAClientMayRejectTheNegotiation(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	unauthorized, reason := 0, error(nil)
	connect := protectedServer(t, Config{
		KeytabLookup: kdc.lookup,
		OnReject:     func(_ fiber.Ctx, err error) { reason = err },
		Unauthorized: func(fiber.Ctx) error { unauthorized++; return nil },
	})
	ticketWithState := func(state byte) string {
		return negotiateHeader(explicit(t, 1, sequence(t, explicit(t, 0, []byte{asn1.TagEnum, 1, state}), explicit(t, 2, marshal(t, kdc.forge(t).mechToken)))))
	}
	for _, reject := range []string{ticketWithState(2), negotiateHeader(explicit(t, 1, sequence(t, explicit(t, 0, []byte{asn1.TagEnum, 1, 2}))))} {
		for _, begun := range []bool{false, true} { // waiting for a token, or for a MIC
			send, request := connect(), kdc.forge(t, ntlmFirst, askMutual)
			send(request.opening(t))
			next := request.follow(t)
			if begun {
				next = request.lastLeg(t, negTokenResp(t, send(next)))
			}
			unauthorized, reason = 0, nil
			require.Equal(t, spnegoBareChallenge, wwwAuthenticate(send(reject)))
			require.ErrorIs(t, reason, errRejected)
			require.Equal(t, 1, unauthorized)
			requireRejected(t, send(next))
			require.ErrorIs(t, reason, errForgotten)
		}
	}
	// The client cannot set the other states.
	for _, state := range []byte{0, 1, 3, 9} {
		send := connect()
		send(kdc.forge(t, tokenless).header)
		requireAccepted(t, send(ticketWithState(state)), "alice@"+testRealm)
	}
}

// An abandoned negotiation is forgotten after a while. A client that has sent its ticket has
// the same time to send the MIC, or it could delay that until long after the ticket has
// expired. Nothing sent in the meantime extends the time.
func TestForgetsAnUnfinishedNegotiation(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	acceptor, now := newIsolatedAcceptor(Config{}), time.Now()
	for wait, forgotten := range map[time.Duration]bool{pendingTimeout - time.Second: false, pendingTimeout + time.Second: true} {
		after := func(wait time.Duration, header string) verdict {
			return kdc.judgeAt(t, acceptor, now.Add(wait), header)
		}
		request := kdc.forge(t, ntlmFirst, signed)
		after(0, request.opening(t))
		begun := after(wait, request.follow(t))

		request = kdc.forge(t, ntlmFirst, askMutual)
		after(0, request.opening(t))
		reply := negTokenRespIn(t, after(0, request.follow(t)).header)
		after(wait/2, kdc.forge(t, ofUnknownType).follow(t))
		signed := after(wait, request.lastLeg(t, reply))
		for _, last := range []verdict{begun, signed} {
			require.Equal(t, forgotten, last.identity == nil)
			require.Equal(t, forgotten, last.reason != nil)
		}
		require.Equal(t, forgotten, errors.Is(begun.reason, errForgotten))
	}

	// A ticket that expires in the meantime no longer lets its client in.
	request := kdc.forge(t, ntlmFirst, askMutual, func(f *forgery) { f.enc.EndTime = now.Add(time.Second - defaultClockSkew) })
	kdc.judgeAt(t, acceptor, now, request.opening(t))
	reply := negTokenRespIn(t, kdc.judgeAt(t, acceptor, now, request.follow(t)).header)
	last := kdc.judgeAt(t, acceptor, now.Add(pendingTimeout/2), request.lastLeg(t, reply))
	requireCode(t, errorcode.KRB_AP_ERR_TKT_EXPIRED, last.reason, "an expired ticket")
}

// Clients that negotiate at the same time do not displace each other. An opening costs its
// sender nothing, so clients that have sent a ticket can finish however many openings arrive.
// Two clients may have the same port at different addresses.
func TestClientsNegotiateSideBySide(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	app := protectedApp(t, Config{KeytabLookup: kdc.lookup})
	from := func(ip string) func(string) *fasthttp.RequestCtx {
		return func(header string) *fasthttp.RequestCtx { return app(header, fromAddress(ip)) }
	}
	one, another := kdc.forge(t, ntlmFirst, askMutual).halfWay(t, from("192.0.2.7")), kdc.forge(t, ntlmFirst, askMutual).halfWay(t, from("192.0.2.8"))
	opening := kdc.forge(t, ntlmFirst).opening(t)
	for port := range 2 * maxPending {
		app(opening, fromPort(port))
	}
	requireRejected(t, from("192.0.2.9")(one))
	requireAccepted(t, from("192.0.2.7")(one), "alice@"+testRealm)
	requireAccepted(t, from("192.0.2.8")(another), "alice@"+testRealm)
}

// Of a waiting client only its ticket is remembered, which is cached anyway, and nothing of
// the token around it. A separate identity would take up to 70 KB of group names for every
// connection.
func TestAnUnfinishedExchangeCostsLittle(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	acceptor := newIsolatedAcceptor(Config{})
	first, known := kdc.forge(t, ntlmFirst, askMutual, withLogonInfo(t)), map[*ticket]bool{}
	for range 2 {
		request := kdc.forge(t, first.again, ntlmFirst, askMutual, delegating(1, strings.Repeat("-", 3000)), agile("tls-server-end-point:mine"))
		require.NoError(t, kdc.asked(acceptor, request.opening(t)))
		for _, opening := range acceptor.openings.newer {
			require.LessOrEqual(t, cap(opening.mechList), 32)
		}
		require.NoError(t, kdc.asked(acceptor, request.follow(t)))
		known[acceptor.tickets.newer[ticketID(sha256.Sum256(first.ticket.Cipher))]] = true
	}
	require.Len(t, known, 1, "it is not opened twice")
	require.Empty(t, acceptor.openings.newer)
	require.Len(t, acceptor.tickets.newer, 1)
	require.Len(t, acceptor.unsigned.newer, 1)
	for _, client := range acceptor.unsigned.newer {
		x := client.exchange
		require.Contains(t, known, x.ticket)
		require.Nil(t, x.ticket.AuthorizationData, "the PAC has been read")
		require.LessOrEqual(t, cap(x.channel.mic), 32)
		require.Nil(t, x.req.ticket.cipher)
		require.Nil(t, x.req.authenticator.cipher)
		require.Nil(t, x.auth.checksum)
	}
	require.Equal(t, []int{maxPending, maxTickets, maxTickets}, []int{acceptor.openings.limit, acceptor.unsigned.limit, acceptor.tickets.limit})
}

// "To mitigate the effect of failures in random number generation [...], it is strongly
// encouraged that any key derived by an application for subsequent use include the full key
// entropy derived from the KDC-generated session key", RFC 4120 section 3.2.6.
func TestASubkeyRestsOnTheSessionKeyToo(t *testing.T) {
	clients := newKey(t, testEtype)
	subkey := func(session types.EncryptionKey, seed uint64) (key messageKey) {
		t.Run("", func(t *testing.T) {
			cryptotest.SetGlobalRandom(t, seed)
			x := exchange{ticket: &ticket{key: session}, auth: &authenticator{subKey: clients}}
			require.NoError(t, x.assertSubkey())
			key = x.messageKey()
		})
		return key
	}
	one, another := newKey(t, testEtype), newKey(t, testEtype)
	first := subkey(one, 1)
	require.Equal(t, first, subkey(one, 1), "the random numbers are the same")
	require.NotEqual(t, first, subkey(another, 1))
	require.NotEqual(t, first, subkey(one, 2))
}

// RFC 9110 section 11.6.1 lets a 401 offer several schemes, and another middleware may already
// have added its own.
func TestLeavesOtherChallengesInPlace(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	send := protectedApp(t, Config{KeytabLookup: kdc.lookup})
	ctx := send("", func(ctx *fasthttp.RequestCtx) {
		ctx.Response.Header.Add(fiber.HeaderWWWAuthenticate, `Basic realm="files"`)
	})
	var challenges []string
	for _, challenge := range ctx.Response.Header.PeekAll(fiber.HeaderWWWAuthenticate) {
		challenges = append(challenges, string(challenge))
	}
	require.Equal(t, []string{`Basic realm="files"`, spnegoBareChallenge}, challenges)
}

// The memory for clients and tickets is bounded: at least the limit, and at most twice that.
// Entries in use stay, however many others come and go, and a taken entry is gone.
func TestRecentRemembersTheLatest(t *testing.T) {
	const limit = 10
	r := recent[int, string]{limit: limit}
	r.put(-1, "in use")
	for i := range 10 * limit {
		r.put(i, "old")
		r.put(i, "new")
		require.LessOrEqual(t, len(r.newer)+len(r.older), 2*limit)
		value, ok := r.get(-1)
		require.True(t, ok, "as of %d", i)
		require.Equal(t, "in use", value)
	}
	_, ok := r.get(8*limit - 1)
	require.False(t, ok)
	for i := 9*limit + 1; i < 10*limit; i++ {
		value, ok := r.take(i)
		require.True(t, ok, "%d is among the latest", i)
		require.Equal(t, "new", value)
		_, ok = r.take(i)
		require.False(t, ok, "nor may an older one come to light")
	}
	atOnce(8, func(key int) { // for the race detector
		for ; key < 8000; key += 8 {
			r.put(key, "")
			r.get(key)
			r.take(key)
		}
	})
}
