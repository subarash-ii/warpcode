# PLAN.md

> Status: Draft v1 · Companion to `ARCHITECTURE.md`  
> Execution order is strictly M0 → M6. Each task lists its acceptance criteria; an AI agent must not mark a task done without an automated test or a documented manual check satisfying them.

## Milestone M0 — Scaffolding

### T0.1 Initialize repository

- **Files:** `go.mod`, `.gitignore`, `.golangci.yml`, `README.md`, `Makefile`
    
- **Deliverables:** module `github.com/subarash-ii/warpcode`, Go 1.22. `make lint`, `make test`, `make build` succeed on an empty project.
    
- **Acceptance:** `go build ./...` exits 0 with a placeholder `main.go` printing `warpcode version 0.0.0-dev`.
    

### T0.2 Config package

- **Files:** `internal/config/config.go`, `internal/config/config_test.go`
    
- **Deliverables:** `Load(flags) (*Config, error)` implementing §8 schema, env override with `WARPCODE_` prefix, defaults, multi-error validation, and unknown-key rejection.
    
- **Acceptance:** tests cover (a) defaults, (b) env override precedence over file, (c) invalid enum returns error listing all fields, (d) unknown TOML key fails load.
    

### T0.3 Logging bootstrap

- **Files:** `internal/logging/logging.go`
    
- **Deliverables:** `New(cfg) *slog.Logger` with text/json handlers, file-or-stderr sink.
    
- **Acceptance:** unit test asserts JSON output contains `level`, `msg`, `time`; text output contains `level=INFO msg=`.
    

## Milestone M1 — Direct proxy (no WARP)

**Goal:** OpenCode can route through `warpcode` and everything works — with a direct internet egress.

### T1.1 Forward proxy skeleton

- **Files:** `internal/proxy/server.go`, `internal/proxy/server_test.go`
    
- **Depends:** T0.2, T0.3
    
- **Deliverables:**
    
    - `http.Server` listening on `proxy.listen_addr` (loopback enforced per NFR-5).
        
    - Handler supports plain HTTP (`http.Transport.RoundTrip`) and `CONNECT` via `Hijack` + `net.Dial`.
        
    - Transport uses an injected `dialContext func(ctx, network, addr) (net.Conn, error)`. For M1, inject `(&net.Dialer{}).DialContext`.
        
- **Acceptance:**
    
    - `curl -x http://127.0.0.1:41987 http://example.com` returns 200.
        
    - `curl -x http://127.0.0.1:41987 https://example.com` returns 200 (CONNECT path).
        
    - Concurrency test: 50 parallel CONNECTs all succeed.
        
    - Attempting to bind on `0.0.0.0:41987` fails unless `--allow-non-loopback` is set.
        

### T1.2 `run` command wires it up

- **Files:** `cmd/warpcode/run.go`, `cmd/warpcode/main.go`
    
- **Depends:** T1.1
    
- **Deliverables:** `warpcode run` loads config, starts proxy, blocks on signal, shuts down cleanly within `proxy.drain_timeout`.
    
- **Acceptance:** `HTTP_PROXY=http://127.0.0.1:41987 opencode <some-command>` completes successfully with direct egress. `SIGINT` triggers graceful shutdown within `drain_timeout`.
    

### T1.3 `doctor` command

- **Files:** `cmd/warpcode/doctor.go`
    
- **Deliverables:** checks: config parses, proxy port free, log file exists & readable, DB file exists & readable, egress reachable via `verify_url`.
    
- **Acceptance:** prints a table; exit 0 if all green, 1 otherwise. Missing log file with present DB is a warning, not a failure.
    

## Milestone M2 — WARP tunnel integration

**Goal:** egress is Cloudflare WARP; rotation can be triggered manually.

### T2.1 `warp.Manager` interface + `warp-pool` impl

- **Files:** `internal/warp/manager.go` (interface), `internal/warp/pool.go` (impl)
    
- **Depends:** T1.1
    
- **Deliverables:** implementation of `warp.Manager` (§6.2) over `mzzsfy/warp-pool`. `DialContext` delegates to the pool. `Drain` translates to `pool.SetStatus(id, StatusDraining)` and blocks on the pool's fresh-tunnel notification. Fixed WARP ingress endpoints `162.159.198.1:500` and `162.159.198.2:500` alternate on each replay.
    
- **Acceptance:**
    
    - `warpcode doctor` with WARP impl shows egress IP in Cloudflare ranges.
        
    - `Current()` returns stable ID before any rotation.
        
    - `Drain(ctx, id)` returns error when `ctx` is canceled; returns nil and a new ID when it succeeds.
        

### T2.2 Inject `warp.Manager` into proxy

- **Files:** `internal/proxy/server.go` (modify), `cmd/warpcode/run.go` (modify)
    
- **Deliverables:** proxy uses `warp.Manager.DialContext`.
    
- **Acceptance:** curl through proxy hits `https://cloudflare.com/cdn-cgi/trace` and `ip=` is a Cloudflare egress.
    

### T2.3 `hop` command (signal-based, no daemon yet)

- **Files:** `cmd/warpcode/hop.go`
    
- **Deliverables:** for M2, `warpcode hop` sends `SIGHUP` to the running process; daemon handles it and calls `Manager.Drain`.
    
- **Acceptance:** after `hop`, `Drain` completes and the active tunnel ID changes within 30 s. Verified change of the quota-relevant egress identity (IPv6 `/64`) and retry-on-same are covered by T4.2–T4.3.
    

## Milestone M3 — Watcher (quota detection)

**Goal:** daemon knows when quota is exhausted without external triggers.

### T3.1 Log tail watcher

- **Files:** `internal/opencode/watcher_log.go`, `internal/opencode/watcher_log_test.go`
    
- **Depends:** T0.3
    
- **Deliverables:** `Watcher` impl (§6.3) using `nxadm/tail`; emits `quota.Signal{Reason: ReasonLogMatch}` on regex match; dedupes within `dedup_window`.
    
- **Acceptance:**
    
    - Test writes a fixture log line-by-line, asserts exactly one signal per matching line.
        
    - Duplicate line within window yields a single signal.
        
    - Log rotation (file renamed + recreated) is handled without reopening failure.
        

### T3.2 DB poll watcher

- **Files:** `internal/opencode/watcher_db.go`, `internal/opencode/watcher_db_test.go`
    
- **Deliverables:** poll query against fixture SQLite; emits `ReasonDBMatch`.
    
- **Acceptance:**
    
    - Fixture DB with a `provider.free-limit` row yields one signal.
        
    - `SQLITE_BUSY` error is swallowed and logged at debug level; next poll succeeds.
        

### T3.3 Composite watcher

- **Files:** `internal/opencode/watcher.go`
    
- **Deliverables:** merges log + DB watchers into one channel; handles the case where one source is missing (warn once, keep running on the other). Fails startup only if both are unavailable.
    
- **Acceptance:** with only log present, DB absence does not fail startup. With only DB present, log absence does not fail startup. With neither, startup fails with a clear error.
    

## Milestone M4 — Auto-rotation orchestrator

**Goal:** quota signal → quota-relevant egress identity (IPv6 `/64` preferred) changes → proxy traffic continues on new tunnel. Parity target: openhop only reports success when the new address differs from the old one.

### T4.1 Rotator state machine

- **Files:** `internal/rotator/rotator.go`, `internal/rotator/rotator_test.go`
    
- **Depends:** T2.1, T3.3
    
- **Deliverables:** `Controller` impl (§6.4); state machine per §5.6; counters in `atomic.Pointer[Stats]`.
    
- **Acceptance:**
    
    - Trigger within cooldown returns `ErrRateLimited`.
        
    - Trigger above hourly cap returns `ErrHourlyCap`.
        
    - Mock manager failing `Drain` twice then succeeding: rotation completes after backoff; `Stats.Failures == 2`; final state `Active`.
        
    - Third consecutive drain failure: controller enters `Failed`, subsequent triggers return `ErrFailed`, `Stats.State == "failed"`.
        

### T4.2 IPv6-first egress identity

- **Files:** `internal/warp/pool.go`, `internal/warp/dial.go` (new), `internal/warp/pool_test.go`, `internal/warp/dial_test.go` (new)
    
- **Deliverables:**
    
    - `Pool.DialContext` resolves AAAA for hostname targets through the active tunnel using TCP DNS to `1.1.1.1:53` dialed via the pool, then dials the resolved IPv6 literal(s) through the pool. It falls back to the original `host:port` when no AAAA exists, resolution fails, or all IPv6 dials fail. Literal IPv4/IPv6 targets bypass resolution.
        
    - `egressIP` / `Current().IP` prefer IPv6 and normalize it to a masked `/64` prefix (`2a09:bac1:7500:28::/64`); IPv4 is used only when no IPv6 egress is available.
        
    - `warp.verify_url` default becomes `https://[2606:4700:4700::1111]/cdn-cgi/trace` so verification always measures IPv6 egress; update `internal/config` defaults and tests.
        
- **Acceptance:**
    
    - With a fake backend and injectable resolver: dual-stack hostname dials `[<v6>]:port`; AAAA-less or resolver error dials original `host:port`; failed IPv6 dial falls back to original; literal targets unchanged.
        
    - `Current().IP` returns the masked `/64` prefix when egress has IPv6, and full IPv4 when it does not.
        
    - Live check in WSL: `curl -x http://127.0.0.1:41987 https://cloudflare.com/cdn-cgi/trace` returns an IPv6 `ip=` and `warp=on`.
        

### T4.3 Verified rotation with retry

- **Files:** `internal/rotator/verify.go` (new), `internal/rotator/verify_test.go` (new), `internal/rotator/rotator.go` (modify), `internal/rotator/rotator_test.go` (modify)
    
- **Depends:** T4.1, T4.2
    
- **Deliverables:**
    
    - After each `Drain`, GET `verify_url` through `warp.Manager.DialContext` (same path as proxy traffic); parse `ip=` and `warp=`; reject missing `ip=` and explicit `warp=off`; normalize IPv6 to masked `/64`, IPv4 unchanged; populate `Result.OldIP`/`NewIP` with normalized identities and `Result.Verified` iff both non-empty and different.
        
    - If verification returns same/empty/invalid identity, retry the full `Drain` + verify cycle within the existing 3-attempt `rotator.backoff` budget. After three unsuccessful verified attempts, emit `WARN` `ROTATION_IP_UNCHANGED` and return `Result{Verified: false}` with last observed identity while state remains `Active`. Drain errors retain the existing retry → `Failed` path.
        
- **Acceptance:**
    
    - Mocked tunnel with different IPv6 `/64` pre/post (e.g. `2a09:bac5:592c:52d::84:85` → `2a09:bac1:7500:28::84:a1`) → `Verified == true`, `OldIP == "2a09:bac5:592c:52d::/64"`, `NewIP == "2a09:bac1:7500:28::/64"`.
        
    - Same `/64` for first two attempts, different on third → rotation completes with `Verified == true` and 3 `Drain` calls.
        
    - Same `/64` on all three attempts → `Verified == false`, `WARN` `ROTATION_IP_UNCHANGED`, 3 `Drain` calls, final state `Active`.
        
    - Trace with `warp=off` or missing `ip=` is treated as failed verification and retried; no direct egress fallback.
        
    - IPv4-only egress still compares full IPv4 addresses correctly.
        
    - Live check in WSL: `curl -x http://127.0.0.1:41987 https://[2606:4700:4700::1111]/cdn-cgi/trace` shows IPv6 `ip=`; after `warpcode hop` it shows a different `/64` within 30 s.
        

### T4.4 Wire watcher → rotator

- **Files:** `cmd/warpcode/run.go` (modify), `cmd/warpcode/hop.go` (modify)
    
- **Depends:** T4.1, T4.3
    
- **Deliverables:** rotator goroutine reads from watcher channel; on each signal calls `Trigger(ctx, signal.Reason)`. Existing SIGHUP/manual `hop` path calls `Controller.Trigger` instead of calling `Manager.Drain` directly, so manual rotations also get verification/retry and the single-owner invariant holds.
    
- **Acceptance:** integration test: append `FreeUsageLimitError` to fixture log, observe the quota-relevant egress identity (IPv6 `/64` preferred, else IPv4) change within 30 s. A manual `hop` while the watcher is idle performs the same verified Drain + retry path.
    

## Milestone M5 — Control socket & CLI polish

### T5.1 Control server

- **Files:** `internal/control/server.go`, `internal/control/server_test.go`
    
- **Depends:** T4.1
    
- **Deliverables:** HTTP-over-Unix-socket with routes per §5.7. Stale socket cleanup. `Retry-After` header on 429 responses.
    
- **Acceptance:** `GET /status` returns JSON with all fields from `Stats` plus `tunnel_id`, `ip`, `uptime`, `watcher_healthy`; `POST /hop` invokes `Controller.Trigger`; stale socket is unlinked and rebound.
    

### T5.2 `hop` and `status` over socket

- **Files:** `cmd/warpcode/hop.go` (rewrite), `cmd/warpcode/status.go`
    
- **Deliverables:** both commands use the control client. `hop` maps `ErrRateLimited`/`ErrHourlyCap` → exit 3 with remaining cooldown or cap reset printed. `status` pretty-prints the JSON snapshot.
    
- **Acceptance:** `warpcode status` shows live counters; `warpcode hop` respects cooldown; `warpcode hop` with no daemon returns exit 2 with a clear message.
    

### T5.3 `SIGHUP` compatibility

- **Files:** `cmd/warpcode/run.go`
    
- **Deliverables:** retain SIGHUP → `Trigger(ReasonManual)` for scripting parity with M2.
    
- **Acceptance:** `kill -HUP <pid>` triggers a rotation, same as `warpcode hop`.
    

## Milestone M6 — Robustness, docs, release

### T6.1 Failure injection suite

- **Files:** `internal/rotator/integration_test.go`
    
- **Deliverables:** end-to-end tests with a fake `warp.Manager` covering: drain timeout, quota-relevant egress identity unchanged on all retries, `warp=off` trace leak, DB locked, log rotated (file renamed while tailing), control socket stale, both sources missing at startup.
    
- **Acceptance:** all cases assert observable outcomes (logs + stats + final state). No test leaves a goroutine running after `t.Cleanup`.
    

### T6.2 Documentation

- **Files:** `README.md`, `docs/troubleshooting.md`, `docs/config.md`
    
- **Deliverables:**
    
    - Install + quickstart (install `warpcode`, set `HTTPS_PROXY`, run `opencode`).
        
    - Config reference copied from ARCHITECTURE.md §8.
        
    - Troubleshooting table copied from ARCHITECTURE.md §9.
        
    - Explain quota-relevant egress identity: IPv6 `/64` preferred over shared WARP IPv4, how to check it (`https://[2606:4700:4700::1111]/cdn-cgi/trace`), and what `ROTATION_IP_UNCHANGED` means.
        
    - Security note: loopback-only binding, no MITM, read-only access to OpenCode artifacts.
        
- **Acceptance:** a fresh reader can run `warpcode run` and see a quota-relevant egress identity change (IPv6 `/64` preferred) within 10 minutes using only the README.
    

### T6.3 Release automation

- **Files:** `.github/workflows/release.yml`, `.goreleaser.yaml`
    
- **Deliverables:** `goreleaser` config; static binaries for linux/{amd64,arm64}, darwin/{amd64,arm64}, windows/amd64; SHA-256 checksums; GitHub release on tag push.
    
- **Acceptance:** tag push produces a GitHub release with artifacts and `warpcode version` matches the tag.
    

## Task ordering & dependency graph

text

M0 ──▶ M1 ──▶ M2 ──▶ M4 ──▶ M5 ──▶ M6
       │      │      ▲
       │      └──┬───┘
       │         │
       └──▶ M3 ──┘

`M3` can be developed in parallel with `M2` once `M1` is done. `M4` requires both.

## Definition of Done (per task)

1. Code compiles under `go build ./...`; tests pass with `-race`.
    
2. Unit tests cover the acceptance criteria bullet-by-bullet.
    
3. `golangci-lint run` is clean.
    
4. New exported symbols have godoc comments.
    
5. No new `TODO`/`FIXME` without a linked issue.
    
6. If a task changes an interface from `ARCHITECTURE.md §6`, the architecture doc is updated in the same commit.
    
7. New log events are listed in `ARCHITECTURE.md §13` (naming surfaces).