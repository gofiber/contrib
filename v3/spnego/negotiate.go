package spnego

import (
	"bytes"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/jcmturner/gokrb5/v8/credentials"
	"github.com/jcmturner/gokrb5/v8/iana/errorcode"
	"github.com/jcmturner/gokrb5/v8/messages"
	cryptoasn1 "golang.org/x/crypto/cryptobyte/asn1"
)

// negotiateScheme is the name of the authentication scheme. By itself it is the challenge that
// opens a negotiation, RFC 4559 section 4.1.
const negotiateScheme = "Negotiate"

const (
	// maxMechList limits the mechanism list that is remembered for a client between two
	// requests. Real lists are less than a tenth of this.
	maxMechList = 1024
	// maxPending is the minimum number of openings to remember.
	maxPending = 2048
	// pendingTimeout is how long a client has to send its next request.
	pendingTimeout = time.Minute
)

var (
	errTwoCredentials = errors.New("the request carries more than one Authorization field")
	errRejected       = errors.New("the client has rejected the negotiation")
	errMissingMIC     = errors.New("the client left out the mechListMIC it was asked for")
	errForgotten      = errors.New("the token continues a negotiation that this server does not remember")
	errNotKerberos    = errors.New("the mechanism token is not a Kerberos one")
	errNTLM           = errors.New("the token is NTLM, which is not supported: the client could not get a Kerberos ticket")
	errNoSPNEGO       = errors.New("the token is Kerberos without SPNEGO, and StrictCompliance is set")
	errUnreadable     = errors.New("the token does not decode as SPNEGO or Kerberos")
)

// negState is the state of a negotiation, RFC 4178 section 4.2.2.
type negState uint8

const (
	negAcceptCompleted negState = iota
	negAcceptIncomplete
	negReject
	negRequestMIC
)

// negInit is a client's first token, RFC 4178 section 4.2.1.
type negInit struct {
	// mechList is the DER of the MechTypeList, which is what the MICs cover.
	mechList []byte
	// mech is the first Kerberos mechanism on the list, or "".
	mech mechanism
	// preferred is set if mech comes first on the list.
	preferred bool
	token     []byte
	mic       []byte
}

func (d der) negInit() (init negInit) {
	seq := d.sequence()
	mechTypes := seq.field(0)
	init.mechList = mechTypes.rest
	first := true
	for list := mechTypes.sequence(); list.more(); first = false {
		mech := kerberosMechanism(list.next(cryptoasn1.OBJECT_IDENTIFIER).rest)
		if init.mech == "" && mech != "" {
			init.mech, init.preferred = mech, first
		}
	}
	seq.optional(1) // reqFlags, which an acceptor MUST ignore
	init.token = seq.optional(2).octets()
	init.mic = seq.optional(3).octets()
	return init
}

// negResp is a client's later token, RFC 4178 section 4.2.2.
type negResp struct {
	// rejected is the only state that a client can set. The other states and the mechanism are
	// for the server to decide.
	rejected bool
	token    []byte
	mic      []byte
}

func (d der) negResp() (resp negResp) {
	seq := d.sequence()
	resp.rejected = seq.optional(0).enum() == int(negReject)
	seq.optional(1)
	resp.token = seq.optional(2).octets()
	resp.mic = seq.optional(3).octets()
	return resp
}

// krb5Token is a decoded KRB5 context token, RFC 4121 section 4.1.
type krb5Token struct {
	mech    mechanism
	id      tokenID
	message []byte
}

func parseKRB5Token(b []byte) (token krb5Token, ok bool) {
	d := newDER(b)
	framed := d.only(applicationTag(0))
	token.mech = kerberosMechanism(framed.next(cryptoasn1.OBJECT_IDENTIFIER).rest)
	d.check(token.mech != "" && framed.rest.ReadUint16((*uint16)(&token.id)))
	token.message = framed.rest
	return token, !*d.bad
}

// answer is the reply to a client.
type answer struct {
	// raw is set for a client that sent Kerberos without SPNEGO around it and expects the
	// reply in the same form.
	raw   bool
	state negState
	// mech is only sent in the first answer.
	mech  mechanism
	token []byte
	mic   []byte
}

// header returns the answer as a WWW-Authenticate value. A success without a token has none.
func (r answer) header() string {
	token := r.token
	if !r.raw {
		token = r.negTokenResp()
	}
	switch {
	case len(token) > 0:
		return negotiateScheme + " " + base64.StdEncoding.EncodeToString(token)
	case r.state == negAcceptCompleted:
		return ""
	default:
		return negotiateScheme
	}
}

func (r answer) negTokenResp() []byte {
	var mech, token, mic []byte
	if r.mech != "" {
		mech = element(contextTag(1), element(cryptoasn1.OBJECT_IDENTIFIER, []byte(r.mech)))
	}
	if r.token != nil {
		token = element(contextTag(2), element(cryptoasn1.OCTET_STRING, r.token))
	}
	if r.mic != nil {
		mic = element(contextTag(3), element(cryptoasn1.OCTET_STRING, r.mic))
	}
	state := element(contextTag(0), element(cryptoasn1.ENUM, []byte{byte(r.state)}))
	return element(contextTag(1), element(cryptoasn1.SEQUENCE, state, mech, token, mic))
}

// verdict is the result of validating a request's credentials.
type verdict struct {
	// identity is the client. It is nil unless the client has proved who it is and may come
	// in.
	identity *credentials.Credentials
	// header is the WWW-Authenticate value to answer with, or "".
	header string
	// reason is why credentials were refused. It is nil if there were none, or if nothing has
	// been wrong with them so far.
	reason error
	// refused is set once the exchange is over. Otherwise the client may continue, even after
	// a token that could not be used.
	refused bool
	// forbidden is set as well for a client that has proved who it is. For the negotiation
	// that counts as a success.
	forbidden bool
	// resumed is set if the client is in by its session, and not by credentials.
	resumed bool
}

// refusal ends an exchange. A client that waits for a Kerberos token gets one. For the others
// the state is enough, RFC 4178.
func refusal(reply answer, reason error, token []byte) verdict {
	reply.state, reply.token, reply.mic = negReject, token, nil
	if token == nil {
		reply.mech = ""
	}
	return verdict{header: reply.header(), reason: reason, refused: true}
}

// unreadable makes a client start over whose token belongs to no exchange. The answer names no
// mechanism, because RFC 4178 section 4.2.2 has it name one that the client offered, and
// Windows rejects any other as invalid.
func unreadable(reason error) verdict {
	return verdict{header: negotiateScheme, reason: reason}
}

// negotiateToken returns the token in an Authorization field. The scheme can be in either case
// and is followed by one or more spaces, RFC 9110 section 11.4. The token is in a list that
// can have empty elements, RFC 4559 section 4.2.
func negotiateToken(field string) string {
	const size = len(negotiateScheme)
	if len(field) <= size || field[size] != ' ' || !strings.EqualFold(field[:size], negotiateScheme) {
		return ""
	}
	return strings.Trim(field[size:], " \t,")
}

// credentials returns the token of a request, or "". RFC 9110 section 11.6.2 allows one
// Authorization field. With several there is no telling which one another reader has used, so
// they are refused, as in Fiber's basicauth.
//
// The value comes from the context, which may be the application's own. It is looked up by the
// name that the client wrote, because fasthttp finds no other spelling if the application sets
// DisableHeaderNormalizing.
func (a attempt) credentials() (string, error) {
	token, fields := negotiateToken(a.ctx.Get(fiber.HeaderAuthorization)), 0
	for name, value := range a.ctx.RequestCtx().Request.Header.All() {
		if !bytes.EqualFold(name, []byte(fiber.HeaderAuthorization)) {
			continue
		}
		fields++
		switch {
		case token != "":
		case fields == 1:
			token = negotiateToken(a.ctx.Get(string(name)))
		default:
			token = negotiateToken(string(value))
		}
	}
	if fields > 1 && token != "" {
		return "", errTwoCredentials
	}
	return token, nil
}

// judge validates the credentials of a request.
func (a attempt) judge() (verdict, *fault) {
	encoded, err := a.credentials()
	if err != nil {
		return refusal(answer{}, err, nil), nil
	}
	if encoded == "" {
		return verdict{header: negotiateScheme}, nil
	}
	token, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return unreadable(fmt.Errorf("the token does not decode: %w", err)), nil
	}

	d := newDER(token)
	if d.rest.PeekASN1Tag(contextTag(1)) {
		if resp := d.only(contextTag(1)).negResp(); !*d.bad {
			return a.followUp(resp)
		}
		return unreadable(errUnreadable), nil
	}
	if _, ok := parseKRB5Token(token); ok {
		if a.cfg.StrictCompliance {
			return a.spend(token, unreadable(errNoSPNEGO))
		}
		return a.establish(opening{}, token, nil, answer{raw: true})
	}
	if bytes.HasPrefix(token, []byte("NTLMSSP\x00")) {
		return unreadable(errNTLM), nil
	}
	framed := d.only(applicationTag(0))
	mech := framed.next(cryptoasn1.OBJECT_IDENTIFIER).rest
	init := framed.only(contextTag(0)).negInit()
	if *d.bad || mechanism(mech) != mechSPNEGO {
		return unreadable(errUnreadable), nil
	}
	return a.begin(init)
}

// begin handles a client's first token. It uses the first mechanism on the client's list that
// this service has, RFC 4178 section 3.1.
func (a attempt) begin(init negInit) (verdict, *fault) {
	if init.mech == "" {
		return a.spend(init.token, refusal(answer{}, fmt.Errorf("the client offers no Kerberos, only %s", spellOut(init.mechList)), nil))
	}
	reply := answer{mech: init.mech}
	o := opening{mechList: init.mechList, micRequired: !init.preferred}
	if init.preferred && len(init.token) > 0 {
		return a.establish(o, init.token, init.mic, reply)
	}
	reply.state = negAcceptIncomplete
	if o.micRequired {
		reply.state = negRequestMIC
	}
	next := verdict{header: reply.header()}
	if err := a.remember(o); err != nil {
		next = refusal(answer{}, err, nil)
	}
	return a.spend(init.token, next)
}

// spellOut formats a mechanism list for the log and shortens a long one.
func spellOut(mechList []byte) string {
	const maxMechs, maxSize = 8, 64
	var text []string
	for list := newDER(mechList).sequence(); list.more(); {
		mech := list.next(cryptoasn1.OBJECT_IDENTIFIER).rest
		var oid x509.OID
		switch {
		case len(text) == maxMechs:
			return strings.Join(append(text, "…"), ", ")
		case len(mech) > maxSize:
			text = append(text, fmt.Sprintf("one of %d bytes", len(mech)))
		case oid.UnmarshalBinary(mech) != nil:
			text = append(text, "an unreadable one")
		default:
			text = append(text, oid.String())
		}
	}
	if text == nil {
		return "nothing"
	}
	return strings.Join(text, ", ")
}

// followUp handles a client's later tokens.
func (a attempt) followUp(resp negResp) (verdict, *fault) {
	conn := a.connection()
	if resp.rejected { // which "terminates the negotiation"
		a.openings.take(conn)
		a.unsigned.take(conn)
		return a.spend(resp.token, verdict{header: negotiateScheme, reason: errRejected, refused: true})
	}
	if len(resp.token) == 0 {
		if a.lost != nil {
			return verdict{}, a.lost
		}
		if client, ok := a.unsigned.take(conn); ok && !a.now.After(client.expires) {
			return a.finish(client, resp.mic)
		}
	}
	o, ok := a.openings.take(conn)
	if !ok || a.now.After(o.expires) {
		return a.spend(resp.token, refusal(answer{}, errForgotten, nil))
	}
	return a.establish(o, resp.token, resp.mic, answer{})
}

// spend ignores what is around a token and marks the authenticator in it as used, because
// anybody who has seen the token can wrap it differently.
func (a attempt) spend(token []byte, v verdict) (verdict, *fault) {
	if krb5, ok := parseKRB5Token(token); ok && krb5.id == tokenAPReq {
		_, err := a.accept(krb5.message)
		if failure, ok := errors.AsType[*fault](err); ok {
			return verdict{}, failure
		}
	}
	return v, nil
}

// finish accepts a client that only had to send its MIC.
func (a attempt) finish(client unsigned, mic []byte) (verdict, *fault) {
	x := client.exchange
	err := verifyMIC(x.messageKey(), client.mechList, mic)
	if err == nil {
		// The ticket may have come over another channel than this request.
		err = a.checkChannel(x.channel)
	}
	if err == nil {
		err = a.checkValidity(x)
	}
	if err == nil {
		// The key may have been replaced since then, for example because it was stolen.
		err = a.checkKey(x)
	}
	if failure, ok := errors.AsType[*fault](err); ok {
		return verdict{}, failure
	}
	if err != nil {
		return refusal(answer{}, err, a.explain(x, client.mech, err)), nil
	}
	return a.admit(x, ""), nil
}

// admit applies the rules on who may come in, once the negotiation has succeeded. RFC 4120
// section 3.2.3 treats this "authorization decision" separately. The client learns the result
// from HTTP, RFC 9110 section 11.4.
func (a attempt) admit(x *exchange, header string) verdict {
	identity := x.ticket.identity(a.now)
	err := a.permits(identity)
	if err == nil {
		err = a.consult(x)
	}
	if err != nil {
		return verdict{header: header, reason: err, refused: true, forbidden: true}
	}
	return verdict{identity: identity, header: header}
}

// establish validates a mechanism token and exchanges the MICs that protect the choice of
// Kerberos, RFC 4178 section 5.
func (a attempt) establish(o opening, token, mic []byte, reply answer) (verdict, *fault) {
	krb5, ok := parseKRB5Token(token)
	if !ok {
		return refusal(reply, errNotKerberos, nil), nil
	}
	if krb5.id != tokenAPReq {
		return a.askAgain(o, krb5, reply), nil
	}
	x, err := a.accept(krb5.message)
	if failure, ok := errors.AsType[*fault](err); ok {
		if !a.cfg.StrictCompliance {
			return verdict{}, failure
		}
		return refusal(reply, nil, a.krbError(x, krb5.mech, errorcode.KRB_ERR_GENERIC, "the service has failed")), failure
	}
	if err != nil {
		return refusal(reply, err, a.explain(x, krb5.mech, err)), nil
	}

	// Without integrity protection there are no MICs.
	owed := o.micRequired && mic == nil && x.gssFlags&gssInteg != 0
	switch {
	case mic != nil:
		err = verifyMIC(x.messageKey(), o.mechList, mic)
	case owed && x.mutual():
		// The client will send the MIC in a request of its own, which has no other proof in
		// it.
		err = x.assertSubkey()
	case owed:
		// The client has nothing left to send, so the MIC is missing.
		err = errMissingMIC
	}
	if err != nil {
		return refusal(reply, err, a.explain(x, krb5.mech, err)), nil
	}
	if x.mutual() {
		message, err := a.apRep(x)
		if err != nil {
			return verdict{}, &fault{kind: ErrSPNEGOHandlerFailed, cause: err}
		}
		reply.token = frameToken(krb5.mech, tokenAPRep, message)
	}
	if mic != nil || owed {
		if reply.mic, err = signMIC(x.messageKey(), x.seqNumber, o.mechList); err != nil {
			return refusal(reply, err, nil), nil
		}
	}
	if owed {
		a.unsigned.put(a.connection(), unsigned{opening: o.keep(a.now), exchange: a.keep(x), mech: krb5.mech})
		reply.state = negAcceptIncomplete
		return verdict{header: reply.header()}, nil
	}
	reply.state = negAcceptCompleted
	return a.admit(x, reply.header()), nil
}

// askAgain answers a KRB5 token of an unknown type. RFC 4121 section 4.1 has the client get a
// KRB_ERROR and another try. What has been agreed about the mechanisms still holds.
func (a attempt) askAgain(o opening, krb5 krb5Token, reply answer) verdict {
	if err := a.remember(o); err != nil {
		return refusal(reply, err, nil)
	}
	reply.state, reply.token = negAcceptIncomplete, a.krbError(&exchange{}, krb5.mech, errorcode.KRB_AP_ERR_MSG_TYPE, "")
	return verdict{
		header: reply.header(),
		reason: refuse(errorcode.KRB_AP_ERR_MSG_TYPE, "the Kerberos token is of type %#04x", uint16(krb5.id)),
	}
}

// explain returns the KRB_ERROR token for a refusal, or nil if the client does not wait for
// one. A client that did not ask for mutual authentication has finished its side and may fail
// on such a token, as Chromium does. RFC 4120 section 5.5.3 makes no exception for it.
func (a attempt) explain(x *exchange, mech mechanism, reason error) []byte {
	if krbErr, ok := errors.AsType[messages.KRBError](reason); ok && (x.mutual() || a.cfg.StrictCompliance) {
		return a.krbError(x, mech, krbErr.ErrorCode, krbErr.EText)
	}
	return nil
}

// connection identifies a client by fasthttp's number for the connection and by the client's
// address, which a middleware may have taken from a proxy.
//
// An adaptor gives every request a new number and does not count the requests of a connection,
// so there only the address is used. If another middleware has removed the port from it, all
// clients on a host look the same.
type connection struct {
	id   uint64
	peer netip.AddrPort
}

func (a attempt) connection() (c connection) {
	ctx := a.ctx.RequestCtx()
	if peer, ok := ctx.RemoteAddr().(*net.TCPAddr); ok {
		c.peer = peer.AddrPort()
	}
	if ctx.ConnRequestNum() > 0 || c.peer.Port() == 0 {
		c.id = ctx.ConnID()
	}
	return c
}

// opening is what has to be remembered from a client's first token.
type opening struct {
	// mechList is what the MICs cover.
	mechList []byte
	// micRequired is set if Kerberos was not the client's first choice.
	micRequired bool
	expires     time.Time
}

// keep returns a copy of an opening to remember, without references to the request.
func (o opening) keep(now time.Time) opening {
	o.mechList = bytes.Clone(o.mechList)
	o.expires = now.Add(pendingTimeout)
	return o
}

// remember stores an opening for the client's next request, unless it is too large.
func (a attempt) remember(o opening) error {
	if len(o.mechList) > maxMechList {
		return fmt.Errorf("the client's mechanism list takes %d bytes", len(o.mechList))
	}
	a.openings.put(a.connection(), o.keep(a.now))
	return nil
}

// unsigned is a client whose ticket has been accepted and whose MIC has yet to come. A proxy
// may put several clients on one connection, so the MIC itself has to show which client it is
// from. It is made with a subkey of this exchange, which only the holder of the session key
// has been told.
type unsigned struct {
	opening
	// exchange includes the client's channel, because the MIC has to come over that one as
	// well.
	exchange *exchange
	mech     mechanism
}
