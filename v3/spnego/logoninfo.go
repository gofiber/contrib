package spnego

import (
	"encoding/binary"
	"encoding/hex"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/jcmturner/gokrb5/v8/credentials"
)

// logonInfoHead is the start of a PAC's logon information: the headers of MS-RPCE section
// 2.2.6, a pointer, and the fixed-size part of KERB_VALIDATION_INFO, MS-PAC section 2.5. The
// data that the non-zero pointers refer to follows in the same order.
type logonInfoHead struct {
	Header                       [4]byte // version, byte order, the header's size
	_                            [12]byte
	Info                         uint32
	LogOnTime, LogOffTime        uint64
	_                            uint64 // KickOffTime
	PasswordLastSet              uint64
	_                            [2]uint64 // PasswordCanChange, PasswordMustChange
	EffectiveName, FullName      rpcUnicodeString
	Unread                       [4]rpcUnicodeString // LogonScript, ProfilePath, HomeDirectory, HomeDirectoryDrive
	_                            uint32              // LogonCount, BadPasswordCount
	UserID, PrimaryGroupID       uint32
	_                            uint32 // GroupCount
	GroupIDs                     uint32
	_                            [5]uint32 // UserFlags, UserSessionKey
	LogonServer, LogonDomainName rpcUnicodeString
	LogonDomainID                uint32
	_                            [11]uint32 // Reserved1 to SidCount
	ExtraSIDs                    uint32
	ResourceGroupDomainSID       uint32
	_                            uint32 // ResourceGroupCount
	ResourceGroupIDs             uint32
}

// rpcUnicodeString is an RPC_UNICODE_STRING, MS-DTYP section 2.3.10.
type rpcUnicodeString struct {
	_      uint32 // Length, MaximumLength
	Buffer uint32
}

// parseLogonInfo decodes a PAC's logon information. It returns what gokrb5 does, except for
// times of zero. gokrb5's decoder allocates as many elements as the message claims to have.
func parseLogonInfo(raw []byte) (*credentials.ADCredentials, bool) {
	var head logonInfoHead
	size, err := binary.Decode(raw, binary.LittleEndian, &head)
	if err != nil || head.Header != [4]byte{1, 0x10, 8, 0} || head.Info == 0 {
		return nil, false
	}
	ad := &credentials.ADCredentials{
		UserID:          int(head.UserID),
		PrimaryGroupID:  int(head.PrimaryGroupID),
		LogOnTime:       fileTime(head.LogOnTime),
		LogOffTime:      fileTime(head.LogOffTime),
		PasswordLastSet: fileTime(head.PasswordLastSet),
	}
	r := ndrReader{raw: raw, at: size}
	ad.EffectiveName = r.text(head.EffectiveName)
	ad.FullName = r.text(head.FullName)
	for _, unread := range head.Unread {
		r.text(unread)
	}
	groups := r.pairs(head.GroupIDs)
	ad.LogonServer = r.text(head.LogonServer)
	ad.LogonDomainName = r.text(head.LogonDomainName)
	ad.LogonDomainID = r.sid(head.LogonDomainID)
	var extra []string
	for sids := r.pairs(head.ExtraSIDs); len(sids) > 0; sids = sids[pairSize:] {
		extra = append(extra, r.sid(binary.LittleEndian.Uint32(sids)))
	}
	resourceDomain := r.sid(head.ResourceGroupDomainSID)
	extra = appendGroups(extra, resourceDomain, r.pairs(head.ResourceGroupIDs))
	if r.broken {
		return nil, false
	}
	ad.GroupMembershipSIDs = appendMissing(appendGroups(nil, ad.LogonDomainID, groups), extra)
	return ad, true
}

// appendGroups appends the SIDs of a domain's groups, which come as GROUP_MEMBERSHIPs.
func appendGroups(sids []string, domain string, groups []byte) []string {
	const longest = len("-4294967295")
	sid := append(make([]byte, 0, len(domain)+longest), domain...)
	sid = append(sid, '-')
	sids = slices.Grow(sids, len(groups)/pairSize)
	for ; len(groups) > 0; groups = groups[pairSize:] {
		sids = append(sids, string(strconv.AppendUint(sid, uint64(binary.LittleEndian.Uint32(groups)), 10)))
	}
	return sids
}

// appendMissing appends the entries of more that are not in the list yet.
func appendMissing(sids, more []string) []string {
	if len(more) == 0 {
		return sids
	}
	known := make(map[string]bool, len(sids)+len(more))
	for _, sid := range sids {
		known[sid] = true
	}
	for _, sid := range more {
		if !known[sid] {
			known[sid] = true
			sids = append(sids, sid)
		}
	}
	return sids
}

// pairSize is the size of a GROUP_MEMBERSHIP and of a KERB_SID_AND_ATTRIBUTES. The
// first half is the group's number, or a pointer to its SID.
const pairSize = 8

// ndrReader reads the data that NDR pointers refer to. It checks counts against the bytes that
// are there. After an error, every read returns nothing.
type ndrReader struct {
	raw    []byte
	at     int
	broken bool
}

// take returns the next count elements of the given size, aligned to four bytes.
func (r *ndrReader) take(count uint32, size int) []byte {
	start := (r.at + 3) &^ 3
	if r.broken || start > len(r.raw) || uint64(count)*uint64(size) > uint64(len(r.raw)-start) {
		r.broken = true
		return nil
	}
	r.at = start + int(count)*size
	return r.raw[start:r.at]
}

func (r *ndrReader) uint32() uint32 {
	number := r.take(1, 4)
	if r.broken {
		return 0
	}
	return binary.LittleEndian.Uint32(number)
}

func (r *ndrReader) text(s rpcUnicodeString) string {
	if s.Buffer == 0 {
		return ""
	}
	most, first, count := r.uint32(), r.uint32(), r.uint32()
	if first != 0 || count > most {
		r.broken = true
	}
	return strings.TrimSuffix(decodeUTF16(r.take(count, 2)), "\x00")
}

func (r *ndrReader) pairs(pointer uint32) []byte {
	if pointer == 0 {
		return nil
	}
	return r.take(r.uint32(), pairSize)
}

// sid reads an RPC_SID, MS-DTYP section 2.4.2.3, and formats it as section 2.4.2.1 describes.
func (r *ndrReader) sid(pointer uint32) string {
	const prefix, revision, most = "S-1-", 1, 15
	if pointer == 0 {
		return prefix + "0"
	}
	count := r.uint32()
	head, parts := r.take(1, 8), r.take(count, 4)
	if r.broken || count > most || head[0] != revision || uint32(head[1]) != count {
		r.broken = true
		return ""
	}
	sid := []byte(prefix)
	authority := uint64(binary.BigEndian.Uint16(head[2:]))<<32 | uint64(binary.BigEndian.Uint32(head[4:]))
	if authority > math.MaxUint32 {
		sid = hex.AppendEncode(append(sid, "0x"...), head[2:])
	} else {
		sid = strconv.AppendUint(sid, authority, 10)
	}
	for ; len(parts) > 0; parts = parts[4:] {
		sid = strconv.AppendUint(append(sid, '-'), uint64(binary.LittleEndian.Uint32(parts)), 10)
	}
	return string(sid)
}

// decodeUTF16 decodes little-endian UTF-16.
func decodeUTF16(raw []byte) string {
	units := make([]uint16, len(raw)/2)
	for i := range units {
		units[i] = binary.LittleEndian.Uint16(raw[2*i:])
	}
	return string(utf16.Decode(units))
}

// fileTime converts a FILETIME, MS-DTYP section 2.3.3. Zero stands for a time that never was.
// The largest value stands for one that will never come. It has always come out as a day in
// 2185, because nanoseconds overflow.
func fileTime(ticks uint64) time.Time {
	const unixEpoch = 116_444_736_000_000_000
	if ticks == 0 {
		return time.Time{}
	}
	return time.Unix(0, (int64(ticks)-unixEpoch)*100).UTC() //nolint:gosec // see above
}
