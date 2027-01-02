package spnego

import (
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofiber/fiber/v3"
	flog "github.com/gofiber/fiber/v3/log"
	"github.com/jcmturner/goidentity/v6"
	"github.com/jcmturner/gokrb5/v8/keytab"
	"github.com/jcmturner/gokrb5/v8/service"
)

type contextKey string

// contextKeyOfIdentity is the key used to store the authenticated identity in the Fiber context
const contextKeyOfIdentity contextKey = "middleware.spnego.Identity"

// DefaultSystemKeytabPath is the keytab consulted by NewSystemKeytabLookupFunc
// when the KRB5_KTNAME environment variable is not set.
const DefaultSystemKeytabPath = "/etc/krb5.keytab"

// KeytabLookupFunc returns a keytab. Called on every request the middleware
// handles, unauthenticated ones included, so cache and refresh out of band.
type KeytabLookupFunc func() (*keytab.Keytab, error)

// UnauthorizedHandler is the type of Config.Unauthorized. It must not remove the
// WWW-Authenticate header, which breaks negotiation, or call Next, which runs the protected
// handler for a client that was refused.
type UnauthorizedHandler func(ctx fiber.Ctx) error

// Config holds the configuration for the SPNEGO middleware
// It includes the keytab lookup function and a logger
type Config struct {
	// Next, when it returns true, skips this middleware for that request, for
	// exempting health probes or CORS preflights from authentication.
	Next func(ctx fiber.Ctx) bool
	// KeytabLookup retrieves the keytab. It is required unless FallbackToSystemKeytab or
	// UserToUserKeys is set. Whatever error it returns is logged and passed to OnError, so it
	// must not carry gokrb5's parse error — that interpolates the buffer, which is the key.
	// See the README for the safe form.
	KeytabLookup KeytabLookupFunc
	// Log receives a line for every request whose Negotiate credentials were accepted or
	// refused, with the client's name or the reason. The lines have no level. If Log is nil,
	// they are not written.
	Log *log.Logger
	// UseFiberLogger sends those lines to Fiber's default logger when Log is nil, if that
	// logger is backed by a *log.Logger. New looks it up once, so register yours first.
	// Fiber's log level has no effect on the lines.
	UseFiberLogger bool
	// Unauthorized customizes the response to a client that is refused. That is a 401 if
	// authentication has failed, mostly because the ticket was rejected, and a 403 if
	// AllowedRealms, RequirePAC or CheckTicket turns the client away. It does not run for the
	// opening challenge or a continuation token, which clients act on only when they arrive
	// untouched.
	//
	// Optional. Default: nil (SPNEGO's own response is returned unmodified).
	Unauthorized UnauthorizedHandler
	// FallbackToSystemKeytab loads the host's system keytab when KeytabLookup is
	// nil, instead of rejecting the configuration. See NewSystemKeytabLookupFunc.
	FallbackToSystemKeytab bool
	// KeytabPrincipal selects which principal's key decrypts an incoming ticket. Without it,
	// the key of any HTTP service in the keytab can, or any key at all if there is no HTTP
	// service. A keytab merged from several services then accepts a ticket for any of them,
	// and one that somebody has made with the key of any. "*" stands for every principal in
	// the keytab, even if there is an HTTP service. New rejects an "@REALM" suffix.
	//
	// It has no effect on user-to-user tickets. Without a keytab, StrictCompliance uses it to
	// name the service in the error about a request that does not decode.
	//
	// Optional. Default: "" (any HTTP service in the keytab. If there is none, any principal,
	// except with StrictCompliance).
	KeytabPrincipal string
	// UserToUserKeys is for a service that runs on a user's account and has no keytab, RFC
	// 4120 section 3.7. It returns the session keys of the service's ticket-granting tickets.
	// Keep returning a key for as long as clients may have tickets that the KDC has encrypted
	// with it. The README has an example. As with a keytab, anybody who has one of the keys
	// can make tickets for the service in any name.
	//
	// It is called for requests that nobody has authenticated yet, and by several at once, so
	// have the keys ready. An error counts as a failure of the service, like one from
	// KeytabLookup. That one is optional if this is set. If both are set, tickets of both
	// kinds are accepted, but none while KeytabLookup fails.
	//
	// Optional. Default: nil (user-to-user authentication is refused).
	UserToUserKeys func() ([]UserToUserKey, error)
	// MaxClockSkew is how far a client's clock may be from this host's. Drift is the usual
	// cause of a service rejecting every ticket. New rejects a negative value.
	//
	// Optional. Default: 0, for the 5 minutes that RFC 4120 recommends.
	MaxClockSkew time.Duration
	// DisablePACDecoding leaves the Privilege Attribute Certificate that Active Directory
	// embeds in a ticket unread and unverified. The name is negative so that the zero value
	// populates the SIDs behind Identity.Authorized. If set, UserName returns the name in the
	// ticket, which can mislead: see RequirePAC. A ticket that requires its PAC to be
	// understood is then refused. Active Directory's do not require that.
	//
	// Optional. Default: false (PAC verified and decoded when present).
	DisablePACDecoding bool
	// RequireHostAddress rejects a ticket carrying no host addresses. Note the
	// address checked is the connection's peer, which behind a reverse proxy is
	// the proxy rather than the client.
	//
	// Optional. Default: false.
	RequireHostAddress bool
	// SessionManager stores the authenticated identity, so that later requests need no ticket
	// until the first one would have expired. This makes the session a credential in its own
	// right, so its identifier must be unguessable and bound to the client.
	//
	// The README documents what the request it is handed carries, which parts of its response
	// are replayed, why a failed New fails the request while a failed Get degrades silently to
	// full validation, and what happens to credentials that come with a session.
	//
	// Optional. Default: nil (every request is validated in full).
	SessionManager service.SessionMgr
	// OnSuccess runs once per request that gets in, after the identity is in
	// the Fiber context and before the next handler. For metrics and audit; it
	// cannot turn the request away.
	//
	// Optional. Default: nil.
	OnSuccess func(ctx fiber.Ctx, identity goidentity.Identity)
	// ChannelBindings returns the channel bindings that a ticket may have: the application
	// data of RFC 5929, such as TLSServerEndPoint computes from a certificate. A ticket bound
	// to anything else was obtained for another TLS endpoint and relayed here, and is refused.
	// Return more than one while a certificate is being replaced. If it returns none, for
	// example for a request that came without TLS, a relayed ticket cannot be told from an
	// honest one, and every ticket is refused.
	//
	// Windows and the browsers on it bind to the TLS channel by themselves. Many other clients
	// do not and are refused: see OptionalChannelBinding.
	//
	// Optional. Default: nil (channel bindings are ignored).
	ChannelBindings func(ctx fiber.Ctx) [][]byte
	// OptionalChannelBinding accepts tickets without a binding, except from a client that says
	// it supports bindings while ChannelBindings returns some. A ticket that is bound to
	// something else is still refused. StrictCompliance overrides this.
	//
	// Optional. Default: false.
	OptionalChannelBinding bool
	// AllowedRealms lists the realms whose clients may sign in, in the case that their KDC
	// uses. Without it, clients of every realm that this one trusts may sign in, and an
	// application that only looks at UserName takes alice@PARTNER.COM for alice@EXAMPLE.COM.
	//
	// Optional. Default: nil (no restriction). An empty list lets no one in.
	AllowedRealms []string
	// TransitedRealms lists realms that a ticket from another realm may have come through,
	// besides those between the client's realm and this one in the hierarchy of their names.
	// It only matters if the KDC has not checked the path itself. Active Directory never does,
	// so there, list the forest root if it is in a different tree than the two realms.
	//
	// Optional. Default: nil.
	TransitedRealms []string
	// RequireAES refuses tickets that are encrypted with RC4 or triple DES, or that come with
	// a session key or subkey for them. RFC 8429 advises against accepting those.
	//
	// Optional. Default: false (whatever the keytab has a key for).
	RequireAES bool
	// RequirePAC refuses tickets without an Active Directory PAC that names the client's
	// account. With such a PAC, UserName returns that name. Otherwise it returns the name that
	// the client signed in with, which in Active Directory can mislead. The README has
	// examples. A client can ask for a ticket without a PAC.
	//
	// Optional. Default: false, since other KDCs leave accounts out of their PACs.
	RequirePAC bool
	// CheckTicket refuses a ticket by a rule of the application's own. The error that it
	// returns goes to OnReject and the log. The client does not get it. CheckTicket is called
	// last, for every request that a ticket would let in, and the ticket is decrypted again
	// for it. The README has examples and says what happens to a ticket that comes with a
	// session.
	//
	// Optional. Default: nil.
	CheckTicket func(ctx fiber.Ctx, ticket Ticket) error
	// OnReject is called with the reason when a request's Negotiate credentials are refused,
	// just before the response. It is for metrics and audit, like OnSuccess. Unlike
	// Unauthorized it also runs for tokens that cannot be used, such as the NTLM of a client
	// without a Kerberos ticket, even though the client may then try another. It does not run
	// for a request that is served from a session, whatever came with it.
	//
	// Kerberos errors arrive as a messages.KRBError. The ErrorCode is one of RFC 4120 section
	// 7.5.9 or RFC 6111 section 3, and the text is for the operator, not the client.
	//
	// Optional. Default: nil.
	OnReject func(ctx fiber.Ctx, err error)
	// OnError runs when the middleware itself fails, just before the request is answered with
	// 500. Authentication outcomes go to OnReject and Unauthorized.
	//
	// Match on ErrLookupKeytabFailed, ErrUserToUserKeysFailed, ErrStorageFailed or
	// ErrSPNEGOHandlerFailed rather than on text, and treat what arrives as internal
	// diagnostics: it names keytab paths, OS errors, and whatever a session manager or
	// Storage reported.
	//
	// Optional. Default: nil.
	OnError func(ctx fiber.Ctx, err error)
	// Storage remembers used authenticators, so that a captured request cannot be sent again.
	// The default keeps them in this process and refuses those made before the process
	// started. Several processes with the same service key need a Storage that they share, RFC
	// 4120 section 3.2.3. Examples are replicas behind a load balancer, Fiber's Prefork, and
	// services of one Active Directory account. A process always refuses what it has just
	// accepted itself, whatever the Storage says.
	//
	// It must implement fiber.IncrementStorage, as those for Redis, Valkey and Rueidis in
	// gofiber/storage do. One that can lose records should also be a ReplayHistory, so that a
	// request is refused if its record may have been lost. The README has examples.
	//
	// Optional. Default: nil (remembered in this process).
	Storage fiber.Storage
	// StrictReplayProtection refuses every request for MaxClockSkew after a start that knows
	// nothing of earlier ones, as RFC 4120 section 3.2.3 requires. A client whose clock is
	// slow is refused for that much longer. Without a Storage, every start of the process
	// is such a start. With one, the wait is twice as long. It begins at the time that a
	// ReplayHistory returns, or else at each start of the process. The README says what this
	// relies on.
	//
	// Optional. Default: false, which refuses only what was made before that start. The last
	// requests of a client whose clock was ahead can then be sent again.
	StrictReplayProtection bool
	// StrictCompliance follows the RFCs to the letter where the middleware otherwise makes
	// allowances for existing clients or for availability, as other implementations do. The
	// README lists what it changes and which clients cannot cope with it. It implies
	// RequireAES and StrictReplayProtection, overrides OptionalChannelBinding, and requires a
	// Storage. New cannot tell whether all servers with the same key share it.
	//
	// Optional. Default: false.
	StrictCompliance bool
}

// ConfigDefault is the zero Config. New reads the fields rather than this, so
// copying it is supported and mutating it is not.
var ConfigDefault = Config{}

// fileStamp identifies a keytab revision cheaply enough to check per request.
// An in-place rewrite at the same length and mtime may not be — rotate by rename.
type fileStamp struct {
	size    int64
	modTime int64
	id      fileID
}

// fileID is an opaque, comparable file identity; zero where unavailable.
type fileID struct {
	a uint64
	b uint64
	c uint64
}

// keytabSnapshot pairs the merged keytab with the revisions it was built from,
// published as a unit so readers never see a half-updated cache.
type keytabSnapshot struct {
	stamps []fileStamp
	merged *keytab.Keytab
}

// defaultKeytabStaleGrace bounds how long an unparsable keytab keeps being
// served: long enough for a mid-rewrite read, short enough to surface a fault.
const defaultKeytabStaleGrace = 30 * time.Second

// errKeytabUnparsable marks a keytab that was read but could not be parsed.
var errKeytabUnparsable = errors.New("keytab did not parse")

// keytabRetryEvery bounds how often a known-bad revision is re-read.
const keytabRetryEvery = time.Second

// degradedState records an episode of an unparsable keytab. Guarded by mu.
type degradedState struct {
	since        time.Time
	stamps       []fileStamp
	cause        error
	lastAttempt  time.Time
	expiryLogged bool
}

// keytabFileCache holds the merged keytab, reloading only when a file changes.
// Episode lines are queued under mu and written after release, so not ordered.
type keytabFileCache struct {
	files      []string
	staleGrace time.Duration
	retryEvery time.Duration
	nowFn      func() time.Time

	// Read without mu, so the cache-hit path does not serialise requests.
	snapshot atomic.Pointer[keytabSnapshot]
	// Mirrors deg.cause != nil. Read-only on the hit path, so the cache line
	// stays clean for the concurrent snapshot readers.
	degraded atomic.Bool

	// Guards reloads, so the file I/O happens once, not once per waiter.
	mu  sync.Mutex
	deg degradedState
	// Episode lines from this locked section, oldest first; drained by emit.
	queue []func()
}

// newKeytabFileCache builds a cache with the production defaults.
func newKeytabFileCache(files []string) *keytabFileCache {
	return &keytabFileCache{
		files:      slices.Clone(files),
		staleGrace: defaultKeytabStaleGrace,
		retryEvery: keytabRetryEvery,
	}
}

// grace reports how long an unparsable keytab may be covered for.
func (c *keytabFileCache) grace() time.Duration {
	if c.staleGrace <= 0 {
		return defaultKeytabStaleGrace
	}
	return c.staleGrace
}

// retry reports how often an already-failing revision is re-read.
func (c *keytabFileCache) retry() time.Duration {
	if c.retryEvery <= 0 {
		return keytabRetryEvery
	}
	return c.retryEvery
}

// stat collects every file's current revision. A file that cannot be stat'ed is
// an error, not a reason to serve the cache — that is how revocation works.
func (c *keytabFileCache) stat() ([]fileStamp, error) {
	stamps := make([]fileStamp, len(c.files))
	for i, keytabFile := range c.files {
		info, err := os.Stat(keytabFile)
		if err != nil {
			return nil, fmt.Errorf("%w: file %s load failed: %w", ErrLoadKeytabFileFailed, keytabFile, err)
		}
		stamps[i] = fileStamp{
			size:    info.Size(),
			modTime: info.ModTime().UnixNano(),
			id:      fileRevisionID(info),
		}
	}
	return stamps, nil
}

// statMatches reports whether every file still carries the recorded stamp. Same
// os.Stat count as stat, without the slice the hit path would throw away.
func (c *keytabFileCache) statMatches(want []fileStamp) (bool, error) {
	// No length guard: want comes from a snapshot stat built, and c.files is fixed.
	for i, keytabFile := range c.files {
		info, err := os.Stat(keytabFile)
		if err != nil {
			return false, fmt.Errorf("%w: file %s load failed: %w", ErrLoadKeytabFileFailed, keytabFile, err)
		}
		got := fileStamp{size: info.Size(), modTime: info.ModTime().UnixNano(), id: fileRevisionID(info)}
		if got != want[i] {
			return false, nil
		}
	}
	return true, nil
}

// readAll re-reads and merges every keytab file. A parse failure is wrapped
// with errKeytabUnparsable so the caller can tell it apart from an I/O failure.
func (c *keytabFileCache) readAll() (*keytab.Keytab, error) {
	// keytab.New sets the format version Marshal writes; the zero value does not.
	mergeKeytab := keytab.New()
	for _, keytabFile := range c.files {
		raw, err := os.ReadFile(keytabFile) //nolint:gosec // path comes from the caller's own configuration
		if err != nil {
			return nil, fmt.Errorf("%w: file %s load failed: %w", ErrLoadKeytabFileFailed, keytabFile, err)
		}
		kt := keytab.New()
		if err = kt.Unmarshal(raw); err != nil {
			// gokrb5's message is dropped, not quoted: five branches in its keytab.go
			// (:242, :449, :464, :480, :495 at v8.4.4) interpolate the key bytes.
			return nil, fmt.Errorf("%w: file %s load failed: %w (%d bytes read)",
				ErrLoadKeytabFileFailed, keytabFile, errKeytabUnparsable, len(raw))
		}
		mergeKeytab.Entries = append(mergeKeytab.Entries, kt.Entries...)
	}
	return mergeKeytab, nil
}

// serveStale covers an unparsable keytab with the last one that parsed, since a
// read can catch a half-written file. A lasting fault still surfaces. Holds mu.
func (c *keytabFileCache) serveStale(cause error, now time.Time) (*keytab.Keytab, error) {
	snap := c.snapshot.Load()
	if snap == nil {
		return nil, cause
	}
	if c.deg.since.IsZero() {
		c.deg.since = now
		// Once per episode, so the rate is bounded by rotations, not requests.
		grace := c.grace()
		// Quoted: the cause names a path, and Unix allows a newline in one.
		detail := quoteForLog([]byte(cause.Error()))
		c.announce(func() {
			flog.Warnf("spnego: %s; serving the last keytab that parsed for up to %s", detail, grace)
		})
		return snap.merged, nil
	}
	if now.Sub(c.deg.since) > c.grace() {
		if !c.deg.expiryLogged {
			c.deg.expiryLogged = true
			// The transition an operator most needs, so it gets error level.
			grace := c.grace()
			detail := quoteForLog([]byte(cause.Error()))
			c.announce(func() {
				flog.Errorf("spnego: keytab still unusable after %s, failing requests: %s", grace, detail)
			})
		}
		return nil, cause
	}
	return snap.merged, nil
}

// revoke forgets the cached keys because a file is gone or cannot be read, so that
// serveStale does not bring them back for a half-written replacement. Holds mu.
func (c *keytabFileCache) revoke(cause error) error {
	c.snapshot.Store(nil)
	return cause
}

// clearDegraded ends the episode and logs an all-clear at the warning's level,
// but only for an episode that announced one. Callers hold mu.
func (c *keytabFileCache) clearDegraded() {
	if c.deg.cause == nil {
		c.degraded.Store(false)
		return
	}
	if !c.deg.since.IsZero() {
		c.announce(func() { flog.Warnf("spnego: keytab loads cleanly again") })
	}
	c.deg = degradedState{}
	c.degraded.Store(false)
}

// endEpisodeIfCurrent closes an episode that resolved without a reload.
// Re-stats under mu, since the caller's stat may predate a rotation.
func (c *keytabFileCache) endEpisodeIfCurrent(expected []fileStamp) {
	c.mu.Lock()
	defer c.emit()
	if c.deg.cause == nil {
		// Another goroutine closed it; clearDegraded would no-op anyway.
		return
	}
	if fresh, err := c.stat(); err == nil && slices.Equal(fresh, expected) {
		c.clearDegraded()
	}
}

// announce queues an episode line for emit. Queueing rather than replacing
// means a second transition cannot drop the first's line. Callers hold mu.
func (c *keytabFileCache) announce(write func()) {
	c.queue = append(c.queue, write)
}

// emit releases mu and writes what this locked section queued, oldest first.
// Called with mu held, returns with it released.
func (c *keytabFileCache) emit() {
	writes := c.queue
	c.queue = nil
	c.mu.Unlock()
	for _, write := range writes {
		write()
	}
}

// load returns the merged keytab, re-reading only when a file's revision
// changed. Detection is inexact (see fileStamp), so rotate by rename.
func (c *keytabFileCache) load() (*keytab.Keytab, error) {
	// Compared in place: this runs per request, and stat's slice is immediately
	// garbage.
	if snap := c.snapshot.Load(); snap != nil {
		match, err := c.statMatches(snap.stamps)
		if err != nil {
			// Under mu, or a reload that is still running could put the keys back.
			c.mu.Lock()
			defer c.mu.Unlock()
			return nil, c.revoke(err)
		}
		if match {
			// Rare: an episode that ended without a reload still needs closing.
			// snap.stamps is what the files were just found to carry.
			if c.degraded.Load() {
				c.endEpisodeIfCurrent(snap.stamps)
			}
			return snap.merged, nil
		}
	}
	c.mu.Lock()
	defer c.emit()
	// Stat under the lock, and only here: stamps taken before it could pair one
	// revision with another's bytes, clobbering a correct snapshot.
	stamps, err := c.stat()
	if err != nil {
		return nil, c.revoke(err)
	}
	// Another goroutine may have reloaded while this one waited for the lock.
	if snap := c.snapshot.Load(); snap != nil && slices.Equal(snap.stamps, stamps) {
		// Back to the cached revision, so any episode is over.
		c.clearDegraded()
		return snap.merged, nil
	}

	now := nowOr(c.nowFn)
	// This revision failed recently; do not re-read every file per request while
	// the fault lasts.
	if c.deg.cause != nil && slices.Equal(c.deg.stamps, stamps) && now.Sub(c.deg.lastAttempt) < c.retry() {
		if errors.Is(c.deg.cause, errKeytabUnparsable) {
			return c.serveStale(c.deg.cause, now)
		}
		return nil, c.deg.cause
	}

	merged, err := c.readAll()
	if err != nil {
		// deg.since is left alone: an episode is bounded by its first failure, so
		// repeated bad writes cannot keep superseded keys alive.
		c.deg.stamps, c.deg.cause, c.deg.lastAttempt = stamps, err, now
		c.degraded.Store(true)
		if errors.Is(err, errKeytabUnparsable) {
			return c.serveStale(err, now)
		}
		return nil, c.revoke(err)
	}
	c.snapshot.Store(&keytabSnapshot{stamps: stamps, merged: merged})
	c.clearDegraded()
	return merged, nil
}

// NewKeytabFileLookupFunc loads and merges keytab files, caching until one's
// size, mtime or identity changes. At least one path, none empty.
func NewKeytabFileLookupFunc(keytabFiles ...string) (KeytabLookupFunc, error) {
	// An empty path is what an unset environment variable expands to; refusing
	// it here fails at startup rather than on every request.
	if slices.Contains(keytabFiles, "") {
		return nil, ErrConfigInvalidOfAtLeastOneKeytabFileRequired
	}
	if len(keytabFiles) == 0 {
		return nil, ErrConfigInvalidOfAtLeastOneKeytabFileRequired
	}
	return newKeytabFileCache(keytabFiles).load, nil
}

// NewSystemKeytabLookupFunc loads KRB5_KTNAME, else DefaultSystemKeytabPath,
// accepting MIT's "TYPE:" prefix for FILE and WRFILE. Not a credential cache.
func NewSystemKeytabLookupFunc() (KeytabLookupFunc, error) {
	keytabPath := os.Getenv("KRB5_KTNAME")
	if keytabPath == "" {
		keytabPath = DefaultSystemKeytabPath
	}
	resolved, err := resolveKeytabResidual(keytabPath)
	if err != nil {
		return nil, err
	}
	if resolved == "" {
		return nil, ErrConfigInvalidOfAtLeastOneKeytabFileRequired
	}
	return NewKeytabFileLookupFunc(resolved)
}

// resolveKeytabResidual strips a supported "TYPE:" prefix and rejects the MIT
// types that are not plain files. An unknown prefix is part of the path.
func resolveKeytabResidual(name string) (string, error) {
	prefix, residual, found := strings.Cut(name, ":")
	if !found {
		return name, nil
	}
	switch strings.ToUpper(prefix) {
	case "FILE", "WRFILE":
		return residual, nil
	case "KEYRING", "MEMORY", "DIR", "ANY", "SRVTAB":
		return "", fmt.Errorf("%w: %s", ErrUnsupportedKeytabResidualType, prefix)
	default:
		// The colon belongs to the name: a path, a drive letter such as C:\.
		return name, nil
	}
}
