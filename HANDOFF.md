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

The next task in strict `PLAN.md` order is **T4.3 Verified rotation with retry** in `internal/rotator/verify.go` (new), `verify_test.go` (new), `rotator.go` (modify), `rotator_test.go` (modify).

Expected outcome for T4.3:

- After each `Drain`, GET `verify_url` through `warp.Manager.DialContext`, parse `ip=`/`warp=`, reject missing `ip=` and explicit `warp=off`, normalize IPv6 to masked `/64` (IPv4 unchanged), populate `Result.OldIP`/`NewIP` with normalized identities and `Result.Verified` iff both non-empty and different.
- If verification returns same/empty/invalid identity, retry the full `Drain` + verify cycle within the existing 3-attempt `rotator.backoff` budget. After three unsuccessful verified attempts, log `ROTATION_IP_UNCHANGED` warning and return `Result{Verified: false}` with last observed identity while state remains `Active`. Drain errors retain retry → `Failed`.
- Configuration fields available for wiring: `warp.verify_egress`, `warp.verify_url`; rotator `Options` will need verify URL/egress toggle and an HTTP client/dialer path through `warp.Manager.DialContext`.

Recently completed:

- **T4.2** `internal/warp/dial.go` + tests, `pool.go`, `pool_test.go`, config default: `Pool.DialContext` now resolves hostnames to AAAA via a tunnel `net.Resolver` (pure Go, `PreferGo`, custom `Dial` that dials TCP `1.1.1.1:53` via `backend.DialContext`), dials resolved IPv6 literals first (trying all returned addresses), and falls back to the original `host:port` on no AAAA/resolver error/all-IPv6-dial failure. Literal IPv4/IPv6 targets bypass resolution. `egressIP`/`Current().IP` prefer IPv6 and normalize to masked `/64` (`netip.Addr.Prefix(64)`), falling back to full IPv4; `Current().IP` normalizes raw backend IP strings too. `warp.verify_url` and `config.Defaults()` now default to `https://[2606:4700:4700::1111]/cdn-cgi/trace`. Live WSL check passed: `curl -x http://127.0.0.1:41987 https://cloudflare.com/cdn-cgi/trace` returned IPv6 `ip=2a09:bac5:592b:52d::84:5a`, `warp=on`.
- **T4.1** `internal/rotator/rotator.go` + tests: frozen `Controller` (`Trigger`, `Stats`), `Result`/`Stats`/`State`/errors per `ARCHITECTURE.md §6.4`; `Options` injects `warp.Manager`, clock, sleep, logger; cooldown (`ErrRateLimited`), rolling hourly cap (`ErrHourlyCap`), drain retry with `2s→8s` waits across 3 attempts, `Failures` per failed drain, terminal `Failed` state with `ErrFailed`; `Stats` published via `atomic.Pointer[Stats]`; `Trigger` serialized via a 1-slot channel token (no mutex); logs `rotation`, `rotation_refused`, `rotation_failed`. `Verified` currently compares non-empty `Current().IP` before/after only; trace-based verification is still T4.3.
- **T3.1** `internal/quota` types and `internal/opencode/watcher_log.go` + tests (commit `3dfd28f`), using `nxadm/tail`. On Windows the log tail uses polling because fsnotify cannot watch a single file path there.
- **T3.2** `internal/opencode/watcher_db.go` + tests: read-only `modernc.org/sqlite` polling of v2 `session_message` / v1 `message` rows matching `provider.free-limit` or JSON `status = 'error' AND code = 'quota'`; `SQLITE_BUSY` skips the poll cycle with a debug log; distinct rows emit once while continuously present and may re-emit after disappearing longer than `dedup_window`.
- **T3.3** `internal/opencode/watcher.go` + tests: frozen `Watcher` interface, `NewWatcher(WatcherOptions)` composing `LogWatcher` and `DBWatcher`; merges both channels, treats missing/unconfigured source as unavailable with one warning and runs on the other, returns a clear `no usable source` error when neither is usable.

Planned openhop-parity requirements in M4 still not implemented:

- **T4.3 Verified rotation with retry** (details above).
- **T4.4 Wire watcher → rotator**: watcher signals and manual `hop`/SIGHUP call `Controller.Trigger` (not `Manager.Drain` directly).

## 3. Current Project State

Verified repository state: branch `dev`. `HANDOFF.md` is tracked and updated/committed as part of completed tasks. Latest task commits: `3dfd28f` (T3.1), T3.2, T3.3, `048e2a3` (T4.1), and T4.2 (current commit).

Implemented and tested:

- `internal/config`: full configuration loading, defaults, precedence, env/flag overrides, validation, unknown TOML key rejection.
- `internal/logging`: structured slog bootstrap with text/JSON handlers and file/stderr sink.
- `internal/quota`: frozen `Reason` constants and `Signal` type per `ARCHITECTURE.md §6.1`.
- `internal/opencode`: `LogWatcher` (tail, line dedup, rotation handling, Windows polling), `DBWatcher` (read-only SQLite polling, v1/v2 message tables, `SQLITE_BUSY` debug skip, per-row dedup), and composite `CompositeWatcher` implementing frozen `Watcher` via `NewWatcher(WatcherOptions)` (merged channel, warn-once on one unavailable source, clear error when neither is usable).
- `internal/proxy`: loopback HTTP forward proxy with plain HTTP via `http.Transport.RoundTrip`, opaque HTTPS via `CONNECT` + `Hijack`, tunnel draining/force-close shutdown.
- `internal/warp`: frozen `warp.Manager` interface (`manager.go`) and `Pool` backed by `mzzsfy/warp-pool` (`pool.go`).
- `internal/rotator`: frozen `Controller` interface and `Rotator` state machine (`rotator.go`) with injectable manager/clock/sleep/logger, cooldown, rolling hourly cap, drain retry backoff, `Failed` state, atomic stats snapshot, and structured rotation logs.
- `cmd/warpcode`: root CLI with `run`, `hop`, `doctor`, `version`; no `status` command yet.
- `warpcode run`: creates `warp.Manager` before listening, injects `manager.DialContext` into proxy, writes atomic PID file, watches Unix `SIGHUP`, calls `handleHop` → `Current()` then `Drain(ctx, info.ID)`, closes manager on shutdown.
- `warpcode hop`: reads PID file (`$XDG_RUNTIME_DIR/warpcode.pid`, fallback `os.TempDir()/warpcode.pid`) and sends `SIGHUP` on Unix; Windows returns `hop via SIGHUP is not supported on Windows`.
- `warpcode doctor`: checks config load, proxy port free, OpenCode log/DB files, and direct egress reachability to `warp.verify_url` (default now IPv6-literal Cloudflare trace).
- Endpoint rotation fix (`9f0f47e`): `warpPoolOptions` passes fixed WARP endpoints `162.159.198.1:500` and `162.159.198.2:500` to `warp-pool`, so replay switches ingress endpoint.

Runtime behavior available now:

- `warpcode run` starts userspace WARP via `warp-pool` (no system `warp-cli`, TUN, or root), listens on `127.0.0.1:41987` by default, and proxies plain HTTP and CONNECT through `warp.Manager.DialContext`.
- `warpcode hop` on Linux/WSL triggers a `Drain`; log line is `event=rotation reason=manual old_ip=... new_ip=... duration_ms=... verified=false`.
- `warp.impl = "cloudflare-warp"` is accepted by config validation but `newWarpManager` returns `not supported yet`; only `warp-pool` works.

Verified checks at latest commit (T4.2):

- `go test -race -count=1 ./...` passed (all packages).
- `go vet ./...` clean.
- `go build ./...` clean.
- `gofmt -l .` clean.
- `golangci-lint run ./...` reports `0 issues`.
- Live WSL check at T4.2: built Linux binary, ran `warpcode run --log-level debug` in `/tmp/wc-t42`, `curl -sS -x http://127.0.0.1:41987 https://cloudflare.com/cdn-cgi/trace` returned `ip=2a09:bac5:592b:52d::84:5a`, `colo=KBP`, `warp=on`, confirming IPv6-first egress through the tunnel.
- Earlier manual WSL/Linux smoke tests: `hop` changed tunnel state and IPv6 `/64`, while IPv4 was shared NAT and sometimes repeated.

Not yet implemented:

- `internal/rotator` is implemented but not yet wired into `warpcode run`; `internal/control` is still a placeholder `doc.go` only; `internal/opencode` watcher stack is complete but not yet wired into `warpcode run`.
- No control socket, `status` command, or automatic quota rotation.
- T4.3 trace-based verification/retry is not coded yet; rotator `Verified` still uses only `Current().IP` comparison.
- `doctor` egress check remains direct (`http.Client` without WARP/proxy); it now targets the IPv6-literal trace URL by default but still does not prove WARP egress or print the observed IP.
- `doctor` egress check is direct (`http.Client` without WARP/proxy); it does not print the observed egress IP or check WARP ranges. This does not yet satisfy the `T2.1` acceptance line about doctor showing a Cloudflare WARP egress IP.

## 4. Completed Work

Commits on `dev` (most recent first):

- T4.2 feat(warp): implement IPv6-first dialing and egress identity (current commit)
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

- Completed: M0 (T0.1–T0.3), M1 (T1.1–T1.3), M2 (T2.1–T2.3), endpoint rotation fix, docs update for openhop parity, T3.1 log tail watcher, T3.2 DB poll watcher, T3.3 composite watcher (M3 complete), T4.1 rotator state machine, T4.2 IPv6-first egress identity.
- Not started: T4.3–T4.4, M5 (T5.1–T5.3), M6 (T6.1–T6.3).

Key implementation details:

- `cmd/warpcode/main.go`: Cobra root with `run`, `hop`, `doctor`, `version`; `main` uses `signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)`; errors propagate to `main`, which prints `warpcode: <err>` and exits 1.
- `cmd/warpcode/run.go`: `newRunCmd` flags `--config`, `--allow-non-loopback`, `--log-level`; `newWarpManager` supports `warp-pool`; `runDaemonWithSignals` is injectable for tests (manager factory and hop signal source), writes PID file after listen, starts signal loop, services proxy, defers manager close and PID cleanup.
- `cmd/warpcode/hop.go`: atomic PID write (temp + rename, mode 0600), PID read/validation, removal only if content matches own PID, `runHopSignalLoop`, `handleHop`. `hop_signal_unix.go` supplies `SIGHUP`; `hop_signal_windows.go` returns `hop via SIGHUP is not supported on Windows`.
- `cmd/warpcode/doctor.go`: `runDoctor` renders `CHECK STATUS DETAIL` via `tabwriter`; config failure reports a failed config row; missing log with usable DB becomes `WARN`; direct egress check has 5s timeout and accepts HTTP 2xx/3xx; returns error if any `FAIL`.
- `internal/warp/manager.go`: frozen `TunnelInfo` and `Manager` interface. `Pool.Current()` returns stable logical ID `<rawID>#<generation>`; `Drain(ctx, id)` sets backend status to draining and waits for fresh healthy instance, returning error on ctx cancellation or unknown ID.
- `internal/warp/pool.go`: backend abstraction allows fake tests; `warpPoolOptions` sets `Min`/`Max` = `PoolSize`, `StateDir`, `ListenBase`, and fixed endpoints; `egressIP`/`normalizeEgress` prefer IPv6 and mask to `/64`, falling back to full IPv4; `Health` uses HTTP client with `Pool.DialContext` to `VerifyURL` (default IPv6-literal trace).
- `internal/warp/dial.go`: `ipResolver` interface (satisfied by `*net.Resolver`), `newTunnelResolver` using `PreferGo` + custom `Dial` to TCP `1.1.1.1:53` through `backend.DialContext`, and `dialIPv6First` implementing split-hostport/literal bypass/AAAA/IPv6-dials/fallback. `Pool.resolver` is injectable for tests.
- `internal/config/config.go`: defaults include `warp.impl=warp-pool`, `pool_size=1`, `verify_egress=true`, `verify_url=https://[2606:4700:4700::1111]/cdn-cgi/trace`, `proxy.listen_addr=127.0.0.1:41987`, `proxy.drain_timeout=30s`, watcher `dedup_window=60s`, rotator `min_interval=10m`, `max_per_hour=6`, `backoff=[2s,8s,32s]`.
- `internal/proxy/server.go`: injected `DialContextFunc`; non-loopback rejection unless allowed; default dialer is direct `net.Dialer` for M1 tests, replaced by `manager.DialContext` in `run.go`; plain HTTP strips hop-by-hop headers and tracks 429 observation as future work; CONNECT tunnels are opaque; shutdown waits then force-closes active tunnels.
- `internal/rotator/rotator.go`: `New(Options) (*Rotator, error)` validates required manager, `MaxPerHour >= 1`, non-negative `MinInterval`, positive non-empty `Backoff`. `Trigger` acquires a 1-slot channel token (serializes concurrent triggers; returns `ctx.Err()` if canceled while waiting), checks `Failed` → cooldown → rolling 1h cap, then retries `Manager.Drain` up to `len(Backoff)` attempts with `Backoff[attempt-1]` sleep after failures 1..n-1 (default: 3 attempts, waits 2s and 8s); third failure sets `Failed`. `Failures` counts each failed Drain attempt; `RotationsTotal`/`RotationsLastHour`/`LastRotationAt` update on successful Drain. `Result.Verified` is currently the §6.4 comparison of non-empty `Current().IP` values; `Result.Duration` uses the injected clock. Logs: `rotation` (reason, old_ip, new_ip, duration_ms, verified), `rotation_refused` (cause `cooldown`/`hourly_cap`/`failed`), `rotation_failed` per failed attempt. If backoff sleep is canceled, state reverts to its previous value and the context error is returned.
- `Makefile`: `bin/warpcode$(shell go env GOEXE)`; targets `build`, `test` (`go test -race ./...`), `lint` (`golangci-lint run ./...`).

## 5. Technical Context

- Module: `github.com/subarash-ii/warpcode`; Go `1.26` in `go.mod` (required by `warp-pool`; `AGENTS.md` says Go 1.26+).
- Direct dependencies: `github.com/BurntSushi/toml v1.6.0`, `github.com/mzzsfy/warp-pool v0.1.0`, `github.com/nxadm/tail v1.4.11`, `modernc.org/sqlite v1.64.0`, `github.com/spf13/cobra v1.10.2`, `github.com/stretchr/testify v1.12.1`. Notable transitive deps: `github.com/skye-z/amz v0.2.3`, quic-go/sing/gvisor stack from warp-pool; modernc sqlite libc deps.
- Layout:
  - `cmd/warpcode/` — CLI (`main.go`, `run.go`, `hop.go`, `hop_signal_unix.go`, `hop_signal_windows.go`, `doctor.go`, tests).
  - `internal/config/` — config loader.
  - `internal/logging/` — slog bootstrap.
  - `internal/proxy/` — forward proxy.
  - `internal/warp/` — `Manager` + `warp-pool` implementation, IPv6-first `dial.go` resolver/dialer.
  - `internal/quota/` — frozen signal types.
  - `internal/opencode/` — `LogWatcher`, `DBWatcher`, and `CompositeWatcher`/`Watcher` implemented (M3 complete).
  - `internal/rotator/` — `Controller` + `Rotator` state machine implemented and tested.
  - `internal/control/` — placeholder only.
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
- Only `internal/rotator` should call `Manager.Drain` long-term; the current T2.3 daemon signal handler in `cmd/warpcode` calls it directly as a temporary M2 mechanism per `PLAN.md` (T4.4 will route manual hop through `Controller.Trigger`).
- `warpcode hop` in M2 is Unix `SIGHUP` + PID file; Windows returns an explicit unsupported error because SIGHUP does not exist there.
- Endpoint list is pinned to two accessible WARP endpoints so replay rotates ingress instead of reusing one NAT path.
- `WARPCODE` logs use structured `slog`; rotation events use `event=rotation` with `reason`, `old_ip`, `new_ip`, `duration_ms`, `verified`; `verified` is currently always `false` in signal-based manual hop because T4.3 verification is not implemented.
- Recent plan decision for openhop parity: quota-relevant identity is WARP IPv6 `/64` when available (IPv4 fallback); force IPv6-first for dual-stack destinations; verification must happen through the same pool `DialContext`, reject `warp=off`/missing `ip=`, normalize `/64`, and retry Drain within the existing 3-attempt backoff budget before reporting unverified.
- `doctor` is currently direct-egress only; treat its result as reachability preflight, not WARP egress proof, until T4.2/T4.3 wiring is done.

## 7. Known Issues and Limitations

Confirmed limitations/gaps of current code:

- Rotator state machine exists but is not yet wired into the daemon; the composite watcher is not yet wired either, so there is no quota-triggered rotation yet.
- `internal/control` is still a placeholder.
- Rotator verification is only the preliminary `Current().IP` before/after comparison; trace-based verification/retry (`verify_url`, `ip=`/`warp=`, `/64` normalization) is not implemented until T4.3.
- Manual `hop` does not verify the new egress identity and does not retry if unchanged; `handleHop` logs `verified=false` unconditionally.
- `doctor` checks direct egress with `net/http` without the WARP manager and does not display an egress IP or validate Cloudflare ranges; this is a gap against T2.1 acceptance wording.
- `status` command and control socket are not implemented (`internal/control` is placeholder).
- `warp.impl = "cloudflare-warp"` is validated by config but unsupported by `run` (`not supported yet`).
- `warp-pool` state dir `./warp-state` is not ignored by `.gitignore`; running from the repo can leave credential-bearing JSON files untracked. Never commit them.
- No unit/automated test covers real live WARP egress or OS-level SIGHUP on Windows; manual WSL/Linux smoke tests were performed outside the repo.
- `warpcode run` with a real `opencode` command has not been exercised end-to-end; no proxy `429` quota signal emission yet (planned M4/quota integration).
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
- **T4.2** IPv6-first egress identity (`internal/warp/dial.go`, `pool.go`, tests; config `verify_url` default update) — current commit.

Not started (in order):

- **T4.3** Verified rotation with retry (`internal/rotator/verify.go`, `verify_test.go`, `rotator.go`, `rotator_test.go`).
- **T4.4** Wire watcher + manual hop through `Controller.Trigger` (`cmd/warpcode/run.go`, `hop.go`).
- **M5**: T5.1 control server, T5.2 socket-based `hop`/`status`, T5.3 SIGHUP compatibility.
- **M6**: T6.1 failure injection suite, T6.2 docs, T6.3 release automation.

## 9. Next Steps

1. Start **T4.3** with TDD in `internal/rotator`:
   - Add `verify.go` with GET `verify_url` through `warp.Manager.DialContext`, parse `ip=`/`warp=`, reject missing `ip=`/`warp=off`, normalize IPv6 to `/64`, IPv4 unchanged. Note `warp.normalizeEgress` is unexported; either export a shared helper or implement normalization in rotator with `net/netip`.
   - Extend `rotator.Options`/logic to carry verify URL/toggle and perform Drain+verify retries within the existing 3-attempt backoff budget; after 3 unverified attempts return `Result{Verified:false}` with last observed identity, state `Active`, and log `ROTATION_IP_UNCHANGED`.
   - Tests cover IPv6 `/64` diff verified, unchanged first two then different third (3 Drains), unchanged all three (`Verified:false`, state `Active`), `warp=off`/missing `ip=` retried, and IPv4-only comparison.
2. Run verification after each task:
   - `go test -race ./...` (with MSYS2 gcc PATH on Windows), `go vet ./...`, `gofmt -l .`, `golangci-lint run ./...`, `go build ./...`.
   - Commit on `dev`, update `AGENTS.md`/`HANDOFF.md`, and include `HANDOFF.md` in the commit.
3. Continue M4 in order T4.3 → T4.4; live-check in WSL as documented in §10 when needed.
4. When implementing T4.2/T4.3, update `warp.TunnelInfo.IP`/`Result` comments/behavior as described in `ARCHITECTURE.md §5.4`, `§5.6`, `§6.2`, `§6.4`, `§8`, `§9`; preserve frozen method signatures.

## 10. Additional Technical Notes

- Manual WSL/Linux testing flow used successfully:
  - Cross-build from Windows: `GOOS=linux GOARCH=amd64 go build -o <tmp>/warpcode-linux ./cmd/warpcode`.
  - Run in Linux/WSL from a working directory such as a temp/test dir: `./warpcode run --log-level debug`; wait for `msg="proxy listening"` and first tunnel readiness; proxy is `http://127.0.0.1:41987`.
  - Check egress: `curl -sS -x http://127.0.0.1:41987 https://cloudflare.com/cdn-cgi/trace` (now returns IPv6 `ip=` because of IPv6-first dialing) and `curl -sS -x http://127.0.0.1:41987 https://[2606:4700:4700::1111]/cdn-cgi/trace`.
  - T4.2 live check used WSL Debian: cross-build Linux binary to `C:\Users\testb\AppData\Local\Temp\opencode\warpcode-linux-t42`, copy into `/tmp/wc-t42/warpcode`, run daemon there, poll curl until `warp=on`; cleanup kills daemon and temp `warp-state` is not committed.
  - `./warpcode hop` sends SIGHUP to PID in `${XDG_RUNTIME_DIR:-/tmp}/warpcode.pid`; both daemon and hop command must run as the same user in the same Linux/WSL namespace.
  - Expected rotation delay: ~18s typical (10s `warp-pool` drain + registration/probe); proxy may return 502 while tunnel is re-registering.
  - `warp-state/inst-0.json` holds registration state; inspect only if necessary and never copy credentials into logs/handoff/commits.
- Existing reusable test helpers are in `internal/proxy/server_test.go`; follow their style for real loopback/HTTP/TLS tests.
- `ARCHITECTURE.md §13` defines reserved log event names (`rotation`, `rotation_refused`, `rotation_failed`, `rotation_verified`, `rotation_ip_unchanged`, `warp_unhealthy`, `quota_signal`); new log events must be added there.
- `ARCHITECTURE.md §11` dependency table is the source for justified dependency versions; avoid adding unlisted deps without updating docs/justification.
