# Stage 2 Session Security

## Scope

Component: the gateway session admission and data plane.

In scope:

* `internal/gateway` session admission (`Admitter`, `SessionStore`).
* `internal/gateway` data plane decryption and deduplication (`DataPlane`).
* Per-session key registration and lookup.
* Return-path registration: which client addresses the exit sends a session's
  return traffic to (`DataGateway.notePath`, `internal/exit` `PathSet`).

Out of scope (covered elsewhere or deferred):

* The on-wire handshake message and pinned-identity distribution.
* Payment and entitlement token issuance internals.
* macOS client and NetworkExtension behaviour.

## Single-use SessionID/key invariant

A SessionID/key pair is **single-use for the gateway's lifetime**.

A fresh handshake mints a fresh cryptographically-random SessionID (128 bits) and
derives a fresh session key by X25519 key agreement (ADR-0007). The gateway never
reuses a SessionID for a second key. A repeated SessionID is therefore either a
duplicate ClientHello or a deliberate attempt to rebind a live session to an
attacker-chosen key.

**Rationale.** Without this invariant, a peer could present a previously-admitted
SessionID alongside a fresh ephemeral key and have the gateway overwrite the
established key, binding the id to a new ("fresh") session. That would let a
party who can choose the SessionID rebind a session it does not own, and would
let a captured datagram for an old session decrypt under a newly-installed key.

**Enforcement.** `SessionStore.register` performs an atomic test-and-set under
its mutex: it refuses to overwrite an existing id and reports the id was taken.
`Admitter.Admit` then returns `ErrSessionReused` and registers nothing, so
admission is fail-closed — the data plane holds no key for the rebind attempt and
rejects its packets as an unknown session. The dual-path client performs **one**
handshake per session and then duplicates data across paths (see
`tests/end-to-end/rig_linux.go`), so refusing a repeated handshake never breaks a
legitimate flow. Covered by `TestAdmitterRejectsReusedSessionID`.

## Return-path registration

The exit sends a session's return traffic to its *return paths*: the client
source addresses its datagrams arrived from, kept per session in
`exit.PathSet`. Every return packet is copied to each fresh path, so whoever can
add a path chooses where the gateway sends traffic, and the number of paths is
the amplification factor.

**Threat (security review, 2026-11-03).** The data gateway used to add the
source of every authenticated datagram as a path, in-window duplicates and stale
copies included, with no per-session limit. Authentication proves the client
sealed the bytes at some time, not that this copy came from the client. Anyone
who captured one datagram could replay it, at any later time, from any number of
spoofed or owned addresses, and each address became a path. Ten replays turned
every return packet into eleven copies, ten of them sent to addresses the
attacker chose: reflection and amplification.

**Invariant.** Only an authenticated *first copy* may add a return path: a
datagram whose packet number the session's RFC 6479 replay window had never
accepted. The packet number is in the AEAD's additional data, so a replay cannot
be a first copy, and minting a new number needs the session key.
`DataGateway.notePath` applies the replay window's verdict:

| Datagram | Effect on the return paths |
|---|---|
| Rejected (fails authentication, unknown session, malformed) | none |
| Stale (below the replay window), or packet number 0 (invalid) | none |
| Duplicate (in the window, already seen) | keeps its source fresh only if it is already a fresh path (`PathSet.Refresh`); never adds a path or revives an expired one |
| First copy | `PathSet.Record`: refresh if known, otherwise add, within the limits below |

**Limits** (`internal/exit/pathset.go`):

* **Cap.** At most `MaxPathsPerSession` = 4 fresh paths per session: two
  uplinks, each with room to change address once while its old address waits
  out the TTL (2 minutes in `cmd/gateway`). In a full session a new path
  displaces the least recently seen one, so a path in use is never displaced
  before an idle one; expired paths hold no place. One return packet reaches at
  most 4 addresses.
* **Rate limit.** Each new path, added or displacing another, spends one unit
  of a per-session budget: a burst of 4, then 1 per second (GCRA, one timestamp
  per session). Over budget, the source is not added and displaces nothing; the
  packet itself is still delivered. Refreshing a known path is never limited.
  This bounds how fast a session can move its return traffic across addresses.
* **Metric.** `gemina_return_paths_total{event}` counts `added`, `evicted` and
  `rate-limited` (`observability/METRICS.md`).

There is no wire-format or protocol change; the client is unaffected.

**Trade-off.** The two uplinks' copies of a packet are byte-identical, so the
gateway cannot tell the slower uplink's copy from a replay. The slower uplink
becomes a return path the first time one of its copies arrives first (the faster
uplink lost or delayed that packet), and its duplicates keep it fresh after
that. Until then, return traffic goes only over uplinks that have delivered a
first copy. When the faster uplink fails, the slower uplink's next datagram is a
first copy and it joins at once.

Covered by `TestReplayedDatagramDoesNotRegisterPath`,
`TestSlowerUplinkJoinsOnItsFirstFreshCopy`,
`TestReturnPathsPerSessionAreCapped` and
`TestRejectedDatagramDoesNotRegisterPath` (`internal/gateway`), and the
`TestPathSet*` tests (`internal/exit`).

## Residual risk

The session table is in-memory and per-session. Sessions reset on gateway
restart by design: a restart loses all keys, a re-handshake yields a fresh
SessionID+key, and no old datagram decrypts into a new session. Surviving a
restart for long-lived sessions is out of scope; if it is ever required, persist
only the scalar replay high-water mark, not the key.

The set of admitted SessionIDs grows with the number of distinct sessions for the
process lifetime. In the hosted tier this is bounded by entitlement and
handshake rate limiting; a self-hosted gateway runs on the operator's own box.
Replay-window width sizing against worst-case path skew is tracked separately.

Return paths:

* An on-path attacker who gets a copy of a datagram to the gateway before every
  genuine copy wins the first copy and adds its address, up to the cap and
  within the rate limit.
* A replayed duplicate sent from the address of a path that is already fresh
  keeps that path fresh while the replayed packet number stays in the replay
  window (the client's next 8192 packets by default). It cannot add an address.
* Return-path validation would close both: the gateway checks a new address
  with a challenge answered over that address before sending to it at full
  rate, and meanwhile sends it at most three times the bytes received from it
  (QUIC's path validation and anti-amplification limit, RFC 9000 §8). That is a
  protocol change, tracked in `TASKS.md`.
* Nothing ends a session yet (`DataPlane.Forget` has no production caller), so
  a session's path entries are dropped only when a return packet for it finds
  every path expired, or when the gateway restarts. Expired paths are never sent
  to, but they stay in memory. Tracked in `TASKS.md`.
