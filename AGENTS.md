# AGENTS.md

Guidance for AI agents working in this repository.

## Project

`warpcode` is a local Go CLI daemon that acts as an HTTP forward proxy for OpenCode, routes outbound traffic through Cloudflare WARP, and rotates the tunnel when OpenCode's free-tier quota is exhausted. No GUI, no MITM, no modification of OpenCode or its files.

## Sources of truth

- `ARCHITECTURE.md` — component boundaries, interface contracts (§6), configuration (§8), failure handling (§9). **Must not deviate from §6 without updating the document in the same commit.**
- `PLAN.md` — milestones M0–M6 and tasks in strict order. Do not mark a task done without an automated test or documented manual check satisfying its acceptance criteria.
- `HANDOFF.md` — current objective, verified state, live-check notes, and next steps. Read it before starting a task.

Current status and next task: see `HANDOFF.md`.

## Efficient exploration

- Start from the relevant package or a symbol search; do not dump or read the whole repository for a localized task.
- Prefer `rg` for text search and targeted file reads over broad directory listings.
- Use Serena for symbol navigation/references when available; use Graphify when `graphify-out/graph.json` exists (`graphify query`, `def`, `callers`, `outline`). Do not invoke them when a simple search suffices.
- Reuse findings from the current session; avoid rereading unchanged files or repeating searches that already gave enough context.
- Exclude generated/local artifacts (`bin/`, `graphify-out/`, `.serena/`) unless the task concerns them.
- Keep command output filtered and investigation summaries concise; do not paste large file contents into reports.
- Make minimal, localized changes; inspect callers and shared contracts before modifying interfaces.
- Never trade correctness, invariants, or test coverage for token savings.

## Layout

```text
cmd/warpcode/          CLI entrypoint (Cobra; run, hop, status, doctor, version)
internal/config/       configuration loader
internal/logging/      slog bootstrap
internal/proxy/        loopback HTTP forward proxy (plain HTTP + CONNECT)
internal/warp/         warp.Manager interface + tunnel pool implementation
internal/opencode/     watcher for OpenCode log and SQLite DB
internal/rotator/      rotation state machine and safety rails
internal/control/      local control API (Unix socket / named pipe)
internal/quota/        shared quota signal types
```

`docs/` and `.github/workflows/` are planned for M6.

## Commands

```sh
go build ./...
go test ./...            # use -race where cgo/gcc is available (required by DoD)
go vet ./...
make build               # bin/warpcode
make test                # go test -race ./...
make lint                # golangci-lint run ./...
```

On Windows without gcc, `-race` and `make test` fail; plain `go test ./...` works.

## Non-negotiable invariants

- **Loopback only.** The proxy and control listeners bind to loopback addresses; non-loopback requires explicit `--allow-non-loopback`.
- **Read-only observation.** Never write to `opencode.log` or `opencode.db`.
- **No MITM.** Never decrypt TLS; `CONNECT` tunnels are opaque.
- **Single owner.** Only `internal/rotator` calls `warp.Manager` lifecycle methods (`Drain`); proxy only calls `DialContext`/`Current`.
- **Concurrency.** No shared mutable state except via channels and `atomic.Pointer[Stats]`. Every goroutine takes a `context.Context` and exits promptly on cancellation; use tickers, not `time.Sleep`, in shutdown paths.
- **Safety rails.** Respect cooldown (`min_interval`), hourly cap (`max_per_hour`), and backoff (`2s → 8s → 32s`, max 3 attempts, then `Failed`) from `ARCHITECTURE.md §5.6`.
- **Interfaces are frozen.** Types and interfaces in `ARCHITECTURE.md §6` are contracts; changing one requires editing that section in the same commit.

## Conventions

- Go 1.26+ (required by `warp-pool`); standard library `log/slog` for logging; `modernc.org/sqlite` (no cgo); `stretchr/testify` for tests; `cobra` for CLI; `BurntSushi/toml` for config.
- Respect pinned dependencies in `ARCHITECTURE.md §11`; new dependencies should be justified.
- Exported symbols have godoc comments. Config validation reports all invalid fields at once and rejects unknown TOML keys.
- Config precedence: `Flags.Overrides` (dotted keys) → `WARPCODE_*` env → `~/.config/warpcode/config.toml` (or `Flags.ConfigPath`/`WARPCODE_CONFIG`) → `Defaults()`. Env/flag list values are comma-separated.
- No new `TODO`/`FIXME` without a linked issue.
- New log events must be listed in `ARCHITECTURE.md §13`; every rotation logs one structured `event=rotation` line with `reason`, `old_ip`, `new_ip`, `duration_ms`, `verified`.
- Tests must clean up goroutines via `t.Cleanup`.
- Keep changes consistent with the existing package layout and naming.

## Definition of Done

1. `go build ./...` succeeds and tests pass with `-race` (where supported).
2. Unit tests cover each acceptance criterion of the task.
3. `golangci-lint run` is clean.
4. Exported symbols documented; no undocumented TODOs.
5. If an interface from `ARCHITECTURE.md §6` changed, the doc was updated in the same commit.
