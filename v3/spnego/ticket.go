package spnego

import (
	"fmt"
	"slices"
	"time"

	"github.com/jcmturner/gokrb5/v8/credentials"
	"github.com/jcmturner/gokrb5/v8/iana/errorcode"
	"github.com/jcmturner/gokrb5/v8/types"
)

// Ticket is the content of a request's Kerberos ticket, RFC 4120 section 5.3, without the key
// in it.
type Ticket struct {
	// Realm and Service are what the client says the ticket is for. Realm is also the realm of
	// the key that opened it. Service is not protected on the way, so it can be any name.
	Realm   string
	Service types.PrincipalName
	// ClientRealm and Client are whom the KDC issued the ticket to. In Active Directory this
	// name can mislead, as Config.RequirePAC explains.
	ClientRealm string
	Client      types.PrincipalName
	// AuthTime is when the client signed in with its KDC. The ticket is valid from StartTime
	// until EndTime and can be renewed until RenewTill, which is zero if it cannot be renewed.
	AuthTime  time.Time
	StartTime time.Time
	EndTime   time.Time
	RenewTill time.Time
	// Addresses are the addresses that the ticket can be used from. Empty means any.
	Addresses types.HostAddresses
	// AuthorizationData is part of the ticket, and AuthenticatorData is what the client sent
	// next to it. Neither has been verified, and a client can put anything into both,
	// including a PAC of its own. Use them only to take rights away and never to grant any,
	// RFC 4120 section 5.2.6. The verified PAC has already gone into the identity.
	AuthorizationData types.AuthorizationData
	AuthenticatorData types.AuthorizationData

	flags         flagSet
	transitedType int32
	transited     string
}

// HasFlag reports whether a flag is set, by its number in RFC 4120 section 5.3. gokrb5's
// package iana/flags has names for the numbers, such as flags.PostDated.
func (t Ticket) HasFlag(number int) bool {
	return number >= 0 && t.flags.has(number)
}

// Transited returns the realms between the client's and the service's that the ticket came
// through. It returns an error if the list cannot be decoded, which is possible even for one
// that the KDC has vouched for.
func (t Ticket) Transited() (realms []string, err error) {
	if t.transited == "" {
		return nil, nil
	}
	if t.transitedType != transitedDomainX500 {
		return nil, fmt.Errorf("the ticket's transited encoding is of type %d", t.transitedType)
	}
	if len(t.ClientRealm)+len(t.transited) > maxTransited {
		return nil, errTransitedEncoding
	}
	for realm, err := range transitedRealms(t.ClientRealm, t.Realm, t.transited) {
		if err != nil {
			return nil, err
		}
		realms = append(realms, realm)
	}
	return realms, nil
}

// permits applies the rules on who may come in, to a new client and to the client of a
// session.
func (a *acceptor) permits(client *credentials.Credentials) error {
	if a.cfg.AllowedRealms != nil && !slices.Contains(a.cfg.AllowedRealms, client.Domain()) {
		return refuse(errorcode.KRB_AP_PATH_NOT_ACCEPTED, "the client's realm %q is not in AllowedRealms", client.Domain())
	}
	if a.cfg.RequirePAC && client.GetADCredentials().EffectiveName == "" {
		return refuse(errorcode.KRB_ERR_GENERIC, "the ticket has no PAC that names an account, and RequirePAC is set")
	}
	return nil
}

// consult asks the application whether to accept a ticket that has passed all other checks.
func (a attempt) consult(x *exchange) error {
	if a.cfg.CheckTicket == nil {
		return nil
	}
	// Decrypted once more, because not all of it is cached. That also gives the application a
	// copy of its own.
	ring := keyring{keys: []types.EncryptionKey{x.ticket.serviceKey}, service: x.req.sname}
	t, err := ring.open(&x.req)
	if err != nil {
		return err
	}
	t.Service, t.AuthenticatorData = x.req.sname, x.auth.authData
	if err = a.cfg.CheckTicket(a.ctx, t.Ticket); err != nil {
		return fmt.Errorf("%w: %w", refuse(errorcode.KRB_ERR_GENERIC, "the application refuses the ticket"), foreign{err})
	}
	return nil
}
