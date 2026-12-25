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

func newTestPathSet(ttl time.Duration, clock func() time.Time) *PathSet {
	ps := NewPathSet(ttl)
	ps.now = clock
	return ps
}
