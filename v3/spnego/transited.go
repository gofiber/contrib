package spnego

import (
	"errors"
	"iter"
	"slices"
	"strings"
)

const (
	// transitedDomainX500 is DOMAIN-X500-COMPRESS, the only encoding registered.
	transitedDomainX500 = 1
	// maxTransited limits the client's realm and the transited field together, in bytes. MIT's
	// KDC writes at most 500 for the field.
	maxTransited = 1024
)

var errTransitedEncoding = errors.New("the transited field does not decode")

// vetTransited returns the first realm in a ticket's transited field that should not be there.
// It returns "" if each one lies between the client's realm and this one in the hierarchy of
// their names, or is listed in extra. RFC 4120 section 2.7 leaves this check to the service if
// the KDC has not done it.
func vetTransited(client, server, encoded string, extra []string) (string, error) {
	if len(client)+len(encoded) > maxTransited {
		return "", errTransitedEncoding
	}
	expected := hierarchy(client, server)
	for realm, err := range transitedRealms(client, server, encoded) {
		if err != nil {
			return "", err
		}
		if !slices.Contains(expected, realm) && !slices.Contains(extra, realm) {
			return realm, nil
		}
	}
	return "", nil
}

// reservedOnPath returns the first well-known realm that a transited field names, or "".
// Completing an abbreviated name never makes it a well-known one, so the rest of the field
// need not be readable or short.
func reservedOnPath(encoded string) string {
	for more := true; more; {
		var realm string
		if realm, encoded, more, _ = nextTransited(encoded, ""); reservedRealm(realm) { //nolint:errcheck // that much is certain
			return realm
		}
	}
	return ""
}

// transitedRealms decodes the transited field, RFC 4120 section 3.3.3.2. An empty name stands
// for every realm between its neighbours. The neighbour before the first name is the client's
// realm, and the one after the last is the server's.
//
// It yields one realm at a time because names abbreviate each other. Written out, the field
// can grow to the square of its length, and the first bad realm ends the loop.
func transitedRealms(client, server, encoded string) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		encoded := strings.TrimSuffix(encoded, "\x00") // MIT has sent C strings
		neighbour, previous, gap := client, "", false
		fill := func(next string) bool {
			if !gap {
				return true
			}
			if formOf(neighbour) == other || formOf(next) == other {
				yield("", errTransitedEncoding)
				return false
			}
			for _, realm := range hierarchy(neighbour, next) {
				if realm != neighbour && realm != next && !yield(realm, nil) {
					return false
				}
			}
			return true
		}
		for more := encoded != ""; more; {
			var realm string
			var err error
			if realm, encoded, more, err = nextTransited(encoded, previous); err != nil {
				yield("", err)
				return
			}
			if realm == "" {
				gap = true
				continue
			}
			if !fill(realm) || !yield(realm, nil) {
				return
			}
			neighbour, previous, gap = realm, realm, false
		}
		fill(server)
	}
}

// nextTransited reads one name. A "\" quotes the next character, and a space separates a "/"
// from the name before it. A name that ends in "." or begins with "/" is completed by the
// previous one.
func nextTransited(encoded, previous string) (realm, rest string, more bool, err error) {
	unspaced, inFront := strings.TrimPrefix(encoded, " "), false
	var b strings.Builder
	i := 0
	for ; i < len(unspaced) && unspaced[i] != ','; i++ {
		inFront = unspaced[i] == '.'
		if unspaced[i] == '\\' {
			if i++; i == len(unspaced) {
				err = errTransitedEncoding
				break
			}
		}
		b.WriteByte(unspaced[i])
	}
	realm = b.String()
	switch {
	case inFront && previous == "":
		err = errTransitedEncoding
	case inFront:
		realm += previous
	case strings.HasPrefix(encoded, "/"):
		realm = previous + realm
	}
	_, rest, more = strings.Cut(unspaced[i:], ",")
	return realm, rest, more, err
}

// hierarchy lists the realms from one to another, including both. The path goes up to the
// nearest shared parent, or to the top if there is none, and down again.
func hierarchy(from, to string) []string {
	var up, down []string
	fromForm, toForm := formOf(from), formOf(to)
	for from != to {
		// Names get shorter towards the top, so the longer one is not shared.
		if len(from) >= len(to) {
			up, from = append(up, from), parent(from, fromForm)
		} else {
			down, to = append(down, to), parent(to, toForm)
		}
	}
	if from != "" {
		up = append(up, from)
	}
	return append(up, down...)
}

// parent is the realm above another, "" at the top.
func parent(realm string, form form) string {
	switch form {
	case domain:
		_, realm, _ = strings.Cut(realm, ".")
		return realm
	case x500:
		return realm[:max(strings.LastIndexByte(realm, '/'), 0)]
	default:
		return ""
	}
}

// The forms of a realm name, RFC 4120 section 6.1. Only the first two are hierarchical.
type form int

const (
	domain form = iota // CORP.EXAMPLE.ORG
	x500               // C=US/O=EXAMPLE, or /US/EXAMPLE
	other              // PREFIX:anything
)

func formOf(realm string) form {
	switch i := strings.IndexAny(realm, ":/="); {
	case i < 0:
		return domain
	case realm[i] == ':':
		return other
	default:
		return x500
	}
}
