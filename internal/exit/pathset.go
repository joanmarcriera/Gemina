package exit

import (
	"net/netip"
	"sync"
	"time"

	"github.com/joanmarcriera/gemina/internal/protocol"
)

// defaultPathTTL is how long a source endpoint stays "fresh" after its last
// observation. Short enough to stop sending to stale paths, long enough to
// survive transient interface flaps.
const defaultPathTTL = 30 * time.Second

// MaxPathsPerSession caps the return paths one session may hold. The return
// path sends a copy of every packet to each fresh path, so this is also the most
// copies one return packet can become. Four covers the product's two uplinks
// with room for each to change address once (NAT rebinding, a new Wi-Fi network)
// while its old address waits out the TTL. When a session is full, a new path
// displaces the least recently seen one, so a path in use is never displaced
// before an idle one.
const MaxPathsPerSession = 4

// New paths, added or displacing another, are rate-limited per session: a
// burst of pathAddBurst, then one per pathAddInterval. Refreshing a known path
// is never limited. The limit bounds how fast a session can churn its paths,
// that is, how many distinct addresses its return traffic can be sprayed at
// over time, not just at once.
const (
	pathAddBurst    = MaxPathsPerSession
	pathAddInterval = time.Second
)

// PathEvent says what Record did with a source address.
type PathEvent uint8

const (
	// PathRefreshed: the address was already a fresh path; its last-seen time
	// moved.
	PathRefreshed PathEvent = iota
	// PathAdded: the address became a new path.
	PathAdded
	// PathEvicted: the address became a new path in place of the least recently
	// seen one, because the session already held MaxPathsPerSession.
	PathEvicted
	// PathRateLimited: the address was not added, and displaced nothing,
	// because the session added new paths faster than the limit allows.
	PathRateLimited
)

// String returns the event's fixed, coarse metric label.
func (e PathEvent) String() string {
	switch e {
	case PathRefreshed:
		return "refreshed"
	case PathAdded:
		return "added"
	case PathEvicted:
		return "evicted"
	case PathRateLimited:
		return "rate-limited"
	default:
		return "unknown"
	}
}

// pathEntry holds one source endpoint and the last time we saw a datagram from
// it for a given session.
type pathEntry struct {
	addr     netip.AddrPort
	lastSeen time.Time
}

// sessionPaths is one session's return paths, at most MaxPathsPerSession, and
// its budget for adding new ones.
type sessionPaths struct {
	entries []pathEntry
	// nextAdd is the GCRA theoretical arrival time of the next new path; see
	// allowAdd. The zero time means a full budget.
	nextAdd time.Time
}

// PathSet tracks the set of source endpoints seen for each session, expiring
// entries that have not been observed within a configurable TTL and keeping at
// most MaxPathsPerSession per session. The return path duplicates to every
// fresh endpoint, so this set must stay minimal.
//
// PathSet is safe for concurrent use.
type PathSet struct {
	mu  sync.Mutex
	ttl time.Duration
	// now is the clock source; injectable so tests use a fake clock without
	// real time.Sleep calls.
	now      func() time.Time
	sessions map[protocol.SessionID]*sessionPaths
}

// NewPathSet creates a PathSet with the given TTL. A zero TTL uses the default
// of 30 seconds. Callers may replace ps.now with a fake clock in tests.
func NewPathSet(ttl time.Duration) *PathSet {
	if ttl <= 0 {
		ttl = defaultPathTTL
	}
	return &PathSet{
		ttl:      ttl,
		now:      time.Now,
		sessions: make(map[protocol.SessionID]*sessionPaths),
	}
}

// Record marks addr as a recently-seen source endpoint for id and reports what
// it did. A known, fresh addr has its timestamp refreshed. An unknown addr is
// added; if the session already holds MaxPathsPerSession fresh paths, it takes
// the place of the least recently seen one. Expired paths hold no place. A new
// path beyond the session's add budget (pathAddBurst at once, then one per
// pathAddInterval) is not added and displaces nothing: PathRateLimited.
// The gateway calls it only for an authenticated first copy; a duplicate may
// only Refresh a path that is already known.
func (ps *PathSet) Record(id protocol.SessionID, addr netip.AddrPort) PathEvent {
	ps.mu.Lock()
	defer ps.mu.Unlock()

	now := ps.now()
	sp := ps.sessions[id]
	if sp == nil {
		sp = &sessionPaths{}
		ps.sessions[id] = sp
	}
	sp.expire(now.Add(-ps.ttl))
	if i := sp.index(addr); i >= 0 {
		sp.entries[i].lastSeen = now
		return PathRefreshed
	}
	if !sp.allowAdd(now) {
		return PathRateLimited
	}
	entry := pathEntry{addr: addr, lastSeen: now}
	if len(sp.entries) < MaxPathsPerSession {
		sp.entries = append(sp.entries, entry)
		return PathAdded
	}
	sp.entries[sp.leastRecent()] = entry
	return PathEvicted
}

// Refresh moves the last-seen time of addr if it is already a fresh path for
// id, and reports whether it was. It never adds a path and never revives an
// expired one. The gateway calls it for an authenticated duplicate: the copies
// of a packet are byte-identical, so a duplicate cannot be told apart from a
// replay and may keep a known path alive but must not introduce a new address.
func (ps *PathSet) Refresh(id protocol.SessionID, addr netip.AddrPort) bool {
	ps.mu.Lock()
	defer ps.mu.Unlock()

	sp := ps.sessions[id]
	if sp == nil {
		return false
	}
	now := ps.now()
	i := sp.index(addr)
	if i < 0 || !sp.entries[i].lastSeen.After(now.Add(-ps.ttl)) {
		return false
	}
	sp.entries[i].lastSeen = now
	return true
}

// Fresh returns all source endpoints for id that have been seen within the TTL.
// Expired entries are removed in-place so the slice stays compact over time,
// and a session left with none is forgotten once its add budget is full again
// (forgetting it sooner would reset the rate limit). Returns nil if no fresh
// paths exist.
func (ps *PathSet) Fresh(id protocol.SessionID) []netip.AddrPort {
	ps.mu.Lock()
	defer ps.mu.Unlock()

	sp := ps.sessions[id]
	if sp == nil {
		return nil
	}
	now := ps.now()
	sp.expire(now.Add(-ps.ttl))
	if len(sp.entries) == 0 {
		if !sp.nextAdd.After(now) {
			delete(ps.sessions, id)
		}
		return nil
	}

	out := make([]netip.AddrPort, len(sp.entries))
	for i, e := range sp.entries {
		out[i] = e.addr
	}
	return out
}

// allowAdd spends one new-path unit of the session's budget, if one is left.
// It is GCRA (the generic cell rate algorithm, ITU-T I.371), a token bucket
// kept as one timestamp: each new path moves nextAdd one pathAddInterval later,
// and a new path is allowed while nextAdd is at most pathAddBurst-1 intervals
// ahead of now. So a full budget allows pathAddBurst new paths at once, and
// one more each pathAddInterval after that.
func (sp *sessionPaths) allowAdd(now time.Time) bool {
	next := sp.nextAdd
	if next.Before(now) {
		next = now
	}
	if next.Sub(now) > (pathAddBurst-1)*pathAddInterval {
		return false
	}
	sp.nextAdd = next.Add(pathAddInterval)
	return true
}

// expire drops the entries last seen at or before cutoff, compacting in place.
func (sp *sessionPaths) expire(cutoff time.Time) {
	live := sp.entries[:0]
	for _, e := range sp.entries {
		if e.lastSeen.After(cutoff) {
			live = append(live, e)
		}
	}
	clear(sp.entries[len(live):]) // drop references held past the new length
	sp.entries = live
}

// index returns the position of addr among the entries, or -1.
func (sp *sessionPaths) index(addr netip.AddrPort) int {
	for i := range sp.entries {
		if sp.entries[i].addr == addr {
			return i
		}
	}
	return -1
}

// leastRecent returns the position of the entry seen longest ago (the earlier
// position on a tie). The entries must not be empty.
func (sp *sessionPaths) leastRecent() int {
	oldest := 0
	for i := 1; i < len(sp.entries); i++ {
		if sp.entries[i].lastSeen.Before(sp.entries[oldest].lastSeen) {
			oldest = i
		}
	}
	return oldest
}
