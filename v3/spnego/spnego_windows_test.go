package spnego

import (
	"cmp"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/gofiber/fiber/v3"
	"github.com/jcmturner/gofork/encoding/asn1"
	"github.com/jcmturner/gokrb5/v8/asn1tools"
	"github.com/jcmturner/gokrb5/v8/crypto"
	"github.com/jcmturner/gokrb5/v8/iana/asnAppTag"
	"github.com/jcmturner/gokrb5/v8/iana/errorcode"
	"github.com/jcmturner/gokrb5/v8/iana/keyusage"
	"github.com/jcmturner/gokrb5/v8/iana/patype"
	"github.com/jcmturner/gokrb5/v8/messages"
	"github.com/jcmturner/gokrb5/v8/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

const alicesPassword = "Correct-Horse-9"

// serve runs a KDC that lets Windows sign alice in with her password and issues tickets for
// the KDC's services until the test ends. Like MIT's, it copies the client's addresses and
// authorization data into the tickets.
func (k *testKDC) serve(t *testing.T, address string) {
	t.Helper()
	require.NoError(t, k.keytab.AddEntry("alice", testRealm, alicesPassword, time.Now(), testKVNO, k.etype))
	require.NoError(t, k.keytab.AddEntry("krbtgt/"+testRealm, testRealm, "of the KDC", time.Now(), testKVNO, k.etype))
	listener, err := net.Listen("tcp", address)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, listener.Close()) })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				for size := uint32(0); binary.Read(conn, binary.BigEndian, &size) == nil; {
					request := make([]byte, size)
					if _, err := io.ReadFull(conn, request); err != nil {
						return
					}
					reply := k.answer(t, request)
					_, _ = conn.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(reply))), reply...))
				}
			}()
		}
	}()
}

func (k *testKDC) answer(t *testing.T, request []byte) []byte {
	t.Helper()
	var signIn messages.ASReq
	if signIn.Unmarshal(request) == nil {
		body := signIn.ReqBody
		key, _, err := k.keytab.GetEncryptionKey(body.CName, testRealm, testKVNO, k.etype)
		require.NoError(t, err)
		fields := k.issue(t, signIn.KDCReqFields, messages.EncTicketPart{CName: body.CName, CAddr: body.Addresses}, key, keyusage.AS_REP_ENCPART, asnAppTag.EncASRepPart)
		reply, err := (&messages.ASRep{KDCRepFields: fields}).Marshal()
		require.NoError(t, err)
		return reply
	}

	var next messages.TGSReq
	require.NoError(t, next.Unmarshal(request))
	if _, _, err := k.keytab.GetEncryptionKey(next.ReqBody.SName, testRealm, testKVNO, k.etype); err != nil {
		unknown := messages.NewKRBError(next.ReqBody.SName, testRealm, errorcode.KDC_ERR_S_PRINCIPAL_UNKNOWN, "")
		reply, err := unknown.Marshal()
		require.NoError(t, err)
		return reply
	}
	var earlier messages.APReq
	proof := slices.IndexFunc(next.PAData, func(data types.PAData) bool { return data.PADataType == patype.PA_TGS_REQ })
	require.NoError(t, earlier.Unmarshal(next.PAData[proof].PADataValue))
	require.NoError(t, earlier.Ticket.DecryptEncPart(k.keytab, nil))
	ticket := earlier.Ticket.DecryptedEncPart
	key := ticket.Key // Windows does not choose another key, but MIT's client does
	if sealed := next.ReqBody.EncAuthData; len(sealed.Cipher) > 0 {
		plain, err := crypto.DecryptEncPart(sealed, key, keyusage.TGS_REQ_KDC_REQ_BODY_AUTHDATA_SESSION_KEY)
		require.NoError(t, err)
		_, err = asn1.Unmarshal(plain, &ticket.AuthorizationData)
		require.NoError(t, err)
	}
	fields := k.issue(t, next.KDCReqFields, ticket, key, keyusage.TGS_REP_ENCPART_SESSION_KEY, asnAppTag.EncTGSRepPart)
	reply, err := (&messages.TGSRep{KDCRepFields: fields}).Marshal()
	require.NoError(t, err)
	return reply
}

// issue makes a ticket for the client of an earlier ticket, or for a client that signs in.
func (k *testKDC) issue(t *testing.T, req messages.KDCReqFields, ticket messages.EncTicketPart, key types.EncryptionKey, usage uint32, tag int) messages.KDCRepFields {
	t.Helper()
	service, _, err := k.keytab.GetEncryptionKey(req.ReqBody.SName, testRealm, testKVNO, k.etype)
	require.NoError(t, err)
	now := time.Now().UTC().Truncate(time.Second)
	ticket.Key, ticket.CRealm, ticket.Flags = newKey(t, k.etype), testRealm, types.NewKrbFlags()
	ticket.AuthTime, ticket.StartTime, ticket.EndTime = now, now, now.Add(time.Hour)
	part := marshal(t, messages.EncKDCRepPart{
		Key: ticket.Key, LastReqs: []messages.LastReq{{LRValue: now}}, Nonce: req.ReqBody.Nonce, Flags: ticket.Flags,
		AuthTime: now, StartTime: now, EndTime: ticket.EndTime, SRealm: testRealm, SName: req.ReqBody.SName, CAddr: ticket.CAddr,
	})
	return messages.KDCRepFields{
		PVNO: 5, MsgType: req.MsgType + 1, CRealm: testRealm, CName: ticket.CName,
		Ticket: messages.Ticket{
			TktVNO: 5, Realm: testRealm, SName: req.ReqBody.SName,
			EncPart: encrypt(t, asn1tools.AddASNAppTag(marshal(t, ticket), asnAppTag.EncTicketPart), service, keyusage.KDC_REP_TICKET, testKVNO),
		},
		EncPart: encrypt(t, asn1tools.AddASNAppTag(part, tag), key, usage, 0),
	}
}

// asAlice runs a command that appears to other hosts as alice, and returns how it ended.
func asAlice(t *testing.T, command string) (exit uint32) {
	t.Helper()
	const networkOnly, withoutWindow = 2, 0x08000000
	text := func(s string) *uint16 {
		text, err := syscall.UTF16PtrFromString(s)
		require.NoError(t, err)
		return text
	}
	user, realm, password, line := text("alice"), text(testRealm), text(alicesPassword), text(command)
	var process syscall.ProcessInformation
	startup := syscall.StartupInfo{Cb: uint32(unsafe.Sizeof(syscall.StartupInfo{}))}
	started, _, err := syscall.NewLazyDLL("advapi32.dll").NewProc("CreateProcessWithLogonW").Call(
		uintptr(unsafe.Pointer(user)), uintptr(unsafe.Pointer(realm)), uintptr(unsafe.Pointer(password)), networkOnly,
		0, uintptr(unsafe.Pointer(line)), withoutWindow, 0, 0, uintptr(unsafe.Pointer(&startup)), uintptr(unsafe.Pointer(&process)))
	require.NotZero(t, started, "%s: %v", command, err)
	defer func() {
		_ = syscall.TerminateProcess(process.Process, 1) // it may have run out of time
		_, _ = syscall.WaitForSingleObject(process.Process, 5_000)
		_ = errors.Join(syscall.CloseHandle(process.Thread), syscall.CloseHandle(process.Process))
	}()
	running, err := syscall.WaitForSingleObject(process.Process, 60_000)
	require.NoError(t, err)
	require.Zero(t, running, "%s does not end", command)
	require.NoError(t, syscall.GetExitCodeProcess(process.Process, &exit))
	return exit
}

// Windows signs in with its own Kerberos. The test registers a KDC of its own on the machine
// and installs a certificate of that KDC as trusted, so it is only for machines that are
// thrown away.
func TestWindowsSignsIn(t *testing.T) {
	if os.Getenv("SPNEGO_WINDOWS_CLIENT") == "" {
		t.Skip("set SPNEGO_WINDOWS_CLIENT to have this machine take itself for the KDC of " + testRealm)
	}
	const known, unknown = "web.example.test", "nobody.example.test"
	kdc, dir := newTestKDC(t, testEtype, "HTTP/"+known), t.TempDir()
	kdc.serve(t, "127.0.0.1:88")
	prepare := func(command string, args ...string) {
		out, err := exec.Command(command, args...).CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	prepare("ksetup", "/addkdc", testRealm, "127.0.0.1")
	prepare("ksetup", "/setrealmflags", testRealm, "tcpsupported")
	hosts, err := os.OpenFile(filepath.Join(os.Getenv("SystemRoot"), `System32\drivers\etc\hosts`), os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = hosts.WriteString("\r\n127.0.0.1 " + known + "\r\n127.0.0.1 " + unknown + "\r\n") // on one line they would be names of the same host
	require.NoError(t, errors.Join(err, hosts.Close()))

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	certificate := func(name string, issuer *x509.Certificate) *x509.Certificate {
		template := &x509.Certificate{
			SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name}, DNSNames: []string{name},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: issuer == nil, BasicConstraintsValid: true,
		}
		raw, err := x509.CreateCertificate(rand.Reader, template, cmp.Or(issuer, template), key.Public(), key)
		require.NoError(t, err)
		cert, err := x509.ParseCertificate(raw)
		require.NoError(t, err)
		return cert
	}
	authority := certificate(testRealm, nil)
	cert := certificate(known, authority)
	binding, err := TLSServerEndPoint(cert)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ca.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: authority.Raw}), 0o600))
	prepare("certutil", "-addstore", "-f", "Root", filepath.Join(dir, "ca.pem"))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "user.js"), []byte(
		`user_pref("network.negotiate-auth.trusted-uris", ".example.test"); user_pref("security.enterprise_roots.enabled", true);`), 0o600))

	var last atomic.Int64 // status
	serve := func(scheme, host string, cfg Config) (url string) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		_, port, err := net.SplitHostPort(listener.Addr().String())
		require.NoError(t, err)
		if scheme == "https" {
			listener = tls.NewListener(listener, &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{cert.Raw}, PrivateKey: key}}})
		}
		cfg.KeytabLookup = kdc.lookup
		cfg.OnReject = func(_ fiber.Ctx, err error) { t.Log(err) }
		middleware, err := New(cfg)
		require.NoError(t, err)
		app := fiber.New()
		app.Get("/", func(c fiber.Ctx) error {
			err := c.Next()
			last.Store(int64(c.Response().StatusCode()))
			return err
		}, middleware, func(c fiber.Ctx) error {
			identity, _ := GetAuthenticatedIdentityFromContext(c)
			assert.Equal(t, "alice@"+testRealm, identity.UserName()+"@"+identity.Domain())
			return nil
		})
		go func() { _ = fasthttp.Serve(listener, app.Handler()) }()
		t.Cleanup(func() { _ = listener.Close() })
		return scheme + "://" + host + ":" + port + "/"
	}
	urls := []string{
		serve("http", known, strictly(Config{})),
		serve("https", known, Config{ChannelBindings: over(string(binding))}),
		serve("https", known, Config{ChannelBindings: over(string(binding)), OptionalChannelBinding: true}),
		serve("http", known, Config{AllowedRealms: []string{"OTHER.TEST"}}),
		serve("http", unknown, Config{}),
	}
	time.Sleep(time.Second) // Windows sends whole seconds, and requests from before the start are refused
	usual := []int64{fiber.StatusOK, fiber.StatusOK, fiber.StatusOK, fiber.StatusForbidden, fiber.StatusUnauthorized}
	const chromium = ` --headless=new --no-sandbox --no-first-run --auth-server-allowlist=*.example.test --dump-dom URL`
	for command, wanted := range map[string][]int64{
		`curl -s --ssl-no-revoke --negotiate -u : URL`:                                                          {fiber.StatusOK, fiber.StatusUnauthorized, fiber.StatusUnauthorized, fiber.StatusForbidden, fiber.StatusUnauthorized},
		`pwsh -NoProfile -Command Invoke-WebRequest -UseDefaultCredentials -AllowUnencryptedAuthentication URL`: usual,
		// The client asks for mutual authentication and accepts any initial sequence number.
		`powershell -NoProfile -Command $ErrorActionPreference = 'Stop'; foreach ($i in 1..20) { $request = [Net.WebRequest]::Create('URL'); ` +
			`$request.UseDefaultCredentials = $true; $request.AuthenticationLevel = 'MutualAuthRequired'; $request.GetResponse().Close() }`: usual,
		`"C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe" --user-data-dir="DIR\edge"` + chromium:                                     usual,
		`"C:\Program Files\Google\Chrome\Application\chrome.exe" --user-data-dir="DIR\chrome"` + chromium:                                          usual,
		`"C:\Program Files\Mozilla Firefox\firefox.exe" --headless --wait-for-browser --no-remote --profile "DIR" --screenshot "DIR\seen.png" URL`: usual,
	} {
		for i, url := range urls {
			last.Store(0)
			command := strings.NewReplacer("URL", url, "DIR", dir).Replace(command)
			exit := asAlice(t, command)
			t.Logf("%s: %d, exit %d", command, last.Load(), exit)
			assert.Equal(t, wanted[i], last.Load(), command)
			if wanted[i] == fiber.StatusOK {
				assert.Zero(t, exit, command)
			}
		}
	}
}
