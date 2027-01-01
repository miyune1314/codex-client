# Changelog

## Unreleased

- **Non-positive `--concurrency`/`--limit` are usage errors.**
  `mcodex queue --concurrency 0` (or a negative) used to be silently
  clamped to serial execution, and `mcodex threads --limit 0` was
  forwarded to the app-server as-is. Both are now rejected (exit 2)
  before the queue file is opened or the app-server launches, like
  `status --limit` already was.

- **Unexpected arguments are usage errors, not silently dropped.**
  `mcodex review fix the bug` used to discard the words and start a
  default review anyway; `threads`/`diff`/`models`/`usage`/`limits`/
  `config`/`skills`/`mcp` ignored stray positionals, `search-files`
  ignored everything after the first query word, `thread show ID extra`
  ignored `extra`, and `thread name ID` with no NAME cleared the
  thread's name. All are now rejected (exit 2) before the app-server
  launches.

- **Progress bar survives corrupt plan counts.** A status record with
  `planDone` outside `[0, planTotal]` (corrupt or hand-edited) made
  `mcodex status <id>` panic on a negative `strings.Repeat` count. The
  bar and percent now clamp to full/empty while the raw counts stay
  visible.

- **Status retention cleans up side files.** The 50-record cap used to
  delete only the status `.json`, leaving every pruned task's
  `.answer.txt`/`.diff` in the state dir forever (58 orphans on one
  machine). Retention now removes a pruned task's side files with it,
  sweeps pre-existing orphans and crash-leftover `.json.tmp<PID>` files
  older than the stale window, and a failed atomic rename no longer
  leaves its tmp file behind.

- **`mcodex status` rejects silently-ignored arguments.** A second
  task ref, `--finished` without `--prune`, a ref alongside
  `--prune`, and a non-positive `--limit` (previously "no limit")
  are now usage errors (exit 2) instead of being swallowed.

- **Restarting a client works.** `Close` followed by `Start` on the same
  `Client` no longer fails the new session's first `WaitTurn` with a
  stale "app-server exited": each session gets its own notification
  channel, and a dead session's EOF can no longer fail the new
  session's pending requests.

- **Invalid invocations fail fast.** Unknown commands, a bad `--timeout`,
  a missing prompt/query/thread action, and a non-finite `--heartbeat`
  are now rejected with a usage error (exit 2) before the app-server is
  launched, instead of spawning codex first — or, when codex cannot
  launch, being masked as a connection failure.

## 1.4.0 — 2027-01-01

- **Queue progress is persisted and visible.** Queue task state, attempts,
  thread ids, tags, and timestamps are saved atomically beside task status
  files. `mcodex queue --status [--json]` shows active and recent queues,
  task positions, and estimated waits; `mcodex status` summarizes active
  queues, and `status --prune` removes stale queues (`--finished` also
  removes completed queue records). Live queue transitions are printed to
  stderr.
- **Status rows align.** List output now computes column widths and includes
  a header, with stable placeholders when labels or model details are absent.
- Library adds queue state records, load/list, pruning, position estimates,
  and pure queue/status formatters. Version is now 1.4.0.

## 1.3.0 — 2027-01-01

- **Status shows the effective model.** Every task record now carries
  `model`, `effort`, `provider`, and the provider `baseUrl`
  (credentials stripped). `--model`/`--effort` values are recorded;
  when omitted, the defaults are resolved from `~/.codex/config.toml`
  (`model`, `model_reasoning_effort`, `model_provider`,
  `[model_providers.*] base_url`), so `mcodex status` answers "what
  model is this actually running?" List rows append `model/effort`;
  `mcodex status <id>` prints model/effort/provider/base_url lines.
- **Prune stale records.** `mcodex status --prune` deletes stale task
  records (and their saved answer/diff); `--finished` also removes
  completed/failed/interrupted ones.
- Library gains `CodexConfig`/`ReadCodexConfig`/`ParseCodexConfig`/
  `SanitiseBaseURL`, `TaskMeta`/`ResolveTaskMeta`, `PruneStatuses`,
  and `Model`/`Effort` on `WaitOptions`/`TaskStatus`.

## 1.2.0 — 2026-12-29

- **Labels + parallel view.** `run`/`review`/`queue` accept repeatable
  `--label TAG` (comma-separated ok); `mcodex status --label TAG
  --running` filters to matching in-flight tasks, with a running
  count header, so parallel tasks fit on one screen.
- **Task queue.** New `mcodex queue [--concurrency N] FILE`: one prompt
  per line or JSON lines (`prompt`/`cwd`/`tags`/`timeout`), bounded
  concurrency, failed tasks retried once, attempts recorded in status
  and the final summary.
- **Results on disk.** On completion the final answer and diff are
  saved next to the status file (`<thread>.answer.txt`,
  `<thread>.diff`); paths appear in `mcodex status <id>` and on stderr.
- **Timeouts interrupt.** `--timeout` now accepts durations (`90s`,
  `10m`) as well as seconds; on timeout the turn is interrupted and
  reported explicitly (status `interrupted`, `timedOut: true`).
- **CI + releases.** GitHub Actions runs vet + race tests on push/PR;
  `v*` tags build linux/darwin/windows amd64+arm64 binaries and publish
  a Release with checksums.
- Backward compatible CLI/output; library gains `Tags`/`Attempt` on
  `WaitOptions`, `FilterStatuses`, `ParseQueue`, `RunQueue`,
  `ParseTimeoutValue`, and `TimedOut`/`AnswerPath`/`DiffPath` on
  `TurnResult`/`TaskStatus`.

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
