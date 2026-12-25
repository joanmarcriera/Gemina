package exit

import (
	"net/netip"
	"testing"
	"time"
)

func TestPathSetRecordAndFresh(t *testing.T) {
	now := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	ps := newTestPathSet(30*time.Second, func() time.Time { return now })

	id := testSessionID(1)
	ep := netip.MustParseAddrPort("192.0.2.1:51820")

	ps.Record(id, ep)

	fresh := ps.Fresh(id)
	if len(fresh) != 1 {
		t.Fatalf("Fresh returned %d paths, want 1", len(fresh))
	}
	if fresh[0] != ep {
		t.Fatalf("Fresh[0] = %s, want %s", fresh[0], ep)
	}
}

func TestPathSetMultipleEndpoints(t *testing.T) {
	now := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	ps := newTestPathSet(30*time.Second, func() time.Time { return now })

	id := testSessionID(1)
	ep1 := netip.MustParseAddrPort("192.0.2.1:51820")   // TEST-NET-1 (Wi-Fi path)
	ep2 := netip.MustParseAddrPort("198.51.100.1:4500") // TEST-NET-2 (cellular path)

	ps.Record(id, ep1)
	ps.Record(id, ep2)

	fresh := ps.Fresh(id)
	if len(fresh) != 2 {
		t.Fatalf("Fresh returned %d paths, want 2", len(fresh))
	}
}

func TestPathSetExpiry(t *testing.T) {
	now := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	ttl := 30 * time.Second
	ps := newTestPathSet(ttl, func() time.Time { return now })

	id := testSessionID(1)
	ep := netip.MustParseAddrPort("192.0.2.1:51820")
	ps.Record(id, ep)

	// Advance the clock past the TTL.
	now = now.Add(ttl + time.Second)

	fresh := ps.Fresh(id)
	if len(fresh) != 0 {
		t.Fatalf("Fresh returned %d paths after expiry, want 0", len(fresh))
	}
}

func TestPathSetPartialExpiry(t *testing.T) {
	now := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	ttl := 30 * time.Second
	ps := newTestPathSet(ttl, func() time.Time { return now })

	id := testSessionID(1)
	ep1 := netip.MustParseAddrPort("192.0.2.1:51820")
	ep2 := netip.MustParseAddrPort("198.51.100.1:4500")

	ps.Record(id, ep1)

	// Advance half the TTL, then record ep2.
	now = now.Add(20 * time.Second)
	ps.Record(id, ep2)

	// Advance past ep1's TTL but not ep2's.
	now = now.Add(15 * time.Second) // total 35s from ep1, 15s from ep2

	fresh := ps.Fresh(id)
	if len(fresh) != 1 {
		t.Fatalf("Fresh returned %d paths, want 1 (only ep2)", len(fresh))
	}
	if fresh[0] != ep2 {
		t.Fatalf("Fresh[0] = %s, want %s", fresh[0], ep2)
	}
}

func TestPathSetRefreshKeepsEndpointAlive(t *testing.T) {
	now := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	ttl := 30 * time.Second
	ps := newTestPathSet(ttl, func() time.Time { return now })

	id := testSessionID(1)
	ep := netip.MustParseAddrPort("192.0.2.1:51820")
	ps.Record(id, ep)

	// Advance 25 seconds, then refresh the endpoint.
	now = now.Add(25 * time.Second)
	ps.Record(id, ep) // refresh

	// Advance another 20 seconds: 45s from first Record, 20s from refresh.
	// Without refresh the entry would be expired; with refresh it must be fresh.
	now = now.Add(20 * time.Second)

	fresh := ps.Fresh(id)
	if len(fresh) != 1 {
		t.Fatalf("Fresh returned %d paths after refresh, want 1", len(fresh))
	}
}

func TestPathSetUnknownSessionReturnsNil(t *testing.T) {
	now := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	ps := newTestPathSet(30*time.Second, func() time.Time { return now })

	fresh := ps.Fresh(testSessionID(99))
	if fresh != nil {
		t.Fatalf("Fresh for unknown session returned %v, want nil", fresh)
	}
}

// TestPathSetRefreshNeverAddsAPath: Refresh, all an authenticated duplicate may
// do, keeps a known path fresh but never adds an unknown address and never
// revives an expired path. A duplicate is byte-identical to a replay.
func TestPathSetRefreshNeverAddsAPath(t *testing.T) {
	now := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	ttl := 30 * time.Second
	ps := newTestPathSet(ttl, func() time.Time { return now })
	id := testSessionID(1)
	known := netip.MustParseAddrPort("192.0.2.1:51820")     // TEST-NET-1
	unknown := netip.MustParseAddrPort("198.51.100.1:4500") // TEST-NET-2

	if ps.Refresh(id, known) {
		t.Fatal("Refresh succeeded for a session with no paths")
	}
	ps.Record(id, known)
	if ps.Refresh(id, unknown) {
		t.Fatal("Refresh reported an unknown address as a path")
	}
	if fresh := ps.Fresh(id); len(fresh) != 1 || fresh[0] != known {
		t.Fatalf("Fresh = %v after refreshing an unknown address, want only %v", fresh, known)
	}

	now = now.Add(25 * time.Second)
	if !ps.Refresh(id, known) {
		t.Fatal("Refresh did not find a known, fresh path")
	}
	now = now.Add(20 * time.Second) // 45 s after Record, 20 s after Refresh
	if fresh := ps.Fresh(id); len(fresh) != 1 {
		t.Fatalf("Fresh = %v, want %v kept alive by Refresh", fresh, known)
	}

	now = now.Add(ttl + time.Second) // past the TTL since the last Refresh
	if ps.Refresh(id, known) {
		t.Fatal("Refresh revived an expired path")
	}
	if fresh := ps.Fresh(id); len(fresh) != 0 {
		t.Fatalf("Fresh = %v after expiry, want none", fresh)
	}
}

// TestPathSetCapsPathsPerSession: however many source addresses send a session
// fresh datagrams, the session keeps at most MaxPathsPerSession return paths,
// and the one displaced is the least recently seen. Without the cap, every
// address becomes a path and each return packet is copied to all of them.
func TestPathSetCapsPathsPerSession(t *testing.T) {
	const sources = 10
	now := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	ps := newTestPathSet(time.Minute, func() time.Time { return now })
	id := testSessionID(1)
	ep := func(i int) netip.AddrPort {
		return netip.AddrPortFrom(netip.AddrFrom4([4]byte{192, 0, 2, byte(i)}), 51820) // TEST-NET-1
	}

	for i := 1; i <= sources; i++ {
		want := PathAdded
		if i > MaxPathsPerSession {
			want = PathEvicted
		}
		if got := ps.Record(id, ep(i)); got != want {
			t.Fatalf("Record(ep(%d)) = %v, want %v", i, got, want)
		}
		now = now.Add(time.Second) // one new path per second
	}
	fresh := ps.Fresh(id)
	if len(fresh) != MaxPathsPerSession {
		t.Fatalf("Fresh returned %d paths, want %d (the cap)", len(fresh), MaxPathsPerSession)
	}
	oldest := sources - MaxPathsPerSession + 1 // the least recently seen path kept
	for i := oldest; i <= sources; i++ {
		if !containsAddrPort(fresh, ep(i)) {
			t.Fatalf("Fresh = %v, want the %d most recently seen paths", fresh, MaxPathsPerSession)
		}
	}

	// Seeing the oldest again makes the next one the least recently seen: it
	// is the one a new path displaces.
	if got := ps.Record(id, ep(oldest)); got != PathRefreshed {
		t.Fatalf("Record of a known path = %v, want %v", got, PathRefreshed)
	}
	now = now.Add(time.Second)
	if got := ps.Record(id, ep(sources+1)); got != PathEvicted {
		t.Fatalf("Record of a new path in a full session = %v, want %v", got, PathEvicted)
	}
	fresh = ps.Fresh(id)
	if containsAddrPort(fresh, ep(oldest+1)) || !containsAddrPort(fresh, ep(oldest)) ||
		!containsAddrPort(fresh, ep(sources+1)) || len(fresh) != MaxPathsPerSession {
		t.Fatalf("Fresh = %v, want ep(%d) displaced and ep(%d), ep(%d) kept",
			fresh, oldest+1, oldest, sources+1)
	}
}

// TestPathSetExpiredPathsHoldNoPlace: a path past its TTL does not count
// towards the cap, so a session whose old paths expired adds a new one without
// displacing anything, and an expired path that is seen again is a new path.
func TestPathSetExpiredPathsHoldNoPlace(t *testing.T) {
	now := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	ttl := 30 * time.Second
	ps := newTestPathSet(ttl, func() time.Time { return now })
	id := testSessionID(1)
	ep := func(i int) netip.AddrPort {
		return netip.AddrPortFrom(netip.AddrFrom4([4]byte{203, 0, 113, byte(i)}), 4500) // TEST-NET-3
	}

	for i := 1; i <= MaxPathsPerSession; i++ {
		ps.Record(id, ep(i))
	}
	now = now.Add(ttl + time.Second) // every path has expired
	if got := ps.Record(id, ep(1)); got != PathAdded {
		t.Fatalf("Record of an expired path = %v, want %v", got, PathAdded)
	}
	if got := ps.Record(id, ep(100)); got != PathAdded {
		t.Fatalf("Record of a new path after expiry = %v, want %v", got, PathAdded)
	}
	if fresh := ps.Fresh(id); len(fresh) != 2 {
		t.Fatalf("Fresh = %v, want only the two paths seen since expiry", fresh)
	}
}

// TestPathSetRateLimitsNewPaths: a session may add pathAddBurst new paths at
// once, then one per pathAddInterval. A source over the limit is not added and
// displaces nothing, so rotating through addresses cannot churn the return
// paths faster than that. Refreshing a known path is never limited.
func TestPathSetRateLimitsNewPaths(t *testing.T) {
	now := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	ps := newTestPathSet(time.Minute, func() time.Time { return now })
	id := testSessionID(1)
	ep := func(i int) netip.AddrPort {
		return netip.AddrPortFrom(netip.AddrFrom4([4]byte{198, 51, 100, byte(i)}), 51820) // TEST-NET-2
	}

	for i := 1; i <= pathAddBurst; i++ {
		if got := ps.Record(id, ep(i)); got != PathAdded {
			t.Fatalf("burst Record(ep(%d)) = %v, want %v", i, got, PathAdded)
		}
	}
	over := pathAddBurst + 1
	if got := ps.Record(id, ep(over)); got != PathRateLimited {
		t.Fatalf("Record past the burst = %v, want %v", got, PathRateLimited)
	}
	if fresh := ps.Fresh(id); containsAddrPort(fresh, ep(over)) || len(fresh) != pathAddBurst {
		t.Fatalf("Fresh = %v, want the rate-limited source left out and nothing displaced", fresh)
	}
	if got := ps.Record(id, ep(2)); got != PathRefreshed {
		t.Fatalf("Record of a known path while limited = %v, want %v", got, PathRefreshed)
	}
	if !ps.Refresh(id, ep(3)) {
		t.Fatal("Refresh of a known path failed while limited")
	}

	now = now.Add(pathAddInterval) // one more new path is due
	if got := ps.Record(id, ep(over)); got != PathEvicted {
		t.Fatalf("Record one interval later = %v, want %v", got, PathEvicted)
	}
	if got := ps.Record(id, ep(over+1)); got != PathRateLimited {
		t.Fatalf("second new path in the same interval = %v, want %v", got, PathRateLimited)
	}

	// After pathAddBurst quiet intervals the whole burst is available again.
	now = now.Add(pathAddBurst * pathAddInterval)
	for i := 1; i <= pathAddBurst; i++ {
		if got := ps.Record(id, ep(100+i)); got == PathRateLimited {
			t.Fatalf("new path %d of a restored burst was rate-limited", i)
		}
	}
	if got := ps.Record(id, ep(200)); got != PathRateLimited {
		t.Fatalf("Record past the restored burst = %v, want %v", got, PathRateLimited)
	}
}

// TestPathSetExpiryKeepsTheAddBudget: letting every path expire must not reset
// a session's add budget. Fresh forgets an empty session only once its budget
// is full again, or a TTL shorter than the burst window would lift the limit.
func TestPathSetExpiryKeepsTheAddBudget(t *testing.T) {
	now := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	ttl := pathAddInterval // shorter than the burst window
	ps := newTestPathSet(ttl, func() time.Time { return now })
	id := testSessionID(1)
	ep := func(i int) netip.AddrPort {
		return netip.AddrPortFrom(netip.AddrFrom4([4]byte{203, 0, 113, byte(i)}), 51820) // TEST-NET-3
	}

	for i := 1; i <= pathAddBurst; i++ {
		ps.Record(id, ep(i))
	}
	now = now.Add(ttl + pathAddInterval/2) // every path expired; budget not yet refilled
	if fresh := ps.Fresh(id); fresh != nil {
		t.Fatalf("Fresh = %v, want none after expiry", fresh)
	}
	if got := ps.Record(id, ep(10)); got != PathAdded {
		t.Fatalf("first new path after expiry = %v, want %v", got, PathAdded)
	}
	if got := ps.Record(id, ep(11)); got != PathRateLimited {
		t.Fatalf("second new path after expiry = %v, want %v (the budget was reset)", got, PathRateLimited)
	}
}

// TestPathEventLabels pins the tokens gemina_return_paths_total uses as its
// event label; observability/METRICS.md lists them as the allowed values.
func TestPathEventLabels(t *testing.T) {
	for ev, want := range map[PathEvent]string{
		PathRefreshed:   "refreshed",
		PathAdded:       "added",
		PathEvicted:     "evicted",
		PathRateLimited: "rate-limited",
		PathEvent(255):  "unknown",
	} {
		if got := ev.String(); got != want {
			t.Errorf("PathEvent(%d).String() = %q, want %q", ev, got, want)
		}
	}
}

func containsAddrPort(list []netip.AddrPort, want netip.AddrPort) bool {
	for _, a := range list {
		if a == want {
			return true
		}
	}
	return false
}

func newTestPathSet(ttl time.Duration, clock func() time.Time) *PathSet {
	ps := NewPathSet(ttl)
	ps.now = clock
	return ps
}

// BenchmarkPathSetRecordKnownPath measures the per-packet case: every first
// copy calls Record, and in steady state its source is already one of the
// session's paths (two uplinks here), so Record only refreshes it. It should
// not allocate.
func BenchmarkPathSetRecordKnownPath(b *testing.B) {
	ps := NewPathSet(time.Minute)
	id := testSessionID(1)
	uplinks := [2]netip.AddrPort{
		netip.MustParseAddrPort("192.0.2.1:51820"),   // TEST-NET-1
		netip.MustParseAddrPort("198.51.100.1:4500"), // TEST-NET-2
	}
	for _, ep := range uplinks {
		ps.Record(id, ep)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ps.Record(id, uplinks[i&1])
	}
}
