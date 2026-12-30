# Project Handoff

## 1. Project Overview

`warpcode` is a local Go CLI daemon that acts as an HTTP forward proxy for OpenCode. It routes outbound OpenCode traffic through a Cloudflare WARP tunnel and rotates the tunnel when OpenCode's free-tier quota is exhausted.

Core constraints:

- No GUI, no HTTPS MITM, no modification of OpenCode or its files.
- OpenCode log/SQLite observation must be read-only.
- Proxy/control listeners bind to loopback only unless `--allow-non-loopback` is explicitly passed.
- `ARCHITECTURE.md` is the source of truth for component boundaries/interfaces. Interfaces in `§6` are frozen; changing one requires updating `ARCHITECTURE.md` in the same commit.
- `PLAN.md` defines milestone/task order and acceptance criteria.

Main technologies: Go 1.26 module `github.com/subarash-ii/warpcode`, Cobra CLI, standard-library `log/slog`, `BurntSushi/toml`, `stretchr/testify`, `github.com/mzzsfy/warp-pool v0.1.0`, `golangci-lint`, Make.

High-level architecture: OpenCode -> local forward proxy (`internal/proxy`) -> `warp.Manager.DialContext` (`internal/warp`) <- rotator (`internal/rotator`) <- watcher of OpenCode log/DB (`internal/opencode`), plus local control API (`internal/control`) and shared quota signal types (`internal/quota`).

## 2. Current Objective

Next task in strict `PLAN.md` order: **T6.1 Failure injection suite** in `internal/rotator/integration_test.go`.

Scope/acceptance:

- End-to-end tests with a fake `warp.Manager` covering: drain timeout, quota-relevant egress identity unchanged on all retries, `warp=off` trace leak, DB locked, log rotated (file renamed while tailing), control socket stale, and both watcher sources missing at startup.
- All cases assert observable outcomes (logs, stats, final state) and leave no goroutine running after `t.Cleanup`.

`HANDOFF.md` is tracked and should be updated/committed as part of completed tasks.

## 3. Current State

- Branch: `dev`; latest commit: `b6f34e5` (`docs(handoff): sync T5.3 commit hash and current state`).
- Completed: M0-M5 (`T0.1`-`T5.3`). M6 not started.
- Not started, in order: `T6.1` failure injection suite, `T6.2` documentation, `T6.3` release automation.

Implemented and tested:

- `internal/config`: defaults, precedence, env/flag overrides, validation reporting all invalid fields, unknown TOML key rejection.
- `internal/logging`: structured slog bootstrap with text/JSON handlers and file/stderr sink.
- `internal/quota`: `Reason` constants and `Signal` type per `ARCHITECTURE.md §6.1`.
- `internal/opencode`: `LogWatcher` (tail, line dedup, rotation handling, Windows polling), `DBWatcher` (read-only SQLite polling, v1/v2 message tables, `SQLITE_BUSY` debug skip, per-row dedup), `CompositeWatcher` implementing frozen `Watcher` via `NewWatcher(WatcherOptions)` (merged channel, warn-once on one unavailable source, clear error when neither is usable).
- `internal/proxy`: loopback HTTP forward proxy: plain HTTP via `http.Transport.RoundTrip`, opaque HTTPS via `CONNECT` + `Hijack`, tunnel draining/force-close shutdown.
- `internal/warp`: frozen `warp.Manager` interface (`manager.go`) and `Pool` backed by `mzzsfy/warp-pool` (`pool.go`); IPv6-first dialing and `/64`-normalized egress identity (`dial.go`).
- `internal/rotator`: frozen `Controller` interface and `Rotator` state machine (`rotator.go`, `verify.go`): cooldown, rolling hourly cap, drain+verify retry backoff, terminal `Failed` state, atomic stats snapshot, trace-based identity verification, structured rotation logs; `RetryAfter(err)` for HTTP 429 responses.
- `internal/control`: HTTP control server/client over Unix socket (`socket_unix.go`) or Windows named pipe (`socket_windows.go`, `go-winio`). Routes: `GET /status`, `POST /hop`, `GET /healthz`; stale Unix socket cleanup; `Retry-After` on 429. `Client` exposes `Status`, `Hop`, `Healthz` and typed `RateLimitError`/`ErrNotRunning`.
- `cmd/warpcode`: Cobra CLI with `run`, `hop`, `status`, `doctor`, `version`; `exitCode(err)` maps `exitError`: no daemon -> 2, cooldown/hourly cap -> 3, other -> 1.
- `warpcode run`: builds manager, rotator, OpenCode watcher, and control server; injects `manager.DialContext` into proxy; installs SIGHUP -> `Controller.Trigger(manual)` handler before publishing atomic PID file; runs watcher -> `Controller.Trigger` loop and control server; closes manager, watcher, control server, and signal loop on shutdown.
- `warpcode hop` / `status`: load config, talk to control socket; `hop` prints old/new identity and `verified=true|false`; exit codes 2/3 as above.
- `warpcode doctor`: checks config load, proxy port free, OpenCode log/DB files, and direct egress reachability to `warp.verify_url`.

Runtime behavior:

- `warpcode run` starts userspace WARP via `warp-pool` (no system `warp-cli`, TUN, or root), listens on `127.0.0.1:41987` by default, proxies plain HTTP and CONNECT through `warp.Manager.DialContext`.
- Rotation logs `event=rotation reason=... old_ip=... new_ip=... duration_ms=... verified=true` plus `rotation_verified`; exhausted unverified runs log `rotation_ip_unchanged` (WARN).
- `warp.impl = "cloudflare-warp"` is accepted by config validation but unsupported by `run` (`not supported yet`); only `warp-pool` works.

Verified at latest commit (`b6f34e5` / T5.3):

- `go test -race -count=1 ./...`, `go vet ./...`, `go build ./...` (Windows and `GOOS=linux` cross-build), `gofmt -l .` all clean.
- `golangci-lint run ./...`: 0 issues.
- Unix SIGHUP integration test (`TestSIGHUPTriggersRotationLikeManualHop`) passed in WSL Debian with a real `kill -HUP` -> rotation observed through `GET /status`.
- Live WSL checks: `kill -HUP` and `warpcode hop` both trigger the same verified rotation path; stale socket recovery; hop cooldown exit 3; no-daemon exit 2; IPv6-first egress through Cloudflare trace.

Known gap against earlier acceptance wording:

- `doctor` egress check is direct (`http.Client` without WARP/proxy); it does not prove WARP egress, print the observed egress IP, or check WARP ranges.

## 4. Key Implementation Details

- `cmd/warpcode/run.go`: `runDaemonWithSignals` is test-injectable (manager factory, hop signal source). Watcher failure aborts and closes manager; control listen failure aborts and cleans up. Watcher health is an `atomic.Bool`. `newOpenCodeWatcher` auto-detects missing log/DB paths via `opencodeCandidateDirs`/`findOpenCodeFile`.
- `cmd/warpcode/hop.go` / `status.go` / `exit.go`: `hop` maps `control.ErrNotRunning` -> exit 2 and `*control.RateLimitError` -> exit 3 (message includes retry wait); `status` pretty-prints `control.Status` JSON. PID helpers and SIGHUP `runHopSignalLoop`/`handleHop` remain; `hop_signal_unix.go` supplies `SIGHUP`, Windows has nil signal list.
- `internal/control`: `ResolveSocketPath` uses config, then `$XDG_RUNTIME_DIR/warpcode.sock` (Unix fallback `/tmp/warpcode-<uid>.sock`) or `\\.\pipe\warpcode` (Windows). Server `retryAfter` prefers `Controller.RetryAfter(error) time.Duration` when implemented, otherwise estimates from `MinInterval`/`Stats.LastRotationAt`, falling back to 1h.
- `internal/warp/manager.go`: `Pool.Current()` returns stable logical ID `<rawID>#<generation>`; `Drain(ctx, id)` marks backend draining and waits for a fresh healthy instance.
- `internal/warp/pool.go`: `warpPoolOptions` sets `Min`/`Max` = `PoolSize`, `StateDir`, `ListenBase`, and fixed endpoints `162.159.198.1:500` / `162.159.198.2:500`. `egressIP`/`normalizeEgress` prefer IPv6 and mask to `/64`, falling back to full IPv4.
- `internal/warp/dial.go`: `newTunnelResolver` uses pure-Go resolver with custom `Dial` to TCP `1.1.1.1:53` through backend; `dialIPv6First` resolves AAAA, dials IPv6 literals first, falls back to original `host:port` on failure/no AAAA. `Pool.resolver` is injectable for tests.
- `internal/rotator/rotator.go` + `verify.go`: `New` validates required manager, `MaxPerHour >= 1`, non-negative `MinInterval`, non-empty positive `Backoff`, and `VerifyURL` when `VerifyEgress` enabled. `Trigger` checks `Failed` -> cooldown -> rolling 1h cap, then runs up to `len(Backoff)` Drain+verify attempts with waits between attempts (default 3 attempts: 2s/8s waits). Trace fetch goes through `Manager.DialContext`, parses `ip=`/`warp=`, rejects missing `ip=`, `warp=off`, non-2xx, invalid IP. IPv6 normalized to `/64`, IPv4 full. Drain failures count in `Failures`, set `Failed` after exhaustion. Stats published via `atomic.Pointer[Stats]`; `Trigger` serialized by a 1-slot channel token.
- `internal/proxy/server.go`: non-loopback rejection unless allowed; default dialer is direct `net.Dialer` for M1 tests, replaced by `manager.DialContext` in `run.go`; plain HTTP strips hop-by-hop headers; CONNECT tunnels are opaque; shutdown waits then force-closes active tunnels. Proxy 429 observation is not implemented yet.
- `Makefile`: `bin/warpcode$(shell go env GOEXE)`; targets `build`, `test` (`go test -race ./...`), `lint` (`golangci-lint run ./...`).

## 5. Technical Context

- Go `1.26` in `go.mod` (required by `warp-pool`). Direct deps: `BurntSushi/toml v1.6.0`, `mzzsfy/warp-pool v0.1.0`, `nxadm/tail v1.4.11`, `modernc.org/sqlite v1.64.0`, `spf13/cobra v1.10.2`, `Microsoft/go-winio v0.6.4` (Windows named-pipe control transport, listed in `ARCHITECTURE.md §11`), `stretchr/testify v1.12.1`. Notable transitive: `sky-z/amz`, quic-go/sing/gvisor stack from warp-pool, modernc sqlite libc deps.
- Config defaults: `warp.impl=warp-pool`, `pool_size=1`, `verify_egress=true`, `verify_url=https://[2606:4700:4700::1111]/cdn-cgi/trace`, `proxy.listen_addr=127.0.0.1:41987`, `proxy.drain_timeout=30s`, watcher `dedup_window=60s`, rotator `min_interval=10m`, `max_per_hour=6`, `backoff=[2s,8s,32s]`.
- Config precedence: `Flags.Overrides` (dotted keys) -> `WARPCODE_*` env -> explicit `--config`/`WARPCODE_CONFIG` -> `~/.config/warpcode/config.toml` -> `Defaults()`. Env/flag list values are comma-separated.
- `warp-pool` behavior: userspace WARP via `amz` (no system WARP/`warp-cli`/TUN); defaults `ListenBase 127.0.0.1:51367`, `StateDir ./warp-state`, `DrainTimeout 10s`; first tunnel registers asynchronously and may take seconds (early proxy requests may get 502). Custom fixed endpoints rotate on replay; observed: `162.159.198.1:500` -> IPv4 `104.28.201.202`, `162.159.198.2:500` -> IPv4 `104.28.233.202`. Replay/deletion of state changes WARP identity and can change IPv6 `/64` even if shared IPv4 stays the same. State files (`./warp-state/inst-*.json`) contain registration credentials: never commit or expose them; `.gitignore` currently does not ignore `warp-state/`.
- Build/test/limits: `go test -race ./...` needs cgo/gcc; on Windows use a PATH with MSYS2 `ucrt64\bin` (e.g. `C:\msys64\ucrt64\bin`). `golangci-lint` may not be on default PATH on Windows. Plain `go test ./...` works without gcc.
- Local artifacts: `graphify-out/` and `.serena/` are untracked local tooling outputs; do not commit unless intended.

## 6. Important Decisions

- Follow TDD for every task: failing test first, verify RED, minimal implementation, verify GREEN, refactor.
- Follow `PLAN.md` task order strictly; do not mark tasks done without automated tests or documented manual checks for acceptance criteria.
- Do not modify frozen `ARCHITECTURE.md §6` interfaces without a same-commit doc update.
- Proxy outbound dialing is injected; `run.go` wires `manager.DialContext` into proxy. No system WARP/`warp-cli`; use userspace `warp-pool`/`amz`. Only `internal/rotator` calls `Manager.Drain`.
- Manual hop and SIGHUP both route through `Controller.Trigger(quota.ReasonManual)`. `warpcode hop` uses control socket on all platforms; SIGHUP + PID file remains as Unix scripting compatibility. Windows has no SIGHUP signal list.
- Endpoint list pinned to two accessible WARP endpoints so replay rotates ingress instead of reusing one NAT path.
- Quota-relevant identity is WARP IPv6 `/64` when available (IPv4 fallback); force IPv6-first for dual-stack destinations; verification goes through the same pool `DialContext`, rejects `warp=off`/missing `ip=`, normalizes `/64`, and retries Drain within the 3-attempt backoff budget before reporting unverified.
- `doctor` is currently direct-egress only: treat its result as reachability preflight, not WARP egress proof, until wired to the WARP manager/egress identity check.

## 7. Known Issues and Limitations

- Automatic watcher-triggered rotation is covered by automated fixture tests; live WSL checks exercised verified manual `hop`/SIGHUP.
- `doctor` checks direct egress with `net/http` without the WARP manager and does not display an egress IP or validate Cloudflare ranges (gap against T2.1 acceptance wording).
- `watcher_healthy` in `/status` reflects whether the composite watcher signal loop is still running (false when loop exits); it does not inspect individual log/DB sources.
- `warp.impl = "cloudflare-warp"` is config-validated but unsupported by `run` (`not supported yet`).
- `warp-state/` is not gitignored; running from the repo can leave credential-bearing JSON untracked.
- No automated test covers live WARP egress or OS-level SIGHUP on Windows; manual WSL/Linux smoke tests were performed outside the repo.
- `warpcode run` with a real `opencode` command has not been exercised end-to-end; proxy `429` quota signal emission is not implemented (watcher-based log/DB detection is).
- On Windows, `-race` fails without gcc; SIGHUP is unsupported by design.
- WARP free IPv4 is shared NAT and may remain the same after replay even when endpoints rotate; IPv6 `/64` is the more reliable rotation identity (why T4.2/T4.3 exist).
- Endpoint registration/fallback can make tunnel startup slower than the nominal ~18s drain/re-register cycle; live tests saw both ~18s successes and longer/failed attempts.

## 8. Pending Tasks and Next Steps

Completed: M0-M5 (T0.1-T5.3), endpoint rotation fix (`9f0f47e`), openhop-parity plan/architecture update (`b910900`).

Not started (in order):

1. **T6.1 Failure injection suite** — start with TDD in `internal/rotator/integration_test.go` covering the cases listed in `PLAN.md`; assert logs + stats + final state and no leaked goroutines.
2. **T6.2 Documentation** — `README.md`, `docs/troubleshooting.md`, `docs/config.md` per `PLAN.md`; install/quickstart, config reference, troubleshooting table, egress identity explanation, security notes.
3. **T6.3 Release automation** — `.github/workflows/release.yml`, `.goreleaser.yaml`; static binaries `linux/{amd64,arm64}`, `darwin/{amd64,arm64}`, `windows/amd64`, SHA-256 checksums, GitHub release on tag push.

Verification after each task:

```sh
go test -race -count=1 ./...
go vet ./...
gofmt -l .
golangci-lint run ./...
go build ./...
GOOS=linux go build ./...
```

Commit on `dev`, update `HANDOFF.md` (and `AGENTS.md` if status/next-task pointer needs no change), include `HANDOFF.md` in the commit.

## 9. Manual WSL/Linux Testing Notes

- Cross-build from Windows: `GOOS=linux GOARCH=amd64 go build -o <tmp>/warpcode-linux ./cmd/warpcode`.
- Run in a temp/test dir (not repo root, to avoid committing `warp-state/`): `./warpcode run --log-level debug`; wait for `msg="proxy listening"`.
- Check egress through proxy: `curl -sS -x http://127.0.0.1:41987 https://cloudflare.com/cdn-cgi/trace` and `curl -sS -x http://127.0.0.1:41987 https://[2606:4700:4700::1111]/cdn-cgi/trace` (expect IPv6 `ip=`, `warp=on`).
- Hop/status use control socket (`control.socket_path` or `$XDG_RUNTIME_DIR/warpcode.sock`). SIGHUP compatibility: read `${XDG_RUNTIME_DIR:-/tmp}/warpcode.pid`, run `kill -HUP "$(cat .../warpcode.pid)"`; daemon and CLI must run as same user in same Linux/WSL namespace.
- Unix SIGHUP test cross-compile: `GOOS=linux GOARCH=amd64 go test -c -o <tmp>/warpcode-cmd.test ./cmd/warpcode`, then run `-test.run '^TestSIGHUPTriggersRotationLikeManualHop$'` in WSL.
- Expected rotation delay ~18s typical (10s `warp-pool` drain + registration/probe); proxy may return 502 while tunnel re-registers.
- `warp-state/inst-0.json` holds registration state; inspect only if necessary and never copy credentials into logs/handoff/commits.
- Existing reusable test helpers live in `internal/proxy/server_test.go`; follow their style for real loopback/HTTP/TLS tests.
- `ARCHITECTURE.md §13` lists reserved log event names (`rotation`, `rotation_refused`, `rotation_failed`, `rotation_verified`, `rotation_ip_unchanged`, `warp_unhealthy`, `quota_signal`); new events must be added there. `ARCHITECTURE.md §11` is the source for dependency versions.
