# Changelog

## 1.1.0 — 2026-12-29

- **Queryable task progress.** `run`/`review` now persist progress to a
  per-thread status file (`$MCODEX_STATE_DIR`, else
  `$XDG_STATE_HOME/mcodex`, else `~/.local/state/mcodex`): state
  (running/completed/failed/interrupted), stage, plan x/y, command/file
  counts, recent milestones, pid, timestamps. Writes are atomic and
  refreshed on every milestone and heartbeat tick.
- **New `mcodex status`** subcommand: list recent tasks, or
  `mcodex status <thread-id|prefix|last>` for detail; `--json` for
  machine-readable output. It reads only the status files (never starts
  the app-server), so another process/agent can poll progress mid-flight.
  A `running` task whose process died or stopped reporting is marked
  `stale`.
- Library: `WaitOptions` gains `StatusDir`, `DisableStatus`, `Label`,
  `Cwd`; new `ListStatuses` / `ResolveStatus` / `TaskStatus` /
  `ProgressTracker.Snapshot`. Fully backward compatible.

## 1.0.0 — 2026-12-29

Rewritten in Go; the Python implementation is removed.

### Breaking

- **The Python API (`codex_client.py`) is gone.** There is no longer a
  Python library to import. The Go package lives in `internal/codex`
  (module-internal); the supported surface is the `mcodex` CLI.
- Install is now `go install github.com/miyune1314/codex-client/cmd/mcodex@latest`
  or `go build -o mcodex ./cmd/mcodex` instead of running the `mcodex`
  Python script from a checkout.

### Kept compatible

- CLI name, subcommands (`run`, `review`, `threads`, `thread`, `models`,
  `usage`, `limits`, `config`, `skills`, `mcp`, `diff`, `search-files`),
  flags, stdin `/steer` + `/interrupt` control, progress lines on stderr,
  final answer / `--json` on stdout, `--thread` full-id / unique-prefix /
  `last` resolution, error categories with next-step hints, and
  `MCODEX_VERBOSE=1` raw detail.
- `CODEX_BIN` lookup order and defaults (sandbox `workspace-write`,
  approval `never`, heartbeat 15s).

### Added

- `mcodex version`.
- Single static binary, standard library only, `go vet` + `go test -race`
  offline fake-server tests.

## 0.3.0 — 2026-12-28 (Python, final)

- Milestone progress with elapsed time, plan bar, heartbeat lines.
- Categorised errors (`connection`/`auth`/`timeout`/`protocol`/`server`/
  `unknown`) with next-step hints and `friendly()` output.
- Short-id / `last` thread resolution, richer `threads` listing.
