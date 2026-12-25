package gateway

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/joanmarcriera/gemina/internal/entitlement"
	"github.com/joanmarcriera/gemina/internal/exit"
	"github.com/joanmarcriera/gemina/internal/protocol"
	"github.com/joanmarcriera/gemina/pkg/clientcore"
)

// exitHarness is a data gateway with the exit path on, served over loopback UDP,
// with one admitted session. A test sends that session's datagrams from any
// number of local sockets (the client's uplinks, or an attacker) and then
// inspects the session's return paths.
type exitHarness struct {
	t        *testing.T
	dg       *DataGateway
	gwAddr   net.Addr
	paths    *exit.PathSet
	dev      *fakeDevice
	id       protocol.SessionID
	session  *clientcore.Session
	tunnelIP netip.Addr
	sent     int // data datagrams written by datagram(); used to name payloads
}

// peerAddr is the internet host the tunnelled packets are addressed to
// (TEST-NET-2, RFC 5737).
var peerAddr = netip.MustParseAddr("198.51.100.7")

func newExitHarness(t *testing.T) *exitHarness {
	t.Helper()
	idPriv, idPub, err := clientcore.GenerateIdentity()
	if err != nil {
		t.Fatalf("identity: %v", err)
	}
	// Dedup capacity 64: the replay window is 64 packet numbers wide.
	dg := NewDataGateway(idPriv, &entitlement.Service{Mode: entitlement.ModeOpen}, 64, nil)
	alloc, err := exit.NewAllocator(netip.MustParsePrefix("10.99.0.0/16"))
	if err != nil {
		t.Fatalf("allocator: %v", err)
	}
	// A deep egress buffer, so Serve never blocks on the fake TUN while a test
	// is still sending first copies.
	dev := &fakeDevice{egress: make(chan []byte, 512), inject: make(chan []byte, 8)}
	paths := exit.NewPathSet(time.Minute)

	gwConn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("gateway listen: %v", err)
	}
	dg.EnableExit(exit.NewRouter(alloc, paths, dev, dg, testSink{gwConn}, dg))
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan struct{})
	go func() { _ = dg.Serve(ctx, gwConn); close(served) }()
	t.Cleanup(func() {
		cancel()
		close(dev.inject)
		<-served
	})

	h := &exitHarness{t: t, dg: dg, gwAddr: gwConn.LocalAddr(), paths: paths, dev: dev}

	// Handshake over a throwaway socket: a ClientHello never registers a path.
	hs0 := h.socket()
	hello, hs, err := clientcore.BeginClientHandshake(idPub, "open")
	if err != nil {
		t.Fatalf("begin handshake: %v", err)
	}
	h.send(hs0, hello)
	buf := make([]byte, 2048)
	_ = hs0.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, _, err := hs0.ReadFrom(buf)
	if err != nil {
		t.Fatalf("read ServerHello: %v", err)
	}
	if h.session, err = hs.Complete(buf[:n], 64); err != nil {
		t.Fatalf("complete handshake: %v", err)
	}
	if h.id, _, _, _, err = clientcore.DecodeClientHello(hello); err != nil {
		t.Fatalf("decode hello: %v", err)
	}
	if h.tunnelIP, err = alloc.Allocate(h.id); err != nil { // idempotent with the admit-time lease
		t.Fatalf("learn tunnel IP: %v", err)
	}
	return h
}

// socket opens a loopback UDP socket standing for one client uplink or attacker.
func (h *exitHarness) socket() net.PacketConn {
	h.t.Helper()
	c, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		h.t.Fatalf("listen: %v", err)
	}
	h.t.Cleanup(func() { _ = c.Close() })
	return c
}

// datagram seals a fresh inner packet (next packet number) for the session.
func (h *exitHarness) datagram() []byte {
	h.t.Helper()
	h.sent++
	wire, err := h.session.Outbound(craftIPv4(h.tunnelIP, peerAddr, fmt.Appendf(nil, "packet %d", h.sent)))
	if err != nil {
		h.t.Fatalf("outbound: %v", err)
	}
	return wire
}

func (h *exitHarness) send(from net.PacketConn, wire []byte) {
	h.t.Helper()
	if _, err := from.WriteTo(wire, h.gwAddr); err != nil {
		h.t.Fatalf("send: %v", err)
	}
}

// waitEgress waits until n more first copies have been forwarded to the TUN.
// Serve records a datagram's path before it egresses, so after this returns the
// return paths reflect every one of those datagrams.
func (h *exitHarness) waitEgress(n int) {
	h.t.Helper()
	for i := 0; i < n; i++ {
		select {
		case <-h.dev.egress:
		case <-time.After(2 * time.Second):
			h.t.Fatalf("only %d of %d packets were forwarded", i, n)
		}
	}
}

// settle waits until the gateway has counted a datagram with the given
// decision (so handleData ran for it), then pushes a fresh datagram from via
// and waits for it to egress. Serve handles datagrams one at a time, so once
// the second datagram egresses the first has been fully handled, including any
// return-path bookkeeping.
func (h *exitHarness) settle(decision string, count int, via net.PacketConn) {
	h.t.Helper()
	want := fmt.Sprintf(`gemina_data_packets_total{decision=%q} %d`, decision, count)
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(h.dg.Metrics().Render(), want) {
		if time.Now().After(deadline) {
			h.t.Fatalf("gateway never counted %s:\n%s", want, h.dg.Metrics().Render())
		}
		time.Sleep(time.Millisecond)
	}
	h.send(via, h.datagram())
	h.waitEgress(1)
}

// counter returns the value of one series of the gateway's metrics, or 0 if
// the series was never written.
func (h *exitHarness) counter(series string) int {
	h.t.Helper()
	for _, line := range strings.Split(h.dg.Metrics().Render(), "\n") {
		if v, ok := strings.CutPrefix(line, series+" "); ok {
			n, err := strconv.Atoi(v)
			if err != nil {
				h.t.Fatalf("series %s: %v", series, err)
			}
			return n
		}
	}
	return 0
}

// hasPath reports whether sock's address is a fresh return path of the session.
func (h *exitHarness) hasPath(sock net.PacketConn) bool {
	addr := sock.LocalAddr().(*net.UDPAddr).AddrPort()
	for _, p := range h.paths.Fresh(h.id) {
		if p == addr {
			return true
		}
	}
	return false
}

// TestReplayedDatagramDoesNotRegisterPath: replaying a captured datagram from
// another source must never add that source as a return path, whether the copy
// still falls inside the replay window (a duplicate) or below it (stale).
// Otherwise anyone who saw one datagram could have the gateway send the
// session's return traffic to an address of their choosing.
func TestReplayedDatagramDoesNotRegisterPath(t *testing.T) {
	cases := []struct {
		name     string
		later    int    // genuine packets sent after the captured one, before the replay
		decision string // how the gateway classifies the replayed copy
	}{
		{name: "in-window duplicate", later: 0, decision: "duplicate"},
		// The window is 64 packet numbers wide; 100 later packets push the
		// captured one below it.
		{name: "stale below the window", later: 100, decision: "stale"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newExitHarness(t)
			client, attacker := h.socket(), h.socket()

			captured := h.datagram()
			h.send(client, captured)
			for i := 0; i < tc.later; i++ {
				h.send(client, h.datagram())
			}
			h.waitEgress(1 + tc.later)

			h.send(attacker, captured)
			h.settle(tc.decision, 1, client)

			if h.hasPath(attacker) {
				t.Fatalf("replayed %s datagram registered the replaying source as a return path", tc.decision)
			}
			if !h.hasPath(client) || len(h.paths.Fresh(h.id)) != 1 {
				t.Fatalf("return paths = %v, want only the genuine client", h.paths.Fresh(h.id))
			}
			if got := h.counter(`gemina_return_paths_total{event="added"}`); got != 1 {
				t.Fatalf(`gemina_return_paths_total{event="added"} = %d, want 1 (the client)`, got)
			}
		})
	}
}

// TestSlowerUplinkJoinsOnItsFirstFreshCopy: the two uplinks' copies of a packet
// are byte-identical, so the gateway cannot tell the slower uplink's copy from a
// replay, and a duplicate never adds a path. The slower uplink becomes a return
// path as soon as one of its copies arrives first (the faster uplink lost or
// delayed that packet), and the faster uplink's late duplicate does not remove it.
func TestSlowerUplinkJoinsOnItsFirstFreshCopy(t *testing.T) {
	h := newExitHarness(t)
	fast, slow := h.socket(), h.socket()

	one := h.datagram()
	h.send(fast, one)
	h.waitEgress(1)
	h.send(slow, one) // the slower copy: a duplicate
	h.settle("duplicate", 1, fast)
	if h.hasPath(slow) {
		t.Fatal("a duplicate added its source as a return path")
	}

	two := h.datagram()
	h.send(slow, two) // the fast uplink lost this one: the slow copy is first
	h.waitEgress(1)
	h.send(fast, two)
	h.settle("duplicate", 2, fast)
	if !h.hasPath(slow) || !h.hasPath(fast) {
		t.Fatalf("return paths = %v, want both uplinks once each delivered a first copy", h.paths.Fresh(h.id))
	}
}

// TestReturnPathsPerSessionAreCapped: a session sending fresh datagrams from
// many source addresses (a malicious client, or anyone holding its key) must not
// make the gateway copy each return packet to all of them. One return packet
// may reach at most exit.MaxPathsPerSession addresses.
func TestReturnPathsPerSessionAreCapped(t *testing.T) {
	const sources = 10
	h := newExitHarness(t)
	socks := make([]net.PacketConn, sources)
	for i := range socks {
		socks[i] = h.socket()
		h.send(socks[i], h.datagram())
	}
	h.waitEgress(sources)

	if got := len(h.paths.Fresh(h.id)); got > exit.MaxPathsPerSession {
		t.Fatalf("session holds %d return paths, want at most %d", got, exit.MaxPathsPerSession)
	}
	// Each new source is counted once: the first MaxPathsPerSession fit, and
	// every later one either displaces the least recently seen path or, when
	// it comes within the add budget's interval, is rate-limited.
	added := h.counter(`gemina_return_paths_total{event="added"}`)
	evicted := h.counter(`gemina_return_paths_total{event="evicted"}`)
	limited := h.counter(`gemina_return_paths_total{event="rate-limited"}`)
	if added != exit.MaxPathsPerSession || evicted+limited != sources-exit.MaxPathsPerSession {
		t.Fatalf("return-path events added=%d evicted=%d rate-limited=%d, want added=%d and %d others",
			added, evicted, limited, exit.MaxPathsPerSession, sources-exit.MaxPathsPerSession)
	}

	// One packet back from the internet: count the copies the gateway sends.
	h.dev.inject <- craftIPv4(peerAddr, h.tunnelIP, []byte("return"))
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		copies int
	)
	for _, s := range socks {
		wg.Add(1)
		go func(s net.PacketConn) {
			defer wg.Done()
			buf := make([]byte, 2048)
			_ = s.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
			if _, _, err := s.ReadFrom(buf); err == nil {
				mu.Lock()
				copies++
				mu.Unlock()
			}
		}(s)
	}
	wg.Wait()
	if copies == 0 {
		t.Fatal("the return packet reached no path")
	}
	if copies > exit.MaxPathsPerSession {
		t.Fatalf("one return packet was sent to %d addresses, want at most %d", copies, exit.MaxPathsPerSession)
	}
}
