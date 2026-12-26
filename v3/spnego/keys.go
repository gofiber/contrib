package spnego

import (
	"errors"
	"slices"
	"strings"
	"sync"

	"github.com/jcmturner/gokrb5/v8/iana/errorcode"
	"github.com/jcmturner/gokrb5/v8/iana/keyusage"
	"github.com/jcmturner/gokrb5/v8/keytab"
	"github.com/jcmturner/gokrb5/v8/types"
)

// UserToUserKey is the session key of one of the service's own ticket-granting tickets, for
// Config.UserToUserKeys.
type UserToUserKey struct {
	// Realm is the last part of that ticket's name, krbtgt/REALM. The key only opens tickets
	// from this realm.
	Realm string
	Key   types.EncryptionKey
}

// keyring holds the keys that may open a ticket.
type keyring struct {
	// keys are those that match the ticket's realm, version and encryption type. The key for
	// the service that the ticket names comes first. Otherwise the name makes no difference:
	// it is not protected, and RFC 6806 section 6 forbids distinguishing between the names of
	// a service.
	keys []types.EncryptionKey
	// named is set if there is a key for that service, outdated if there is one of another
	// version, and foreign if a key was left out because it is not for HTTP.
	named, outdated, foreign bool
	// service is the service that the ticket has to be for. The application sets it, or else
	// it is the one that the ticket names.
	service types.PrincipalName
}

// sessionKeys returns a function that asks the application for its user-to-user keys at most
// once per request, because it may have to fetch them.
func (a attempt) sessionKeys(x *exchange) ([]UserToUserKey, error) {
	if a.cfg.UserToUserKeys == nil {
		return nil, nil
	}
	if x.sessionKeys == nil {
		x.sessionKeys = sync.OnceValues(a.cfg.UserToUserKeys)
	}
	return x.sessionKeys()
}

// keysFor returns the keys that may open a ticket: those in the keytab, or the session keys
// for user-to-user authentication. The flag that says which is not protected, so keys of one
// kind are never tried for the other. If only is set, no other key is returned.
func (a attempt) keysFor(x *exchange, only *types.EncryptionKey, room []types.EncryptionKey) (keyring, error) {
	req, ring := &x.req, keyring{keys: room[:0]}
	if !req.useSessionKey {
		if a.keytab == nil {
			return ring, refuse(errorcode.KRB_AP_ERR_USER_TO_USER_REQUIRED, "the service has no keytab, and takes tickets for user-to-user authentication only")
		}
		return a.findKeys(req, only, room), nil
	}
	held, err := a.sessionKeys(x)
	if err != nil {
		return ring, &fault{kind: ErrUserToUserKeysFailed, cause: err}
	}
	for _, own := range held { // session keys have no version, RFC 4120 section 5.2.9
		if own.Realm == req.realm && own.Key.KeyType == req.ticket.etype && (only == nil || sameKey(own.Key, *only)) {
			ring.keys = append(ring.keys, own.Key)
		}
	}
	if len(ring.keys) == 0 {
		return ring, refuse(errorcode.KRB_AP_ERR_NO_TGT, "UserToUserKeys has no key for the realm %s with encryption type %d",
			quoteForLog([]byte(req.realm)), req.ticket.etype)
	}
	return ring, nil
}

// checkKey checks that the key which opened a ticket is still there.
func (a attempt) checkKey(x *exchange) error {
	ring, err := a.keysFor(x, &x.ticket.serviceKey, nil)
	if err == nil && len(ring.keys) == 0 {
		err = refuse(errorcode.KRB_AP_ERR_NOKEY, "the key of the ticket is no longer in the keytab")
	}
	return err
}

// findKeys collects the matching keys of the keytab in room.
func (a attempt) findKeys(req *apReq, only *types.EncryptionKey, room []types.EncryptionKey) keyring {
	ring := keyring{keys: room[:0], service: req.sname}
	if a.principal != nil {
		ring.service = *a.principal
	}
	httpOnly := a.cfg.KeytabPrincipal == "" && (a.cfg.StrictCompliance || servesHTTP(a.keytab))
	for i := range a.keytab.Entries {
		if only != nil && len(ring.keys) > 0 {
			break
		}
		entry := &a.keytab.Entries[i]
		if entry.Key.KeyType != req.ticket.etype || len(entry.Key.KeyValue) == 0 || entry.Principal.Realm != req.realm ||
			only != nil && !sameKey(entry.Key, *only) {
			continue
		}
		named, fits := slices.Equal(entry.Principal.Components, ring.service.NameString), fitsVersion(entry.KVNO, req.ticket.kvno)
		ring.outdated = ring.outdated || named && !fits
		switch {
		case !fits, !named && a.principal != nil:
		case httpOnly && !isHTTPService(entry.Principal.Components):
			ring.foreign = ring.foreign || named
		case named && !ring.named:
			ring.named = true
			ring.keys = slices.Insert(ring.keys, 0, entry.Key)
		default:
			ring.keys = append(ring.keys, entry.Key)
		}
	}
	return ring
}

// ownName returns the name of this service, for an error about a request that does not say it.
// The name comes from the keytab or else from the application, and is empty if neither has it.
func (a attempt) ownName(x *exchange) (realm string, name types.PrincipalName) {
	if a.keytab != nil {
		anything := a.cfg.KeytabPrincipal == "*" && !servesHTTP(a.keytab)
		for i := range a.keytab.Entries {
			principal := &a.keytab.Entries[i].Principal
			own := anything || isHTTPService(principal.Components)
			if a.principal != nil {
				own = slices.Equal(principal.Components, a.principal.NameString)
			}
			if own {
				return principal.Realm, types.PrincipalName{NameType: principal.NameType, NameString: principal.Components}
			}
		}
	}
	if a.principal != nil {
		name = *a.principal
	}
	if held, err := a.sessionKeys(x); err == nil && len(held) > 0 {
		realm = held[0].Realm
	}
	return realm, name
}

// fitsVersion reports whether a key can have the version that a ticket names. A ticket need
// not name one. A keytab may hold only the low 8 bits of a version, or 0 if whoever made it
// did not know the version.
func fitsVersion(held, wanted uint32) bool {
	return held == wanted || held == wanted&0xFF || held == 0 || wanted == 0
}

// isHTTPService reports whether a principal has the form that RFC 4559 section 4.1 gives for
// an HTTP server.
func isHTTPService(components []string) bool {
	return len(components) > 1 && strings.EqualFold(components[0], "HTTP")
}

// servesHTTP reports whether a keytab has a key for an HTTP service.
func servesHTTP(kt *keytab.Keytab) bool {
	for i := range kt.Entries {
		if isHTTPService(kt.Entries[i].Principal.Components) {
			return true
		}
	}
	return false
}

// open decrypts a ticket with the first key that fits.
func (r keyring) open(req *apReq) (t ticket, err error) {
	// The services of one account have the same key and are next to each other in a keytab.
	// Comparing a key with all others would take longer than trying it twice.
	const near = 100
	var unusable error
	for i, key := range r.keys {
		if slices.ContainsFunc(r.keys[max(0, i-near):i], func(tried types.EncryptionKey) bool { return sameKey(tried, key) }) {
			continue
		}
		plaintext, err := unseal(key, keyusage.KDC_REP_TICKET, req.ticket.cipher)
		switch {
		case err == nil:
			t, err = parseTicketPart(plaintext)
			t.Realm, t.serviceKey = req.realm, key
			return t, err
		case !errors.Is(err, errIntegrity):
			unusable = err
		}
	}
	if unusable != nil {
		return t, refuse(errorcode.KRB_ERR_GENERIC, "the service key is unusable: %v", unusable)
	}
	return t, r.missing(req)
}

// missing explains why no key opens a ticket. RFC 4120 section 3.2.3 has a code for each
// reason.
func (r keyring) missing(req *apReq) error {
	if req.useSessionKey {
		return refuse(errorcode.KRB_AP_ERR_BAD_INTEGRITY, "no key of UserToUserKeys opens the ticket; is it for an earlier ticket-granting ticket?")
	}
	if r.named {
		return refuse(errorcode.KRB_AP_ERR_BAD_INTEGRITY, "the service key does not open the ticket; is the keytab out of date?")
	}
	code, others := errorcode.KRB_AP_ERR_NOKEY, ""
	if r.outdated {
		code = errorcode.KRB_AP_ERR_BADKEYVER
	}
	switch {
	case r.foreign:
		others = " that is an HTTP service's: see KeytabPrincipal"
	case len(r.keys) > 0:
		others = ", and no other that opens the ticket"
	}
	return refuse(code, "the keytab has no key for %s with version %d and encryption type %d%s",
		quoteForLog([]byte(r.service.PrincipalNameString()+"@"+req.realm)), req.ticket.kvno, req.ticket.etype, others)
}
