package spnego

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	mathrand "math/rand/v2"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/jcmturner/gokrb5/v8/credentials"
	"github.com/jcmturner/gokrb5/v8/crypto"
	"github.com/jcmturner/gokrb5/v8/crypto/rfc4757"
	"github.com/jcmturner/gokrb5/v8/iana/chksumtype"
	"github.com/jcmturner/gokrb5/v8/iana/errorcode"
	"github.com/jcmturner/gokrb5/v8/iana/keyusage"
	"github.com/jcmturner/gokrb5/v8/iana/nametype"
	"github.com/jcmturner/gokrb5/v8/keytab"
	"github.com/jcmturner/gokrb5/v8/pac"
	"github.com/jcmturner/gokrb5/v8/test/testdata"
	"github.com/jcmturner/gokrb5/v8/types"
	"github.com/stretchr/testify/require"
)

// activeDirectoryPAC is a PAC from a Windows domain controller, taken from gokrb5's test
// vectors, with its key and client.
func activeDirectoryPAC(t *testing.T) (pac []byte, key types.EncryptionKey, client types.PrincipalName, authTime time.Time) {
	t.Helper()
	kt := keytab.New()
	require.NoError(t, kt.Unmarshal(unhex(t, testdata.KEYTAB_SYSHTTP_TEST_GOKRB5)))
	key, _, err := kt.GetEncryptionKey(types.NewPrincipalName(nametype.KRB_NT_PRINCIPAL, "sysHTTP"), "TEST.GOKRB5", 2, 18)
	require.NoError(t, err)
	fileTime := binary.LittleEndian.Uint64(unhex(t, testdata.MarshaledPAC_Client_Info))
	return unhex(t, testdata.MarshaledPAC_AD_WIN2K_PAC), key,
		types.NewPrincipalName(nametype.KRB_NT_PRINCIPAL, "testuser1"),
		time.Unix(int64(fileTime/10_000_000)-11644473600, 0)
}

// A PAC belongs to one ticket of one client. Without this check, a PAC from another ticket for
// the service could be used for its groups.
func TestReadsAnActiveDirectoryPAC(t *testing.T) {
	pac, key, client, authTime := activeDirectoryPAC(t)
	before := slices.Clone(pac)
	ad, err := readPAC(pac, key, client, authTime)
	require.NoError(t, err)
	require.Equal(t, before, pac, "zeroing the signatures is done on a copy")
	require.Equal(t, "testuser1", ad.EffectiveName)
	require.Equal(t, "Test1 User1", ad.FullName)
	require.Equal(t, "TEST", ad.LogonDomainName)
	require.Equal(t, "S-1-5-21-3167651404-3865080224-2280184895", ad.LogonDomainID)
	require.Equal(t, 1105, ad.UserID)
	require.Equal(t, 513, ad.PrimaryGroupID)
	var groups []string
	for _, rid := range []string{"513", "1108", "1109", "1115", "1116", "1114", "1111"} {
		groups = append(groups, ad.LogonDomainID+"-"+rid)
	}
	require.Equal(t, groups, ad.GroupMembershipSIDs)

	_, err = readPAC(pac, key, types.NewPrincipalName(nametype.KRB_NT_PRINCIPAL, "testuser2"), authTime)
	require.ErrorContains(t, err, "KRB_AP_ERR_BADMATCH")
	_, err = readPAC(pac, key, client, authTime.Add(time.Second))
	require.ErrorContains(t, err, "KRB_AP_ERR_BADMATCH")

	unnoticed := 0
	for i := range pac {
		pac[i] ^= 1
		if _, err = readPAC(pac, key, client, authTime); err == nil {
			unnoticed++
		}
		pac[i] ^= 1
	}
	require.Len(t, unhex(t, testdata.MarshaledPAC_KDC_Signature)[4:], unnoticed, "that is not for this service to verify")
}

// Windows signs with KERB_CHECKSUM_HMAC_MD5 under keys of any type. Every other checksum
// belongs to one type of key, and a signature under the name of another type is refused.
func TestReadsSignaturesOfEveryKeyType(t *testing.T) {
	alice, now := types.NewPrincipalName(nametype.KRB_NT_PRINCIPAL, "alice"), time.Now()
	for _, etype := range allEtypes {
		et, err := crypto.GetEtype(etype)
		require.NoError(t, err)
		for _, kind := range []int32{et.GetHashID(), chksumtype.KERB_CHECKSUM_HMAC_MD5, chksumtype.HMAC_SHA1_96_AES128, chksumtype.HMAC_SHA256_128_AES128} {
			key, how := newKey(t, etype), fmt.Sprintf("etype %d, signature %d", etype, kind)
			pac := signPACWith(kind, func(message []byte) (sum []byte) {
				if kind == chksumtype.KERB_CHECKSUM_HMAC_MD5 {
					sum, err = rfc4757.Checksum(key.KeyValue, keyusage.KERB_NON_KERB_CKSUM_SALT, message)
				} else {
					sum, err = et.GetChecksumHash(key.KeyValue, message, keyusage.KERB_NON_KERB_CKSUM_SALT)
				}
				require.NoError(t, err, how)
				return sum
			}, byAnyKDC, clientInfo("alice", now))
			ad, err := readPAC(pac, key, alice, now)
			if kind != et.GetHashID() && kind != chksumtype.KERB_CHECKSUM_HMAC_MD5 {
				require.ErrorContains(t, err, "KRB_AP_ERR_INAPP_CKSUM", how)
				continue
			}
			require.NoError(t, err, how)
			require.Nil(t, ad, "no logon information, as from an MIT KDC")
			_, err = readPAC(pac, newKey(t, etype), alice, now)
			require.ErrorContains(t, err, "KRB_AP_ERR_MODIFIED", how)
		}
	}

	// The KDC signs with its own key and checksum, which this service need not know. Here that
	// is the checksum of RFC 6803, or a longer one from a read-only domain controller, which
	// adds its identifier, MS-PAC section 2.8.
	kdc := newTestKDC(t, testEtype)
	for _, byKDC := range [][]byte{{18, 0, 0, 0}, append(bytes.Clone(byAnyKDC), 0x34, 0x12)} {
		_, err := readPAC(signPAC(t, kdc.serviceKey(t), byKDC, clientInfo("alice", now)), kdc.serviceKey(t), alice, now)
		require.NoError(t, err)
	}
	// The service's signature may also be followed by more data.
	et, err := crypto.GetEtype(testEtype)
	require.NoError(t, err)
	key := kdc.serviceKey(t)
	longer := signPACWith(et.GetHashID(), func(message []byte) []byte {
		sum, _ := et.GetChecksumHash(key.KeyValue, message, keyusage.KERB_NON_KERB_CKSUM_SALT)
		return append(sum, 0x34, 0x12)
	}, byAnyKDC, clientInfo("alice", now))
	_, err = readPAC(longer, key, alice, now)
	require.NoError(t, err)
}

// MIT's KDC escapes separators inside the components of a name, and some characters that do
// not print. Other KDCs do not.
func TestReadsTheClientNameAsMITWritesIt(t *testing.T) {
	kdc, now := newTestKDC(t, testEtype), time.Now()
	for _, tc := range []struct {
		parts           []string
		quoted, another string
	}{
		{[]string{"a/b", "c"}, `a\/b/c`, `a/b\/c`},
		{[]string{`a\b`}, `a\\b`, `a\\\b`},
		{[]string{"a\tb\nc\bd\x00e"}, `a\tb\nc\bd\0e`, `a\tb`},
		{[]string{"a@b"}, "a@b", `a\@b`},
		{[]string{"alice"}, "alice", ""}, {[]string{"alice"}, "alice", "alic"}, {[]string{"alice"}, "alice", "Alice"},
	} {
		client := types.PrincipalName{NameType: nametype.KRB_NT_PRINCIPAL, NameString: tc.parts}
		for name, accepted := range map[string]bool{client.PrincipalNameString(): true, tc.quoted: true, tc.another: false} {
			_, err := readPAC(kdc.signedPAC(t, clientInfo(name, now)), kdc.serviceKey(t), client, now)
			if accepted {
				require.NoError(t, err, "%q for %q", name, tc.parts)
			} else {
				require.ErrorContains(t, err, "KRB_AP_ERR_BADMATCH", "%q for %q", name, tc.parts)
			}
		}
	}
}

// The sender chooses the count, sizes and offsets in the header.
func TestRefusesAnIncompletePAC(t *testing.T) {
	kdc, now := newTestKDC(t, testEtype), time.Now()
	alice, info := types.NewPrincipalName(nametype.KRB_NT_PRINCIPAL, "alice"), clientInfo("alice", now)
	overstated := bytes.Clone(info.data)
	overstated[9]++ // the length of the name, which is complete
	laidOut := func(buffers ...pacBuffer) []byte {
		pac, _ := layOutPAC(append([]pacBuffer{info}, buffers...)...)
		return pac
	}
	noVersion := laidOut()
	noVersion[4] = 1
	byKDC := pacBuffer{pacKDCChecksum, make([]byte, 16)}
	entry := func(count, size uint32, offset uint64) []byte {
		pac := binary.LittleEndian.AppendUint32(make([]byte, 0, 24), count)
		pac = binary.LittleEndian.AppendUint32(append(pac, 0, 0, 0, 0, pacClientInfo, 0, 0, 0), size)
		return binary.LittleEndian.AppendUint64(pac, offset)
	}
	const generic, inapplicable, mismatch = errorcode.KRB_ERR_GENERIC, errorcode.KRB_AP_ERR_INAPP_CKSUM, errorcode.KRB_AP_ERR_BADMATCH
	for name, tc := range map[string]struct {
		pac  []byte
		code int32
	}{
		"empty":                    {nil, generic},
		"more entries than bytes":  {entry(math.MaxUint32, 0, 0), generic},
		"offset past the end":      {entry(1, 0, 25), generic},
		"size past the end":        {entry(1, 2, 23), generic},
		"offset near overflow":     {entry(1, 2, math.MaxUint64), generic},
		"another version":          {noVersion, generic},
		"no server signature":      {laidOut(byKDC), inapplicable},
		"unknown signature type":   {laidOut(pacBuffer{pacServerChecksum, make([]byte, 16)}, byKDC), inapplicable},
		"signature cut short":      {laidOut(pacBuffer{pacServerChecksum, []byte{16, 0, 0, 0, 1, 2, 3}}, byKDC), inapplicable},
		"signature without type":   {laidOut(pacBuffer{pacServerChecksum, []byte{16, 0}}, byKDC), inapplicable},
		"KDC signature cut short":  {signPAC(t, kdc.serviceKey(t), []byte{16, 0, 0}, info), inapplicable},
		"no client information":    {kdc.signedPAC(t), mismatch},
		"client information cut":   {kdc.signedPAC(t, pacBuffer{pacClientInfo, info.data[:9]}), mismatch},
		"client name cut":          {kdc.signedPAC(t, pacBuffer{pacClientInfo, overstated}), mismatch},
		"client information twice": {kdc.signedPAC(t, info, info), generic},
		"broken logon information": {kdc.signedPAC(t, info, pacBuffer{pacLogonInfo, []byte("not NDR")}), generic},
	} {
		_, err := readPAC(tc.pac, kdc.serviceKey(t), alice, now)
		requireCode(t, tc.code, err, name)
	}
}

// logonInfo is a KERB_VALIDATION_INFO to encode, MS-PAC section 2.5. A nil pointer is encoded
// as one.
type logonInfo struct {
	names                      [6]*string // EffectiveName to HomeDirectoryDrive
	server, domainName         *string
	domain, resourceDomain     []uint32 // sub-authorities under 5
	groups, resourceGroups     []uint32
	extras                     [][]uint32
	logOn, logOff, passwordSet uint64
	user, primaryGroup         uint32
}

// ndrWriter writes little-endian NDR.
type ndrWriter struct {
	out []byte
	// later is the data that the pointers written so far refer to.
	later []func()
}

func (w *ndrWriter) align() {
	for len(w.out)%4 != 0 {
		w.out = append(w.out, 0)
	}
}

func (w *ndrWriter) u32(values ...uint32) {
	w.align()
	for _, v := range values {
		w.out = binary.LittleEndian.AppendUint32(w.out, v)
	}
}

func (w *ndrWriter) pointer(there bool, referent func()) {
	if !there {
		w.u32(0)
		return
	}
	w.u32(uint32(0x20000 + 4*len(w.later)))
	w.later = append(w.later, referent)
}

func (w *ndrWriter) text(s *string) {
	var units []uint16
	if s != nil {
		units = utf16.Encode([]rune(*s))
	}
	size := uint32(2 * len(units))
	w.u32(size | size<<16)
	w.pointer(s != nil, func() {
		w.u32(uint32(len(units)), 0, uint32(len(units)))
		for _, unit := range units {
			w.out = binary.LittleEndian.AppendUint16(w.out, unit)
		}
	})
}

func (w *ndrWriter) sid(subAuthorities []uint32) {
	w.u32(uint32(len(subAuthorities)))
	w.out = append(w.out, 1, byte(len(subAuthorities)), 0, 0, 0, 0, 0, 5)
	w.u32(subAuthorities...)
}

func (w *ndrWriter) groups(rids []uint32) {
	w.u32(uint32(len(rids)))
	w.pointer(rids != nil, func() {
		w.u32(uint32(len(rids)))
		for _, rid := range rids {
			w.u32(rid, 7)
		}
	})
}

func (l *logonInfo) marshal() []byte {
	w := &ndrWriter{out: []byte{1, 0x10, 8, 0, 0xCC, 0xCC, 0xCC, 0xCC, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 2, 0}}
	for _, ticks := range []uint64{l.logOn, l.logOff, 0, l.passwordSet, 0, 0} {
		w.u32(uint32(ticks), uint32(ticks>>32))
	}
	for _, name := range l.names {
		w.text(name)
	}
	w.u32(3|4<<16, l.user, l.primaryGroup)
	w.groups(l.groups)
	w.u32(0x20, 1, 2, 3, 4) // UserFlags, UserSessionKey
	w.text(l.server)
	w.text(l.domainName)
	w.pointer(l.domain != nil, func() { w.sid(l.domain) })
	w.u32(5, 6, 0x210, 0, 7, 8, 9, 10, 0, 0) // Reserved1 to Reserved3
	w.u32(uint32(len(l.extras)))
	w.pointer(l.extras != nil, func() {
		w.u32(uint32(len(l.extras)))
		for i, extra := range l.extras {
			if extra == nil {
				w.u32(0, 7)
			} else {
				w.u32(uint32(0x30000+4*i), 7)
			}
		}
		for _, extra := range l.extras {
			if extra != nil {
				w.sid(extra)
			}
		}
	})
	w.pointer(l.resourceDomain != nil, func() { w.sid(l.resourceDomain) })
	w.groups(l.resourceGroups)
	for len(w.later) > 0 {
		referent := w.later[0]
		w.later = w.later[1:]
		referent()
	}
	for len(w.out)%8 != 0 {
		w.out = append(w.out, 0)
	}
	binary.LittleEndian.PutUint32(w.out[8:], uint32(len(w.out)-16))
	return w.out
}

// readByGokrb5 returns the same information as gokrb5 decodes it, except for times of zero.
func readByGokrb5(raw []byte) (*credentials.ADCredentials, error) {
	var info pac.KerbValidationInfo
	if err := info.Unmarshal(raw); err != nil {
		return nil, err
	}
	return &credentials.ADCredentials{
		EffectiveName:       info.EffectiveName.Value,
		FullName:            info.FullName.Value,
		UserID:              int(info.UserID),
		PrimaryGroupID:      int(info.PrimaryGroupID),
		LogOnTime:           timeByGokrb5(info.LogOnTime),
		LogOffTime:          timeByGokrb5(info.LogOffTime),
		PasswordLastSet:     timeByGokrb5(info.PasswordLastSet),
		GroupMembershipSIDs: info.GetGroupMembershipSIDs(),
		LogonDomainName:     info.LogonDomainName.Value,
		LogonDomainID:       info.LogonDomainID.String(),
		LogonServer:         info.LogonServer.Value,
	}, nil
}

func timeByGokrb5(ticks interface {
	MSEpoch() int64
	Time() time.Time
},
) time.Time {
	if ticks.MSEpoch() == 0 {
		return time.Time{}
	}
	return ticks.Time()
}

func requireAsGokrb5(t *testing.T, raw []byte) *credentials.ADCredentials {
	t.Helper()
	want, err := readByGokrb5(raw)
	require.NoError(t, err)
	got, ok := parseLogonInfo(raw)
	require.True(t, ok)
	require.Equal(t, want, got)
	return got
}

var domainControllerLogonInfo = []string{
	testdata.MarshaledPAC_Kerb_Validation_Info,
	testdata.MarshaledPAC_Kerb_Validation_Info_MS,
	testdata.MarshaledPAC_Kerb_Validation_Info_Trust,
}

func randomLogonInfo(rng *mathrand.Rand) *logonInfo {
	text := func() *string {
		if rng.IntN(4) == 0 {
			return nil
		}
		s := strings.Repeat("ü", rng.IntN(3)) + strings.Repeat("x", rng.IntN(20)) + strings.Repeat("\x00", rng.IntN(2))
		return &s
	}
	// A small range of numbers, so that there are duplicates.
	numbers := func(most int) []uint32 {
		if rng.IntN(4) == 0 {
			return nil
		}
		list := make([]uint32, rng.IntN(most+1))
		for i := range list {
			list[i] = 1000 + rng.Uint32N(40)
		}
		return list
	}
	sid := func() []uint32 {
		if rng.IntN(6) == 0 {
			return nil
		}
		return append([]uint32{21, 1, 2, 3 + rng.Uint32N(2)}[:rng.IntN(5)], numbers(1)...)
	}
	info := &logonInfo{
		server: text(), domainName: text(), domain: sid(), resourceDomain: sid(),
		groups: numbers(60), resourceGroups: numbers(20),
		logOn: rng.Uint64() >> 1, logOff: 1<<63 - 1, passwordSet: rng.Uint64() >> 1,
		user: rng.Uint32(), primaryGroup: 513,
	}
	for i := range info.names {
		info.names[i] = text()
	}
	if rng.IntN(3) > 0 {
		info.extras = make([][]uint32, rng.IntN(30))
		for i := range info.extras {
			info.extras[i] = sid()
		}
	}
	return info
}

func TestReadsLogonInformationAsGokrb5Does(t *testing.T) {
	for _, sample := range domainControllerLogonInfo {
		require.NotEmpty(t, requireAsGokrb5(t, unhex(t, sample)).GroupMembershipSIDs)
	}
	rng := mathrand.New(mathrand.NewPCG(1, 2))
	for range 2000 {
		requireAsGokrb5(t, randomLogonInfo(rng).marshal())
	}
}

// Cases that gokrb5 gets wrong. MS-PAC section 2.5 has a zero for an account that has not
// signed in before and for a password that was never set, which gokrb5 turns into a day in
// 2185. In a name it replaces each character outside the basic plane with two unknown ones. An
// identifier authority has 48 bits and is written in hexadecimal if it needs more than 32,
// MS-DTYP section 2.4.2.1.
func TestReadsWhatGokrb5DoesNot(t *testing.T) {
	name := "a𝒻𝓊𝓃𝓃𝓎name"
	raw := (&logonInfo{logOff: 1<<63 - 1, names: [6]*string{&name}, domain: []uint32{1, 2}, groups: []uint32{3}}).marshal()
	at := strings.LastIndex(string(raw), "\x00\x00\x00\x00\x00\x05")
	for authority, sid := range map[[6]byte]string{
		{0, 0, 0, 0, 0, 18}: "S-1-18-1-2", {0, 0, 0xFF, 0xFF, 0xFF, 0xFF}: "S-1-4294967295-1-2", {0xAB, 1, 2, 3, 4, 5}: "S-1-0xab0102030405-1-2",
	} {
		copy(raw[at:], authority[:])
		ad, ok := parseLogonInfo(raw)
		require.True(t, ok)
		require.Equal(t, name, ad.EffectiveName)
		require.Zero(t, ad.LogOnTime)
		require.Zero(t, ad.PasswordLastSet)
		require.True(t, ad.LogOffTime.After(time.Now()), "a session that does not end")
		require.Equal(t, []string{sid + "-3"}, ad.GroupMembershipSIDs)
	}
	require.NotZero(t, requireAsGokrb5(t, (&logonInfo{logOn: 1}).marshal()).LogOnTime, "only zero is none")
}

// Data that NDR and MS-DTYP rule out, and truncated data. The sender chooses the counts, and
// allocating what they say could end the process, which cannot be recovered from.
func TestRefusesLogonInformationThatContradictsItself(t *testing.T) {
	const pointer, referents = 16, 236 // where the fixed part begins and ends
	name := "alice"
	named := (&logonInfo{names: [6]*string{&name}}).marshal()
	inDomain := (&logonInfo{domain: []uint32{21, 1, 2, 3}}).marshal()
	for what, tc := range map[string]struct {
		raw   []byte
		alter map[int]byte
	}{
		"more characters than room for them": {named, map[int]byte{referents: 4}},
		"characters that begin further on":   {named, map[int]byte{referents: 6, referents + 4: 1}},
		"nothing where the information was":  {named, map[int]byte{pointer + 2: 0}},
		"a SID of another revision":          {inDomain, map[int]byte{referents + 4: 2}},
		"a SID that says it is shorter":      {inDomain, map[int]byte{referents + 5: 3}},
		"another version of the encoding":    {named, map[int]byte{0: 2}},
		"another order of bytes":             {named, map[int]byte{1: 0}},
		"a longer header":                    {named, map[int]byte{2: 9}},
	} {
		_, ok := parseLogonInfo(tc.raw)
		require.True(t, ok, what)
		altered := slices.Clone(tc.raw)
		for at, value := range tc.alter {
			altered[at] = value
		}
		_, ok = parseLogonInfo(altered)
		require.False(t, ok, what)
	}
	for _, parts := range []int{15, 16} { // of a SID, MS-DTYP section 2.4.2.3
		_, ok := parseLogonInfo((&logonInfo{domain: make([]uint32, parts)}).marshal())
		require.Equal(t, parts <= 15, ok, "%d parts", parts)
	}

	raw := unhex(t, domainControllerLogonInfo[0])
	whole, ok := parseLogonInfo(raw)
	require.True(t, ok)
	for length := range raw {
		if ad, ok := parseLogonInfo(raw[:length]); ok {
			require.Equal(t, whole, ad)
			require.Greater(t, length, len(raw)-8, "only the padding may be missing")
		}
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for at := 0; at+4 <= len(raw); at += 4 {
		for _, count := range []uint32{1<<32 - 1, 1 << 29, uint32(len(raw))} {
			hostile := slices.Clone(raw)
			binary.LittleEndian.PutUint32(hostile[at:], count)
			_, _ = parseLogonInfo(hostile)
		}
	}
	runtime.ReadMemStats(&after)
	require.Less(t, (after.TotalAlloc-before.TotalAlloc)/uint64(len(raw)), uint64(20*len(raw)), "bytes for each")
}

func FuzzLogonInfo(f *testing.F) {
	for _, sample := range domainControllerLogonInfo {
		f.Add(unhex(f, sample))
	}
	rng := mathrand.New(mathrand.NewPCG(3, 4))
	for range 20 {
		f.Add(randomLogonInfo(rng).marshal())
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		got, ok := parseLogonInfo(raw)
		if !ok {
			return // gokrb5 might allocate more memory than there is
		}
		want, err := readByGokrb5(raw)
		if err != nil || strings.ContainsRune(want.EffectiveName+want.FullName+want.LogonServer+want.LogonDomainName, utf8.RuneError) {
			return // for the latter see TestReadsWhatGokrb5DoesNot
		}
		require.Equal(t, want, got)
	})
}
