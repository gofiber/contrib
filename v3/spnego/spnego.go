package spnego

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gofiber/fiber/v3"
	flog "github.com/gofiber/fiber/v3/log"
	"github.com/jcmturner/gokrb5/v8/credentials"
	"github.com/jcmturner/gokrb5/v8/keytab"
	"github.com/jcmturner/gokrb5/v8/types"
)

const (
	// unauthorizedBody is the body of every 401 from gokrb5's handler.
	unauthorizedBody = "Unauthorised.\n\n"
	forbiddenBody    = "Forbidden.\n\n"
)

// loggedBodyLimit bounds text this package did not write. Not a redaction —
// readAll drops gokrb5's parse errors rather than capping them.
const loggedBodyLimit = 512

// quoteForLog renders untrusted bytes as one quoted token, truncated first so
// escaping cannot inflate past the limit. Quoting stops a newline forging a line.
func quoteForLog(body []byte) string {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) <= loggedBodyLimit {
		return strconv.Quote(string(trimmed))
	}
	// Backed up to a rune boundary, or a split rune renders as hex escapes.
	// Bounded at UTFMax-1: the keytab case is not UTF-8 at all.
	kept := trimmed[:loggedBodyLimit]
	for range utf8.UTFMax - 1 {
		// size, not just r: an empty slice reports RuneError at width zero.
		if r, size := utf8.DecodeLastRune(kept); r != utf8.RuneError || size != 1 {
			break
		}
		kept = kept[:len(kept)-1]
	}
	return strconv.Quote(string(kept)) +
		fmt.Sprintf(" (+%d bytes)", len(trimmed)-len(kept))
}

// nowOr reports fn's time, or the wall clock when fn is nil (a test's seam).
func nowOr(fn func() time.Time) time.Time {
	if fn != nil {
		return fn()
	}
	return time.Now()
}

// internalErrorLogEvery throttles a repeating internal failure, whose rate
// unauthenticated callers would otherwise control.
const internalErrorLogEvery = 30 * time.Second

// logThrottle runs at most one write per internalErrorLogEvery, outside the
// lock so a slow sink is not latency on the request path. Zero value is ready.
type logThrottle struct {
	// Test seam, read without the mutex. Set before the throttle is shared.
	nowFn func() time.Time

	mu   sync.Mutex
	last time.Time
}

// do runs write if the window elapsed, consuming it. Taking the write rather
// than reporting a verdict keeps the consumption at the call site.
func (t *logThrottle) do(write func()) {
	// nowFn is caller-supplied, so it is read outside the lock, like write.
	if t.claimWindow(nowOr(t.nowFn)) {
		write()
	}
}

// claimWindow reports whether the window elapsed and claims it — named for the
// mutation, since claiming without writing swallows a line.
func (t *logThrottle) claimWindow(now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if now.Sub(t.last) < internalErrorLogEvery {
		return false
	}
	t.last = now
	return true
}

// fault is a failure of this service: one of the package's sentinel errors and its cause.
type fault struct{ kind, cause error }

func (f *fault) Error() string { return f.kind.Error() + ": " + f.cause.Error() }

func (f *fault) Unwrap() []error { return []error{f.kind, f.cause} }

// foreign wraps an error from the application, which may panic when asked for its text, for
// example because it is a nil pointer inside an interface. Fiber calls an ErrorHandler outside
// of its recover middleware, so such a panic would end the process.
type foreign struct{ error }

func (f foreign) Error() (text string) {
	defer func() {
		if recover() != nil {
			text = fmt.Sprintf("%T without a text", f.error)
		}
	}()
	return f.error.Error()
}

func (f foreign) Is(target error) (is bool) {
	defer func() { _ = recover() }()
	return errors.Is(f.error, target)
}

func (f foreign) As(target any) (as bool) {
	defer func() { _ = recover() }()
	return errors.As(f.error, target)
}

// clientSafeError keeps the cause matchable by errors.Is while showing a fixed
// message. Is and not Unwrap: an exposed chain lets a *fiber.Error set status.
type clientSafeError struct{ cause error }

func (e *clientSafeError) Error() string { return "Internal Server Error" }

func (e *clientSafeError) Is(target error) bool { return errors.Is(e.cause, target) }

// resolveLogger returns the logger for the diagnostics, or nil. fiberLogger is nil unless
// Fiber's registered logger is a *log.Logger.
func resolveLogger(cfg Config, fiberLogger flog.AllLogger[*log.Logger]) *log.Logger {
	if cfg.Log != nil || !cfg.UseFiberLogger || fiberLogger == nil {
		return cfg.Log
	}
	return fiberLogger.Logger()
}

func newAcceptor(cfg Config, replays *replayMemory) *acceptor {
	if cfg.StrictCompliance {
		cfg.StrictReplayProtection, cfg.RequireAES, cfg.OptionalChannelBinding = true, true, false
	}
	// Copied, so that nobody can change the lists of a running server.
	cfg.AllowedRealms = slices.Clone(cfg.AllowedRealms)
	cfg.TransitedRealms = slices.Clone(cfg.TransitedRealms)
	cfg.Log = resolveLogger(cfg, flog.DefaultLogger[*log.Logger]())
	a := &acceptor{
		cfg:      cfg,
		skew:     min(cmp.Or(cfg.MaxClockSkew, defaultClockSkew), maxClockSkew),
		replays:  replays,
		openings: recent[connection, opening]{limit: maxPending},
		unsigned: recent[connection, unsigned]{limit: maxTickets},
		tickets:  recent[ticketID, *ticket]{limit: maxTickets},
	}
	if cfg.KeytabPrincipal != "" && cfg.KeytabPrincipal != "*" {
		principal, _ := types.ParseSPNString(cfg.KeytabPrincipal)
		a.principal = &principal
	}
	a.counters, _ = cfg.Storage.(fiber.IncrementStorage)
	replays.cover(a.skew, cfg.Storage != nil)
	return a
}

// authenticate finds out who sent a request, from its session or its credentials. If the
// keytab could not be loaded, for the reason in lost, it lets nobody in.
//
// Credentials are validated even if there is a session. They count as used afterwards, and the
// client may be waiting for the server to prove its identity.
//
// A panic becomes a fault. fasthttp would let it end the process, and anyone can send the
// tokens that are decoded here.
func (a *acceptor) authenticate(ctx fiber.Ctx, kt *keytab.Keytab, lost *fault) (v verdict, failure *fault) {
	defer func() {
		if p := recover(); p != nil {
			v, failure = verdict{}, &fault{kind: ErrSPNEGOHandlerFailed, cause: fmt.Errorf("panic: %v", p)}
		}
	}()
	attempt := attempt{acceptor: a, ctx: ctx, keytab: kt, lost: lost}
	var req *http.Request
	var session *credentials.Credentials
	if a.cfg.SessionManager != nil && lost == nil {
		req = sessionRequest(ctx)
		session = attempt.resume(req)
	}
	// Read the clock after the session store, which may have taken long.
	attempt.before, attempt.now = time.Now(), time.Now()
	if v, failure = attempt.judge(); failure != nil {
		return v, failure
	}
	if lost != nil {
		return verdict{}, lost
	}
	if v.identity == nil {
		if v.reason != nil && a.cfg.Log != nil { // the text takes time to format
			a.trace(ctx, "%s - SPNEGO validation error: %s", printable(v.reason.Error()))
		}
		// By default a session is not affected by credentials that cannot be used. RFC 9110
		// section 11.4 wants a 401 for them, which StrictCompliance sends.
		if session == nil || a.cfg.StrictCompliance && (v.reason != nil || v.header != negotiateScheme) {
			return v, nil
		}
		a.trace(ctx, "%s - SPNEGO request served under session %s", session.SessionID())
		if !v.forbidden { // a forbidden client may be waiting for the answer
			v.header = ""
		}
		return verdict{identity: session, header: v.header, resumed: true}, nil
	}
	switch {
	case session != nil && agree(session, v.identity):
		v.identity = session
		a.trace(ctx, "%s - SPNEGO request served under session %s", session.SessionID())
	case req != nil:
		if failure = attempt.startSession(req, v.identity); failure != nil {
			return verdict{}, failure
		}
	}
	a.trace(ctx, "%s %s@%s - SPNEGO authentication succeeded", printableName(v.identity.UserName()), printableName(v.identity.Domain()))
	return v, nil
}

// trace writes a line about a request to Config.Log, starting with the peer.
func (a *acceptor) trace(ctx fiber.Ctx, format string, args ...any) {
	if a.cfg.Log != nil {
		a.cfg.Log.Printf(format, append([]any{printableName(ctx.RequestCtx().RemoteAddr().String())}, args...)...)
	}
}

// printable quotes text with characters that a log would not show as they are.
func printable(text string) string {
	if !utf8.ValidString(text) || strings.ContainsFunc(text, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return strconv.Quote(text)
	}
	return text
}

// printableName also quotes a name that could be mistaken for more of the log line, or for a
// quoted name.
func printableName(name string) string {
	if strings.ContainsAny(name, ` "`) {
		return strconv.Quote(name)
	}
	return printable(name)
}

// New builds the SPNEGO middleware from a Config, returning a Fiber handler or
// an error if the configuration is invalid.
func New(cfg Config) (fiber.Handler, error) {
	// Validate configuration
	if cfg.MaxClockSkew < 0 {
		return nil, ErrConfigInvalidOfNegativeMaxClockSkew
	}
	if strings.Contains(cfg.KeytabPrincipal, "@") {
		return nil, ErrConfigInvalidOfKeytabPrincipalRealm
	}
	if cfg.RequirePAC && cfg.DisablePACDecoding {
		return nil, ErrConfigInvalidOfRequiredPAC
	}
	if cfg.StrictCompliance && cfg.Storage == nil {
		return nil, ErrConfigInvalidOfStorageRequired
	}
	if _, ok := cfg.Storage.(fiber.IncrementStorage); cfg.Storage != nil && !ok {
		return nil, ErrConfigInvalidOfStorageWithoutIncrement
	}
	keytabLookup := cfg.KeytabLookup
	if keytabLookup == nil && !cfg.FallbackToSystemKeytab && cfg.UserToUserKeys == nil {
		return nil, ErrConfigInvalidOfKeytabLookupFunctionRequired
	}
	if keytabLookup == nil && cfg.FallbackToSystemKeytab {
		var err error
		if keytabLookup, err = NewSystemKeytabLookupFunc(); err != nil {
			return nil, err
		}
		// Nothing named the keytab, so confirm the resolved one loads — otherwise
		// a misconfigured host starts clean and fails every request.
		if _, err = keytabLookup(); err != nil {
			return nil, err
		}
	}
	if cfg.Storage == nil && fiber.IsChild() {
		flog.Warn("spnego: a request captured on its way to one Prefork child can be sent again to another. Set Storage to one that they share.")
	}
	acceptor := newAcceptor(cfg, &processReplays)

	// Throttled separately: one shared throttle would let a keytab line suppress
	// a session-store line, and vice versa.
	throttles := map[error]*logThrottle{
		ErrLookupKeytabFailed:   {},
		ErrUserToUserKeysFailed: {},
		ErrStorageFailed:        {},
		ErrSPNEGOHandlerFailed:  {},
	}
	return func(ctx fiber.Ctx) error {
		if cfg.Next != nil && cfg.Next(ctx) {
			return ctx.Next()
		}
		var kt *keytab.Keytab
		var lost *fault
		if keytabLookup != nil {
			var err error
			if kt, err = keytabLookup(); err == nil && kt == nil {
				err = errNilKeytab
			}
			if err != nil {
				lost = &fault{kind: ErrLookupKeytabFailed, cause: err}
			}
		}
		result, failure := acceptor.authenticate(ctx, kt, lost)
		if result.header != "" {
			// Added, because another scheme's challenge may already be there.
			ctx.Response().Header.Add(fiber.HeaderWWWAuthenticate, result.header)
		}
		if failure != nil {
			failure = &fault{kind: failure.kind, cause: foreign{failure.cause}}
			// The client does not learn the cause. The log and OnError do.
			throttles[failure.kind].do(func() {
				// Quoted, because the error of a lookup or a store can contain text from
				// elsewhere.
				flog.Errorf("spnego: %v: %s", failure.kind, quoteForLog([]byte(failure.cause.Error())))
			})
			if cfg.OnError != nil {
				cfg.OnError(ctx, failure)
			}
			return &clientSafeError{cause: failure}
		}
		if result.identity != nil {
			SetAuthenticatedIdentityToContext(ctx, result.identity)
			// Before ctx.Next, so the hook is not ordered behind the whole chain.
			if cfg.OnSuccess != nil {
				cfg.OnSuccess(ctx, result.identity)
			}
			if result.resumed {
				return keepPrivate(ctx)
			}
			return ctx.Next()
		}
		if result.reason != nil && cfg.OnReject != nil {
			cfg.OnReject(ctx, result.reason)
		}
		// RFC 9110 section 11.4 has valid but insufficient credentials answered with 403.
		status, body := fiber.StatusUnauthorized, unauthorizedBody
		if result.forbidden {
			status, body = fiber.StatusForbidden, forbiddenBody
		}
		ctx.Set(fiber.HeaderContentType, "text/plain; charset=utf-8")
		ctx.Set(fiber.HeaderXContentTypeOptions, "nosniff")
		ctx.Status(status)
		// Only a refusal reaches the caller's handler: clients renegotiate only
		// when the challenge legs arrive untouched.
		if cfg.Unauthorized != nil && result.refused {
			return cfg.Unauthorized(ctx)
		}
		return ctx.SendString(body) //nolint:wrapcheck // Fiber's own error
	}, nil
}
