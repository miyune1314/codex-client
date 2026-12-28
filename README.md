# codex-client (mcodex)

A small, stdlib-only Python client for the official `codex app-server`
JSON-RPC protocol (stdio, newline-delimited JSON) — the same interface the
Codex editor extensions use. It replaces fire-and-wait `codex exec` when you
want to watch a turn as it happens and intervene mid-flight.

Protocol shapes were verified against codex-cli 0.179.0 via
`codex app-server generate-ts`. No third-party dependencies; Python 3.10+.

## What it gives you over `codex exec`

- **Live streaming progress** — every notification (`item/started`,
  `item/agentMessage/delta`, `item/commandExecution/outputDelta`,
  `turn/plan/updated`, `turn/diff/updated`, `thread/tokenUsage/updated`, …)
  as it happens, summarised to one line each by `summarize_event()`.
- **`turn/steer`** — inject guidance into the active turn mid-flight.
- **`turn/interrupt`** — stop a turn cleanly (status `interrupted`).
- **Thread resume/fork/list/read/archive/compact**, `review/start`
  (uncommitted / base branch / commit / custom), **plan mode**
  (`collaborationMode`), `model/list`, `config/read`, `skills/list`,
  `mcpServerStatus/list`, `gitDiffToRemote`, fuzzy file search — typed
  wrappers for the methods worth using, plus generic `request(method, params)`
  for everything else. `TurnResult` carries the final plan, unified diff,
  changed files, and token usage.
- **Server→client requests** (approvals etc.) are answered; the default
  policy is `approvalPolicy=never` with decline-by-default if one still
  arrives. Customise via `on_server_request`.

## Requirements

A `codex` binary with `app-server` support, already configured/logged in
(`~/.codex/config.toml`). The binary is located via, in order:

1. the `CODEX_BIN` environment variable,
2. `~/workspace/tools/codex-cli/bin/codex` or `~/.local/bin/codex` if present,
3. `codex` on `PATH`.

## CLI

```bash
./mcodex review --cwd /path/to/repo            # review uncommitted changes
./mcodex review --base main                    # review vs base branch
./mcodex run --plan "design X"                 # plan mode, no edits
./mcodex threads --cwd /path/to/repo           # list past threads
./mcodex thread fork|archive|compact <id>      # manage a thread
./mcodex models | config | skills | mcp        # introspection
./mcodex diff                                  # unified diff vs remote
./mcodex search-files query                    # fuzzy file search
```

### Run a task and watch progress

Milestone progress goes to stderr (elapsed time, plan progress bar, current
step, a heartbeat line every 15s of silence so long turns never look hung);
the final answer goes to stdout.

```bash
./mcodex run --cwd /path/to/repo --effort xhigh "fix the failing tests"
# [00:00] ● turn started
# [00:04] ☰ plan: run tests · █░░░░░░░░░ 1/4 (25%)
# [00:19] … still working: run tests · last: command: pytest -q
# [01:02] ■ turn completed (6 commands, 2 file changes) · ██████████ 4/4 (100%)
```

`--heartbeat 0` disables heartbeats; `--events /tmp/events.jsonl` also dumps
every raw notification as JSONL; `--json` prints the result as one JSON object.

### Steer or interrupt mid-turn

While a turn runs, stdin lines control it (pipe them in, or type in a
terminal that is not a TTY):

```bash
printf '/steer also update the README\n' | ./mcodex run "implement the feature"
printf '/interrupt\n' | ./mcodex run "long task"   # stops cleanly, status=interrupted
```

### Resume a thread

`--thread` accepts a full id, a unique id prefix, or `last` (most recently
updated). `mcodex threads` shows short ids, update time, status, cwd, title.
After an interrupted/failed turn the CLI prints the exact resume command.

```bash
./mcodex threads --cwd /path/to/repo
./mcodex run --thread last "continue where you left off"
./mcodex run --thread a1b2c3 "follow-up on that thread"
./mcodex thread compact last                   # shrink a long thread's context
```

### Review and plan mode

```bash
./mcodex review --cwd /path/to/repo                    # uncommitted changes
./mcodex review --base main                            # vs a base branch
./mcodex review --instructions "focus on security"     # custom review
./mcodex run --plan "design the migration, no edits"   # plan mode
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

```python
from codex_client import CodexAppServer, CodexError

with CodexAppServer(cwd=repo) as cx:
    tid = cx.thread_start(cwd=repo)["thread"]["id"]
    turn = cx.turn_start(tid, prompt, effort="xhigh")
    # from any thread while waiting:
    #   cx.steer(tid, turn, "...") / cx.interrupt(tid, turn)
    try:
        res = cx.wait_turn(tid, turn, on_progress=print)  # milestones + heartbeat
    except CodexError as e:
        print(e.friendly())          # category + next step; e.category / e.error for detail
        raise
    print(res.status, res.final_text)
    # resume later by short id or most-recent:
    tid = cx.resolve_thread("last", cwd=repo)
```

Defaults: sandbox `workspace-write`, approval `never`. Pass
`sandbox="danger-full-access"` only when a task truly needs it.

## Tests

```bash
python3 test_client.py
```

Offline fake-server protocol test (no model calls): handshake, steer,
interrupt, approval decline, delta aggregation.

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
