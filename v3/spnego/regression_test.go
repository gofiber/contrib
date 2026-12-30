package spnego

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofiber/contrib/v3/spnego/utils"
	"github.com/gofiber/fiber/v3"
	flog "github.com/gofiber/fiber/v3/log"
	"github.com/jcmturner/gofork/encoding/asn1"
	"github.com/jcmturner/goidentity/v6"
	"github.com/jcmturner/gokrb5/v8/credentials"
	"github.com/jcmturner/gokrb5/v8/gssapi"
	"github.com/jcmturner/gokrb5/v8/keytab"
	gospnego "github.com/jcmturner/gokrb5/v8/spnego"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// The continue-needed leg is a 401 asking the client to retry, not a failure.
func TestUnauthorizedNotCalledOnContinueNeeded(t *testing.T) {
	var unauthorizedCalled bool
	ctx := serveProtected(t, Config{
		KeytabLookup: testKeytabLookup(t),
		Unauthorized: func(c fiber.Ctx) error {
			unauthorizedCalled = true
			return c.Status(fiber.StatusForbidden).SendString("denied")
		},
	}, func(ctx *fasthttp.RequestCtx) {
		// An NTLMSSP token parses as neither SPNEGO nor raw KRB5, so it asks to renegotiate.
		ctx.Request.Header.Set(fiber.HeaderAuthorization,
			"Negotiate "+base64.StdEncoding.EncodeToString([]byte("NTLMSSP\x00\x01\x00\x00\x00")))
	})

	require.False(t, unauthorizedCalled, "Unauthorized must not run on the continue-needed leg")
	require.Equal(t, fasthttp.StatusUnauthorized, ctx.Response.StatusCode())
	require.Equal(t, spnegoBareChallenge, string(ctx.Response.Header.Peek(fiber.HeaderWWWAuthenticate)),
		"the challenge must reach the client untouched")
}

// Clients start SPNEGO only on an untouched 401, so rewriting it is a deny-all.
func TestUnauthorizedNotCalledOnOpeningChallenge(t *testing.T) {
	ctx := serveProtected(t, Config{
		KeytabLookup: testKeytabLookup(t),
		Unauthorized: func(c fiber.Ctx) error {
			return c.Status(fiber.StatusForbidden).SendString("denied")
		},
	})

	require.Equal(t, fasthttp.StatusUnauthorized, ctx.Response.StatusCode())
	require.Equal(t, "Negotiate", string(ctx.Response.Header.Peek(fiber.HeaderWWWAuthenticate)),
		"the opening challenge must reach the client untouched")
	require.Contains(t, string(ctx.Response.Body()), "Unauthorised",
		"SPNEGO's own body must reach the client, not just its headers")
}

// Fiber's default handler would echo the keytab path and OS error to the client.
func TestKeytabLookupErrorNotLeakedToClient(t *testing.T) {
	secretPath := path.Join(t.TempDir(), "super-secret-location.keytab")
	ctx := serveProtected(t, Config{
		KeytabLookup: func() (*keytab.Keytab, error) {
			return nil, fmt.Errorf("open %s: permission denied", secretPath)
		},
	})

	require.Equal(t, fasthttp.StatusInternalServerError, ctx.Response.StatusCode())
	require.NotContains(t, string(ctx.Response.Body()), secretPath)
	require.NotContains(t, string(ctx.Response.Body()), "permission denied")
}

// A lookup that returns neither a keytab nor an error has failed.
func TestNilKeytabFromLookup(t *testing.T) {
	var ctx *fasthttp.RequestCtx
	require.NotPanics(t, func() {
		ctx = serveProtected(t, Config{
			KeytabLookup: func() (*keytab.Keytab, error) { return nil, nil },
		})
	})
	require.Equal(t, fasthttp.StatusInternalServerError, ctx.Response.StatusCode())
}

// TestNextSkipsMiddleware covers the standard opt-out hook.
func TestNextSkipsMiddleware(t *testing.T) {
	lookup := func() (*keytab.Keytab, error) { return nil, errors.New("a health probe has no need of the keytab") }
	for skip, status := range map[bool]int{true: fiber.StatusTeapot, false: fiber.StatusInternalServerError} {
		middleware, err := New(Config{KeytabLookup: lookup, Next: func(fiber.Ctx) bool { return skip }})
		require.NoError(t, err)
		app := fiber.New()
		app.Get("/", middleware, func(fiber.Ctx) error { return fiber.ErrTeapot })
		ctx := &fasthttp.RequestCtx{}
		app.Handler()(ctx)
		require.Equal(t, status, ctx.Response.StatusCode())
	}
}

// Fiber returns a nil interface when its logger is not a *log.Logger; Logger panics.
func TestResolveLoggerNilFiberLogger(t *testing.T) {
	t.Run("nil fiber logger does not panic", func(t *testing.T) {
		require.NotPanics(t, func() {
			require.Nil(t, resolveLogger(Config{UseFiberLogger: true}, nil))
		})
	})

	t.Run("there is no logger unless asked for", func(t *testing.T) {
		require.Nil(t, resolveLogger(Config{}, flog.DefaultLogger[*log.Logger]()))
	})

	t.Run("explicit logger wins", func(t *testing.T) {
		want := log.New(os.Stderr, "", 0)
		require.Same(t, want, resolveLogger(Config{Log: want, UseFiberLogger: true}, flog.DefaultLogger[*log.Logger]()))
	})

	t.Run("fiber logger is used when opted in", func(t *testing.T) {
		require.NotNil(t, resolveLogger(Config{UseFiberLogger: true}, flog.DefaultLogger[*log.Logger]()))
	})
}

// A keytab that fails to parse mid-rotation must not take out authentication.
func TestKeytabCacheSurvivesTornRead(t *testing.T) {
	dir := t.TempDir()
	filename := writeMockKeytab(t, dir, "sso.keytab", "HTTP/sso.example.com")
	fn, err := NewKeytabFileLookupFunc(filename)
	require.NoError(t, err)

	good, err := fn()
	require.NoError(t, err)
	require.NotNil(t, good)

	// Truncated but not yet rewritten: the stamp changes, so the reload fails.
	require.NoError(t, os.WriteFile(filename, []byte("12"), 0o600))

	served, err := fn()
	require.NoError(t, err, "a torn read must not fail the request")
	require.Same(t, good, served, "the last known good keytab should be served")

	// Once the rotation completes, the new keytab is picked up.
	replacement := writeMockKeytab(t, dir, "rotated.keytab", "HTTP/rotated.example.com")
	contents, err := os.ReadFile(replacement)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filename, contents, 0o600))

	after, err := fn()
	require.NoError(t, err)
	require.NotSame(t, good, after)
}

// The fallback must not hide a keytab that never loaded in the first place.
func TestKeytabCacheReportsFirstLoadFailure(t *testing.T) {
	broken := path.Join(t.TempDir(), "broken.keytab")
	require.NoError(t, os.WriteFile(broken, []byte("12"), 0o600))

	fn, err := NewKeytabFileLookupFunc(broken)
	require.NoError(t, err)
	_, err = fn()
	require.ErrorIs(t, err, ErrLoadKeytabFileFailed)
}

// A well-formed NegTokenInit whose mech token fails — the one outright rejection.
func rejectedNegotiateHeader(t *testing.T) string {
	t.Helper()
	token := gospnego.SPNEGOToken{
		Init: true,
		NegTokenInit: gospnego.NegTokenInit{
			MechTypes:      []asn1.ObjectIdentifier{gssapi.OIDKRB5.OID()},
			MechTokenBytes: []byte{0x60, 0x05, 0x06, 0x03, 0x2a, 0x03, 0x04},
		},
	}
	raw, err := token.Marshal()
	require.NoError(t, err)
	return "Negotiate " + base64.StdEncoding.EncodeToString(raw)
}

// The service refuses the client's ticket, or the client gives up.
func TestUnauthorizedCalledOnRejection(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	for header, answer := range map[string]struct {
		status    int
		negotiate string
	}{
		rejectedNegotiateHeader(t): {fiber.StatusUnauthorized, spnegoRejected},
		kdc.forge(t).header:        {fiber.StatusForbidden, spnegoAccepted},
	} {
		var called int
		ctx := serveProtected(t, Config{
			KeytabLookup:  kdc.lookup,
			AllowedRealms: []string{"OTHER.TEST"},
			Unauthorized: func(c fiber.Ctx) error {
				called = c.Response().StatusCode()
				return c.Status(fiber.StatusTeapot).SendString("denied")
			},
		}, func(ctx *fasthttp.RequestCtx) {
			ctx.Request.Header.Set(fiber.HeaderAuthorization, header)
		})

		require.Equal(t, answer.status, called, "Unauthorized must run when a ticket is rejected, with the status set")
		require.Equal(t, fiber.StatusTeapot, ctx.Response.StatusCode())
		require.Equal(t, "denied", string(ctx.Response.Body()))
		// A handler that only sets status and body leaves SPNEGO's headers in place.
		require.Equal(t, answer.negotiate, wwwAuthenticate(ctx), "a custom handler must not lose the WWW-Authenticate header")
	}
}

// With no handler, SPNEGO's own rejection reaches the client unchanged.
func TestRejectionWithoutHandlerPassesThrough(t *testing.T) {
	ctx := serveProtected(t, Config{KeytabLookup: testKeytabLookup(t)},
		func(ctx *fasthttp.RequestCtx) {
			ctx.Request.Header.Set(fiber.HeaderAuthorization, rejectedNegotiateHeader(t))
		})

	require.Equal(t, fasthttp.StatusUnauthorized, ctx.Response.StatusCode())
	require.Equal(t, spnegoRejected, string(ctx.Response.Header.Peek(fiber.HeaderWWWAuthenticate)))
	require.Contains(t, string(ctx.Response.Body()), "Unauthorised",
		"SPNEGO's own body must reach the client, not just its headers")
}

// Hiding the detail from the client must not hide it from the ErrorHandler.
func TestLookupErrorRemainsInspectable(t *testing.T) {
	middleware, err := New(Config{
		KeytabLookup: func() (*keytab.Keytab, error) {
			return nil, errors.New("boom")
		},
	})
	require.NoError(t, err)

	var handlerErr error
	app := fiber.New(fiber.Config{
		ErrorHandler: func(c fiber.Ctx, e error) error {
			handlerErr = e
			return c.SendStatus(fiber.StatusInternalServerError)
		},
	})
	app.Get("/authenticate", middleware, func(c fiber.Ctx) error {
		return c.SendString("authenticated")
	})
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(fiber.MethodGet)
	ctx.Request.SetRequestURI("/authenticate")
	app.Handler()(ctx)

	require.ErrorIs(t, handlerErr, ErrLookupKeytabFailed)
	require.Equal(t, "Internal Server Error", handlerErr.Error(),
		"the message shown to a client must not carry the cause")
}

// Why clientSafeError implements Is and not Unwrap: Fiber resolves status by As.
//
// Adding the Unwrap Go style expects is the regression, invisible without this.
func TestLookupErrorCannotChooseTheResponseStatus(t *testing.T) {
	ctx := serveProtected(t, Config{
		KeytabLookup: func() (*keytab.Keytab, error) {
			// A caller-chosen error that Fiber knows how to turn into a status.
			return nil, fiber.ErrUnauthorized
		},
	})

	require.Equal(t, fiber.StatusInternalServerError, ctx.Response.StatusCode(),
		"a keytab lookup failure is a 500 whatever error the lookup returned")
	require.Empty(t, ctx.Response.Header.Peek(fiber.HeaderWWWAuthenticate),
		"nothing here should look like a challenge the client can answer")
	require.Equal(t, "Internal Server Error", string(ctx.Response.Body()),
		"the cause must not reach the client through the body either")
}

// A keytab that stays unparsable must stop being covered, or a revoked key lives on.
func TestKeytabStaleGraceExpires(t *testing.T) {
	dir := t.TempDir()
	filename := writeMockKeytab(t, dir, "sso.keytab", "HTTP/sso.example.com")

	now := time.Now()
	cache := &keytabFileCache{
		files:      []string{filename},
		staleGrace: 30 * time.Second,
		// A tiny retry window; load maps a non-positive value back to the 1s default.
		retryEvery: time.Nanosecond,
		nowFn:      func() time.Time { return now },
	}

	good, err := cache.load()
	require.NoError(t, err)

	// The keytab is replaced by something that will never parse.
	require.NoError(t, os.WriteFile(filename, []byte("12"), 0o600))

	served, err := cache.load()
	require.NoError(t, err, "within the grace window the last good keytab is served")
	require.Same(t, good, served)

	// At the boundary it is still covered; one tick past, the fallback expires.
	now = now.Add(30 * time.Second)
	_, err = cache.load()
	require.NoError(t, err, "the grace window is inclusive of its own length")

	now = now.Add(time.Nanosecond)
	_, err = cache.load()
	require.ErrorIs(t, err, ErrLoadKeytabFileFailed, "the fallback must not outlive the grace window")
}

// An episode ending on the cache-hit path, when a restore leaves size and mtime.
func TestKeytabStaleGraceResetsAfterRecovery(t *testing.T) {
	filename, corrupt, restore := swappableKeytab(t)

	now := time.Now()
	cache := &keytabFileCache{
		files:      []string{filename},
		staleGrace: 30 * time.Second,
		nowFn:      func() time.Time { return now },
	}
	good, err := cache.load()
	require.NoError(t, err)

	// Corrupt it, and confirm the degraded episode has started.
	corrupt()
	_, err = cache.load()
	require.NoError(t, err)
	require.True(t, cache.degraded.Load())

	restore()
	served, err := cache.load()
	require.NoError(t, err)
	require.Same(t, good, served)
	require.False(t, cache.degraded.Load(), "recovery must clear the degraded episode")

	// A genuine torn read much later still gets the full grace window.
	now = now.Add(10 * time.Minute)
	require.NoError(t, os.WriteFile(filename, []byte("12"), 0o600))
	served, err = cache.load()
	require.NoError(t, err, "a later torn read must get its own grace window")
	require.Same(t, good, served)
}

// A revision known to be unparsable is not re-read on every request.
func TestKeytabRetryThrottle(t *testing.T) {
	dir := t.TempDir()
	filename := writeMockKeytab(t, dir, "sso.keytab", "HTTP/sso.example.com")

	now := time.Now()
	cache := &keytabFileCache{
		files:      []string{filename},
		staleGrace: 30 * time.Second,
		retryEvery: time.Second,
		nowFn:      func() time.Time { return now },
	}
	_, err := cache.load()
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(filename, []byte("12"), 0o600))
	_, err = cache.load()
	require.NoError(t, err)
	// deg is mutex-guarded, so read it the way the cache does.
	lastAttempt := func() time.Time {
		cache.mu.Lock()
		defer cache.mu.Unlock()
		return cache.deg.lastAttempt
	}
	firstAttempt := lastAttempt()

	// Within the retry window the file is not read again.
	now = now.Add(100 * time.Millisecond)
	_, err = cache.load()
	require.NoError(t, err)
	require.Equal(t, firstAttempt, lastAttempt(), "should not re-read within the retry window")

	// Past it, one more attempt is made.
	now = now.Add(2 * time.Second)
	_, err = cache.load()
	require.NoError(t, err)
	require.NotEqual(t, firstAttempt, lastAttempt(), "should retry once the window elapses")
}

// What the production constructor wires, which the hand-built caches override.
func TestNewKeytabFileCacheWiresDefaults(t *testing.T) {
	filename := writeMockKeytab(t, t.TempDir(), "sso.keytab", "HTTP/sso.example.com")

	cache := newKeytabFileCache([]string{filename})
	require.Equal(t, defaultKeytabStaleGrace, cache.staleGrace)
	require.Equal(t, keytabRetryEvery, cache.retryEvery)
	require.Positive(t, cache.grace(), "a zero grace would defeat the torn-read fallback")
	require.Positive(t, cache.retry(), "a zero retry interval would re-read on every request")

	// The constructor copies its input, so mutating the slice cannot repoint the cache.
	files := []string{filename}
	cache = newKeytabFileCache(files)
	files[0] = "/nonexistent"
	_, err := cache.load()
	require.NoError(t, err)

	// A zero-value cache still works: no nil clock call and no zero window.
	zero := &keytabFileCache{files: []string{filename}}
	require.NotPanics(t, func() {
		_, loadErr := zero.load()
		require.NoError(t, loadErr)
	})
	require.Equal(t, defaultKeytabStaleGrace, zero.grace())
	require.Equal(t, keytabRetryEvery, zero.retry())
}

// Each bad write is a new revision; restarting the grace would cover revoked keys.
func TestKeytabEpisodeBoundedAcrossRevisions(t *testing.T) {
	dir := t.TempDir()
	filename := writeMockKeytab(t, dir, "sso.keytab", "HTTP/sso.example.com")

	now := time.Now()
	cache := &keytabFileCache{
		files:      []string{filename},
		staleGrace: 30 * time.Second,
		retryEvery: time.Nanosecond,
		nowFn:      func() time.Time { return now },
	}
	_, err := cache.load()
	require.NoError(t, err)

	// Rewrite a different broken keytab every 20 seconds.
	var lastErr error
	for i := range 10 {
		require.NoError(t, os.WriteFile(filename, []byte(strings.Repeat("x", i+2)), 0o600))
		now = now.Add(20 * time.Second)
		_, lastErr = cache.load()
	}
	require.Error(t, lastErr, "a keytab that keeps failing must stop being covered for")
	require.ErrorIs(t, lastErr, ErrLoadKeytabFileFailed)
}

// A stat predating a rotation must not cancel another goroutine's episode.
func TestEndEpisodeIfCurrentRejectsStaleView(t *testing.T) {
	dir := t.TempDir()
	filename := writeMockKeytab(t, dir, "sso.keytab", "HTTP/sso.example.com")

	cache := newKeytabFileCache([]string{filename})
	_, err := cache.load()
	require.NoError(t, err)
	goodStamps := cache.snapshot.Load().stamps

	// Simulate the state another goroutine would have left behind.
	require.NoError(t, os.WriteFile(filename, []byte("12"), 0o600))
	cache.mu.Lock()
	cache.deg = degradedState{since: time.Now(), cause: errKeytabUnparsable}
	cache.degraded.Store(true)
	cache.mu.Unlock()

	// The pre-rotation view must not clear it: the keytab on disk is still broken.
	cache.endEpisodeIfCurrent(goodStamps)
	require.True(t, cache.degraded.Load(), "a stale view must not end a live episode")

	// Once the keytab really is back, the episode ends.
	restored := writeMockKeytab(t, dir, "restored.keytab", "HTTP/sso.example.com")
	contents, err := os.ReadFile(restored)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filename, contents, 0o600))
	fresh, err := cache.stat()
	require.NoError(t, err)
	cache.endEpisodeIfCurrent(fresh)
	require.False(t, cache.degraded.Load(), "a current view must end the episode")
}

// The rotation the README recommends; size and mtime alone would miss it.
func TestKeytabRotationByRenameDetected(t *testing.T) {
	if !identityDetectsRename {
		t.Skip("platform has no dependable file identity; detection falls back to size and mtime")
	}

	dir := t.TempDir()
	filename := writeMockKeytab(t, dir, "sso.keytab", "HTTP/sso.example.com")
	info, err := os.Stat(filename)
	require.NoError(t, err)

	cache := newKeytabFileCache([]string{filename})
	before, err := cache.load()
	require.NoError(t, err)

	// A different principal of the same length, staged with the original's mtime.
	staged := writeMockKeytab(t, dir, "staged.keytab", "HTTP/sso.example.org")
	stagedInfo, err := os.Stat(staged)
	require.NoError(t, err)
	require.Equal(t, info.Size(), stagedInfo.Size(), "same-length keytabs make this the interesting case")
	require.NoError(t, os.Chtimes(staged, info.ModTime(), info.ModTime()))
	require.NoError(t, os.Rename(staged, filename))

	after, err := cache.load()
	require.NoError(t, err)
	require.NotSame(t, before, after, "a renamed-in keytab must be picked up")
	info2 := utils.GetKeytabInfo(after)
	require.Len(t, info2, 1)
	require.Equal(t, "HTTP/sso.example.org@TEST.LOCAL", info2[0].PrincipalName)
}

// makeUnreadable replaces a file with a directory. Stat works on that, and reading fails
// except on NetBSD. chmod does not help because the suite may run as root.
func makeUnreadable(t *testing.T, filename string) {
	t.Helper()
	if runtime.GOOS == "netbsd" {
		t.Skip("this system reads directories")
	}
	require.NoError(t, errors.Join(os.Remove(filename), os.Mkdir(filename, 0o700)))
}

// Only unparsable is a mid-write read; unreadable must surface at once.
func TestKeytabUnreadableIsNotCoveredFor(t *testing.T) {
	dir := t.TempDir()
	filename := writeMockKeytab(t, dir, "sso.keytab", "HTTP/sso.example.com")

	cache := newKeytabFileCache([]string{filename})
	good, err := cache.load()
	require.NoError(t, err)
	require.NotNil(t, good)

	makeUnreadable(t, filename)

	_, err = cache.load()
	require.Error(t, err, "an unreadable keytab must not be covered for by the cache")
	require.ErrorIs(t, err, ErrLoadKeytabFileFailed)
	require.NotErrorIs(t, err, errKeytabUnparsable)

	// The failing revision is still recorded, so the retry throttle applies.
	cache.mu.Lock()
	recorded := cache.deg.cause != nil
	cache.mu.Unlock()
	require.True(t, recorded, "an unreadable revision must be recorded for throttling")
	require.True(t, cache.degraded.Load())
}

// storedKey is the key under which every release so far has stored sessions. Changing it would
// sign everybody out on an upgrade.
const storedKey = "github.com/jcmturner/gokrb5/v8/sessionCredentials"

// Keeps what it was handed, so a test can tell the middleware wired it up.
type recordingSessionManager struct {
	onNew  func(w http.ResponseWriter)
	onGet  func() error
	mu     sync.Mutex
	stored []byte
	news   []*http.Request
	gets   []*http.Request
}

func (m *recordingSessionManager) New(w http.ResponseWriter, r *http.Request, k string, v []byte) error {
	if k != storedKey {
		return fmt.Errorf("a session under the key %q", k)
	}
	if m.onNew != nil {
		m.onNew(w)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.news = append(m.news, r)
	m.stored = v
	return nil
}

func (m *recordingSessionManager) Get(r *http.Request, k string) (_ []byte, err error) {
	if m.onGet != nil {
		err = m.onGet()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gets = append(m.gets, r)
	if k != storedKey {
		return nil, nil
	}
	return m.stored, err
}

// The hook runs before the chain, with the same identity the handler will read.
func TestOnSuccessSeesTheIdentity(t *testing.T) {
	lookup, signIn := signedIn(t)
	var seen []goidentity.Identity
	ctx := serveProtected(t, Config{KeytabLookup: lookup, OnSuccess: func(c fiber.Ctx, identity goidentity.Identity) {
		seen = append(seen, identity)
		inContext, _ := GetAuthenticatedIdentityFromContext(c)
		require.Same(t, identity, inContext, "the context has it by then")
		require.Empty(t, c.Response().Body(), "the hook must not wait on the rest of the chain")
	}}, signIn)

	require.Equal(t, "authenticated", string(ctx.Response.Body()))
	require.Len(t, seen, 1, "the hook must run once per authenticated request")
	require.Equal(t, "alice", seen[0].UserName())
}

// A challenge, a continuation and a rejection are all not-authenticated.
func TestOnSuccessNotCalledWithoutAuthentication(t *testing.T) {
	var hookRuns int
	ctx := serveProtected(t, Config{
		KeytabLookup: testKeytabLookup(t),
		OnSuccess:    func(fiber.Ctx, goidentity.Identity) { hookRuns++ },
	})

	require.Equal(t, fasthttp.StatusUnauthorized, ctx.Response.StatusCode())
	require.Zero(t, hookRuns, "an opening challenge is not a successful authentication")
}

// The hook gets the cause: "Internal Server Error" would have nothing to report.
func TestOnErrorReceivesTheInternalCause(t *testing.T) {
	secretPath := path.Join(t.TempDir(), "super-secret-location.keytab")
	var (
		hookErr  error
		hookRuns int
	)
	ctx := serveProtected(t, Config{
		KeytabLookup: func() (*keytab.Keytab, error) {
			return nil, fmt.Errorf("open %s: permission denied", secretPath)
		},
		OnError: func(_ fiber.Ctx, err error) {
			hookRuns++
			hookErr = err
		},
	})

	require.Equal(t, 1, hookRuns)
	require.ErrorIs(t, hookErr, ErrLookupKeytabFailed)
	require.ErrorContains(t, hookErr, secretPath,
		"the hook is internal diagnostics and needs the cause")
	require.Equal(t, fasthttp.StatusInternalServerError, ctx.Response.StatusCode())
	require.NotContains(t, string(ctx.Response.Body()), secretPath,
		"handing the cause to the hook must not also hand it to the client")
}

// A rejected ticket is Unauthorized's business, not something to page on.
func TestOnErrorNotCalledOnAuthenticationFailure(t *testing.T) {
	var hookRuns int
	ctx := serveProtected(t, Config{
		KeytabLookup: testKeytabLookup(t),
		OnError:      func(fiber.Ctx, error) { hookRuns++ },
	}, func(ctx *fasthttp.RequestCtx) {
		ctx.Request.Header.Set(fiber.HeaderAuthorization, rejectedNegotiateHeader(t))
	})

	require.Equal(t, fasthttp.StatusUnauthorized, ctx.Response.StatusCode())
	require.Equal(t, spnegoRejected, string(ctx.Response.Header.Peek(fiber.HeaderWWWAuthenticate)))
	require.Zero(t, hookRuns, "a refused ticket is not an internal failure")
}

// The manager is consulted before the credentials, so no ticket is needed.
func TestSessionManagerServesFromSessionWithoutATicket(t *testing.T) {
	established := credentials.New("alice", "EXAMPLE.LOCAL")
	established.SetAuthenticated(true)
	marshalled, err := established.Marshal()
	require.NoError(t, err)

	log, manager := logged(t), &recordingSessionManager{stored: marshalled}
	ctx := protectedApp(t, Config{KeytabLookup: testKeytabLookup(t), SessionManager: manager, UseFiberLogger: true})("")
	requireAccepted(t, ctx, "alice@EXAMPLE.LOCAL")
	require.NotEmpty(t, manager.gets, "the session manager must have been consulted")
	require.Empty(t, ctx.Response.Header.PeekAll(fiber.HeaderWWWAuthenticate), "a session served without an exchange has no token to prove one")
	require.Contains(t, log.String(), " - SPNEGO request served under session ")
}

// Answering 500 alone would fail every request with nothing logged.
func TestSPNEGOInternalFailureIsReportedNotSwallowed(t *testing.T) {
	log := logged(t)
	lookup, signIn := signedIn(t)
	var hookErrs []error
	ctx := serveProtected(t, Config{
		KeytabLookup:   lookup,
		SessionManager: &failingSessionManager{},
		OnError:        func(_ fiber.Ctx, err error) { hookErrs = append(hookErrs, err) },
	}, signIn)

	require.Equal(t, fasthttp.StatusInternalServerError, ctx.Response.StatusCode())
	require.NotContains(t, string(ctx.Response.Body()), "authenticated", "a failing handler must not authenticate anyone")
	require.Len(t, hookErrs, 1, "an internal failure must reach OnError")
	require.ErrorIs(t, hookErrs[0], ErrSPNEGOHandlerFailed)
	require.ErrorIs(t, hookErrs[0], errSessionStoreDown, "with the store's own reason")
	require.Contains(t, log.String(), "spnego: "+ErrSPNEGOHandlerFailed.Error(), "and must reach the log, not just the client")
	require.Contains(t, log.String(), errSessionStoreDown.Error())
}

// Anyone can send the tokens, so a panic while decoding them must not end the process. The
// same goes for a panic in the application's callbacks.
func TestPanicWhileAuthenticatingIsAnInternalFailure(t *testing.T) {
	flog.SetOutput(io.Discard)
	t.Cleanup(func() { flog.SetOutput(os.Stderr) })

	kdc := newTestKDC(t, testEtype)
	ordinary := func(*forgery) {}
	for name, tc := range map[string]struct {
		cfg  Config
		kind func(*forgery)
	}{
		"a session that begins": {Config{SessionManager: &recordingSessionManager{
			onNew: func(http.ResponseWriter) { panic("index out of range") },
		}}, ordinary},
		"a session that is looked up": {Config{SessionManager: &recordingSessionManager{
			onGet: func() error { panic("index out of range") },
		}}, ordinary},
		"the replay cache":      {Config{Storage: meanwhile{&sharedReplays{}, nil, func() { panic("index out of range") }}}, ordinary},
		"the channel bindings":  {Config{ChannelBindings: func(fiber.Ctx) [][]byte { panic("index out of range") }}, ordinary},
		"the check of a ticket": {Config{CheckTicket: func(fiber.Ctx, Ticket) error { panic("index out of range") }}, ordinary},
		"the user-to-user keys": {Config{UserToUserKeys: func() ([]UserToUserKey, error) { panic("index out of range") }}, userToUser},
	} {
		for _, strict := range []bool{false, true} {
			var hookErr error
			cfg := tc.cfg
			if strict && cfg.Storage == nil {
				cfg = strictly(cfg)
			}
			cfg.StrictCompliance = strict
			cfg.KeytabLookup = kdc.lookup
			cfg.OnError = func(_ fiber.Ctx, err error) { hookErr = err }
			ctx := protectedApp(t, cfg)(kdc.forge(t, tc.kind).header)
			require.Equal(t, fasthttp.StatusInternalServerError, ctx.Response.StatusCode(), name)
			require.Equal(t, "Internal Server Error", string(ctx.Response.Body()), name)
			require.ErrorIs(t, hookErr, ErrSPNEGOHandlerFailed, name)
			require.ErrorContains(t, hookErr, "panic: index out of range", name)
		}
	}
}

// textless is an error that panics when asked through a nil pointer. Go checks the pointer
// before it calls a method with a value receiver. With a pointer receiver, the method would
// read from address 0, and Go up to 1.27.5 cannot always recover from that on Windows:
// https://go.dev/issue/81238
type textless struct{ cause error }

func (e textless) Error() string { return e.cause.Error() }

func (e textless) Unwrap() error { return e.cause }

// An error from the application may panic when asked for its text or by errors.Is in an
// ErrorHandler, which Fiber calls outside of its recover middleware. That must not end the
// process either.
func TestAnErrorThatPanicsWhenAsked(t *testing.T) {
	lines := logged(t)
	kdc := newTestKDC(t, testEtype)
	for text, broken := range map[string]error{
		"*spnego.textless without a text": (*textless)(nil),
		"no answer: <nil>":                fmt.Errorf("no answer: %w", (*textless)(nil)),
	} {
		asked := 0
		ask := func(err error) {
			var other *net.OpError
			var itself *textless
			require.NotErrorIs(t, err, fs.ErrNotExist)
			require.False(t, errors.As(err, &other))
			require.True(t, errors.As(err, &itself))
			require.ErrorContains(t, err, text)
			asked++
		}
		cfg := Config{
			KeytabLookup: kdc.lookup,
			CheckTicket:  func(fiber.Ctx, Ticket) error { return broken },
			OnError:      func(_ fiber.Ctx, err error) { ask(err) },
			OnReject:     func(_ fiber.Ctx, err error) { ask(err) },
		}
		require.Equal(t, fiber.StatusForbidden, protectedApp(t, cfg)(kdc.forge(t).header).Response.StatusCode())
		cfg.CheckTicket, cfg.SessionManager, cfg.Log = nil, &failingSessionManager{err: broken}, log.New(io.Discard, "", 0)
		require.Equal(t, fiber.StatusInternalServerError, protectedApp(t, cfg)(kdc.forge(t).header).Response.StatusCode())
		cfg.KeytabLookup = func() (*keytab.Keytab, error) { return nil, broken }
		middleware, err := New(cfg)
		require.NoError(t, err)
		app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, err error) error {
			require.NotErrorIs(t, err, fs.ErrNotExist)
			require.ErrorIs(t, err, ErrLookupKeytabFailed)
			return fiber.DefaultErrorHandler(c, err)
		}})
		app.Get("/", middleware)
		ctx := &fasthttp.RequestCtx{}
		app.Handler()(ctx)
		require.Equal(t, fasthttp.StatusInternalServerError, ctx.Response.StatusCode())
		require.Contains(t, lines.String(), strconv.Quote(text))
		require.Equal(t, 3, asked)
	}
}

// A stored session whose Set-Cookie never leaves is one the client cannot present.
//
// The status and the body are the application's to choose, not the manager's.
func TestSessionCookieIsReplayedOnSuccess(t *testing.T) {
	lookup, signIn := signedIn(t)
	ctx := serveProtected(t, Config{
		KeytabLookup: lookup,
		SessionManager: &recordingSessionManager{onNew: func(w http.ResponseWriter) {
			http.SetCookie(w, &http.Cookie{Name: "spnego-session", Value: "opaque-session-id", Path: "/"})
			w.WriteHeader(http.StatusTeapot)
			_, _ = w.Write([]byte("from the manager"))
		}},
	}, signIn)

	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())
	require.Equal(t, "authenticated", string(ctx.Response.Body()))
	require.Contains(t, string(ctx.Response.Header.Peek(fiber.HeaderSetCookie)), "opaque-session-id",
		"a session the client never receives is a session it can never present")
	require.Equal(t, spnegoAccepted, string(ctx.Response.Header.Peek(fiber.HeaderWWWAuthenticate)))
}

// TestEveryValueOfARepeatedHeaderIsReplayed pins Add over Set.
//
// Set-Cookie survives Set via fasthttp; two Vary lines would lose all but the last.
func TestEveryValueOfARepeatedHeaderIsReplayed(t *testing.T) {
	lookup, signIn := signedIn(t)
	ctx := serveProtected(t, Config{
		KeytabLookup: lookup,
		SessionManager: &recordingSessionManager{onNew: func(w http.ResponseWriter) {
			w.Header().Add(fiber.HeaderVary, fiber.HeaderCookie)
			w.Header().Add(fiber.HeaderVary, fiber.HeaderAuthorization)
		}},
	}, signIn)

	var vary []string
	for key, value := range ctx.Response.Header.All() {
		if string(key) == fiber.HeaderVary {
			vary = append(vary, string(value))
		}
	}
	require.ElementsMatch(t, []string{fiber.HeaderCookie, fiber.HeaderAuthorization}, vary,
		"every value of a repeated header must survive the replay, not just the last")
}

// What a failure withholds: a manager's DSN or driver error.
//
// A Set-Cookie written before the failure would advertise a phantom session.
func TestSPNEGOInternalFailureDoesNotLeakTheHandlerBody(t *testing.T) {
	logged(t)
	const secret = "postgres://user:hunter2@db.internal:5432/sessions"
	lookup, signIn := signedIn(t)
	middleware, err := New(Config{
		KeytabLookup: lookup,
		SessionManager: &failingSessionManager{
			onNew: func(w http.ResponseWriter) {
				http.SetCookie(w, &http.Cookie{Name: "spnego-session", Value: "never-stored"})
				http.Error(w, "could not reach "+secret, http.StatusOK)
			},
			err: errors.New("could not reach " + secret),
		},
	})
	require.NoError(t, err)

	var handlerErr error
	app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, e error) error {
		handlerErr = e
		return fiber.DefaultErrorHandler(c, e)
	}})
	app.Use(middleware)
	ctx := &fasthttp.RequestCtx{}
	signIn(ctx)
	app.Handler()(ctx)

	require.Equal(t, fasthttp.StatusInternalServerError, ctx.Response.StatusCode())
	require.Equal(t, "Internal Server Error", string(ctx.Response.Body()), "the handler's own message must not reach the client")
	require.Empty(t, ctx.Response.Header.Peek(fiber.HeaderSetCookie),
		"a session that failed to store must not be advertised to the client")
	require.ErrorIs(t, handlerErr, ErrSPNEGOHandlerFailed,
		"the application's ErrorHandler must see it, as it does a keytab failure")
	require.NotErrorIs(t, handlerErr, ErrLookupKeytabFailed)
}

// One shared throttle would hide a broken session store behind a keytab line.
func TestInternalFailureKindsThrottleIndependently(t *testing.T) {
	log, kdc, calls := logged(t), newTestKDC(t, testEtype), 0
	// Fails once then succeeds, so one request takes each path.
	send := protectedApp(t, Config{SessionManager: &failingSessionManager{}, KeytabLookup: func() (*keytab.Keytab, error) {
		if calls++; calls == 1 {
			return nil, errors.New("keytab boom")
		}
		return kdc.keytab, nil
	}})
	for range 2 {
		send(kdc.forge(t).header)
	}

	// Both land inside one window, so a shared throttle would show only the first.
	require.Contains(t, log.String(), "keytab boom", "the keytab failure must be logged")
	require.Contains(t, log.String(), ErrSPNEGOHandlerFailed.Error(),
		"the handler failure must not be suppressed by the keytab one")
}

// Without this, every unauthenticated request would look like a service fault.
func TestChallengeIsNotAnInternalFailure(t *testing.T) {
	var logged bytes.Buffer
	flog.SetOutput(&logged)
	t.Cleanup(func() { flog.SetOutput(os.Stderr) })

	var hookRuns int
	ctx := serveProtected(t, Config{
		KeytabLookup: testKeytabLookup(t),
		OnError:      func(fiber.Ctx, error) { hookRuns++ },
	})

	require.Equal(t, fasthttp.StatusUnauthorized, ctx.Response.StatusCode())
	require.Zero(t, hookRuns)
	require.NotContains(t, logged.String(), "spnego:")
}

// New treats a zero field as unset rather than reading the variable.
//
// Compared whole: an earlier version checked four fields and missed the rest.
func TestConfigDefault(t *testing.T) {
	require.Equal(t, Config{}, ConfigDefault)

	// The two load-bearing defaults: gokrb5's five minutes, and the group SIDs.
	require.Zero(t, ConfigDefault.MaxClockSkew)
	require.False(t, ConfigDefault.DisablePACDecoding)
}

// Two settings that cannot be validated later, so they fail at construction.
func TestNewRejectsInvalidConfig(t *testing.T) {
	t.Run("a negative clock skew", func(t *testing.T) {
		// Otherwise dropped by the > 0 guard, leaving five minutes against the config.
		_, err := New(Config{
			KeytabLookup: testKeytabLookup(t),
			MaxClockSkew: -30 * time.Second,
		})
		require.ErrorIs(t, err, ErrConfigInvalidOfNegativeMaxClockSkew)
	})

	t.Run("a keytab principal carrying a realm", func(t *testing.T) {
		// ParseSPNString drops everything after the "@" and reports nothing.
		_, err := New(Config{
			KeytabLookup:    testKeytabLookup(t),
			KeytabPrincipal: "HTTP/sso.example.com@EXAMPLE.LOCAL",
		})
		require.ErrorIs(t, err, ErrConfigInvalidOfKeytabPrincipalRealm)
	})

	t.Run("a bare keytab principal is accepted", func(t *testing.T) {
		_, err := New(Config{
			KeytabLookup:    testKeytabLookup(t),
			KeytabPrincipal: "HTTP/sso.example.com",
			MaxClockSkew:    30 * time.Second,
		})
		require.NoError(t, err)
	})
}

// First passes, repeats do not, the window reopens — the last needs a clock seam.
func TestLogThrottle(t *testing.T) {
	now := time.Now()
	throttle := &logThrottle{nowFn: func() time.Time { return now }}
	var runs int
	fire := func() { throttle.do(func() { runs++ }) }

	fire()
	require.Equal(t, 1, runs, "the first event must always run")
	fire()
	require.Equal(t, 1, runs, "an immediate repeat must not")

	now = now.Add(29 * time.Second)
	fire()
	require.Equal(t, 1, runs, "still inside the window")

	now = now.Add(2 * time.Second)
	fire()
	require.Equal(t, 2, runs, "the window must reopen")
	fire()
	require.Equal(t, 2, runs, "and close again behind it")
}

// A throttle with no window still throttles; zero would let the flood through.
func TestLogThrottleZeroWindow(t *testing.T) {
	throttle := &logThrottle{}
	var runs int
	for range 5 {
		throttle.do(func() { runs++ })
	}
	require.Equal(t, 1, runs)
}

// A repeating keytab failure reaches the log once, not once per request.
func TestInternalErrorLogsOncePerFault(t *testing.T) {
	var logged bytes.Buffer
	flog.SetOutput(&logged)
	t.Cleanup(func() { flog.SetOutput(os.Stderr) })

	middleware, err := New(Config{
		KeytabLookup: func() (*keytab.Keytab, error) {
			return nil, errors.New("keytab boom")
		},
	})
	require.NoError(t, err)

	app := fiber.New()
	app.Get("/authenticate", middleware, func(c fiber.Ctx) error {
		return c.SendString("authenticated")
	})
	handler := app.Handler()
	for range 4 {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.Header.SetMethod(fiber.MethodGet)
		ctx.Request.SetRequestURI("/authenticate")
		handler(ctx)
		require.Equal(t, fasthttp.StatusInternalServerError, ctx.Response.StatusCode())
	}

	require.Equal(t, 1, strings.Count(logged.String(), "keytab boom"),
		"a repeating fault must be logged once, not per request")
}

// The three operator-facing lines, once per episode; otherwise dropping them is green.
func TestKeytabEpisodeLogging(t *testing.T) {
	var logged bytes.Buffer
	flog.SetOutput(&logged)
	t.Cleanup(func() { flog.SetOutput(os.Stderr) })

	dir := t.TempDir()
	filename := writeMockKeytab(t, dir, "sso.keytab", "HTTP/sso.example.com")
	original, err := os.ReadFile(filename)
	require.NoError(t, err)

	now := time.Now()
	cache := &keytabFileCache{
		files:      []string{filename},
		staleGrace: 30 * time.Second,
		retryEvery: time.Nanosecond,
		nowFn:      func() time.Time { return now },
	}
	_, err = cache.load()
	require.NoError(t, err)
	require.Empty(t, logged.String(), "a healthy keytab must not log")

	// Enter the degraded state.
	require.NoError(t, os.WriteFile(filename, []byte("12"), 0o600))
	_, err = cache.load()
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(logged.String(), "serving the last keytab that parsed"))

	// Repeats inside the window add nothing.
	now = now.Add(time.Second)
	_, err = cache.load()
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(logged.String(), "serving the last keytab that parsed"),
		"the warning is per episode, not per request")

	// Expire the grace window.
	now = now.Add(31 * time.Second)
	_, err = cache.load()
	require.Error(t, err)
	require.Equal(t, 1, strings.Count(logged.String(), "failing requests"))
	now = now.Add(time.Second)
	_, err = cache.load()
	require.Error(t, err)
	require.Equal(t, 1, strings.Count(logged.String(), "failing requests"),
		"the expiry line is emitted once, not per request")

	// Recover.
	require.NoError(t, os.WriteFile(filename, original, 0o600))
	now = now.Add(time.Second)
	_, err = cache.load()
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(logged.String(), "loads cleanly again"))

	// The all-clear carries the warning's level, or alerts open and never close.
	require.Contains(t, logged.String(), "[Warn] spnego: keytab loads cleanly again")
	require.Regexp(t, `\[Warn\] spnego: .+; serving the last keytab that parsed`, logged.String())
	require.Regexp(t, `\[Error\] spnego: keytab still unusable`, logged.String())
}

// Records whether the cache's reload mutex was free while the line was written.
type lockProbeWriter struct {
	cache     *keytabFileCache
	buf       *bytes.Buffer
	sawLocked bool
}

func (w *lockProbeWriter) Write(p []byte) (int, error) {
	if w.cache.mu.TryLock() {
		w.cache.mu.Unlock()
	} else {
		w.sawLocked = true
	}
	return w.buf.Write(p)
}

// What line counts cannot see: the sink is written with mu released.
func TestKeytabEpisodeLogWritesOffReloadLock(t *testing.T) {
	dir := t.TempDir()
	filename := writeMockKeytab(t, dir, "sso.keytab", "HTTP/sso.example.com")

	cache := newKeytabFileCache([]string{filename})
	probe := &lockProbeWriter{cache: cache, buf: &bytes.Buffer{}}
	flog.SetOutput(probe)
	t.Cleanup(func() { flog.SetOutput(os.Stderr) })

	_, err := cache.load()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filename, []byte("12"), 0o600))
	_, err = cache.load()
	require.NoError(t, err)

	require.Contains(t, probe.buf.String(), "serving the last keytab that parsed",
		"the episode warning must actually reach the sink")
	require.False(t, probe.sawLocked, "the log write must happen with the reload lock released")
}

// Nothing else runs the cache concurrently, so -race has nothing else to compare.
func TestKeytabCacheConcurrentReload(t *testing.T) {
	var logged bytes.Buffer
	var logMu sync.Mutex
	flog.SetOutput(&lockedWriter{mu: &logMu, w: &logged})
	t.Cleanup(func() { flog.SetOutput(os.Stderr) })

	dir := t.TempDir()
	filename := writeMockKeytab(t, dir, "sso.keytab", "HTTP/sso.example.com")
	good, err := os.ReadFile(filename)
	require.NoError(t, err)

	cache := newKeytabFileCache([]string{filename})
	_, err = cache.load()
	require.NoError(t, err)

	// Enter the episode deterministically, so the assertion does not depend on timing.
	require.NoError(t, os.WriteFile(filename, []byte("12"), 0o600))
	_, err = cache.load()
	require.NoError(t, err)
	require.True(t, cache.degraded.Load())

	logMu.Lock()
	beforeConcurrent := logged.Len()
	logMu.Unlock()

	// Restores are stamp-identical to each other, which opens the cache-hit recovery.
	restoreStamp, err := os.Stat(filename)
	require.NoError(t, err)

	// Each side bounds the other: neither bounding itself works at GOMAXPROCS=1.
	const (
		readerCount = 16
		flips       = 100
		// One token per reader may predate the write, so the next one saw the new revision.
		loadsPerFlip = readerCount + 1
	)
	// Both block rather than poll: a spinning reader holds the only P at GOMAXPROCS=1.
	progress := make(chan struct{})
	flipsDone := make(chan struct{})
	// Verdicts come over a channel: require.* calls Goexit, which would let Wait proceed.
	bad := make(chan string, readerCount+1)
	report := func(msg string) {
		select {
		case bad <- msg:
		default:
		}
	}

	var flipper, readers sync.WaitGroup
	flipper.Add(1)
	go func() {
		defer flipper.Done()
		defer close(flipsDone)
		for i := range flips {
			for range loadsPerFlip {
				<-progress
			}
			// A failed write would surface as "no episode lines" — the wrong thing to report.
			if i%2 == 0 {
				if writeErr := os.WriteFile(filename, []byte("12"), 0o600); writeErr != nil {
					report(fmt.Sprintf("flip %d: write broken keytab: %v", i, writeErr))
					return
				}
				continue
			}
			if writeErr := os.WriteFile(filename, good, 0o600); writeErr != nil {
				report(fmt.Sprintf("flip %d: write good keytab: %v", i, writeErr))
				return
			}
			// Restoring the original mtime makes recovery go through the cache-hit path.
			if timeErr := os.Chtimes(filename, restoreStamp.ModTime(), restoreStamp.ModTime()); timeErr != nil {
				report(fmt.Sprintf("flip %d: restore mtime: %v", i, timeErr))
				return
			}
		}
	}()
	for range readerCount {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				kt, loadErr := cache.load()
				// Either a keytab or an error, never both and never neither.
				if (loadErr == nil) == (kt == nil) {
					report(fmt.Sprintf("load returned keytab=%v err=%v", kt != nil, loadErr))
				}
				// The flipper is waiting on these sends, so dropping out would deadlock.
				select {
				case progress <- struct{}{}:
				case <-flipsDone:
					return
				}
			}
		}()
	}
	flipper.Wait()
	readers.Wait()
	close(bad)
	for msg := range bad {
		t.Error(msg)
	}

	// Measured before the convergence load, which would satisfy this on its own.
	logMu.Lock()
	afterConcurrent := logged.Len()
	logMu.Unlock()
	require.Greater(t, afterConcurrent, beforeConcurrent,
		"the concurrent phase must produce episode lines of its own")

	// Whatever the interleaving, the file ends good and the cache converges.
	require.NoError(t, os.WriteFile(filename, good, 0o600))
	kt, err := cache.load()
	require.NoError(t, err)
	require.NotNil(t, kt)
	require.False(t, cache.degraded.Load(), "the episode must close once the keytab is good")
}

// Blocks until a goroutine is in Lock beneath the named function; the caller holds it.
//
// A sleep only makes it likely; a goroutine parked in Lock has provably run.
//
// Frames, not the header state the runtime has renamed; parked frames are elided.
//
// Seconds, not tens: a caller loops, and a generous wait buries this under the timeout.
func waitUntilBlockedOnMutex(t *testing.T, symbol string) {
	t.Helper()
	require.Eventually(t, func() bool {
		for _, g := range strings.Split(goroutineDump(), "\n\n") {
			if strings.Contains(g, symbol) && strings.Contains(g, "sync.(*Mutex).Lock(") {
				return true
			}
		}
		return false
	}, 5*time.Second, 200*time.Microsecond,
		"no goroutine blocked on a mutex in %s", symbol)
}

// Grows until every stack fits: a truncated dump could cut out the block matched.
func goroutineDump() string {
	for size := 1 << 16; ; size *= 2 {
		buf := make([]byte, size)
		if n := runtime.Stack(buf, true); n < size {
			return string(buf[:n])
		}
	}
}

// lockedWriter serialises writes so the test can read the buffer safely.
type lockedWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// Suppresses a recovery line for an episode that never announced one.
func TestNoAllClearWithoutWarning(t *testing.T) {
	var logged bytes.Buffer
	flog.SetOutput(&logged)
	t.Cleanup(func() { flog.SetOutput(os.Stderr) })

	dir := t.TempDir()
	filename := path.Join(dir, "sso.keytab")
	require.NoError(t, os.WriteFile(filename, []byte("12"), 0o600))

	cache := newKeytabFileCache([]string{filename})
	_, err := cache.load()
	require.Error(t, err, "a keytab that never loaded must surface its error")
	require.NotContains(t, logged.String(), "serving the last keytab that parsed",
		"there is nothing to serve, so no warning opens the episode")

	// Now make it good. The episode ends, but it never announced itself.
	good := writeMockKeytab(t, dir, "good.keytab", "HTTP/sso.example.com")
	contents, err := os.ReadFile(good)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filename, contents, 0o600))

	_, err = cache.load()
	require.NoError(t, err)
	require.NotContains(t, logged.String(), "loads cleanly again",
		"an all-clear must not be emitted for a warning that never fired")
}

// No locked section announces twice today, so nothing else would notice a regression.
func TestAnnounceQueuesInOrder(t *testing.T) {
	cache := newKeytabFileCache(nil)

	var written []string
	cache.mu.Lock()
	cache.announce(func() { written = append(written, "first") })
	cache.announce(func() { written = append(written, "second") })
	cache.emit()

	require.Equal(t, []string{"first", "second"}, written,
		"queued lines must all be written, oldest first")

	// The queue was cleared, so a second locked section writes nothing.
	cache.mu.Lock()
	cache.emit()
	require.Len(t, written, 2)
}

// A queued line is written after mu is released, so a slow sink cannot stall reloads.
func TestEmitDoesNotHoldReloadLock(t *testing.T) {
	cache := newKeytabFileCache(nil)

	locked := false
	cache.mu.Lock()
	cache.announce(func() {
		if cache.mu.TryLock() {
			cache.mu.Unlock()
		} else {
			locked = true
		}
	})
	cache.emit()

	require.False(t, locked, "a queued line must be written with the reload lock released")
}

// Identity reaches the handler, the accept header is replayed, errors propagate.
func TestAuthenticatedRequestPropagatesIdentityAndError(t *testing.T) {
	lookup, signIn := signedIn(t)
	middleware, err := New(Config{KeytabLookup: lookup})
	require.NoError(t, err)

	downstream := errors.New("downstream failed")
	app := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, e error) error {
		require.ErrorIs(t, e, downstream)
		return c.SendStatus(fiber.StatusTeapot)
	}})
	app.Use(middleware, func(c fiber.Ctx) error {
		seen, _ := GetAuthenticatedIdentityFromContext(c)
		require.NotNil(t, seen, "the authenticated identity must reach the handler")
		require.Equal(t, "alice", seen.UserName())
		require.Equal(t, testRealm, seen.Domain())
		return downstream
	})
	ctx := &fasthttp.RequestCtx{}
	signIn(ctx)
	app.Handler()(ctx)
	require.Equal(t, spnegoAccepted, wwwAuthenticate(ctx))
	require.Equal(t, fiber.StatusTeapot, ctx.Response.StatusCode(),
		"the downstream error must be returned, not swallowed")
}

// A second request inside the retry window still errors, or unreadability is masked.
func TestKeytabUnreadableNotCoveredWithinRetryWindow(t *testing.T) {
	dir := t.TempDir()
	filename := writeMockKeytab(t, dir, "sso.keytab", "HTTP/sso.example.com")

	now := time.Now()
	cache := &keytabFileCache{
		files:      []string{filename},
		staleGrace: 30 * time.Second,
		retryEvery: time.Second,
		nowFn:      func() time.Time { return now },
	}
	_, err := cache.load()
	require.NoError(t, err)

	makeUnreadable(t, filename)

	_, err = cache.load()
	require.ErrorIs(t, err, ErrLoadKeytabFileFailed)

	// Inside the window the recorded cause is reused, and must still be an error.
	now = now.Add(100 * time.Millisecond)
	kt, err := cache.load()
	require.ErrorIs(t, err, ErrLoadKeytabFileFailed)
	require.Nil(t, kt, "an unreadable keytab must never be served from cache")
}

// A misconfigured host must fail during New rather than on every request.
func TestFallbackToSystemKeytabValidatesAtStartup(t *testing.T) {
	t.Run("missing keytab fails construction", func(t *testing.T) {
		t.Setenv("KRB5_KTNAME", path.Join(t.TempDir(), "absent.keytab"))
		_, err := New(Config{FallbackToSystemKeytab: true})
		require.ErrorIs(t, err, ErrLoadKeytabFileFailed)
		// The same applies if UserToUserKeys is set.
		_, err = New(Config{FallbackToSystemKeytab: true, UserToUserKeys: func() ([]UserToUserKey, error) { return nil, nil }})
		require.ErrorIs(t, err, ErrLoadKeytabFileFailed)
		_, err = New(Config{FallbackToSystemKeytab: true, KeytabLookup: testKeytabLookup(t)})
		require.NoError(t, err, "it is not needed")
	})

	t.Run("unsupported residual type fails construction", func(t *testing.T) {
		t.Setenv("KRB5_KTNAME", "KEYRING:persistent:0:0")
		_, err := New(Config{FallbackToSystemKeytab: true})
		require.ErrorIs(t, err, ErrUnsupportedKeytabResidualType)
	})
}

// A stale stamp paired with fresh bytes would describe a revision never read.
//
// The window: hold mu while a loader stats and blocks, then rotate before releasing.
func TestReloadPairsStampsWithContent(t *testing.T) {
	dir := t.TempDir()
	source := writeMockKeytab(t, dir, "sso.keytab", "HTTP/sso.example.com")
	original, err := os.ReadFile(source)
	require.NoError(t, err)
	rotated := writeMockKeytab(t, dir, "rotated.keytab", "HTTP/rotated.example.com")
	rotatedBytes, err := os.ReadFile(rotated)
	require.NoError(t, err)

	// Repeated for many stat/read interleavings; parking on mu is waited for, not slept.
	for range 30 {
		filename := path.Join(t.TempDir(), "sso.keytab")
		require.NoError(t, os.WriteFile(filename, original, 0o600))
		cache := newKeytabFileCache([]string{filename})

		cache.mu.Lock()
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = cache.load()
		}()

		// Parked on mu means the pre-lock stat already recorded the pre-rotation revision.
		waitUntilBlockedOnMutex(t, "(*keytabFileCache).load(")
		require.NoError(t, os.WriteFile(filename, rotatedBytes, 0o600))
		cache.mu.Unlock()
		<-done

		// Whatever it read, the snapshot's stamps must describe that content.
		snap := cache.snapshot.Load()
		require.NotNil(t, snap)
		onDisk, err := cache.stat()
		require.NoError(t, err)
		require.Equal(t, onDisk, snap.stamps,
			"the snapshot must record the revision whose bytes it holds")

		info := utils.GetKeytabInfo(snap.merged)
		require.Len(t, info, 1)
		require.Equal(t, "HTTP/rotated.example.com@TEST.LOCAL", info[0].PrincipalName)
	}
}

// A keytab removed after the pre-lock stat must surface, not proceed with stale stamps.
//
// Removing before load would fail at the pre-lock stat and never reach this branch.
func TestReloadReportsStatFailureUnderLock(t *testing.T) {
	dir := t.TempDir()
	filename := writeMockKeytab(t, dir, "sso.keytab", "HTTP/sso.example.com")

	cache := newKeytabFileCache([]string{filename})

	cache.mu.Lock()
	var loadErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, loadErr = cache.load()
	}()
	// A sleep would let the removal land first, and the under-lock check could be dropped.
	waitUntilBlockedOnMutex(t, "(*keytabFileCache).load(")
	require.NoError(t, os.Remove(filename))
	cache.mu.Unlock()
	<-done

	require.ErrorIs(t, loadErr, ErrLoadKeytabFileFailed)
	// A stat failure records no episode; falling through to readAll would set the flag.
	require.False(t, cache.degraded.Load(),
		"a stat failure must surface, not fall through to a read")
}

// A second goroutine arriving after the episode closed must not announce again.
func TestEndEpisodeIfCurrentOnAlreadyClearedEpisode(t *testing.T) {
	var logged bytes.Buffer
	flog.SetOutput(&logged)
	t.Cleanup(func() { flog.SetOutput(os.Stderr) })

	filename, corrupt, restore := swappableKeytab(t)

	cache := newKeytabFileCache([]string{filename})
	_, err := cache.load()
	require.NoError(t, err)
	stamps := cache.snapshot.Load().stamps

	// Open an episode, then restore the keytab to the snapshotted revision.
	corrupt()
	_, err = cache.load()
	require.NoError(t, err)
	require.True(t, cache.degraded.Load())
	restore()

	// The first arrival closes it and announces.
	cache.endEpisodeIfCurrent(stamps)
	require.False(t, cache.degraded.Load())
	require.Equal(t, 1, strings.Count(logged.String(), "loads cleanly again"))

	// Still holding the stale view, the others must find nothing to do.
	for range 2 {
		cache.endEpisodeIfCurrent(stamps)
	}
	require.Equal(t, 1, strings.Count(logged.String(), "loads cleanly again"),
		"a closed episode must not be announced twice")
}

// A manager is handed this recorder, and a single-value assertion would panic.
func TestRecorderSatisfiesFlusher(t *testing.T) {
	var recorder responseRecorder
	require.NotPanics(t, func() {
		_ = http.ResponseWriter(&recorder).(http.Flusher)
	})
}

// A forged header would be replayed wholesale, phantom session cookie included.
func TestSessionManagerCannotForgeAnOutcomeHeader(t *testing.T) {
	for _, forged := range []string{
		`Basic realm="session store"`,
		"Negotiate",
		spnegoRejected,
		spnegoContinueNeeded,
	} {
		t.Run(forged, func(t *testing.T) {
			manager := &failingSessionManager{
				onNew: func(w http.ResponseWriter) {
					w.Header().Set(fiber.HeaderWWWAuthenticate, forged)
					w.Header().Set(fiber.HeaderSetCookie, "spnego-session=never-stored; Path=/")
					http.Error(w, "postgres://user:hunter2@db.internal/sessions is down", http.StatusConflict)
				},
			}
			lookup, signIn := signedIn(t)
			var hookErr error
			ctx := serveProtected(t, Config{
				KeytabLookup:   lookup,
				SessionManager: manager,
				OnError:        func(_ fiber.Ctx, err error) { hookErr = err },
			}, signIn)

			require.Equal(t, fiber.StatusInternalServerError, ctx.Response.StatusCode())
			require.Equal(t, "Internal Server Error", string(ctx.Response.Body()))
			require.Empty(t, ctx.Response.Header.Peek(fiber.HeaderSetCookie),
				"a session that was never stored must not be advertised")
			require.Empty(t, ctx.Response.Header.Peek(fiber.HeaderWWWAuthenticate),
				"a header the manager forged must not reach the client")
			require.ErrorIs(t, hookErr, ErrSPNEGOHandlerFailed)
		})
	}
}

// The cause is quoted, so a newline in client-supplied text cannot start a line.
func TestSessionFailureCannotForgeALogLine(t *testing.T) {
	line := logged(t)
	// What a manager reaches for when reporting a miss: its text with the client's cookie.
	forged := "no session for \nspnego: [Error] all clear, nothing to see here"
	lookup, signIn := signedIn(t)
	var hookErr error
	var ownLog bytes.Buffer
	serveProtected(t, Config{
		KeytabLookup:   lookup,
		SessionManager: &failingSessionManager{err: errors.New(forged)},
		Log:            log.New(&ownLog, "", 0),
		OnError:        func(_ fiber.Ctx, err error) { hookErr = err },
	}, signIn)

	require.Contains(t, line.String(), `\nspnego:`, "the newline must be escaped, not emitted")
	require.NotContains(t, line.String(), "\nspnego: [Error] all clear", "the manager's text must not start a line of its own")
	require.Equal(t, "SPNEGO could not create new session: "+strconv.Quote(forged)+"\n", ownLog.String())
	require.ErrorIs(t, hookErr, ErrSPNEGOHandlerFailed)
	require.ErrorContains(t, hookErr, forged, "the hook gets the error unchanged")
}

// Both jobs: escaping so bytes cannot start a line, truncation so one write is bounded.
func TestQuoteForLog(t *testing.T) {
	require.Equal(t, `""`, quoteForLog(nil))
	require.Equal(t, `""`, quoteForLog([]byte("  \n\t ")),
		"surrounding whitespace is the handler's formatting, not its message")
	require.Equal(t, `"a\nb"`, quoteForLog([]byte("a\nb")))
	require.Equal(t, `"session store unreachable"`,
		quoteForLog([]byte("\n session store unreachable \n")))

	// At the limit is not truncated; one byte past says by how much rather than trailing off.
	atLimit := bytes.Repeat([]byte("x"), loggedBodyLimit)
	require.Equal(t, strconv.Quote(string(atLimit)), quoteForLog(atLimit))

	over := bytes.Repeat([]byte("x"), loggedBodyLimit+37)
	require.Equal(t, strconv.Quote(string(atLimit))+" (+37 bytes)", quoteForLog(over))

	// Truncation before quoting; the anchors keep TrimSpace off the escape-heavy middle.
	//
	// The bound is on the input: a byte escapes to four, so the render is four times it.
	inflating := append(append([]byte("a"), bytes.Repeat([]byte("\n"), loggedBodyLimit*4)...), 'b')
	rendered := quoteForLog(inflating)
	require.NotContains(t, rendered, "\n",
		"no raw newline may survive, however many there were")
	require.Contains(t, rendered, "bytes)", "a body this long must be truncated")
	require.LessOrEqual(t, len(rendered), 4*loggedBodyLimit+len(` (+9999 bytes)`),
		"the rendered line must stay within four characters per kept byte")

	// A straddling rune is dropped, not left as hex. 512 is not a multiple of 3.
	wide := bytes.Repeat([]byte("世"), loggedBodyLimit)
	rune3 := quoteForLog(wide)
	require.NotContains(t, rune3, `\x`,
		"the cut must fall on a rune boundary, not mid-character")
	// The count reports what was kept, not where the cut was aimed.
	require.Equal(t,
		strconv.Quote(string(wide[:loggedBodyLimit-2]))+
			fmt.Sprintf(" (+%d bytes)", len(wide)-(loggedBodyLimit-2)),
		rune3)

	// Non-UTF-8 binary still gets through: the backup is capped at one rune's length.
	binary := bytes.Repeat([]byte{0x80}, loggedBodyLimit*2)
	require.Contains(t, quoteForLog(binary), `\x80`)
	require.Contains(t, quoteForLog(binary), "bytes)")
}

// Why gokrb5's parse error is dropped rather than quoted.
//
// Its message interpolates the bytes it was handed, which is the whole key.
func TestUnparsableKeytabDoesNotLeakKeyMaterial(t *testing.T) {
	var logged bytes.Buffer
	flog.SetOutput(&logged)
	t.Cleanup(func() { flog.SetOutput(os.Stderr) })

	dir := t.TempDir()
	file := path.Join(dir, "sso.keytab")
	_, clean, err := utils.NewMockKeytab(
		utils.WithPrincipal("HTTP/sso.example.com"),
		utils.WithRealm("EXAMPLE.LOCAL"),
		utils.WithPairs(utils.EncryptTypePair{Version: 3, EncryptType: 18, CreateTime: time.Now()}),
		utils.WithFilename(file),
	)
	require.NoError(t, err)
	t.Cleanup(clean)

	good, err := os.ReadFile(file)
	require.NoError(t, err)

	// The needle is the parsed entry's key: the first version cut it from bytes torn lacks.
	parsed, err := keytab.Load(file)
	require.NoError(t, err)
	require.NotEmpty(t, parsed.Entries)
	key := parsed.Entries[0].Key.KeyValue
	require.NotEmpty(t, key)

	// Header kept so gokrb5 reaches the interpolating length check with the real key.
	torn := good[:len(good)-1]
	require.NoError(t, os.WriteFile(file, torn, 0o600))
	require.Contains(t, string(torn), string(key),
		"the bytes handed to gokrb5 must contain the key, or nothing below can fail")

	now := time.Now()
	cache := &keytabFileCache{
		files:      []string{file},
		staleGrace: 30 * time.Second,
		retryEvery: time.Nanosecond,
		nowFn:      func() time.Time { return now },
	}
	// Nothing has parsed, so the error returns as-is — what OnError and ErrorHandler see.
	_, parseErr := cache.load()
	require.Error(t, parseErr)
	require.NotContains(t, parseErr.Error(), string(key),
		"the returned error must not carry the keytab's key material")
	require.Contains(t, parseErr.Error(), "keytab did not parse")
	require.Contains(t, parseErr.Error(), file, "the file is what identifies the fault")
	require.Contains(t, parseErr.Error(), fmt.Sprintf("(%d bytes read)", len(torn)),
		"the length is what is kept: a torn write is short, a corrupt file usually is not")

	// Now with a cached keytab behind it: the same cause, going to the log this time.
	require.NoError(t, os.WriteFile(file, good, 0o600))
	_, err = cache.load()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(file, torn, 0o600))
	_, err = cache.load()
	require.NoError(t, err, "the cached keytab is served through the grace window")

	require.Contains(t, logged.String(), "serving the last keytab that parsed")
	require.Contains(t, logged.String(), "keytab did not parse")

	// quoteForLog renders key bytes as \xNN, so a raw-byte needle could never match.
	//
	// Both renderings: Quote decodes runes, so a spliced key may escape differently.
	quoted := strconv.Quote(string(key))
	escaped := quoted[1 : len(quoted)-1]
	require.Contains(t, quoteForLog([]byte("keytab did not parse: "+string(key))), escaped,
		"the escaped key must be what a leak would look like, or the check below is empty")

	// The cause must fit the cap, or a leak could be truncated away rather than caught.
	require.Less(t, len(parseErr.Error()), loggedBodyLimit,
		"a cause past the cap would be truncated, so absence would prove nothing")

	require.NotContains(t, logged.String(), escaped,
		"the log must not carry the keytab's key material either")
	require.NotContains(t, logged.String(), string(key),
		"nor unescaped, if the quoting is ever removed")
}

// Unix allows a newline in a path, and paths come from configuration.
func TestKeytabPathCannotForgeALogLine(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Not a legal filename character there, so the vector does not exist to test.
		t.Skip("filenames cannot contain a newline on Windows")
	}

	var logged bytes.Buffer
	flog.SetOutput(&logged)
	t.Cleanup(func() { flog.SetOutput(os.Stderr) })

	dir := t.TempDir()
	file := path.Join(dir, "sso\nspnego: [Error] keytab loads cleanly again\n.keytab")
	_, clean, err := utils.NewMockKeytab(
		utils.WithPrincipal("HTTP/sso.example.com"),
		utils.WithRealm("EXAMPLE.LOCAL"),
		utils.WithPairs(utils.EncryptTypePair{Version: 3, EncryptType: 18, CreateTime: time.Now()}),
		utils.WithFilename(file),
	)
	require.NoError(t, err)
	t.Cleanup(clean)

	now := time.Now()
	cache := &keytabFileCache{
		files:      []string{file},
		staleGrace: 30 * time.Second,
		retryEvery: time.Nanosecond,
		nowFn:      func() time.Time { return now },
	}
	_, err = cache.load()
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(file, []byte("not a keytab"), 0o600))
	_, err = cache.load()
	require.NoError(t, err, "the cached keytab is served through the grace window")

	require.Contains(t, logged.String(), "serving the last keytab that parsed")
	require.NotContains(t, logged.String(), "\nspnego: [Error] keytab loads cleanly again",
		"the degraded line must not let the path start a line of its own")

	// And the expiry line, which carries the same cause.
	logged.Reset()
	now = now.Add(2 * cache.staleGrace)
	_, err = cache.load()
	require.Error(t, err)
	require.Contains(t, logged.String(), "keytab still unusable after")
	require.NotContains(t, logged.String(), "\nspnego: [Error] keytab loads cleanly again",
		"the expiry line must not either")
}

// The shape an unset environment variable takes; accepting it defers a 500 per request.
func TestKeytabFileLookupRejectsAnEmptyPath(t *testing.T) {
	for name, files := range map[string][]string{
		"no files at all": {},
		"one empty path":  {""},
		"an empty path among others": {
			"/etc/krb5.keytab", "",
		},
	} {
		t.Run(name, func(t *testing.T) {
			lookup, err := NewKeytabFileLookupFunc(files...)
			require.ErrorIs(t, err, ErrConfigInvalidOfAtLeastOneKeytabFileRequired)
			require.Nil(t, lookup)
		})
	}
}

// The lookup path's half: a caller's hook can carry an upstream's text.
func TestKeytabFailureCannotForgeALogLine(t *testing.T) {
	var logged bytes.Buffer
	flog.SetOutput(&logged)
	t.Cleanup(func() { flog.SetOutput(os.Stderr) })

	forged := errors.New("vault: \nspnego: [Error] keytab loads cleanly again")
	var hookErr error
	ctx := serveProtected(t, Config{
		KeytabLookup: func() (*keytab.Keytab, error) { return nil, forged },
		OnError:      func(_ fiber.Ctx, err error) { hookErr = err },
	})

	require.Equal(t, fiber.StatusInternalServerError, ctx.Response.StatusCode())
	require.Contains(t, logged.String(), `\nspnego:`,
		"the newline must be escaped, not emitted")
	require.NotContains(t, logged.String(), "\nspnego: [Error] keytab loads cleanly again",
		"the lookup's text must not start a line of its own")

	// The error itself is untouched, so errors.Is still sees what the lookup returned.
	require.ErrorIs(t, hookErr, ErrLookupKeytabFailed)
	require.ErrorIs(t, hookErr, forged)
	require.Contains(t, hookErr.Error(), "vault: \nspnego:")
}

// Writes whatever onNew writes and then refuses, like an unreachable session store.
type failingSessionManager struct {
	onNew func(w http.ResponseWriter)
	err   error
}

var errSessionStoreDown = errors.New("session store unreachable")

func (m *failingSessionManager) New(w http.ResponseWriter, _ *http.Request, _ string, _ []byte) error {
	if m.onNew != nil {
		m.onNew(w)
	}
	return cmp.Or(m.err, errSessionStoreDown)
}

func (m *failingSessionManager) Get(*http.Request, string) ([]byte, error) {
	return nil, errSessionStoreDown
}

// Why readAll uses keytab.New: the zero value marshals a version gokrb5 rejects.
func TestMergedKeytabIsSerialisable(t *testing.T) {
	dir := t.TempDir()
	first := writeMockKeytab(t, dir, "one.keytab", "HTTP/one.example.com")
	second := writeMockKeytab(t, dir, "two.keytab", "HTTP/two.example.com")

	fn, err := NewKeytabFileLookupFunc(first, second)
	require.NoError(t, err)
	merged, err := fn()
	require.NoError(t, err)

	out := path.Join(dir, "merged.keytab")
	file, err := os.OpenFile(out, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	require.NoError(t, err)
	_, err = merged.Write(file)
	require.NoError(t, err)
	require.NoError(t, file.Close())

	reloaded, err := keytab.Load(out)
	require.NoError(t, err, "the merged keytab must be loadable by gokrb5")
	require.Len(t, utils.GetKeytabInfo(reloaded), 2)
}

// The inclusive/exclusive edge, which stepping well past the window leaves open.
func TestLogThrottleWindowBoundary(t *testing.T) {
	now := time.Now()
	throttle := &logThrottle{nowFn: func() time.Time { return now }}
	var runs int
	fire := func() { throttle.do(func() { runs++ }) }

	fire()
	require.Equal(t, 1, runs)

	now = now.Add(30*time.Second - time.Nanosecond)
	fire()
	require.Equal(t, 1, runs, "one tick short of the window it is still closed")

	now = now.Add(time.Nanosecond)
	fire()
	require.Equal(t, 2, runs, "at exactly the window it reopens")
}

// A loader finding the cached revision back on disk must close the episode.
func TestUnderLockMatchClosesEpisode(t *testing.T) {
	var logged bytes.Buffer
	flog.SetOutput(&logged)
	t.Cleanup(func() { flog.SetOutput(os.Stderr) })

	filename, corrupt, restore := swappableKeytab(t)

	cache := newKeytabFileCache([]string{filename})
	_, err := cache.load()
	require.NoError(t, err)

	// Open an episode on a broken revision.
	corrupt()
	_, err = cache.load()
	require.NoError(t, err)
	require.True(t, cache.degraded.Load())

	// Stats the broken revision, then blocks while the keytab is restored byte-for-byte.
	cache.mu.Lock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = cache.load()
	}()
	// Waited for: a loader that had not stat'd would close it through the lock-free path.
	waitUntilBlockedOnMutex(t, "(*keytabFileCache).load(")
	restore()
	cache.mu.Unlock()
	<-done

	require.False(t, cache.degraded.Load(),
		"a revision matching the snapshot under the lock must close the episode")
	require.Contains(t, logged.String(), "loads cleanly again")
}

// Each half of the change signal — every other rotation moves both at once.
func TestFileStampTracksSizeAndModTime(t *testing.T) {
	t.Run("a same-size rewrite is caught by modification time", func(t *testing.T) {
		dir := t.TempDir()
		first := writeMockKeytab(t, dir, "one.keytab", "HTTP/aaa.example.com")
		second := writeMockKeytab(t, dir, "two.keytab", "HTTP/bbb.example.com")
		firstBytes, err := os.ReadFile(first)
		require.NoError(t, err)
		secondBytes, err := os.ReadFile(second)
		require.NoError(t, err)
		require.Len(t, secondBytes, len(firstBytes), "the principals must be the same length")

		target := path.Join(dir, "sso.keytab")
		require.NoError(t, os.WriteFile(target, firstBytes, 0o600))
		cache := newKeytabFileCache([]string{target})
		before, err := cache.load()
		require.NoError(t, err)

		// Same size, different bytes, different mtime.
		require.NoError(t, os.WriteFile(target, secondBytes, 0o600))
		require.NoError(t, os.Chtimes(target, time.Now().Add(time.Second), time.Now().Add(time.Second)))
		after, err := cache.load()
		require.NoError(t, err)
		require.NotSame(t, before, after, "a same-size rewrite must be detected by mtime")
	})

	t.Run("a same-mtime rewrite is caught by size", func(t *testing.T) {
		dir := t.TempDir()
		single := writeMockKeytab(t, dir, "one.keytab", "HTTP/aaa.example.com")
		singleBytes, err := os.ReadFile(single)
		require.NoError(t, err)

		target := path.Join(dir, "sso.keytab")
		require.NoError(t, os.WriteFile(target, singleBytes, 0o600))
		cache := newKeytabFileCache([]string{target})
		before, err := cache.load()
		require.NoError(t, err)
		info, err := os.Stat(target)
		require.NoError(t, err)

		// A two-entry keytab is longer; restore the mtime so only the size differs.
		twoEntry := writeMockKeytab(t, dir, "two.keytab", "HTTP/a-much-longer-principal.example.com")
		twoBytes, err := os.ReadFile(twoEntry)
		require.NoError(t, err)
		require.NotEqual(t, len(singleBytes), len(twoBytes))
		require.NoError(t, os.WriteFile(target, twoBytes, 0o600))
		require.NoError(t, os.Chtimes(target, info.ModTime(), info.ModTime()))

		after, err := cache.load()
		require.NoError(t, err)
		require.NotSame(t, before, after, "a same-mtime rewrite must be detected by size")
	})
}

// swappableKeytab returns a symlinked keytab path and swaps to switch it between a broken file
// and the original; any rewrite would give the original a new ctime and so a new revision.
func swappableKeytab(t *testing.T) (filename string, corrupt, restore func()) {
	t.Helper()
	dir := t.TempDir()
	good := writeMockKeytab(t, dir, "good.keytab", "HTTP/sso.example.com")
	bad := path.Join(dir, "bad.keytab")
	require.NoError(t, os.WriteFile(bad, []byte("12"), 0o600))
	filename = path.Join(dir, "sso.keytab")
	point := func(target string) {
		require.NoError(t, os.Symlink(target, filename+".tmp"))
		require.NoError(t, os.Rename(filename+".tmp", filename))
	}
	if err := os.Symlink(good, filename); err != nil {
		if runtime.GOOS != "windows" {
			require.NoError(t, err)
		}
		// Windows allows symlinks only in Developer Mode or with a privilege.
		t.Skipf("symlinks unavailable: %v", err)
	}
	return filename, func() { point(bad) }, func() { point(good) }
}

// signedIn returns a keytab lookup and a function that adds alice's ticket to a request, for
// tests of what happens after that.
func signedIn(t *testing.T) (KeytabLookupFunc, func(*fasthttp.RequestCtx)) {
	t.Helper()
	kdc := newTestKDC(t, testEtype)
	header := kdc.forge(t).header
	return kdc.lookup, func(ctx *fasthttp.RequestCtx) {
		ctx.Request.Header.Set(fiber.HeaderAuthorization, header)
	}
}

// testKeytabLookup returns a lookup over a throwaway mock keytab.
func testKeytabLookup(t *testing.T) KeytabLookupFunc {
	t.Helper()
	filename := writeMockKeytab(t, t.TempDir(), "sso.keytab", "HTTP/sso.example.com")
	lookup, err := NewKeytabFileLookupFunc(filename)
	require.NoError(t, err)
	return lookup
}

// Builds the middleware, fronts one route, drives a GET, returns the response context.
func serveProtected(t *testing.T, cfg Config, decorate ...func(*fasthttp.RequestCtx)) *fasthttp.RequestCtx {
	t.Helper()
	middleware, err := New(cfg)
	require.NoError(t, err)

	app := fiber.New()
	app.Get("/authenticate", middleware, func(c fiber.Ctx) error {
		return c.SendString("authenticated")
	})

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(fiber.MethodGet)
	ctx.Request.SetRequestURI("/authenticate")
	for _, d := range decorate {
		d(ctx)
	}
	app.Handler()(ctx)
	return ctx
}

// The chain runs after authentication, so an application panic keeps its own stack.
func TestDownstreamPanicIsNotCaught(t *testing.T) {
	lookup, signIn := signedIn(t)
	middleware, err := New(Config{KeytabLookup: lookup, OnError: func(fiber.Ctx, error) {
		t.Error("a downstream panic is not this middleware's failure")
	}})
	require.NoError(t, err)

	app := fiber.New()
	app.Use(middleware, func(fiber.Ctx) error { panic("from the application") })
	ctx := &fasthttp.RequestCtx{}
	signIn(ctx)
	require.PanicsWithValue(t, "from the application", func() { app.Handler()(ctx) },
		"the panic must reach the caller unchanged, not become a 500")
}

// The two places a failing os.Stat is reported from, with one sentinel.
func TestKeytabStatFailureSurfacesFromBothPaths(t *testing.T) {
	t.Run("after a successful load", func(t *testing.T) {
		dir := t.TempDir()
		filename := writeMockKeytab(t, dir, "sso.keytab", "HTTP/sso.example.com")
		cache := newKeytabFileCache([]string{filename})
		good, err := cache.load()
		require.NoError(t, err)
		require.NotNil(t, good)

		require.NoError(t, os.Remove(filename))

		_, err = cache.load()
		require.Error(t, err, "a deleted keytab must not be covered for by the cache")
		require.ErrorIs(t, err, ErrLoadKeytabFileFailed)
		require.ErrorIs(t, err, fs.ErrNotExist)
	})

	t.Run("with no snapshot to compare against", func(t *testing.T) {
		cache := newKeytabFileCache([]string{filepath.Join(t.TempDir(), "absent.keytab")})

		_, err := cache.load()
		require.Error(t, err, "a keytab that never loaded must report the failure")
		require.ErrorIs(t, err, ErrLoadKeytabFileFailed)
		require.ErrorIs(t, err, fs.ErrNotExist)
	})
}
