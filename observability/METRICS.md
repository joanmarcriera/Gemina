# Metrics

The single source of truth for the system's metric names, label sets and the
allowed label-value tokens. The gateway exposes these in the Prometheus text
format at `GET /metrics` on `GEMINA_GATEWAY_METRICS_ADDR` (unset = disabled).

**Redaction invariant.** Every label *value* is a fixed coarse token from the
enums below — never a session id, IP, MAC, port or serial. Call sites pass only
these tokens; `internal/gateway` never builds a label from network data, and a
test asserts the rendered output carries no identifier.

## Gateway metrics (implemented)

### `gemina_packets_total` (counter)

Probe datagrams handled, by outcome and path. This is the **failover hero**:
first-copy-by-path shows which uplink is delivering; duplicate-by-path shows the
redundancy actually working.

| Label | Allowed values |
|---|---|
| `decision` | `first-copy`, `duplicate`, `rejected` |
| `path` | `wi-fi`, `android-usb-tether`, `unknown` |

### `gemina_rejected_total` (counter)

Datagrams rejected before deduplication, by reason.

| Label | Allowed values |
|---|---|
| `reason` | `short`, `bad-magic`, `unsupported-version`, `invalid-identity`, `other` |

## Data gateway metrics (implemented, `GEMINA_GATEWAY_MODE=data`)

Only the return-path series is listed here so far; the data gateway's other
series are not yet documented in this file.

### `gemina_return_paths_total` (counter)

Changes to the sessions' return paths, the client addresses the exit sends
return traffic to. Only an authenticated first copy can change them; see
`docs/security/stage-2-session-security.md` ("Return-path registration").
Refreshing a known path, the per-packet case, is not counted.

| Label | Allowed values |
|---|---|
| `event` | `added`, `evicted` (a new path displaced the least recently seen one at the cap of 4 per session), `rate-limited` (a new path refused: more than 4 at once, or more than 1 a second after that) |

A steady `rate-limited` rate, or `evicted` well above `added`, means a session
is sending fresh traffic from far more addresses than two uplinks would: a
misbehaving client or a leaked session key.

## Client metrics (planned — defined now, implemented with the macOS app)

The app will expose the failover-survival view best seen client-side, using the
same `path` tokens:

- `gemina_path_state{path}` (gauge) — 1 up, 0 down, per uplink.
- `gemina_failovers_survived_total` (counter) — increments when one path goes
  quiet but the session continues over the other.
- `gemina_active_paths` (gauge) — uplinks currently carrying traffic.

## Reading failover effectiveness

- **Which path carries traffic:** `sum by (path) (rate(gemina_packets_total{decision="first-copy"}[5m]))`.
- **Redundancy working:** a healthy `duplicate` rate alongside `first-copy` means
  both paths are delivering the same packets.
- **Survived path loss:** one path's `first-copy` series falls to zero while the
  other continues — the session rode through a link drop.
- **Outage:** `first-copy` rate at zero across all paths (see the alert rules).
