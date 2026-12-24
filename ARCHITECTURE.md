# ARCHITECTURE.md

> Status: Draft v1 · Target: Go 1.26+ (warp-pool requirement) · Owner: Subarashii  
> This document is the source of truth for component boundaries, interfaces, and runtime behavior. Implementation must not deviate from §6 (Interface Contracts) without updating this file in the same commit.

---

## 1. Purpose

`warpcode` is a local CLI daemon that acts as an HTTP forward proxy for [OpenCode](https://opencode.ai/). It routes OpenCode's outbound traffic through a Cloudflare WARP tunnel and automatically rotates the egress IP when OpenCode's free-tier quota is exhausted — without modifying OpenCode, without MITM, and without touching any account credentials.

The metaphor: OpenCode is a courier who is refused entry ("quota exhausted"). `warpcode` is the changing room at the entrance — the courier enters through a back door (the local proxy port) and exits in a new coat (a fresh Cloudflare IP).

## 2. Goals & Non-Goals

### 2.1 Goals

- **G1** — Intercept OpenCode's HTTP/HTTPS traffic via a standard forward proxy (`HTTP_PROXY` / `HTTPS_PROXY`).
    
- **G2** — Route all outbound connections through Cloudflare WARP, presenting a Cloudflare egress IP.
    
- **G3** — Detect quota exhaustion from OpenCode's own artifacts (log file and/or SQLite DB) with zero modification to OpenCode.
    
- **G4** — Automatically rotate the WARP tunnel to obtain a new egress IP when quota exhaustion is detected.
    
- **G5** — Enforce rotation safety rails: cooldown, hourly cap, exponential backoff on failure.
    
- **G6** — Expose a small CLI surface (`run`, `hop`, `status`, `doctor`, `version`) and a local control socket for scripting.
    
- **G7** — Observe and log every rotation as a structured event with `old_ip`, `new_ip`, `duration_ms`, `verified`.
    

### 2.2 Non-Goals

- **N1** — No HTTPS MITM. The proxy never decrypts TLS.
    
- **N2** — No modification of OpenCode's files, configuration, or binary.
    
- **N3** — No management of the OpenCode account (auth tokens, billing, registration).
    
- **N4** — No attempt to bypass authorization or the terms of service of any provider.
    
- **N5** — No GUI. CLI + structured logs only.
    
- **N6** — No Windows-native service installation in v1 (foreground or Task Scheduler only).
    
- **N7** — No listening on non-loopback interfaces. Ever.
    

## 3. Concepts (for a fresh reader)

|Term|Meaning in this project|
|---|---|
|**quota signal**|An event emitted when OpenCode's log or DB contains a known quota-exhaustion pattern.|
|**rotation**|The act of draining the current WARP tunnel and obtaining a new one, which yields a new egress IP.|
|**egress IP**|The public IPv4/IPv6 address that OpenCode's backend sees as the source of a request.|
|**watcher**|The component that reads OpenCode's log/DB and emits quota signals.|
|**rotator**|The single-owner state machine that performs rotations and enforces safety rails.|
|**tunnel**|A single WARP session (one account, one egress IP) managed by the pool.|
|**pool**|The `warp-pool` instance holding one or more tunnels; for v1, size = 1.|

## 4. System Context

### 4.1 Deployment view

text

┌──────────────────────────────────────────────────────────────────┐
│  Workstation                                                      │
│                                                                   │
│   ┌────────────┐    HTTP_PROXY=http://127.0.0.1:41987           │
│   │  OpenCode  │───────────────────────────────┐                 │
│   │  (client)  │                               ▼                 │
│   └─────┬──────┘                       ┌───────────────┐         │
│         │ writes                        │   warpcode    │         │
│         │                               │   daemon      │         │
│         ▼                               │               │         │
│   ┌───────────────┐   tail / poll      │ ┌───────────┐ │         │
│   │ opencode.log  │◀───────────────────│ │  watcher  │ │         │
│   │ opencode.db   │                    │ └─────┬─────┘ │         │
│   └───────────────┘                    │       │       │         │
│                                        │ ┌─────▼─────┐ │         │
│                                        │ │  rotator  │ │         │
│                                        │ └─────┬─────┘ │         │
│                                        │       │       │         │
│                                        │ ┌─────▼─────┐ │         │
│                                        │ │   proxy   │ │         │
│                                        │ └─────┬─────┘ │         │
│                                        │       │       │         │
│                                        │ ┌─────▼─────┐ │         │
│                                        │ │ warp pool │ │         │
│                                        │ └─────┬─────┘ │         │
│                                        └───────┼───────┘         │
│                                                │                 │
│         ┌──────────────┐              unix.sock│                 │
│         │ warpcode hop │───────────────────────┘                 │
│         └──────────────┘                                         │
└───────────────────────────────────┬──────────────────────────────┘
                                    │ WireGuard / MASQUE
                                    ▼
                        ┌───────────────────────┐
                        │   Cloudflare WARP     │
                        │  (egress IP rotator)  │
                        └───────────┬───────────┘
                                    ▼
                        ┌───────────────────────┐
                        │  OpenCode backend     │
                        └───────────────────────┘

### 4.2 Key external interfaces

|Interface|Direction|Protocol|Notes|
|---|---|---|---|
|`opencode → warpcode`|ingress|HTTP proxy (`CONNECT` + plain)|bound to `127.0.0.1:41987` only|
|`opencode → filesystem`|observation|append-only log, SQLite WAL|`warpcode` opens read-only|
|`warpcode → Cloudflare`|egress|WireGuard / MASQUE via `warp-pool`|library-managed|
|`CLI → daemon`|control|HTTP over Unix socket (Windows: named pipe)|`warpcode hop`, `warpcode status`|

## 5. Component Model

### 5.1 `cmd/warpcode` — CLI entrypoint

Cobra command tree:

|Command|Description|Exit codes|
|---|---|---|
|`warpcode run`|Start proxy + watcher + rotator + control socket. Blocks.|`0` clean shutdown, `1` startup failure|
|`warpcode hop`|Trigger a rotation via the control socket.|`0` ok, `2` daemon not running, `3` rate-limited (cooldown/hourly cap), `1` other error|
|`warpcode status`|Print current tunnel, IP, counters, watcher health.|`0` ok, `2` daemon not running|
|`warpcode doctor`|Pre-flight checks (config, port, log, DB, egress reachability).|`0` all green, `1` any check failed|
|`warpcode version`|Print version + commit.|`0`|

`run` is the only long-running command; blocks until `SIGINT`/`SIGTERM` or context cancellation.

### 5.2 `internal/config` — Configuration loader

Resolution order (highest to lowest): CLI flags → env vars (`WARPCODE_*`) → `~/.config/warpcode/config.toml` → compiled defaults.

Validation: fail fast, report **all** invalid fields in one error (not just the first). Reject unknown TOML keys by default.

### 5.3 `internal/proxy` — Forward proxy server

- Listens on `proxy.listen_addr` (default `127.0.0.1:41987`).
    
- Implements `http.Handler` with `http.Hijacker` for `CONNECT`.
    
- Transport uses `warp.Manager.DialContext` — every outbound TCP connection originates from the WARP pool.
    
- **Plain HTTP**: response status is observed. A `429` from OpenCode's API is emitted as a `quota.Signal{Reason: ReasonHTTP429}` on the rotator's event channel. Best-effort.
    
- **`CONNECT` tunnels**: status is opaque (TLS inside). Rotation is triggered only by the watcher or explicit `hop`. This is a documented limitation, not a bug.
    
- Graceful shutdown: stop accepting, wait up to `proxy.drain_timeout` for in-flight connections, then force-close.
    

### 5.4 `internal/warp` — Tunnel pool

- Wraps `github.com/mzzsfy/warp-pool` behind the `Manager` interface (§6.2).
    
- Primary responsibilities: expose `DialContext`, maintain `Active`/`Healthy` state, provide `Drain(id)`.
    
- On `Drain`, the underlying pool re-registers the WARP account and re-establishes the tunnel; the connection set is refreshed.
    
- Alternative implementation (interface-compatible): `github.com/shahradelahi/cloudflare-warp` + custom lifecycle. Selected at build time via `impl_pool.go` vs `impl_cf.go`.
    
- **Key invariant**: after `Drain(ctx, id)` returns nil, `Current().ID != id`.
    

### 5.5 `internal/opencode` — Watcher

Two strategies, combined into a single `Watcher` (§6.3):

- **Log tail** (default, fast): `github.com/nxadm/tail` on `opencode.log`. Matches a configured set of regexes against new lines. Emits `quota.Signal{Reason: ReasonLogMatch}`.
    
- **DB poll** (fallback, reliable): opens `opencode.db` read-only with `_query_only=true&_busy_timeout=5000`. Runs a prepared query every `watcher.db_poll_interval` (default 30s). Emits `quota.Signal{Reason: ReasonDBMatch}`.
    

Both strategies are idempotent and deduplicated by signal fingerprint (`sha1(reason|timestamp_bucket)`) within `watcher.dedup_window` (default 60s).

**Default quota patterns** (configurable):

- Log: `FreeUsageLimitError`, `Free usage limit reached`, `QuotaExceeded`, `rate_limit_exceeded`
    
- DB: `provider.free-limit`, `status = 'error' AND code = 'quota'`
    

If one source (log or DB) is missing, the watcher keeps running on the other and logs a single warning. If both are missing, startup fails.

### 5.6 `internal/rotator` — Rotation orchestrator

A single goroutine consuming `quota.Signal` and control commands. The **only** writer to `warp.Manager`'s lifecycle methods.

State machine:

text

        ┌────────┐  signal   ┌──────────┐  drain ok   ┌─────────┐
        │  Idle  │──────────▶│ Draining │────────────▶│ Active  │
        └────┬───┘           └────┬─────┘             └────┬────┘
             │                    │ drain err              │
             │                    ▼                        │
             │              ┌──────────┐                   │
             │              │ Backoff  │───────────────────┘
             │              └────┬─────┘   retry (≤3)
             │                   │ exceeded
             │                   ▼
             │              ┌──────────┐
             └──────────────│  Failed  │  (requires manual `hop` or restart)
                            └──────────┘

**Safety rails**:

- **Cooldown**: minimum `rotator.min_interval` (default 10m) between rotations. Refuses with `ErrRateLimited`; CLI exit code 3.
    
- **Hourly cap**: `rotator.max_per_hour` (default 6). Refuses with `ErrHourlyCap`; logs `RATE_LIMITED_HOURLY`.
    
- **Backoff on drain failure**: `2s → 8s → 32s`, max 3 attempts, then `Failed`.
    
- **Verification** (enabled by default): after rotation, GET `verify_url` through the pool, parse `ip=`, compare to pre-rotation IP. Log `ROTATION_VERIFIED` or `ROTATION_IP_UNCHANGED` (warning). `Result.Verified` reflects this.
    
- **Failed state**: all subsequent `Trigger` calls return `ErrFailed` until the daemon restarts.
    

### 5.7 `internal/control` — Control socket

- Unix domain socket at `control.socket_path` (default `$XDG_RUNTIME_DIR/warpcode.sock`; fallback `/tmp/warpcode-<uid>.sock`).
    
- Serves a tiny `net/http` mux:
    
    - `POST /hop` → triggers rotation; returns `{ok, result}` or `429` with `Retry-After`.
        
    - `GET /status` → JSON snapshot: current tunnel ID, IP, uptime, rotation counters, watcher health, last rotation time.
        
    - `GET /healthz` → `200` if daemon is alive and watcher is running.
        
- **Stale socket handling**: on `net.Listen` failure with `EADDRINUSE`, `stat` the socket; if mtime is older than process start, unlink it and retry once.
    
- Windows: named pipe (`\\.\pipe\warpcode`) with the same HTTP protocol.
    

## 6. Interface Contracts

These must be frozen before M3 begins. Changes require updating this section in the same commit.

### 6.1 Quota signal types

go

package quota
type Reason string
const (
    ReasonLogMatch Reason = "log_match"
    ReasonDBMatch  Reason = "db_match"
    ReasonHTTP429  Reason = "http_429"
    ReasonManual   Reason = "manual"
    ReasonTimer    Reason = "timer"
)
type Signal struct {
    Reason Reason
    Raw    string    // matched line or DB row snippet (for logs)
    At     time.Time
    Source string    // "log" | "db" | "proxy" | "cli"
}

### 6.2 Tunnel manager

go

package warp
type TunnelInfo struct {
    ID      string
    IP      string    // last observed egress IP; empty until verified
    Since   time.Time
    Healthy bool
}
type Manager interface {
    // DialContext dials through the current active tunnel.
    DialContext(ctx context.Context, network, addr string) (net.Conn, error)
    // Current returns the active tunnel's metadata. Never blocks.
    Current() TunnelInfo
    // Drain marks the given tunnel for re-registration and blocks
    // until the pool has a fresh healthy tunnel (or ctx is done).
    // Invariant: on nil return, Current().ID != id.
    Drain(ctx context.Context, id string) error
    // Health runs a connectivity check across the pool.
    Health(ctx context.Context) error
}

### 6.3 Watcher

go

package opencode
type Watcher interface {
    // Watch returns a channel that emits on every detected quota signal.
    // The channel is closed when ctx is canceled.
    // Returns an error if neither log nor DB source is usable.
    Watch(ctx context.Context) (<-chan quota.Signal, error)
}

### 6.4 Rotator controller

go

package rotator
type Result struct {
    OldTunnelID string
    NewTunnelID string
    OldIP       string
    NewIP       string
    Verified    bool          // true iff OldIP != NewIP and both non-empty
    Duration    time.Duration
}
type Stats struct {
    RotationsTotal   uint64
    RotationsLastHour uint64
    Failures         uint64
    LastRotationAt   time.Time
    State            State    // "idle" | "draining" | "active" | "failed"
}
var (
    ErrRateLimited = errors.New("rotation refused: cooldown active")
    ErrHourlyCap   = errors.New("rotation refused: hourly cap reached")
    ErrFailed      = errors.New("rotator in failed state; manual intervention required")
)
type Controller interface {
    // Trigger initiates a rotation. Returns ErrRateLimited / ErrHourlyCap /
    // ErrFailed for the corresponding states, or a wrapped drain error.
    Trigger(ctx context.Context, reason quota.Reason) (Result, error)
    // Stats returns a snapshot. Never blocks.
    Stats() Stats
}

## 7. Concurrency Model

|Goroutine|Owned by|Terminates on|
|---|---|---|
|`proxy.Server` (per-conn)|`internal/proxy`|conn close or shutdown ctx|
|`watcher.log`|`internal/opencode`|watcher ctx|
|`watcher.db`|`internal/opencode`|watcher ctx|
|`rotator.loop`|`internal/rotator`|rotator ctx|
|`control.Server`|`internal/control`|shutdown ctx|

**Rules:**

- No shared mutable state between goroutines except via channels.
    
- `rotator` is the **only** writer to `warp.Manager`'s lifecycle methods. The proxy only calls `DialContext` and `Current()`.
    
- `Stats` is exposed via `atomic.Pointer[rotator.Stats]` updated by the rotator loop.
    
- Every goroutine accepts a `context.Context` and returns promptly on cancellation. No `time.Sleep` in shutdown paths — use `time.NewTicker` + `select`.
    

## 8. Configuration

`~/.config/warpcode/config.toml`:

toml

[proxy]
listen_addr   = "127.0.0.1:41987"
drain_timeout = "30s"
[warp]
impl          = "warp-pool"           # or "cloudflare-warp"
pool_size     = 1                     # active tunnels; 1 is enough for v1
verify_egress = true
verify_url    = "https://cloudflare.com/cdn-cgi/trace"
[opencode]
log_path         = ""                 # auto-detect if empty
db_path          = ""                 # auto-detect if empty
log_patterns     = ["FreeUsageLimitError", "Free usage limit reached", "QuotaExceeded", "rate_limit_exceeded"]
db_poll_interval = "30s"
[watcher]
dedup_window = "60s"
[rotator]
min_interval = "10m"
max_per_hour = 6
backoff      = ["2s", "8s", "32s"]
[control]
socket_path  = ""                     # defaults to $XDG_RUNTIME_DIR/warpcode.sock
[logging]
level  = "info"                       # debug | info | warn | error
format = "text"                       # text | json
file   = ""                           # stderr if empty

**Auto-detection of OpenCode paths** (when `log_path` / `db_path` are empty):

1. `$XDG_DATA_HOME/opencode/` (Linux)
    
2. `~/.local/share/opencode/` (Linux fallback)
    
3. `~/Library/Application Support/opencode/` (macOS)
    
4. `%LOCALAPPDATA%\opencode\` (Windows)
    

Look for `log/opencode.log` and `opencode.db` within each candidate.

## 9. Failure Modes & Handling

|Failure|Detection|Handling|
|---|---|---|
|WARP tunnel down|`DialContext` returns error|Retry once; if still failing, emit `warp_unhealthy` and rotate|
|Log file missing|`os.Open` at startup|Fall back to DB watcher; warn once|
|DB locked (`SQLITE_BUSY`)|Query returns error|Skip poll cycle; continue; debug log|
|Rotation refused by cooldown|Rotator state|Return `ErrRateLimited`; CLI exit 3; daemon logs `RATE_LIMITED`|
|Rotation refused by hourly cap|Rotator state|Return `ErrHourlyCap`; daemon logs `RATE_LIMITED_HOURLY`|
|Rotation drain timeout|`ctx` done on `Drain`|Backoff; log `ROTATION_FAILED`; after 3 attempts enter `Failed`|
|Egress IP unchanged after rotation|Verification step|Log `ROTATION_IP_UNCHANGED` warning; still return `Result{Verified: false}`|
|Control socket exists (stale)|`net.Listen` returns `EADDRINUSE`|Unlink stale socket after `stat` check; retry once|
|Both log and DB sources unavailable|Watcher startup|Fail fast with a clear error; do not start the proxy|

## 10. Observability

- Structured logging via `log/slog`. Every rotation emits **one** `INFO` line with fields: `event=rotation`, `reason`, `old_ip`, `new_ip`, `duration_ms`, `verified`.
    
- Every refused rotation emits a `WARN` line with `event=rotation_refused` and `cause`.
    
- No metrics endpoint in v1.
    
- `--log-level=debug` prints each watcher regex match and each `DialContext` target (host:port only, no payloads).
    

## 11. Dependencies (pinned)

|Module|Version|Purpose|
|---|---|---|
|`github.com/spf13/cobra`|≥1.8|CLI|
|`github.com/mzzsfy/warp-pool`|latest|WARP tunnels + drain|
|`github.com/nxadm/tail`|≥1.4|Log tailing|
|`modernc.org/sqlite`|≥1.29|Pure-Go SQLite (no cgo)|
|`github.com/BurntSushi/toml`|≥1.3|Config|
|`github.com/stretchr/testify`|≥1.9|Tests (dev only)|

## 12. Non-Functional Requirements

- **NFR-1** — Binary size < 30 MB with the WARP stack.
    
- **NFR-2** — Cold start to ready (proxy listening + first healthy tunnel) < 10 s on a clean network.
    
- **NFR-3** — Idle memory < 80 MB.
    
- **NFR-4** — `warpcode` never writes to `opencode.log` or `opencode.db`. All opens are read-only; enforced by code review and a startup `stat` check (warn if the process opens a source file with write flags).
    
- **NFR-5** — The proxy listener must be on a loopback address. Startup refuses any non-loopback `listen_addr` unless `--allow-non-loopback` is explicitly passed.
    

## 13. Naming surfaces

|Surface|Value|
|---|---|
|Repository|`github.com/subarash-ii/warpcode`|
|Go module|`github.com/subarash-ii/warpcode`|
|Binary|`warpcode`|
|Daemon command|`warpcode run`|
|Rotate command|`warpcode hop`|
|Control socket|`$XDG_RUNTIME_DIR/warpcode.sock`|
|Config file|`~/.config/warpcode/config.toml`|
|Env prefix|`WARPCODE_*`|
|Default listen|`127.0.0.1:41987`|
|Log event names|`rotation`, `rotation_refused`, `rotation_failed`, `rotation_verified`, `rotation_ip_unchanged`, `warp_unhealthy`, `quota_signal`|