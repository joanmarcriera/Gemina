package gateway

import (
	"context"
	"crypto/ed25519"
	"errors"
	"log/slog"
	"net"
	"net/netip"

	"github.com/joanmarcriera/gemina/internal/dedup"
	"github.com/joanmarcriera/gemina/internal/entitlement"
	"github.com/joanmarcriera/gemina/internal/exit"
	"github.com/joanmarcriera/gemina/internal/metrics"
	"github.com/joanmarcriera/gemina/internal/protocol"
	"github.com/joanmarcriera/gemina/pkg/clientcore"
)

// dataPath is the opaque path label the gateway uses for dedup bookkeeping. The
// duplicated copies of one logical packet are byte-identical, so the gateway
// cannot (and must not) attribute a datagram to Wi-Fi vs cellular from the packet
// alone — per-path delivery is a client-side signal. The gateway counts the
// decision (first-copy / duplicate / stale / rejected) only.
const dataPath = "remote"

// DataRecord is what the DataGateway decided about one datagram, for the caller
// to act on (forward a delivered payload) and for logging.
type DataRecord struct {
	Kind      string               // client-hello | data | ping | unknown
	Admitted  bool                 // for a client-hello: was the session admitted
	Deliver   bool                 // for data: is this the first copy to forward
	Payload   []byte               // for data: the decrypted payload when Deliver is true
	Decision  dedup.ReplayDecision // for data: the replay-window verdict (ReplayInvalid if rejected)
	SessionID protocol.SessionID   // the session this datagram belongs to (zero if unknown)
	TunnelIP  netip.Addr           // for an admitted client-hello with exit on: the leased tunnel IP
}

// DataGateway is the real gateway: it terminates the authenticated handshake,
// admits sessions by entitlement, decrypts+deduplicates the data plane, and —
// when an exit Router is enabled — forwards delivered packets to the internet and
// routes return traffic back. It exposes redacted Prometheus metrics and never
// logs or stores a source address.
type DataGateway struct {
	identityPriv ed25519.PrivateKey
	admitter     *Admitter
	store        *SessionStore
	dataPlane    *DataPlane
	capacity     int
	logger       *slog.Logger

	// exit is the optional internet exit path. When nil the gateway decrypts and
	// dedups but drops the payload (the Stage-1 probe behaviour).
	exit *exit.Router

	metrics       *metrics.Registry
	handshakes    *metrics.CounterVec // gemina_handshakes_total{result}
	dataPackets   *metrics.CounterVec // gemina_data_packets_total{decision}
	activeSession *metrics.GaugeVec   // gemina_active_sessions

	exitForwarded      *metrics.CounterVec // gemina_exit_forwarded_total
	exitForwardedBytes *metrics.CounterVec // gemina_exit_forwarded_bytes_total
	exitReturned       *metrics.CounterVec // gemina_exit_returned_total
	exitReturnedBytes  *metrics.CounterVec // gemina_exit_returned_bytes_total
	exitDropped        *metrics.CounterVec // gemina_exit_dropped_total{reason}
	returnPaths        *metrics.CounterVec // gemina_return_paths_total{event}
}

// NewDataGateway builds a gateway with the given Ed25519 identity, entitlement
// service (ModeOpen for self-host, ModeHosted for the paid tier) and per-session
// dedup capacity. A nil logger discards logs. The exit path is off until
// EnableExit is called.
func NewDataGateway(identityPriv ed25519.PrivateKey, service *entitlement.Service, dedupCapacity int, logger *slog.Logger) *DataGateway {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	store := NewSessionStore()
	reg := metrics.NewRegistry()
	return &DataGateway{
		identityPriv: identityPriv,
		admitter:     NewAdmitter(service, store),
		store:        store,
		dataPlane:    NewDataPlane(store, dedupCapacity),
		capacity:     dedupCapacity,
		logger:       logger,
		metrics:      reg,
		handshakes:   reg.Counter("gemina_handshakes_total", "Handshakes by result.", "result"),
		dataPackets:  reg.Counter("gemina_data_packets_total", "Data datagrams by decision.", "decision"),
		activeSession: reg.Gauge("gemina_active_sessions",
			"Sessions currently admitted on the gateway."),
		exitForwarded:      reg.Counter("gemina_exit_forwarded_total", "Inner packets forwarded to the internet."),
		exitForwardedBytes: reg.Counter("gemina_exit_forwarded_bytes_total", "Inner bytes forwarded to the internet."),
		exitReturned:       reg.Counter("gemina_exit_returned_total", "Return datagrams sent back to clients."),
		exitReturnedBytes:  reg.Counter("gemina_exit_returned_bytes_total", "Return bytes sent back to clients."),
		exitDropped:        reg.Counter("gemina_exit_dropped_total", "Exit-path drops by reason.", "reason"),
		returnPaths: reg.Counter("gemina_return_paths_total",
			"Return paths added, evicted or rate-limited, by event.", "event"),
	}
}

// EnableExit turns on the internet exit path, routing delivered packets through r
// and serving return traffic when Serve runs. It also wires the router's
// (idempotent) Lease as the admitter's tunnel-IP leaser so the handshake delivers
// the assigned address to the client in-band. Call before Serve.
func (g *DataGateway) EnableExit(r *exit.Router) {
	g.exit = r
	g.admitter.SetLeaser(r.Lease)
}

// FrameReturn implements exit.Framer: it re-encapsulates a return inner-IP
// payload into a CVD1 datagram for the session so the client can decrypt it.
func (g *DataGateway) FrameReturn(id protocol.SessionID, payload []byte) ([]byte, error) {
	return g.dataPlane.FrameReturn(id, payload)
}

// Forwarded, Dropped and Returned implement exit.Metrics, feeding the router's
// decisions into the gateway's redacted Prometheus counters.
func (g *DataGateway) Forwarded(bytes int) {
	g.exitForwarded.Inc()
	g.exitForwardedBytes.Add(int64(bytes))
}

func (g *DataGateway) Dropped(reason string) { g.exitDropped.Inc(reason) }

func (g *DataGateway) Returned(bytes int) {
	g.exitReturned.Inc()
	g.exitReturnedBytes.Add(int64(bytes))
}

// Metrics returns the registry rendering the gateway's redacted metrics.
func (g *DataGateway) Metrics() *metrics.Registry { return g.metrics }

// HandleDatagram processes one received datagram. For a ClientHello it returns
// the ServerHello to send back (or nil if the client was not admitted). For a
// data datagram it returns a nil reply and a record whose Payload should be
// forwarded when Deliver is true. It never returns or logs the source address.
func (g *DataGateway) HandleDatagram(datagram []byte) (reply []byte, rec DataRecord) {
	switch clientcore.ClassifyDatagram(datagram) {
	case clientcore.KindClientHello:
		return g.handleHandshake(datagram)
	case clientcore.KindData:
		return nil, g.handleData(datagram)
	case clientcore.KindPing:
		// Echo a pong for latency/loss measurement (geminactl benchmark).
		// The pong is the same size as the ping, so there is no amplification.
		if isPong, nonce, err := clientcore.DecodePing(datagram); err == nil && !isPong {
			return clientcore.EncodePong(nonce), DataRecord{Kind: "ping"}
		}
		return nil, DataRecord{Kind: "ping"}
	default:
		g.dataPackets.Inc("rejected")
		return nil, DataRecord{Kind: "unknown"}
	}
}

func (g *DataGateway) handleHandshake(datagram []byte) ([]byte, DataRecord) {
	// The admitter leases the tunnel IP (when the exit path is on) and delivers it
	// in-band in the ServerHello; tunnelIP mirrors the lease so the reverse-path
	// filter and return-path lookup work from the first packet.
	serverHello, _, id, tunnelIP, err := g.admitter.Handshake(datagram, g.identityPriv, g.capacity)
	if err != nil {
		g.handshakes.Inc("rejected")
		if g.logger.Enabled(context.Background(), slog.LevelDebug) {
			g.logger.Debug("handshake rejected", "reason", err.Error())
		}
		return nil, DataRecord{Kind: "client-hello", Admitted: false}
	}
	g.handshakes.Inc("admitted")
	g.activeSession.Set(int64(g.store.len()))

	// With the exit path on, the admitter refuses a handshake whose lease failed
	// (ErrLeaseFailed), so an admitted session always has a valid tunnelIP here;
	// with it off, tunnelIP is the zero value.
	rec := DataRecord{Kind: "client-hello", Admitted: true, SessionID: id}
	if tunnelIP.IsValid() {
		rec.TunnelIP = tunnelIP
	}
	return serverHello, rec
}

func (g *DataGateway) handleData(datagram []byte) DataRecord {
	// Decode the session id first so the Serve loop can attribute an
	// authenticated datagram (first copy, duplicate or stale) to its session; a
	// malformed or rejected datagram leaves it zero.
	id, _ := clientcore.SessionIDFromDatagram(datagram)

	payload, decision, err := g.dataPlane.HandleClassified(datagram, dataPath)
	if err != nil {
		g.dataPackets.Inc("rejected")
		// No SessionID: an unauthenticated datagram must never register its
		// source as a return path, or one forged packet could steer a session.
		return DataRecord{Kind: "data"}
	}
	rec := DataRecord{Kind: "data", Decision: decision, SessionID: id}
	switch decision {
	case dedup.ReplayFirstCopy:
		g.dataPackets.Inc("first-copy")
		rec.Deliver, rec.Payload = true, payload
	case dedup.ReplayStale:
		g.dataPackets.Inc("stale")
	default: // ReplayDuplicate
		g.dataPackets.Inc("duplicate")
	}
	return rec
}

// notePath updates the session's return paths from the source of one
// authenticated data datagram. The replay window decides, not authentication
// alone:
//   - a first copy, whose packet number the window had never accepted, may add
//     its source as a return path. A replay of a captured datagram can never be
//     one, and forging a new packet number needs the session key;
//   - an in-window duplicate may only keep an already known path fresh. It is
//     usually the slower uplink's copy, but it is byte-identical to a replay, so
//     it must not introduce a new address;
//   - a stale datagram, below the window, never touches the return paths.
//
// The slower uplink therefore becomes a return path the first time one of its
// copies arrives first, and its duplicates keep it fresh from then on. Every
// change to the paths is counted by event; a refresh, the per-packet case, is
// not.
func (g *DataGateway) notePath(rec DataRecord, src netip.AddrPort) {
	switch rec.Decision {
	case dedup.ReplayFirstCopy:
		if ev := g.exit.RecordPath(rec.SessionID, src); ev != exit.PathRefreshed {
			g.returnPaths.Inc(ev.String())
		}
	case dedup.ReplayDuplicate:
		g.exit.RefreshPath(rec.SessionID, src)
	}
}

// Serve reads datagrams until ctx is cancelled, handling each and sending any
// handshake reply back to its source. When the exit path is enabled it also runs
// the return loop and forwards each delivered packet to the internet, recording
// the (transient, never-logged) source endpoint so return traffic can find the
// client. The source address is used only to reply/route and is never logged.
func (g *DataGateway) Serve(ctx context.Context, conn net.PacketConn) error {
	go func() {
		<-ctx.Done()
		_ = conn.Close()
		// Close the exit device too, so the ServeReturn goroutine parked in a
		// blocking TUN read wakes and exits instead of leaking past shutdown.
		if g.exit != nil {
			_ = g.exit.Close()
		}
	}()

	if g.exit != nil {
		go func() {
			if err := g.exit.ServeReturn(ctx); err != nil {
				g.logger.Error("exit return loop", "error", err.Error())
			}
		}()
	}

	buf := make([]byte, 2048)
	for {
		n, src, err := conn.ReadFrom(buf)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		reply, rec := g.HandleDatagram(buf[:n])
		if reply != nil {
			_, _ = conn.WriteTo(reply, src)
		}

		if g.exit != nil && rec.Kind == "data" && !rec.SessionID.IsZero() {
			// Return traffic is duplicated to every uplink the session has
			// proven with a first copy; see notePath for why a replay cannot add
			// one. handleData zeroes SessionID for rejected datagrams.
			if ap, ok := udpAddrPort(src); ok {
				g.notePath(rec, ap)
			}
			if rec.Deliver {
				if err := g.exit.Egress(rec.SessionID, rec.Payload); err != nil &&
					g.logger.Enabled(ctx, slog.LevelDebug) {
					g.logger.Debug("egress dropped", "reason", err.Error())
				}
			}
		}
	}
}

// udpAddrPort extracts a netip.AddrPort from a UDP source address, returning
// false for any non-UDP address (the return path only handles UDP clients).
func udpAddrPort(a net.Addr) (netip.AddrPort, bool) {
	if ua, ok := a.(*net.UDPAddr); ok {
		return ua.AddrPort(), true
	}
	return netip.AddrPort{}, false
}
