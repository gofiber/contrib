package spnego

import (
	"context"
	"crypto/sha256"
	"sync"
	"sync/atomic"
	"time"
)

// ReplayHistory is implemented by a Config.Storage that knows since when it has every record. A
// request that may have been accepted before that time is refused, as RFC 4120 section 3.2.3
// requires of a service that has lost records. Any other Storage is trusted not to lose records
// while the process runs and, without StrictReplayProtection, not to have lost any before.
type ReplayHistory interface {
	// Since returns the time from which the Storage has every record. For a new one that is
	// when it was created. The time starts over when records may have been lost, or when a
	// service has run without the Storage. The zero time means that neither has ever happened.
	//
	// Since is called after each record. It must not answer from memory, because records may
	// have been lost since the last call. An error fails the request with 500, since a replay
	// cannot be ruled out.
	//
	// The time is by the clock of one of the servers that share the Storage. If that clock is
	// slow, a request that another server accepted just before a loss can be sent again.
	// StrictReplayProtection allows for that.
	Since(ctx context.Context) (time.Time, error)
}

// replayPrefix begins the keys of the records in a Storage, which may serve others too.
const replayPrefix = "spnego-replay:"

// replayMargin is the time that a request may at least take between the check of its time and
// the Storage. That keeps records for twice the skew plus this margin: once for the client's
// clock, and once for the clocks of the servers that share it. The skew is at least the default
// one, for servers that have not lowered theirs.
const replayMargin = time.Minute

// processReplays is shared by every middleware in the process, including those with a Storage,
// because two of them may use the same service key.
var processReplays = replayMemory{start: time.Now()}

// maxRememberedTwice limits for how long the process remembers what a Storage remembers as
// well. An hour at 100 requests a second takes 18 MB.
const maxRememberedTwice = time.Hour

// replayBucketSpan is the client time in seconds that a bucket covers. An id may be kept for
// that much longer than needed.
const replayBucketSpan = 60

// replayMemory is the built-in cache. It groups ids by the minute that their authenticator was
// made in and drops a whole minute at once, so it needs neither a scan over the ids nor a
// goroutine. The keys hold no pointers for the garbage collector to follow.
type replayMemory struct {
	mu      sync.Mutex
	buckets map[int64]map[[16]byte]struct{}
	// oldest is the earliest bucket that is still needed.
	oldest int64
	// forgotten is the latest bucket that has been dropped.
	forgotten int64
	// span is for how long an authenticator can be used here, in seconds.
	span int64
	// widest is the widest clock skew of any middleware, and shared is the widest of those
	// that have a Storage.
	widest, shared risingSkew
	// start is when the memory began. An older authenticator may have been used at a previous
	// process, and is refused.
	start time.Time
}

// risingSkew is the widest clock skew so far.
type risingSkew struct{ widest atomic.Int64 }

func (r *risingSkew) cover(skew time.Duration) {
	for widest := r.widest.Load(); widest < int64(skew) && !r.widest.CompareAndSwap(widest, int64(skew)); {
		widest = r.widest.Load()
	}
}

func (r *risingSkew) get() time.Duration { return time.Duration(r.widest.Load()) }

// cover makes the cache remember for as long as a middleware needs. With a Storage there is a
// limit to that.
func (m *replayMemory) cover(skew time.Duration, shared bool) {
	m.widest.cover(skew)
	if shared {
		m.shared.cover(skew)
		skew = min(skew, maxRememberedTwice)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.span = max(m.span, int64(skew/time.Second)+1)
}

// since returns when the memory began.
func (m *replayMemory) since() time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.start
}

// add records an authenticator made at ctime and reports whether it is new. It cannot know
// that for a minute that has been dropped. Without a Storage, authenticators from such a
// minute are only still valid if the clock has been set back, and RFC 4120 section 3.2.3 has
// them refused.
func (m *replayMemory) add(id [sha256.Size]byte, ctime time.Time, nowFn func() time.Time) (added, known bool) {
	key := [16]byte(id[:16])
	bucket := ctime.Unix() / replayBucketSpan

	m.mu.Lock()
	defer m.mu.Unlock()
	// The clock is read this late because other requests may have dropped this minute while
	// the request waited.
	now := nowOr(nowFn)
	if oldest := (now.Unix() - m.span) / replayBucketSpan; oldest != m.oldest {
		m.oldest = oldest
		for held := range m.buckets {
			if held < oldest {
				delete(m.buckets, held)
				m.forgotten = max(m.forgotten, held)
			}
		}
	}
	if bucket <= m.forgotten && m.forgotten > now.Unix()/replayBucketSpan {
		// The clock was ahead and has been corrected. The dropped minutes are now in the
		// future. Clients should not have to wait for them to pass, so this starts over like a
		// new process.
		m.forgotten, m.start = 0, now
	}
	if bucket <= m.forgotten {
		return false, false
	}
	ids := m.buckets[bucket]
	if _, seen := ids[key]; seen {
		return false, true
	}
	if ids == nil {
		ids = make(map[[16]byte]struct{})
		if m.buckets == nil {
			m.buckets = make(map[int64]map[[16]byte]struct{})
		}
		m.buckets[bucket] = ids
	}
	ids[key] = struct{}{}
	return true, true
}
