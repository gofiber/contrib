package mcp

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp/fasthttputil"
)

// listen serves app on an in-memory listener until tb ends, when the app is shut down and the error Listener
// returned is checked, and returns the listener once the server accepts connections.
func listen(tb testing.TB, app *fiber.App) *fasthttputil.InmemoryListener {
	tb.Helper()
	ln := fasthttputil.NewInmemoryListener()
	stopped := make(chan error, 1)
	go func() { stopped <- app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true}) }()
	tb.Cleanup(func() {
		require.NoError(tb, app.Shutdown())
		if err := recv(tb, stopped, 10*time.Second, "the server did not stop"); !errors.Is(err, net.ErrClosed) {
			require.NoError(tb, err)
		}
	})
	require.Eventually(tb, func() bool {
		conn, err := ln.Dial()
		return err == nil && conn.Close() == nil
	}, 5*time.Second, 5*time.Millisecond, "the server did not start serving")
	return ln
}

// dial opens a connection to ln with a five-second deadline, closed when tb ends, for a test that writes raw
// requests and reads what comes back.
func dial(tb testing.TB, ln *fasthttputil.InmemoryListener) net.Conn {
	tb.Helper()
	conn, err := ln.Dial()
	require.NoError(tb, err)
	tb.Cleanup(func() { _ = conn.Close() }) //nolint:errcheck // usually closed by the server already
	require.NoError(tb, conn.SetDeadline(time.Now().Add(5*time.Second)))
	return conn
}

// recv returns the next value from ch and fails the test when none arrives within timeout. msgAndArgs say what the
// test was waiting for, as the optional message of a testify assertion does.
func recv[T any](tb testing.TB, ch <-chan T, timeout time.Duration, msgAndArgs ...any) T {
	tb.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(timeout):
		require.FailNow(tb, "no value arrived within "+timeout.String(), msgAndArgs...)
		panic("unreachable") // FailNow stops the test
	}
}

// requestTarget is what expect sends: a string is the target of a GET request without a body, a *http.Request is
// sent as it is.
type requestTarget interface {
	string | *http.Request
}

// expect sends target through app and fails the test unless the response has the given status. A mismatch reports
// the response body, which usually says why.
func expect[T requestTarget](tb testing.TB, app *fiber.App, target T, status int) *http.Response {
	tb.Helper()
	var req *http.Request
	switch v := any(target).(type) {
	case string:
		req = httptest.NewRequest(http.MethodGet, v, http.NoBody)
	case *http.Request:
		req = v
	}
	resp, err := app.Test(req)
	require.NoError(tb, err, "%s %s", req.Method, req.URL)
	if resp.StatusCode != status {
		tb.Fatalf("%s %s: status = %d, want %d; body: %q", req.Method, req.URL, resp.StatusCode, status, bodyBytes(tb, resp))
	}
	return resp
}

// bodyBytes reads and closes the response body, failing the test on a read error, and leaves a copy to read again.
func bodyBytes(tb testing.TB, resp *http.Response) []byte {
	tb.Helper()
	b, err := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()
	require.NoError(tb, err, "read response body")
	require.NoError(tb, closeErr, "close response body")
	resp.Body = io.NopCloser(bytes.NewReader(b))
	return b
}

// bodyOf is bodyBytes as a string.
func bodyOf(tb testing.TB, resp *http.Response) string {
	tb.Helper()
	return string(bodyBytes(tb, resp))
}

// printfFunc is a fasthttp.Logger that hands what it is given to the function.
type printfFunc func(format string, args ...any)

func (f printfFunc) Printf(format string, args ...any) { f(format, args...) }

// tlsConfigs returns the TLS config of a server with a certificate for 127.0.0.1 that it signed itself, and that of
// a client that trusts it.
func tlsConfigs(tb testing.TB) (server, client *tls.Config) { //nolint:nonamedreturns // the names tell the two configs apart
	tb.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(tb, err)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{Organization: []string{"Fiber"}},
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(tb, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(tb, err)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	server = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	client = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool}
	return server, client
}
