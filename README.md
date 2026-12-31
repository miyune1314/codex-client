# codex-client (mcodex)

A small, dependency-free Go client for the official `codex app-server`
JSON-RPC protocol (stdio, newline-delimited JSON) — the same interface the
Codex editor extensions use. It replaces fire-and-wait `codex exec` when you
want to watch a turn as it happens and intervene mid-flight.

Protocol shapes were verified against codex-cli 0.179.0 via
`codex app-server generate-ts`. Standard library only; Go 1.24+.

> This project was originally a Python client; v1.0.0 rewrote it in Go and
> removed the Python implementation. The CLI (`mcodex`) keeps the same
> subcommands, flags, and output format. See [CHANGELOG.md](CHANGELOG.md).

## What it gives you over `codex exec`

- **Live streaming progress** — every notification (`item/started`,
  `item/agentMessage/delta`, `item/commandExecution/outputDelta`,
  `turn/plan/updated`, `turn/diff/updated`, `thread/tokenUsage/updated`, …)
  as it happens, summarised to milestone lines with elapsed time, a plan
  progress bar, and a heartbeat during silence.
- **`turn/steer`** — inject guidance into the active turn mid-flight.
- **`turn/interrupt`** — stop a turn cleanly (status `interrupted`).
- **Thread resume/fork/list/read/archive/compact**, `review/start`
  (uncommitted / base branch / commit / custom), **plan mode**
  (`collaborationMode`), `model/list`, `config/read`, `skills/list`,
  `mcpServerStatus/list`, `gitDiffToRemote`, fuzzy file search — typed
  wrappers for the methods worth using, plus generic `Request(method, params)`
  for everything else. `TurnResult` carries the final plan, unified diff,
  changed files, and token usage.
- **Server→client requests** (approvals etc.) are answered; the default
  policy is `approvalPolicy=never` with decline-by-default if one still
  arrives. Customise via `Options.OnServerRequest`.

## Install

```bash
go install github.com/miyune1314/codex-client/cmd/mcodex@latest
# or from a checkout:
go build -o mcodex ./cmd/mcodex
```

Prebuilt binaries for linux/darwin/windows (amd64 + arm64) are attached
to each [GitHub Release](https://github.com/miyune1314/codex-client/releases)
with `checksums.txt`.

## Requirements

A `codex` binary with `app-server` support, already configured/logged in
(`~/.codex/config.toml`). The binary is located via, in order:

1. the `CODEX_BIN` environment variable,
2. `~/.local/bin/codex` if present,
3. `codex` on `PATH`.

## CLI

```bash
mcodex review --cwd /path/to/repo            # review uncommitted changes
mcodex review --base main                    # review vs base branch
mcodex run --plan "design X"                 # plan mode, no edits
mcodex threads --cwd /path/to/repo           # list past threads
mcodex thread fork|archive|compact <id>      # manage a thread
mcodex models | config | skills | mcp        # introspection
mcodex diff                                  # unified diff vs remote
mcodex search-files query                    # fuzzy file search
mcodex status [--running] [--label TAG] [ID|last]  # progress incl. model/effort
mcodex status --prune [--finished]         # delete stale task and queue records
mcodex queue --status [--json]             # inspect saved queue runs
mcodex version
```

### Run a task and watch progress

Milestone progress goes to stderr (elapsed time, plan progress bar, current
step, a heartbeat line every 15s of silence so long turns never look hung);
the final answer goes to stdout.

```bash
mcodex run --cwd /path/to/repo --effort xhigh "fix the failing tests"
# [00:00] ● turn started
# [00:04] ☰ plan: run tests · █░░░░░░░░░ 1/4 (25%)
# [00:19] … still working: run tests · last: command: pytest -q
# [01:02] ■ turn completed (6 commands, 2 file changes) · ██████████ 4/4 (100%)
```

`--heartbeat 0` disables heartbeats; `--events /tmp/events.jsonl` also dumps
every raw notification as JSONL; `--json` prints the result as one JSON object.

### Check progress from another process

Progress is also persisted to a per-thread status file
(`$MCODEX_STATE_DIR`, else `$XDG_STATE_HOME/mcodex`, else
`~/.local/state/mcodex`), refreshed on every milestone and heartbeat
tick. `mcodex status` reads only those files — it never starts the
app-server — so a supervising process or agent can poll a running task
at any time:

```bash
mcodex status                 # recent tasks: state, elapsed, model, stage
mcodex status last            # detail: stage, counts, milestones
mcodex status a1b2c3 --json   # machine-readable, by short id
# ID             STATE      ELAPSED  LABEL / TAGS  MODEL / EFFORT  STAGE  PROMPT PREVIEW
# a1b2c3d4e5f6  running    03:12    [ci]          gpt-5.2/xhigh   tests  fix the failing tests
```

A task still marked `running` whose process died or stopped reporting
is shown as `stale` instead of pretending to be alive.

Tag tasks with `--label` and filter by them; `--running` shows only
in-flight work, so parallel tasks fit on one screen:

```bash
mcodex run --label ci --label urgent "fix the build"
mcodex status --running --label ci
```

When a turn finishes, the final answer and diff are saved next to the
status file (`<thread>.answer.txt`, `<thread>.diff`); `mcodex status
<id>` prints their paths.

### Queue several tasks

`mcodex queue` runs prompts from a file with bounded concurrency.
Each line is a prompt, or a JSON object with `prompt`/`cwd`/`tags`/
`timeout`. A failed task is retried once; the summary reports attempts.

```bash
cat > tasks.txt <<'EOF'
fix the failing tests
{"prompt": "update the docs", "tags": ["docs"], "timeout": "10m"}
EOF
mcodex queue --concurrency 2 --label batch tasks.txt
mcodex status --running --label batch   # watch them from elsewhere
mcodex queue --status                   # queue/task positions and estimates
mcodex queue --status --json            # machine-readable queue records
```

Each queue run is saved in the state directory beside task status files.
`queue --status` lists active and recent finished runs, including task state,
attempt count, thread id, elapsed or estimated wait, tags, and prompt preview.
Queued rows show their order and estimated completions before starting. A
queue owned by a process that has exited is marked stale. `status --prune`
removes stale queue files; `status --prune --finished` also removes completed
queue records.

If your provider or relay limits you to a single concurrent
connection, use `--concurrency 1` — tasks then run strictly one
after another instead of failing against the limit.

### Timeouts

`--timeout` accepts seconds or a duration (`90s`, `10m`, `1h`). On
timeout mcodex interrupts the turn and reports it explicitly
(`timed out: turn interrupted by --timeout`, status `interrupted`
with `timedOut: true`) instead of just giving up:

```bash
mcodex run --timeout 10m "long refactor"
```

### Steer or interrupt mid-turn

While a turn runs, stdin lines control it (pipe them in, or type in a
terminal that is not a TTY):

```bash
printf '/steer also update the README\n' | mcodex run "implement the feature"
printf '/interrupt\n' | mcodex run "long task"   # stops cleanly, status=interrupted
```

### Resume a thread

`--thread` accepts a full id, a unique id prefix, or `last` (most recently
updated). `mcodex threads` shows short ids, update time, status, cwd, title.
After an interrupted/failed turn the CLI prints the exact resume command.

```bash
mcodex threads --cwd /path/to/repo
mcodex run --thread last "continue where you left off"
mcodex run --thread a1b2c3 "follow-up on that thread"
mcodex thread compact last                   # shrink a long thread's context
```

### Review and plan mode

```bash
mcodex review --cwd /path/to/repo                    # uncommitted changes
mcodex review --base main                            # vs a base branch
mcodex review --instructions "focus on security"     # custom review
mcodex run --plan "design the migration, no edits"   # plan mode
```

### Errors

Failures print a category and a next step instead of a raw dump:

```
error (auth): Unauthorized
next step: Codex is not authenticated for this provider. Re-run its login/setup flow, then retry; ...
```

Categories: `connection`, `auth`, `timeout`, `protocol`, `server`, `unknown`.
Set `MCODEX_VERBOSE=1` to also print the raw error detail.

## Library

The Go package lives in `internal/codex` (importable within this module;
copy it or fork if you need it as a library — the CLI is the product).

```go
cx := codex.New(codex.Options{Cwd: repo})
if _, err := cx.Start(); err != nil { log.Fatal(err) }
defer cx.Close()

resp, _ := cx.ThreadStart(repo, "", false, nil)
tid := resp["thread"].(map[string]any)["id"].(string)
turn, _ := cx.TurnStart(tid, prompt, codex.TurnOptions{Effort: "xhigh"})
// from any goroutine while waiting:
//   cx.Steer(tid, turn, "...") / cx.Interrupt(tid, turn)
res, err := cx.WaitTurn(tid, turn, codex.WaitOptions{
    OnProgress: func(line string) { fmt.Fprintln(os.Stderr, line) },
})
if err != nil {
    var ce *codex.CodexError
    if errors.As(err, &ce) {
        fmt.Fprintln(os.Stderr, ce.Friendly(false)) // category + next step
    }
    log.Fatal(err)
}
fmt.Println(res.Status, res.FinalText)
// resume later by short id or most-recent:
tid, _ = cx.ResolveThread("last", repo)
```

Defaults: sandbox `workspace-write`, approval `never`. Pass
`Sandbox: "danger-full-access"` only when a task truly needs it.

## Tests

```bash
go vet ./...
go test -race ./...
```

Offline fake-server protocol tests (no model calls): handshake, steer,
interrupt, approval decline, delta aggregation, short-id resolution,
progress milestones/heartbeat, error classification.

## Notes

An official experimental Python SDK exists in
[openai/codex](https://github.com/openai/codex) under `sdk/python`. This
thin wrapper avoids vendoring it and adds progress summarising plus
steer/interrupt control; revisit if the SDK stabilises.

## License

MIT + NO CLAUDE License (MITNC-1.0), SPDX `LicenseRef-MITNC-1.0` — MIT-style
terms for everyone except Anthropic, PBC and its affiliates/products
(Claude etc.), who receive no license of any kind. See [LICENSE](LICENSE).
Official text: https://github.com/the-shop/mitnc (versions/MITNC-1.0).
