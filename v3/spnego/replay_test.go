package spnego

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"maps"
	"math"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	flog "github.com/gofiber/fiber/v3/log"
	"github.com/jcmturner/gokrb5/v8/iana/errorcode"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

func replayID(s string) [sha256.Size]byte { return sha256.Sum256([]byte(s)) }

func TestReplayMemoryRemembersWhileAnAuthenticatorIsGood(t *testing.T) {
	const skew = 5*time.Minute + time.Second/2
	// At any position within a bucket.
	for second := range int64(replayBucketSpan) {
		var memory replayMemory
		memory.cover(skew, false)
		ctime := time.Unix(1_800_000_000+second, 0)
		// The times range from the earliest that a fast client clock allows to the latest for
		// a slow one.
		require.True(t, memory.addAt(replayID("a"), ctime, ctime.Add(-skew)))
		for elapsed := -skew; elapsed <= skew; elapsed += time.Second {
			require.False(t, memory.addAt(replayID("a"), ctime, ctime.Add(elapsed)), "after %s, made at %d", elapsed, second)
		}
		// Another authenticator from the same second is no replay, up to the last moment that
		// it is valid.
		made := ctime.Add(time.Second - time.Microsecond)
		require.True(t, memory.addAt(replayID("b"), ctime, made.Add(skew)), "made at %d", second)
	}

	// An id that begins with the same bytes is no replay either. Among a million ids, two
	// would share their first 4 bytes.
	var memory replayMemory
	ctime := time.Unix(1_800_000_000, 0)
	id := replayID("a")
	require.True(t, memory.addAt(id, ctime, ctime))
	id[15]++
	require.True(t, memory.addAt(id, ctime, ctime))
}

// It also makes no difference which of them have a Storage, or which one, because one
// cache does not know what is in the others.
func TestTheProcessRemembersBesideAStorage(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	middlewares := map[string]func(string, ...func(*fasthttp.RequestCtx)) *fasthttp.RequestCtx{
		"no cache":      protectedApp(t, Config{KeytabLookup: kdc.lookup}),
		"a cache":       protectedApp(t, Config{KeytabLookup: kdc.lookup, Storage: &sharedReplays{}}),
		"another cache": protectedApp(t, Config{KeytabLookup: kdc.lookup, Storage: &sharedReplays{}}),
	}
	for first, one := range middlewares {
		captured := kdc.forge(t).header
		requireAccepted(t, one(captured), "alice@"+testRealm)
		for second, other := range middlewares {
			require.Equal(t, fiber.StatusUnauthorized, other(captured).Response.StatusCode(), "from the one with %s to the one with %s", first, second)
		}
	}

	// This lasts for as long as the request is valid.
	replays, now := new(replayMemory), time.Now()
	one, other := newAcceptor(Config{Storage: &sharedReplays{}}, replays), newAcceptor(Config{Storage: &sharedReplays{}}, replays)
	captured, later := kdc.madeAgo(t, now, 0), now.Add(defaultClockSkew-time.Second)
	require.NoError(t, kdc.judgeAt(t, one, now, captured).reason)
	require.NoError(t, kdc.judgeAt(t, other, later, kdc.madeAgo(t, later, 0)).reason)
	require.ErrorContains(t, kdc.judgeAt(t, other, later, captured).reason, "KRB_AP_ERR_REPEAT")
}

// addAt adds an id with the clock at now.
func (m *replayMemory) addAt(id [sha256.Size]byte, ctime, now time.Time) bool {
	added, _ := m.add(id, ctime, func() time.Time { return now })
	return added
}

// If a clock jumps ahead and is corrected, the memory has forgotten authenticators that are
// still valid.
func TestReplayMemoryOutlivesAClockJump(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	for range 20 { // minutes are dropped in random order
		var memory replayMemory
		memory.cover(5*time.Minute, false)
		for minute := range time.Duration(5) {
			require.True(t, memory.addAt(replayID("a"), now.Add(-minute*time.Minute), now))
		}
		ahead := now.AddDate(10, 0, 0)
		require.True(t, memory.addAt(replayID("b"), ahead, ahead))
		for minute := range time.Duration(5) {
			require.False(t, memory.addAt(replayID("a"), now.Add(-minute*time.Minute), now), "a replay of minute %d", minute)
		}
	}
}

// The clock may be ahead for hours, for example on a host that has just started and has not
// found a time server yet. Once it is corrected, the forgotten minutes are in the future, and
// clients should not have to wait for them. Requests accepted before the correction may have
// been forgotten as well, as after a restart.
func TestReplayMemoryAfterAClockThatWasAhead(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	acceptor, now := newIsolatedAcceptor(Config{}), time.Now()
	request := func(made time.Time) string {
		return kdc.forge(t, func(f *forgery) {
			f.enc.EndTime = now.AddDate(1, 0, 0)
			f.authenticator.CTime, f.authenticator.Cusec = made.UTC(), made.Nanosecond()/1000
		}).header
	}
	judge := func(now time.Time, header string) error { return kdc.judgeAt(t, acceptor, now, header).reason }
	captured := request(now)
	require.NoError(t, judge(now, captured))
	for minute := range 20 {
		ahead := now.Add(24*time.Hour + time.Duration(minute)*time.Minute)
		require.NoError(t, judge(ahead, request(ahead)))
	}
	require.LessOrEqual(t, len(acceptor.replays.buckets), 8, "what has expired is forgotten")

	now = now.Add(time.Minute)
	require.ErrorContains(t, judge(now, request(now.Add(-time.Millisecond))), "before this service began to remember")
	next := request(now.Add(time.Millisecond))
	require.NoError(t, judge(now.Add(time.Second), next))
	require.ErrorContains(t, judge(now.Add(time.Second), next), "KRB_AP_ERR_REPEAT")
	require.ErrorContains(t, judge(now.Add(time.Second), captured), "KRB_AP_ERR_SKEW")
}

// Other requests may drop a minute while one is waiting for them, so its time is taken when
// its turn comes.
func TestReplayMemoryLooksAtTheClockInTurn(t *testing.T) {
	var memory replayMemory
	memory.cover(time.Minute, false)
	now, looked := time.Now(), false
	added, _ := memory.add(replayID("one"), now, func() time.Time {
		looked = true
		require.False(t, memory.mu.TryLock(), "it is not this one's turn yet")
		return now
	})
	require.True(t, added)
	require.True(t, looked)
}

// sharedReplays is a Storage like one that several servers share.
type sharedReplays struct {
	fiber.Storage
	mu    sync.Mutex
	seen  map[string]int64
	last  time.Duration // how long it was last asked to remember
	ctx   context.Context
	fails error
}

func (s *sharedReplays) IncrementWithContext(ctx context.Context, key string, delta int64, exp time.Duration) (int64, time.Duration, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fails != nil {
		return 0, 0, s.fails
	}
	if s.seen == nil {
		s.seen = make(map[string]int64)
	}
	s.ctx, s.last = ctx, exp
	s.seen[key] += delta
	return s.seen[key], exp, nil
}

// expiringReplays forgets a record when its time is over, like the stores of gofiber/storage.
// Like those, it never extends a record and refuses to keep one for no time.
type expiringReplays struct {
	fiber.Storage
	now  time.Time
	gone map[string]time.Time
}

func (s *expiringReplays) IncrementWithContext(_ context.Context, key string, _ int64, exp time.Duration) (int64, time.Duration, error) {
	if exp <= 0 {
		return 0, 0, errors.New("increment needs a positive expiration")
	}
	if gone, held := s.gone[key]; held && s.now.Before(gone) {
		return 2, gone.Sub(s.now), nil
	}
	s.gone[key] = s.now.Add(exp)
	return 1, exp, nil
}

// RFC 4120 section 3.2.3: "If multiple servers [...] share a service principal [...], either
// they MUST share this replay cache, or the application protocol MUST be designed so as to
// eliminate the need for it." The servers' clocks may differ, and so may their MaxClockSkew,
// up to the default. A replay may also arrive in time and be delayed until the store has
// forgotten the original.
func TestServersShareAReplayCache(t *testing.T) {
	type server struct {
		ahead  time.Duration // how far its clock is from the client's and the store's
		skew   time.Duration // MaxClockSkew, if not the default
		beside *Config       // of another middleware in the same process
	}
	kdc, made := newTestKDC(t, testEtype), time.Now().Truncate(time.Microsecond)
	for name, tc := range map[string]struct {
		first, other server
		kept         time.Duration // how long, from when the client made the request
	}{
		"alike":                               {server{}, server{}, 11 * time.Minute},
		"the first one is stricter":           {server{skew: time.Second}, server{}, 11 * time.Minute},
		"the other one is":                    {server{}, server{skew: time.Second}, 11 * time.Minute},
		"the other one is beside a wider one": {server{}, server{beside: &Config{MaxClockSkew: time.Hour, Storage: &sharedReplays{}}}, 11 * time.Minute},
		"above the default":                   {server{skew: 10 * time.Minute}, server{skew: 10 * time.Minute}, 21 * time.Minute},
		"the first one is beside a wider one": {server{beside: &Config{MaxClockSkew: 20 * time.Minute, Storage: &sharedReplays{}}}, server{skew: 20 * time.Minute}, 41 * time.Minute},
		"that has no Storage":                 {server{beside: &Config{MaxClockSkew: time.Hour}}, server{}, 11 * time.Minute},
		"the first one's clock is ahead":      {server{ahead: defaultClockSkew}, server{}, 11 * time.Minute},
		"the other one's is":                  {server{ahead: -defaultClockSkew}, server{ahead: -2 * defaultClockSkew}, 11 * time.Minute},
	} {
		store := &expiringReplays{gone: map[string]time.Time{}}
		judge := func(by server, header string, looked, after time.Duration) error { // in a process that has just started
			memory := new(replayMemory)
			if by.beside != nil {
				newAcceptor(*by.beside, memory)
			}
			before := made.Add(looked + by.ahead)
			store.now = made.Add(after)
			result, failure := kdc.judge(attempt{
				acceptor: newAcceptor(Config{Storage: store, MaxClockSkew: by.skew}, memory),
				before:   before, now: before, nowFn: func() time.Time { return made.Add(after + by.ahead) },
			}, header)
			require.Nil(t, failure)
			return result.reason
		}
		captured := kdc.madeAgo(t, made, 0)
		require.NoError(t, judge(tc.first, captured, 0, 0), name)
		accepted, kept := store.gone, tc.kept-tc.first.ahead
		for id, gone := range accepted {
			require.Regexp(t, "^spnego-replay:[0-9a-f]{64}$", id)
			require.Equal(t, kept, gone.Sub(made), name)
		}
		skew := cmp.Or(tc.other.skew, defaultClockSkew)
		for after := time.Duration(0); after < 2*tc.kept; after += 5 * time.Second {
			// The replay comes now, or came at the last moment that it was valid.
			looked, reason := min(after, skew-tc.other.ahead), "KRB_AP_ERR_REPEAT"
			if looked+tc.other.ahead < -skew || after >= kept {
				reason = "KRB_AP_ERR_SKEW"
			}
			store.gone = maps.Clone(accepted)
			require.ErrorContains(t, judge(tc.other, captured, looked, after), reason, "%s, after %s", name, after)
		}
		// A delay of less than replayMargin makes no difference.
		looked, limit := skew-tc.other.ahead, max(skew, defaultClockSkew)+replayMargin-tc.other.ahead
		for after, held := range map[time.Duration]bool{limit - time.Microsecond: false, limit: true} {
			clear(store.gone) // the next one is another request of the same microsecond
			if err := judge(tc.other, kdc.madeAgo(t, made, 0), looked, after); held {
				require.ErrorContains(t, err, "the request was held up", name)
			} else {
				require.NoError(t, err, name)
			}
		}
	}
}

// "If a server loses track of authenticators presented within the allowable clock skew, it
// MUST reject all requests until the clock skew interval has passed, providing assurance that
// any lost or replayed authenticators will fall outside the allowable clock skew and can no
// longer be successfully replayed." The built-in memory is lost with its process. By default,
// requests made before the loss are refused. StrictReplayProtection waits for three reasons: a
// client's clock may have been ahead, another middleware with a wider skew may have accepted a
// request that this one would have refused, and the clocks of servers that share a store may
// differ.
func TestRefusesWhatMayHaveBeenAcceptedBefore(t *testing.T) {
	const always = -time.Hour
	begun := time.Now()
	complete := func() fiber.Storage { return &lossyReplays{since: begun} }
	for name, tc := range map[string]struct {
		strict       bool
		skew, beside time.Duration // of another middleware with the same cache, if there is one
		cache        func() fiber.Storage
		waits        time.Duration
	}{
		"by default":                      {},
		"a store that says since when":    {cache: complete},
		"one that does not is trusted":    {cache: func() fiber.Storage { return &sharedReplays{} }, waits: always},
		"strictly":                        {strict: true, waits: 5 * time.Minute},
		"with a narrow skew":              {strict: true, skew: time.Minute, waits: time.Minute},
		"beside a wider one":              {strict: true, skew: time.Minute, beside: 20 * time.Minute, waits: 20 * time.Minute},
		"in a store that says since when": {strict: true, cache: complete, waits: 10 * time.Minute},
		"in one beside a wider one":       {strict: true, cache: complete, beside: 12 * time.Minute, waits: 24 * time.Minute},
		"in one that does not":            {strict: true, cache: func() fiber.Storage { return &sharedReplays{} }, waits: 10 * time.Minute},
		"in one that has them all":        {strict: true, cache: func() fiber.Storage { return &lossyReplays{} }, waits: always},
	} {
		start, memory, cfg := begun, &replayMemory{start: begun}, Config{StrictReplayProtection: tc.strict, MaxClockSkew: tc.skew}
		if tc.cache != nil {
			cfg.Storage = tc.cache()
		}
		if tc.beside != 0 {
			newAcceptor(Config{MaxClockSkew: tc.beside, Storage: cfg.Storage}, memory)
		}
		acceptor, ctx := newAcceptor(cfg, memory), fiber.New().AcquireCtx(&fasthttp.RequestCtx{})
		if history, ok := cfg.Storage.(ReplayHistory); ok {
			since, err := history.Since(t.Context())
			require.NoError(t, err)
			start, memory.start = since, start.Add(20*time.Minute) // a new process has not lost anything
		}
		if tc.waits == always {
			start = time.Now()
		}
		for ahead := -6 * time.Minute; ahead <= 6*time.Minute; ahead += time.Minute { // the client's clock
			for minutes := range 60 {
				after := time.Duration(minutes/2)*time.Minute + []time.Duration{time.Microsecond, time.Minute}[minutes%2]
				now := start.Add(after)
				err := attempt{acceptor: acceptor, ctx: ctx, before: now.Add(-time.Microsecond), now: now}.checkFreshness(&exchange{auth: &authenticator{ctime: now.Add(ahead)}})
				reason := "until " + (tc.waits + max(-ahead, 0)).String() + " after this service began to remember requests"
				if after+ahead <= 0 {
					reason = "before this service began to remember requests"
				}
				if after+min(ahead, 0) > tc.waits {
					require.NoError(t, err, "%s: %s after the start, by a clock %s ahead", name, after, ahead)
				} else {
					requireCode(t, errorcode.KRB_AP_ERR_SKEW, err, name)
					require.ErrorContains(t, err, reason, "%s: %s", name, after)
				}
			}
		}
	}
	require.False(t, processReplays.since().IsZero())

	// The same applies to a client whose ticket has been accepted before.
	kdc := newTestKDC(t, testEtype)
	for _, strict := range []bool{false, true} {
		store := &lossyReplays{}
		acceptor, known := newIsolatedAcceptor(Config{Storage: store, StrictReplayProtection: strict}), kdc.forge(t)
		require.NoError(t, kdc.asked(acceptor, known.header))
		late := kdc.forge(t, known.again).header
		// Like a time that was stored, it has no monotonic reading. The clients' times have none
		// either, and on Windows the two clocks do not advance by exactly the same amount.
		store.since = time.Now().Round(0)
		requireCode(t, errorcode.KRB_AP_ERR_SKEW, kdc.asked(acceptor, late), "made before the store lost its records")
		require.Equal(t, strict, kdc.asked(acceptor, kdc.forge(t, known.again).header) != nil)
	}

	// Middlewares that start at the same time all have their skews counted.
	var widest risingSkew
	atOnce(4, func(i int) {
		for range 100_000 {
			skew := widest.get() + time.Duration(i+1)
			if widest.cover(skew); widest.get() < skew {
				t.Error("lost ", skew)
				return
			}
		}
	})
}

// meanwhile is a store that runs a function while it answers.
type meanwhile struct {
	fiber.IncrementStorage
	fiber.Storage
	do func()
}

func (m meanwhile) IncrementWithContext(ctx context.Context, key string, delta int64, exp time.Duration) (int64, time.Duration, error) {
	defer m.do()
	return m.IncrementStorage.IncrementWithContext(ctx, key, delta, exp)
}

// A record is kept for the widest skew in the process at the time. If a middleware with a
// wider one starts at the same moment, the record would expire too early for it.
func TestAWiderSkewComesWhileARequestIsRecorded(t *testing.T) {
	kdc, failure := newTestKDC(t, testEtype), errors.New("out of reach")
	for _, strict := range []bool{false, true} {
		store, memory := &lossyReplays{since: time.Now().Add(-10 * time.Hour)}, new(replayMemory)
		begins := func() { newAcceptor(Config{Storage: store, MaxClockSkew: time.Hour}, memory) }
		narrow := newAcceptor(Config{Storage: meanwhile{store, nil, begins}, StrictReplayProtection: strict}, memory)
		require.ErrorContains(t, kdc.asked(narrow, kdc.forge(t).header), "a wider MaxClockSkew")
		require.Greater(t, store.last, 2*time.Hour, "and is recorded again for that one")
		captured := kdc.forge(t).header
		require.NoError(t, kdc.asked(narrow, captured))

		// A replay is still reported as a replay, and the second record may fail as well.
		memory = new(replayMemory)
		require.ErrorContains(t, kdc.asked(newAcceptor(Config{Storage: meanwhile{store, nil, begins}}, memory), captured), "KRB_AP_ERR_REPEAT")
		memory = new(replayMemory)
		fails := func() { begins(); store.sharedReplays.fails = failure }
		require.ErrorIs(t, kdc.asked(newAcceptor(Config{Storage: meanwhile{store, nil, fails}}, memory), kdc.forge(t).header), failure)
	}
}

// lossyReplays is a store that knows since when it has every record.
type lossyReplays struct {
	sharedReplays
	since time.Time
	fails error
	// askedIn is the context of the last call of Since.
	askedIn context.Context
}

func (s *lossyReplays) Since(ctx context.Context) (time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.askedIn = ctx
	return s.since, s.fails
}

// The application passes the deadline and the trace of a request in the context.
func TestTheStorageIsAskedInTheContextOfTheRequest(t *testing.T) {
	kdc := newTestKDC(t, testEtype)
	replays := &lossyReplays{}
	ctx := fiber.New().AcquireCtx(&fasthttp.RequestCtx{})
	ctx.Request().Header.Set(fiber.HeaderAuthorization, kdc.forge(t).header)
	ctx.SetContext(context.WithValue(context.Background(), carriedValueKey{}, "from the application"))
	result, failure := attempt{acceptor: newIsolatedAcceptor(Config{Storage: replays}), ctx: ctx, keytab: kdc.keytab, before: time.Now(), now: time.Now()}.judge()
	require.Nil(t, failure)
	require.NoError(t, result.reason)
	require.Equal(t, "from the application", replays.ctx.Value(carriedValueKey{}))
	require.Equal(t, "from the application", replays.askedIn.Value(carriedValueKey{}))
}

// What a process remembers takes memory. With a Storage, it only has to cover what another
// middleware in the process may accept, so a very wide skew does not apply in full. Without
// one there is no other record, and it does.
func TestReplayMemoryLastsForTheWholeSkew(t *testing.T) {
	kdc, start := newTestKDC(t, testEtype), time.Now()
	for _, cache := range []fiber.Storage{nil, &sharedReplays{}} {
		acceptor := newIsolatedAcceptor(Config{Storage: cache, MaxClockSkew: 24 * time.Hour})
		newAcceptor(Config{}, acceptor.replays) // needs less, which reduces nothing
		at := func(after time.Duration, header string) error {
			return kdc.judgeAt(t, acceptor, start.Add(after), header).reason
		}
		first := kdc.madeAgo(t, start, 0)
		require.NoError(t, at(0, first))
		for hour := time.Hour; hour <= 23*time.Hour; hour += time.Hour {
			require.NoError(t, at(hour, kdc.madeAgo(t, start.Add(hour), 0)))
		}
		require.ErrorContains(t, at(23*time.Hour, first), "KRB_AP_ERR_REPEAT")
		require.NoError(t, at(23*time.Hour, kdc.madeAgo(t, start, time.Minute)), "nobody has used this one")
		require.Equal(t, cache != nil, len(acceptor.replays.buckets) < 10)
		require.Equal(t, 24*time.Hour, acceptor.widestSkew(), "for which a Storage is asked to")
	}
	require.Equal(t, maxClockSkew, newIsolatedAcceptor(Config{MaxClockSkew: math.MaxInt64}).skew)
}

// logged returns a buffer with everything that is logged from now on.
func logged(t *testing.T) *bytes.Buffer {
	t.Helper()
	log := new(bytes.Buffer)
	flog.SetOutput(log)
	t.Cleanup(func() { flog.SetOutput(os.Stderr) })
	return log
}

// atOnce runs a function n times in parallel and starts them all at the same moment.
func atOnce(n int, run func(i int)) {
	var ready atomic.Int32
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			ready.Add(1)
			for int(ready.Load()) < n {
				runtime.Gosched()
			}
			run(i)
		})
	}
	wg.Wait()
}

// Nothing else reveals that Prefork's children accept each other's replays.
func TestWarnsPreforkChildrenThatShareNoCache(t *testing.T) {
	kdc, log := newTestKDC(t, testEtype), logged(t)
	warnings := func(cfg Config) int {
		log.Reset()
		cfg.KeytabLookup = kdc.lookup
		_, err := New(cfg)
		require.NoError(t, err)
		return strings.Count(log.String(), "Prefork")
	}
	require.Zero(t, warnings(Config{}))
	t.Setenv("FASTHTTP_PREFORK_CHILD", "1")
	require.Equal(t, 1, warnings(Config{}))
	require.Zero(t, warnings(Config{Storage: &sharedReplays{}}))
}
