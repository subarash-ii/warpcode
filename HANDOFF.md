# Project Handoff

## 1. Project Overview

`warpcode` is a local Go CLI daemon that acts as an HTTP forward proxy for OpenCode. It routes outbound OpenCode traffic through a Cloudflare WARP tunnel and rotates the tunnel when OpenCode's free-tier quota is exhausted.

Core constraints:

- No GUI, no HTTPS MITM, no modification of OpenCode or its files.
- OpenCode log/SQLite observation must be read-only.
- Proxy/control listeners bind to loopback only unless `--allow-non-loopback` is explicitly passed; no non-loopback binding in v1.
- `ARCHITECTURE.md` is the source of truth for component boundaries/interfaces. Interfaces in `§6` are frozen; changing one requires updating `ARCHITECTURE.md` in the same commit.
- `PLAN.md` defines milestone/task order and acceptance criteria.

Main technologies: Go 1.26 module `github.com/subarash-ii/warpcode`, Cobra CLI, standard-library `log/slog`, `BurntSushi/toml`, `stretchr/testify`, `github.com/mzzsfy/warp-pool v0.1.0`, `golangci-lint`, Make.

High-level architecture (planned/full): OpenCode → local forward proxy (`internal/proxy`) → `warp.Manager.DialContext` (`internal/warp`) ← rotator (`internal/rotator`) ← watcher of OpenCode log/DB (`internal/opencode`), plus local control API (`internal/control`) and shared quota signal types (`internal/quota`).

## 2. Current Objective

The next task in strict `PLAN.md` order is **T6.1 Failure injection suite** in `internal/rotator/integration_test.go`; M5 (T5.1–T5.3) is complete.

Expected outcome for T6.1:

- End-to-end tests with a fake `warp.Manager` covering: drain timeout, quota-relevant egress identity unchanged on all retries, `warp=off` trace leak, DB locked, log rotated (file renamed while tailing), control socket stale, and both sources missing at startup.
- Acceptance: all cases assert observable outcomes (logs, stats, final state) and leave no goroutine running after `t.Cleanup`.

Recently completed:

- **T5.3** `cmd/warpcode/run.go` + tests: SIGHUP continues to route through `Controller.Trigger(quota.ReasonManual)` via `runHopSignalLoop`/`handleHop`, exactly like `POST /hop`. The hop signal handler is now registered **before** the PID file is published, closing the startup race where `kill -HUP` on a freshly read PID could hit the default terminate action. Added an ordering regression test plus a Unix subprocess integration test that runs the daemon, sends a real `kill -HUP <pid>`, and observes the rotation through the control API; live WSL check confirmed `kill -HUP` produces the same rotation as `warpcode hop`.
- **T5.2** `cmd/warpcode/hop.go` rewrite, `status.go`, `exit.go`, `main.go`, tests: `hop` and `status` load config (`--config`), resolve `control.socket_path` via `control.ResolveSocketPath`, and talk to the daemon over the control socket. `hop` prints the rotation result; `status` pretty-prints the JSON snapshot. Error mapping: daemon unreachable → exit 2 (`control.ErrNotRunning`), cooldown/hourly cap → exit 3 with `retry after ...` (cap reset printed as remaining duration), other errors → exit 1; `main` uses `exitCode(err)`. End-to-end tests cover status counters, hop, cooldown refusal (no second Drain), hourly-cap exit 3, and no-daemon exit 2. PID-file write/remove/cleanup and SIGHUP loop retained.
- **T5.1** `internal/control/server.go`, `client.go`, `socket_unix.go`, `socket_windows.go`, tests, plus `rotator.RetryAfter` and daemon wiring: HTTP control API per `ARCHITECTURE.md §5.7` on Unix domain socket (`$XDG_RUNTIME_DIR/warpcode.sock` fallback `/tmp/warpcode-<uid>.sock`) or Windows named pipe (`\\.\pipe\warpcode` via `github.com/Microsoft/go-winio v0.6.4`). Routes: `GET /status` (all `Stats` fields + `tunnel_id`, `ip`, `uptime`, `watcher_healthy`), `POST /hop` (`Controller.Trigger(manual)`, JSON `{ok, result}`), `GET /healthz` (200/503 based on watcher health); 429 with `Retry-After` for `ErrRateLimited`/`ErrHourlyCap`, 409 for `ErrFailed`, 500 otherwise. Stale Unix socket cleanup checks `EADDRINUSE`, socket mode, and mtime older than process start, then unlinks and rebinds. `warpcode run` now starts the control server alongside proxy/watcher/rotator, reports watcher health via atomic flag, removes socket/pipe on shutdown. `Rotator.RetryAfter(err)` computes cooldown remaining or hourly-cap reset without changing the frozen `Controller` interface.

- **T4.4** `cmd/warpcode/run.go` + `hop.go` and tests: daemon now builds `rotator.Rotator` from config (`verify_egress`, `verify_url`, rotator rails), creates the OpenCode watcher (auto-detecting missing log/DB paths via existing doctor helpers), fails fast when watcher has no usable source, and runs a watcher loop calling `Controller.Trigger(ctx, signal.Reason)`; `handleHop`/SIGHUP routes through `Controller.Trigger(quota.ReasonManual)` (only rotator calls `Manager.Drain`); no-active-tunnel guard preserved. Integration test appends `FreeUsageLimitError` to a fixture log and observes verified IPv6 `/64` rotation; manual SIGHUP avoids cooldown, retries an unchanged identity, and completes verified. Race-safe test log buffer; existing daemon tests configured with fixture logs and verification disabled where rotation is not under test.
- **T4.3** `internal/rotator/verify.go` + `verify_test.go`, `rotator.go`, `rotator_test.go`: `Options` gains `VerifyEgress`/`VerifyURL` (URL required when enabled). After each `Drain`, GET `verify_url` through `warp.Manager.DialContext` (10s per-fetch timeout), parse `ip=`/`warp=`, reject missing `ip=`, explicit `warp=off`, non-2xx and invalid IPs; normalize IPv6 to masked `/64`, keep IPv4 full. Same/invalid/failed verification retries the full Drain+verify cycle within the existing 3-attempt backoff budget (`2s`, `8s` waits); after exhaustion returns `Result{Verified:false}` with last observed identity, state stays `Active`, logs `rotation_ip_unchanged` warning; verified rotations log `rotation` plus `rotation_verified`. Drain failures still go through 3-attempt backoff → `Failed`. When verification is disabled, behavior falls back to `Current().IP` comparison.
- **T4.2** `internal/warp/dial.go` + tests, `pool.go`, `pool_test.go`, config default: `Pool.DialContext` now resolves hostnames to AAAA via a tunnel `net.Resolver` (pure Go, `PreferGo`, custom `Dial` that dials TCP `1.1.1.1:53` via `backend.DialContext`), dials resolved IPv6 literals first (trying all returned addresses), and falls back to the original `host:port` on no AAAA/resolver error/all-IPv6-dial failure. Literal IPv4/IPv6 targets bypass resolution. `egressIP`/`Current().IP` prefer IPv6 and normalize to masked `/64` (`netip.Addr.Prefix(64)`), falling back to full IPv4; `Current().IP` normalizes raw backend IP strings too. `warp.verify_url` and `config.Defaults()` now default to `https://[2606:4700:4700::1111]/cdn-cgi/trace`. Live WSL check passed: `curl -x http://127.0.0.1:41987 https://cloudflare.com/cdn-cgi/trace` returned IPv6 `ip=2a09:bac5:592b:52d::84:5a`, `warp=on`.
- **T4.1** `internal/rotator/rotator.go` + tests: frozen `Controller` (`Trigger`, `Stats`), `Result`/`Stats`/`State`/errors per `ARCHITECTURE.md §6.4`; `Options` injects `warp.Manager`, clock, sleep, logger; cooldown (`ErrRateLimited`), rolling hourly cap (`ErrHourlyCap`), drain retry with `2s→8s` waits across 3 attempts, `Failures` per failed drain, terminal `Failed` state with `ErrFailed`; `Stats` published via `atomic.Pointer[Stats]`; `Trigger` serialized via a 1-slot channel token (no mutex); logs `rotation`, `rotation_refused`, `rotation_failed`. `Verified` currently compares non-empty `Current().IP` before/after only; trace-based verification is still T4.3.
- **T3.1** `internal/quota` types and `internal/opencode/watcher_log.go` + tests (commit `3dfd28f`), using `nxadm/tail`. On Windows the log tail uses polling because fsnotify cannot watch a single file path there.
- **T3.2** `internal/opencode/watcher_db.go` + tests: read-only `modernc.org/sqlite` polling of v2 `session_message` / v1 `message` rows matching `provider.free-limit` or JSON `status = 'error' AND code = 'quota'`; `SQLITE_BUSY` skips the poll cycle with a debug log; distinct rows emit once while continuously present and may re-emit after disappearing longer than `dedup_window`.
- **T3.3** `internal/opencode/watcher.go` + tests: frozen `Watcher` interface, `NewWatcher(WatcherOptions)` composing `LogWatcher` and `DBWatcher`; merges both channels, treats missing/unconfigured source as unavailable with one warning and runs on the other, returns a clear `no usable source` error when neither is usable.

M4 and M5 are complete (T5.1–T5.3); M6 remains.

## 3. Current Project State

Verified repository state: branch `dev`. `HANDOFF.md` is tracked and updated/committed as part of completed tasks. Latest task commits: `3dfd28f` (T3.1), T3.2, T3.3, `048e2a3` (T4.1), `e85f5e1` (T4.2), `9162ba1` (T4.3), `e29c500` (T4.4), `3819725` (T5.1+T5.2), and `2ad0090` (T5.3).

Implemented and tested:

- `internal/config`: full configuration loading, defaults, precedence, env/flag overrides, validation, unknown TOML key rejection.
- `internal/logging`: structured slog bootstrap with text/JSON handlers and file/stderr sink.
- `internal/quota`: frozen `Reason` constants and `Signal` type per `ARCHITECTURE.md §6.1`.
- `internal/opencode`: `LogWatcher` (tail, line dedup, rotation handling, Windows polling), `DBWatcher` (read-only SQLite polling, v1/v2 message tables, `SQLITE_BUSY` debug skip, per-row dedup), and composite `CompositeWatcher` implementing frozen `Watcher` via `NewWatcher(WatcherOptions)` (merged channel, warn-once on one unavailable source, clear error when neither is usable).
- `internal/proxy`: loopback HTTP forward proxy with plain HTTP via `http.Transport.RoundTrip`, opaque HTTPS via `CONNECT` + `Hijack`, tunnel draining/force-close shutdown.
- `internal/warp`: frozen `warp.Manager` interface (`manager.go`) and `Pool` backed by `mzzsfy/warp-pool` (`pool.go`).
- `internal/rotator`: frozen `Controller` interface and `Rotator` state machine (`rotator.go`, `verify.go`) with injectable manager/clock/sleep/logger, cooldown, rolling hourly cap, drain+verify retry backoff, `Failed` state, atomic stats snapshot, trace-based identity verification, and structured rotation logs; `RetryAfter(err)` reports cooldown remaining or hourly-cap reset for HTTP 429 responses.
- `internal/control`: HTTP control server and client over Unix socket (`socket_unix.go`) or Windows named pipe (`socket_windows.go`, `go-winio`). Routes `GET /status`, `POST /hop`, `GET /healthz`; stale Unix socket cleanup; `Retry-After` on 429. `Start`/`Listen`/`Serve` pattern matches `internal/proxy`; `Client` has `Status`, `Hop`, `Healthz` and typed `RateLimitError`/`ErrNotRunning`.
- `cmd/warpcode`: root CLI with `run`, `hop`, `status`, `doctor`, `version`; `exitCode(err)` maps typed `exitError` codes (hop/status no daemon → 2, rate limited/hourly cap → 3, other → 1).
- `warpcode run`: creates `warp.Manager`, `rotator.Rotator`, OpenCode watcher, and control server before serving, injects `manager.DialContext` into proxy, installs the SIGHUP→`Controller.Trigger(manual)` handler before publishing the atomic PID file, starts watcher→`Controller.Trigger` and the control HTTP server on the resolved socket/pipe; closes manager, watcher, control server, and signal loop on shutdown.
- `warpcode hop`: loads config (`--config`), calls `Client.Hop` over the control socket (`POST /hop`), prints old/new identity and `verified=true|false`; maps `ErrNotRunning` → exit 2 and cooldown/hourly cap → exit 3 with remaining wait. `warpcode status`: loads config, calls `GET /status`, pretty-prints the JSON snapshot; daemon absent → exit 2.
- `warpcode doctor`: checks config load, proxy port free, OpenCode log/DB files, and direct egress reachability to `warp.verify_url` (default now IPv6-literal Cloudflare trace).
- Endpoint rotation fix (`9f0f47e`): `warpPoolOptions` passes fixed WARP endpoints `162.159.198.1:500` and `162.159.198.2:500` to `warp-pool`, so replay switches ingress endpoint.

Runtime behavior available now:

- `warpcode run` starts userspace WARP via `warp-pool` (no system `warp-cli`, TUN, or root), listens on `127.0.0.1:41987` by default, and proxies plain HTTP and CONNECT through `warp.Manager.DialContext`.
- `warpcode hop` on Linux/WSL talks to the running daemon's control socket, which triggers `Controller.Trigger(manual)` with the same verified Drain+verify retry path; successful rotations log `event=rotation reason=manual old_ip=... new_ip=... duration_ms=... verified=true` (plus `rotation_verified`). `warpcode status` prints live counters and watcher health from the same socket.
- `warp.impl = "cloudflare-warp"` is accepted by config validation but `newWarpManager` returns `not supported yet`; only `warp-pool` works.

Verified checks at latest commit (T5.3):

- `go test -race -count=1 ./...` passed (all packages).
- `go vet ./...` clean.
- `go build ./...` clean (Windows and `GOOS=linux` cross-build).
- `gofmt -l .` clean.
- `golangci-lint run ./...` reports `0 issues`.
- Unix SIGHUP integration test (`TestSIGHUPTriggersRotationLikeManualHop`) compiled as a Linux test binary and passed in WSL Debian: real `SIGHUP` sent via `kill -HUP <pid>` caused a rotation observed through `GET /status`; helper daemon shut down cleanly on SIGTERM.
- Live WSL check at T5.3 (Debian): started the Linux binary in `/tmp/wc-t53` with `min_interval = "0s"`; read `${XDG_RUNTIME_DIR:-/tmp}/warpcode.pid`; `kill -HUP <pid>` produced `rotations_total=1`, `state=active`, `ip=2a09:bac1:7540:28::/64`; a following `warpcode hop` completed `verified=true` and produced `rotations_total=2`, confirming SIGHUP and `hop` use the same rotation path.
- Live WSL check at T5.1/T5.2 (Debian): started the Linux binary with `/tmp/wc-t5/control.sock`; `warpcode status --config config.toml` printed JSON (`state=idle`, `watcher_healthy=true`); `kill -9` left a stale socket, restart rebound it and status worked again; `warpcode hop` completed (`rotation complete: old_ip= new_ip=2a09:bac5:5929:52d::/64 verified=false` because the first dial had not yet observed an IP), second `hop` returned exit 3 with `rotation refused: cooldown active (retry after 10m0s)`, status showed `rotations_total=1`, `rotations_last_hour=1`, `state=active`, `ip=2a09:bac5:5929:52d::/64`; after stopping the daemon `warpcode hop` returned exit 2 with `warpcode daemon is not running`.
- Live WSL check at T4.3/T4.4 (Debian): built Linux binary, ran `warpcode run --config config.toml --log-level debug` in `/tmp/wc-t44` with fixture OpenCode log; initial IPv6-literal trace returned `ip=2a09:bac1:7500:28::84:89`, `warp=on`; `warpcode hop` logged `event=rotation reason=manual old_ip=2a09:bac1:7500:28::/64 new_ip=2a09:bac5:5929:52d::/64 duration_ms=18354 verified=true` plus `rotation_verified`, and the post-hop trace returned `ip=2a09:bac5:5929:52d::84:a9`, `colo=KBP`, `warp=on` (different `/64`).
- Live WSL check at T4.2: built Linux binary, ran `warpcode run --log-level debug` in `/tmp/wc-t42`, `curl -sS -x http://127.0.0.1:41987 https://cloudflare.com/cdn-cgi/trace` returned `ip=2a09:bac5:592b:52d::84:5a`, `colo=KBP`, `warp=on`, confirming IPv6-first egress through the tunnel.
- Earlier manual WSL/Linux smoke tests: `hop` changed tunnel state and IPv6 `/64`, while IPv4 was shared NAT and sometimes repeated.

Not yet implemented:

- `warpcode run` watcher→rotator wiring, verified manual hop, SIGHUP rotation, and control socket are implemented (M4 + M5) and live-checked in WSL; automatic watcher-triggered rotation is covered by automated fixture tests.
- **M6** not started: T6.1 failure injection suite, T6.2 documentation (`README.md`, `docs/troubleshooting.md`, `docs/config.md`), T6.3 release automation.
- `doctor` egress check remains direct (`http.Client` without WARP/proxy); it does not prove WARP egress, print the observed egress IP, or check WARP ranges, so it does not yet satisfy the `T2.1` acceptance line about doctor showing a Cloudflare WARP egress IP.

## 4. Completed Work

Commits on `dev` (most recent first):

- `2ad0090` fix(cli): register SIGHUP handler before publishing pid file (T5.3)
- `3819725` feat(control): add control server and socket-based hop/status (T5.1+T5.2)
- `e29c500` feat(cli): wire watcher and hop through rotator (T4.4)
- `9162ba1` feat(rotator): implement verified rotation with retry (T4.3)
- `e85f5e1` feat(warp): implement IPv6-first dialing and egress identity (T4.2)
- `048e2a3` feat(rotator): implement rotation state machine (T4.1)
- `6d30704` feat(opencode): implement composite watcher (T3.3)
- `57bfd5f` feat(opencode): implement DB poll watcher (T3.2)
- `3dfd28f` feat(opencode): implement log tail watcher (T3.1)
- `b910900` docs(plan): require IPv6-first egress and verified rotation
- `9f0f47e` fix(warp): rotate WARP endpoints on tunnel replay
- `11867bf` feat(cli): add signal-based hop command (T2.3)
- `30f7ce3` feat(cli): route proxy through warp.Manager (T2.2)
- `c4e32da` feat(warp): implement warp.Manager pool (T2.1)
- `de10d6d` feat(cli): add doctor command (T1.3)
- `4dd86e9` feat(cli): wire warpcode run command (T1.2)
- `fc82c05` chore: ignore bin/ and use GOEXE for build output
- `db5f23f` feat(proxy): implement forward proxy skeleton (T1.1)
- `0ecc2a0` chore: scaffold project structure and docs (T0.1)
- `cc6628a` feat(config): implement configuration loader (T0.2)
- `4cbffd5` refactor(config): fold package doc into config.go
- `d47e6dc` feat(logging): implement slog bootstrap (T0.3)

Milestone/task status:

- Completed: M0 (T0.1–T0.3), M1 (T1.1–T1.3), M2 (T2.1–T2.2), endpoint rotation fix, docs update for openhop parity, T3.1 log tail watcher, T3.2 DB poll watcher, T3.3 composite watcher (M3 complete), T4.1 rotator state machine, T4.2 IPv6-first egress identity, T4.3 verified rotation with retry, T4.4 watcher→rotator + verified manual hop (M4 complete), T5.1 control server/client + daemon wiring, T5.2 socket-based `hop`/`status` with exit codes, T5.3 SIGHUP compatibility verification (M5 complete).
- Not started: M6 (T6.1–T6.3).

Key implementation details:

- `cmd/warpcode/main.go`: Cobra root with `run`, `hop`, `status`, `doctor`, `version`; `main` uses `signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)`; errors propagate to `main`, which prints `warpcode: <err>` and exits with `exitCode(err)` (0/1/2/3).
- `cmd/warpcode/exit.go`: `exitError{code, err}` implements `ExitCode() int`; `exitCode(err)` uses `errors.As` and defaults to 1.
- `cmd/warpcode/run.go`: `newRunCmd` flags `--config`, `--allow-non-loopback`, `--log-level`; `newWarpManager` supports `warp-pool`; `runDaemonWithSignals` is injectable for tests (manager factory and hop signal source), creates manager/rotator/watcher/control server before serving (watcher failure aborts and closes manager; control listen failure aborts and cleans up), starts watcher quota-signal loop (tracks watcher health in an `atomic.Bool`) and control HTTP server, registers the hop signal loop before writing the PID file after proxy listen, services proxy, defers control cancel/wait, watcher cancel/wait, hop loop cancel/wait, manager close, and PID cleanup. `newOpenCodeWatcher` reuses `opencodeCandidateDirs`/`findOpenCodeFile` for empty log/DB paths.
- `cmd/warpcode/hop.go` + `status.go`: `--config` flag; resolve socket path with `control.ResolveSocketPath`; `hop` maps `control.ErrNotRunning` → exit 2 and `*control.RateLimitError` → exit 3 (message includes retry wait), prints `rotation complete: old_ip=... new_ip=... verified=... duration=...`; `status` marshals `control.Status` with `json.MarshalIndent`. PID helpers (`writePIDFile`/`removePIDFile`/`pidFilePath`) and SIGHUP `runHopSignalLoop`/`handleHop` remain; `hop_signal_unix.go` supplies `SIGHUP`, Windows supplies nil signal list.
- `internal/control/`: `Server` (`New`, `Listen`, `Serve`, `SocketPath`), `Client` (`NewClient`, `Status`, `Hop`, `Healthz`), types `Status`, `HopResult`, `HopResponse`, `ErrorResponse`, errors `ErrNotRunning`, `RateLimitError`, `APIError`; platform transports in `socket_unix.go`/`socket_windows.go`; `ResolveSocketPath` uses config, then `$XDG_RUNTIME_DIR/warpcode.sock` (fallback `/tmp/warpcode-<uid>.sock`) on Unix or `\\.\pipe\warpcode` on Windows. Server `retryAfter` prefers `Controller.RetryAfter(error) time.Duration` when implemented, otherwise estimates cooldown from `MinInterval`/`Stats.LastRotationAt` and falls back to 1h for hourly cap.
- `cmd/warpcode/doctor.go`: `runDoctor` renders `CHECK STATUS DETAIL` via `tabwriter`; config failure reports a failed config row; missing log with usable DB becomes `WARN`; direct egress check has 5s timeout and accepts HTTP 2xx/3xx; returns error if any `FAIL`.
- `internal/warp/manager.go`: frozen `TunnelInfo` and `Manager` interface. `Pool.Current()` returns stable logical ID `<rawID>#<generation>`; `Drain(ctx, id)` sets backend status to draining and waits for fresh healthy instance, returning error on ctx cancellation or unknown ID.
- `internal/warp/pool.go`: backend abstraction allows fake tests; `warpPoolOptions` sets `Min`/`Max` = `PoolSize`, `StateDir`, `ListenBase`, and fixed endpoints; `egressIP`/`normalizeEgress` prefer IPv6 and mask to `/64`, falling back to full IPv4; `Health` uses HTTP client with `Pool.DialContext` to `VerifyURL` (default IPv6-literal trace).
- `internal/warp/dial.go`: `ipResolver` interface (satisfied by `*net.Resolver`), `newTunnelResolver` using `PreferGo` + custom `Dial` to TCP `1.1.1.1:53` through `backend.DialContext`, and `dialIPv6First` implementing split-hostport/literal bypass/AAAA/IPv6-dials/fallback. `Pool.resolver` is injectable for tests.
- `internal/config/config.go`: defaults include `warp.impl=warp-pool`, `pool_size=1`, `verify_egress=true`, `verify_url=https://[2606:4700:4700::1111]/cdn-cgi/trace`, `proxy.listen_addr=127.0.0.1:41987`, `proxy.drain_timeout=30s`, watcher `dedup_window=60s`, rotator `min_interval=10m`, `max_per_hour=6`, `backoff=[2s,8s,32s]`.
- `internal/proxy/server.go`: injected `DialContextFunc`; non-loopback rejection unless allowed; default dialer is direct `net.Dialer` for M1 tests, replaced by `manager.DialContext` in `run.go`; plain HTTP strips hop-by-hop headers and tracks 429 observation as future work; CONNECT tunnels are opaque; shutdown waits then force-closes active tunnels.
- `internal/rotator/rotator.go` + `verify.go`: `New(Options) (*Rotator, error)` validates required manager, `MaxPerHour >= 1`, non-negative `MinInterval`, positive non-empty `Backoff`, and `VerifyURL` when `VerifyEgress` is enabled. `Trigger` acquires a 1-slot channel token, checks `Failed` → cooldown → rolling 1h cap, then runs up to `len(Backoff)` Drain+verify attempts with `Backoff[attempt-1]` sleep between attempts (default 3 attempts, 2s/8s waits). Trace fetch goes through `Manager.DialContext`, parses `ip=`/`warp=`, rejects missing `ip=`, `warp=off`, non-2xx, invalid IP; IPv6 normalized to `/64`, IPv4 kept full. Unverified attempts retry; after exhaustion returns `Result{Verified:false}` with last observed identity, state `Active`, logs `rotation_ip_unchanged` warning. Drain failures count in `Failures` and set `Failed` after exhaustion. Logs: `rotation`, `rotation_verified`/`rotation_ip_unchanged` when verification enabled, `rotation_refused`, `rotation_failed`.
- `Makefile`: `bin/warpcode$(shell go env GOEXE)`; targets `build`, `test` (`go test -race ./...`), `lint` (`golangci-lint run ./...`).

## 5. Technical Context

- Module: `github.com/subarash-ii/warpcode`; Go `1.26` in `go.mod` (required by `warp-pool`; `AGENTS.md` says Go 1.26+).
- Direct dependencies: `github.com/BurntSushi/toml v1.6.0`, `github.com/mzzsfy/warp-pool v0.1.0`, `github.com/nxadm/tail v1.4.11`, `modernc.org/sqlite v1.64.0`, `github.com/spf13/cobra v1.10.2`, `github.com/Microsoft/go-winio v0.6.4` (Windows named-pipe control transport; added for T5.1 and listed in `ARCHITECTURE.md §11`), `github.com/stretchr/testify v1.12.1`. Notable transitive deps: `github.com/skye-z/amz v0.2.3`, quic-go/sing/gvisor stack from warp-pool; modernc sqlite libc deps.
- Layout:
  - `cmd/warpcode/` — CLI (`main.go`, `run.go`, `hop.go`, `status.go`, `exit.go`, `hop_signal_unix.go`, `hop_signal_windows.go`, `doctor.go`, tests including `sighup_unix_test.go`).
  - `internal/config/` — config loader.
  - `internal/logging/` — slog bootstrap.
  - `internal/proxy/` — forward proxy.
  - `internal/warp/` — `Manager` + `warp-pool` implementation, IPv6-first `dial.go` resolver/dialer.
  - `internal/quota/` — frozen signal types.
  - `internal/opencode/` — `LogWatcher`, `DBWatcher`, and `CompositeWatcher`/`Watcher` implemented (M3 complete).
  - `internal/rotator/` — `Controller` + `Rotator` state machine with trace verification/retry implemented and tested.
  - `internal/control/` — HTTP control server/client, `Status`/`Hop` API, Unix socket and Windows named-pipe transports.
- `warp-pool` behavior relevant to this project:
  - Userspace WARP via `amz`; no system WARP/`warp-cli`/TUN required.
  - Defaults: `ListenBase 127.0.0.1:51367`, `StateDir ./warp-state`, `DrainTimeout 10s`; first tunnel registers asynchronously and may take seconds, so early proxy requests can fail with 502.
  - Custom fixed endpoints rotate on each replay; observed accessible endpoints in test environment: `162.159.198.1:500` → IPv4 `104.28.201.202`, `162.159.198.2:500` → IPv4 `104.28.233.202`; other tested Cloudflare endpoints timed out.
  - Replay/deletion of state changes the WARP identity and can change IPv6 `/64` even when shared IPv4 stays the same.
  - State files (`./warp-state/inst-*.json` when run from repo root) contain WARP registration credentials; do not commit or expose them. `.gitignore` currently does not ignore `warp-state/` (hygiene consideration for a future commit).
- Build/test/limit context:
  - `go build ./...`, `go vet ./...`, `gofmt -l .`.
  - `go test -race ./...` requires cgo/gcc; on Windows use a PATH containing MSYS2 `ucrt64\bin` (e.g. `C:\msys64\ucrt64\bin`).
  - `golangci-lint` may not be on default PATH on Windows; invoke the installed binary or add its directory to PATH.
  - `go test ./...` works without gcc when `-race` is unavailable.
- Config precedence: `Flags.Overrides` (dotted keys) → `WARPCODE_*` env → explicit `--config`/`WARPCODE_CONFIG` → `~/.config/warpcode/config.toml` → `Defaults()`. Env/flag list values are comma-separated.

## 6. Important Decisions

- Follow TDD for every task: failing test first, verify RED, minimal implementation, verify GREEN, refactor.
- Follow `PLAN.md` task order strictly; do not mark tasks done without automated tests or documented manual checks for acceptance criteria.
- Do not modify frozen `ARCHITECTURE.md §6` interfaces without a same-commit doc update.
- Proxy outbound dialing is injected; `run.go` wires `manager.DialContext` into the proxy. `warpcode` does not use system WARP or `warp-cli`; it uses the userspace `warp-pool`/`amz` stack to stay rootless and cross-platform, with rotation controlled directly via `Drain`.
- Only `internal/rotator` calls `Manager.Drain`; the daemon signal handler in `cmd/warpcode` now routes manual hop through `Controller.Trigger` (T4.4).
- `warpcode hop` now uses the control socket on all platforms; `SIGHUP` + PID file remains as a Unix scripting compatibility path (T5.3). Windows has no SIGHUP signal list.
- Endpoint list is pinned to two accessible WARP endpoints so replay rotates ingress instead of reusing one NAT path.
- `WARPCODE` logs use structured `slog`; rotation events use `event=rotation` with `reason`, `old_ip`, `new_ip`, `duration_ms`, `verified`; verified rotator runs also log `rotation_verified`, and exhausted unverified runs log `rotation_ip_unchanged` (WARN). Both watcher signals and manual hop use this path.
- Recent plan decision for openhop parity: quota-relevant identity is WARP IPv6 `/64` when available (IPv4 fallback); force IPv6-first for dual-stack destinations; verification must happen through the same pool `DialContext`, reject `warp=off`/missing `ip=`, normalize `/64`, and retry Drain within the existing 3-attempt backoff budget before reporting unverified.
- `doctor` is currently direct-egress only; treat its result as reachability preflight, not WARP egress proof, until `doctor` is wired to the WARP manager/egress identity check.

## 7. Known Issues and Limitations

Confirmed limitations/gaps of current code:

- Automatic watcher-triggered rotation is covered by automated fixture tests; live WSL check exercised verified manual `hop` end-to-end.
- `doctor` checks direct egress with `net/http` without the WARP manager and does not display an egress IP or validate Cloudflare ranges; this is a gap against T2.1 acceptance wording.
- `watcher_healthy` in `/status` reflects whether the composite watcher signal loop is still running (set false when the loop exits); it does not inspect individual log/DB sources.
- On Windows the control transport uses `go-winio` named pipes; on Unix it uses a Unix domain socket. Cross-platform automated tests run on Windows; Unix stale-socket cleanup and the Unix SIGHUP integration test were verified in WSL Debian.
- `warp.impl = "cloudflare-warp"` is validated by config but unsupported by `run` (`not supported yet`).
- `warp-pool` state dir `./warp-state` is not ignored by `.gitignore`; running from the repo can leave credential-bearing JSON files untracked. Never commit them.
- No unit/automated test covers real live WARP egress or OS-level SIGHUP on Windows; manual WSL/Linux smoke tests were performed outside the repo.
- `warpcode run` with a real `opencode` command has not been exercised end-to-end; no proxy `429` quota signal emission yet (watcher-based log/DB quota detection is implemented, but proxy 429 observation remains future work).
- On Windows, `-race` fails without gcc; `hop` via SIGHUP is unsupported by design.

Suspected/observed but not fixed:

- WARP free IPv4 is shared NAT and may remain the same after replay even when endpoints rotate; IPv6 `/64` is the more reliable rotation identity, which is why T4.2/T4.3 were added to the plan.
- Occasional endpoint registration/fallback may make tunnel startup slower than the nominal ~18s drain/re-register cycle; live tests saw both ~18s successes and longer/failed attempts.

## 8. Pending Tasks

Completed:

- M0: T0.1–T0.3.
- M1: T1.1–T1.3.
- M2: T2.1–T2.3.
- `fix(warp): rotate WARP endpoints on tunnel replay` (`9f0f47e`).
- Plan/architecture openhop-parity update (`b910900`).
- **T3.1** Log tail watcher (`internal/quota`, `internal/opencode/watcher_log.go`, tests) — `3dfd28f`.
- **T3.2** DB poll watcher (`internal/opencode/watcher_db.go`, tests).
- **T3.3** Composite watcher (`internal/opencode/watcher.go`, tests) — `6d30704`.
- **T4.1** Rotator state machine (`internal/rotator/rotator.go`, tests) — `048e2a3`.
- **T4.2** IPv6-first egress identity (`internal/warp/dial.go`, `pool.go`, tests; config `verify_url` default update) — `e85f5e1`.
- **T4.3** Verified rotation with retry (`internal/rotator/verify.go`, `verify_test.go`, `rotator.go`, `rotator_test.go`) — `9162ba1`.
- **T4.4** Wire watcher + manual hop through `Controller.Trigger` (`cmd/warpcode/run.go`, `hop.go`, tests) — `e29c500`.
- **T5.1** Control server/client (`internal/control/`, `rotator.RetryAfter`, daemon wiring) — `3819725`.
- **T5.2** Socket-based `hop`/`status` with exit codes 2/3 (`cmd/warpcode/hop.go`, `status.go`, `exit.go`) — `3819725`.
- **T5.3** SIGHUP compatibility, signal registration before PID publication, automated Unix SIGHUP test, live WSL `kill -HUP` check — `2ad0090`.

Not started (in order):

- **M6**: T6.1 failure injection suite, T6.2 docs, T6.3 release automation.

## 9. Next Steps

1. Start **T6.1** with TDD in `internal/rotator/integration_test.go`: end-to-end failure injection cases (drain timeout, unchanged egress identity on all retries, `warp=off` trace leak, DB locked, log rotated while tailing, stale control socket, both watcher sources missing at startup), asserting logs + stats + final state and no leaked goroutines.
2. Run verification after each task:
   - `go test -race ./...` (with MSYS2 gcc PATH on Windows), `go vet ./...`, `gofmt -l .`, `golangci-lint run ./...`, `go build ./...`, and cross-build `GOOS=linux go build ./...`.
   - Commit on `dev`, update `AGENTS.md`/`HANDOFF.md`, and include `HANDOFF.md` in the commit.
3. Continue with M6 (failure injection suite, docs, release automation); live-check in WSL as documented in §10 when needed.

## 10. Additional Technical Notes

- Manual WSL/Linux testing flow used successfully:
  - Cross-build from Windows: `GOOS=linux GOARCH=amd64 go build -o <tmp>/warpcode-linux ./cmd/warpcode`.
  - Run in Linux/WSL from a working directory such as a temp/test dir: `./warpcode run --log-level debug`; wait for `msg="proxy listening"` and first tunnel readiness; proxy is `http://127.0.0.1:41987`.
  - Check egress: `curl -sS -x http://127.0.0.1:41987 https://cloudflare.com/cdn-cgi/trace` (now returns IPv6 `ip=` because of IPv6-first dialing) and `curl -sS -x http://127.0.0.1:41987 https://[2606:4700:4700::1111]/cdn-cgi/trace`.
  - T4.2 live check used WSL Debian: cross-build Linux binary to `C:\Users\testb\AppData\Local\Temp\opencode\warpcode-linux-t42`, copy into `/tmp/wc-t42/warpcode`, run daemon there, poll curl until `warp=on`; cleanup kills daemon and temp `warp-state` is not committed.
  - `./warpcode hop --config config.toml` and `./warpcode status --config config.toml` use the control socket (`control.socket_path` or `$XDG_RUNTIME_DIR/warpcode.sock`). To exercise SIGHUP compatibility, read `${XDG_RUNTIME_DIR:-/tmp}/warpcode.pid` and run `kill -HUP "$(cat .../warpcode.pid)"`; both daemon and CLI must run as the same user in the same Linux/WSL namespace.
  - T5 live check used `/tmp/wc-t5` with `control.socket_path=/tmp/wc-t5/control.sock`, `kill -9` to leave a stale socket, restart to verify rebinding, `hop` then second `hop` → exit 3, stop daemon → `hop` → exit 2.
  - T5.3 live check used `/tmp/wc-t53` with `min_interval = "0s"`: `kill -HUP "$(cat ${XDG_RUNTIME_DIR:-/tmp}/warpcode.pid)"` produced `rotations_total=1`, then `warpcode hop` produced a second verified rotation (`rotations_total=2`). The Unix SIGHUP integration test can be cross-compiled (`GOOS=linux GOARCH=amd64 go test -c -o <tmp>/warpcode-cmd.test ./cmd/warpcode`) and run in WSL (`-test.run '^TestSIGHUPTriggersRotationLikeManualHop$'`).
  - Expected rotation delay: ~18s typical (10s `warp-pool` drain + registration/probe); proxy may return 502 while tunnel is re-registering.
  - `warp-state/inst-0.json` holds registration state; inspect only if necessary and never copy credentials into logs/handoff/commits.
- Existing reusable test helpers are in `internal/proxy/server_test.go`; follow their style for real loopback/HTTP/TLS tests.
- `ARCHITECTURE.md §13` defines reserved log event names (`rotation`, `rotation_refused`, `rotation_failed`, `rotation_verified`, `rotation_ip_unchanged`, `warp_unhealthy`, `quota_signal`); new log events must be added there.
- `ARCHITECTURE.md §11` dependency table is the source for justified dependency versions; avoid adding unlisted deps without updating docs/justification.
