package spnego

import (
	"bytes"
	"encoding/asn1"
	"encoding/binary"
	"math"
	"time"

	"golang.org/x/crypto/cryptobyte"
	cryptoasn1 "golang.org/x/crypto/cryptobyte/asn1"
)

// der reads DER and remembers whether any of it was malformed, so that a message can be read
// field by field and checked once at the end.
//
// Unknown elements at the end of a sequence are ignored. RFC 4120 section 1.5.1 forbids
// declining a request because of a field that someone has added.
type der struct {
	rest cryptobyte.String
	// bad is nil for an optional field that is missing.
	bad *bool
}

func newDER(b []byte) der { return der{rest: b, bad: new(bool)} }

func contextTag(n uint8) cryptoasn1.Tag { return cryptoasn1.Tag(n).ContextSpecific().Constructed() }

func applicationTag(n uint8) cryptoasn1.Tag { return cryptoasn1.Tag(0x40 | n).Constructed() }

func (d der) check(ok bool) {
	if !ok && d.bad != nil {
		*d.bad = true
	}
}

// next consumes one element and returns its contents.
func (d *der) next(tag cryptoasn1.Tag) der {
	contents := der{bad: d.bad}
	d.check(d.rest.ReadASN1(&contents.rest, tag))
	return contents
}

// more reports whether a list has another element. It returns false once the list is
// malformed.
func (d *der) more() bool { return !d.rest.Empty() && !*d.bad }

// field consumes field n of a sequence. Kerberos and SPNEGO tag all their fields.
func (d *der) field(n uint8) der { return d.next(contextTag(n)) }

// optional is field for one that the sender may leave out. Its content is then zero.
func (d *der) optional(n uint8) der {
	if !d.rest.PeekASN1Tag(contextTag(n)) {
		return der{}
	}
	return d.field(n)
}

// added skips fields that someone has added after field n, the last one known. If a known
// field is among them, the message counts as malformed, because that field has not been read
// and may restrict the ticket.
func (d *der) added(n int) {
	for d.more() {
		var field asn1.RawValue
		rest, err := asn1.Unmarshal(d.rest, &field)
		d.check(err == nil && (field.Class != asn1.ClassContextSpecific || field.Tag > n))
		d.rest = rest
	}
}

// only returns the content of an element that must have nothing after it.
func (d der) only(tag cryptoasn1.Tag) der {
	contents := d.next(tag)
	d.check(d.rest.Empty())
	return contents
}

func (d der) sequence() der  { return d.only(cryptoasn1.SEQUENCE) }
func (d der) octets() []byte { return d.only(cryptoasn1.OCTET_STRING).rest }
func (d der) text() string   { return string(d.only(cryptoasn1.GeneralString).rest) }

func (d der) integer() (v int64) {
	d.check(d.rest.ReadASN1Int64WithTag(&v, cryptoasn1.INTEGER) && d.rest.Empty())
	return v
}

func (d der) enum() (v int) {
	d.check(d.rest.ReadASN1Enum(&v) && d.rest.Empty())
	return v
}

// word reads a 32-bit number as signed or unsigned, because implementations disagree on the
// unsigned fields.
func (d der) word() int32 {
	v := d.integer()
	d.check(v >= math.MinInt32 && v <= math.MaxUint32)
	return int32(v) //nolint:gosec // the wrap is the point
}

func (d der) flags() flagSet {
	var v asn1.BitString
	d.check(d.rest.ReadASN1BitString(&v) && d.rest.Empty())
	var first [4]byte
	copy(first[:], v.Bytes)
	return flagSet(binary.BigEndian.Uint32(first[:]))
}

// flagSet holds the KerberosFlags that have a meaning, RFC 4120 section 5.2.8.
type flagSet uint32

// has reports whether a flag is set. Flags are numbered from the highest bit.
func (f flagSet) has(flag int) bool { return f&(1<<31>>flag) != 0 }

// time reads a KerberosTime, which RFC 4120 section 5.2.3 requires to be in UTC.
func (d der) time() (v time.Time) {
	d.check(d.rest.ReadASN1GeneralizedTime(&v) && d.rest.Empty() && v.Location() == time.UTC)
	return v
}

// element builds a DER element from its contents, often elements themselves.
func element(tag cryptoasn1.Tag, contents ...[]byte) []byte {
	size := 0
	for _, part := range contents {
		size += len(part)
	}
	b := append(make([]byte, 0, size+6), byte(tag))
	if size < 0x80 {
		b = append(b, byte(size))
	} else {
		length := binary.BigEndian.AppendUint32(nil, uint32(size)) //nolint:gosec // made of parts already in memory
		length = bytes.TrimLeft(length, "\x00")
		b = append(append(b, 0x80|byte(len(length))), length...)
	}
	for _, part := range contents {
		b = append(b, part...)
	}
	return b
}

func generalString(s string) []byte { return element(cryptoasn1.GeneralString, []byte(s)) }

func kerberosTime(t time.Time) []byte {
	return element(cryptoasn1.GeneralizedTime, []byte(t.UTC().Format("20060102150405Z")))
}

// integer builds an INTEGER with as few octets as its sign allows.
func integer(v int64) []byte {
	b := binary.BigEndian.AppendUint64(nil, uint64(v)) //nolint:gosec // two's complement is what DER wants
	for len(b) > 1 && (b[0] == 0 && b[1] < 0x80 || b[0] == 0xFF && b[1] >= 0x80) {
		b = b[1:]
	}
	return element(cryptoasn1.INTEGER, b)
}
