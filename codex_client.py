"""Persistent client for `codex app-server` (JSON-RPC over stdio, newline-delimited).

Why not `codex exec`: app-server streams every item/notification as it happens,
supports turn/steer (inject guidance mid-turn) and turn/interrupt, thread
resume/fork, review/start, model/list, etc. — exec is fire-and-wait.

Protocol verified against codex-cli 0.179.0 generated TS bindings
(`codex app-server generate-ts`): initialize -> initialized notification ->
thread/start -> turn/start; progress arrives as notifications
(item/started, item/agentMessage/delta, item/commandExecution/outputDelta,
turn/plan/updated, turn/diff/updated, thread/tokenUsage/updated,
turn/completed). Server->client requests (approvals etc.) must be answered.

Stdlib only. Thread-safe request/response correlation; notifications are
fanned out to registered handlers and an internal queue.
"""
from __future__ import annotations

import json
import os
import queue
import shutil
import subprocess
import threading
import time
from dataclasses import dataclass, field
from typing import Any, Callable, Optional

def _default_codex() -> str:
    """CODEX_BIN env, else a known install location, else `codex` on PATH."""
    if os.environ.get("CODEX_BIN"):
        return os.environ["CODEX_BIN"]
    for cand in ("~/workspace/tools/codex-cli/bin/codex", "~/.local/bin/codex"):
        path = os.path.expanduser(cand)
        if os.path.isfile(path) and os.access(path, os.X_OK):
            return path
    return shutil.which("codex") or "codex"


DEFAULT_CODEX = _default_codex()


_ERROR_HINTS = {
    "connection": "Check the codex binary exists and runs (`codex --version`); "
                  "set CODEX_BIN to its path if it is not on PATH.",
    "auth": "Codex is not authenticated for this provider. Re-run its login/setup "
            "flow, then retry; do not paste tokens into prompts or logs.",
    "timeout": "The turn/request did not finish in time. Retry with a larger "
               "timeout, or resume the same thread to continue where it left off.",
    "protocol": "Client and app-server disagree on the protocol. Upgrade codex-cli "
                "and this client together; check `codex app-server generate-ts`.",
    "server": "The app-server/provider returned an error. Retry once; if it persists, "
              "check provider status and the raw error detail.",
    "unknown": "Retry once; if it persists, capture the raw error detail and stderr tail.",
}


def classify_error(method: str, error: Any) -> str:
    """Bucket an error: connection | auth | timeout | protocol | server | unknown."""
    text = json.dumps(error, ensure_ascii=False).lower() if not isinstance(error, str) else error.lower()
    if any(k in text for k in ("timed out", "timeout", "deadline")):
        return "timeout"
    if any(k in text for k in ("401", "403", "unauthorized", "unauthenticated",
                               "invalid api key", "authentication", "login required")):
        return "auth"
    if any(k in text for k in ("app-server exited", "connection refused", "broken pipe",
                               "no such file", "not found: codex", "eof")):
        return "connection"
    if any(k in text for k in ("method not found", "-32601", "-32602", "invalid params",
                               "unknown variant", "missing field", "deserialize")):
        return "protocol"
    if isinstance(error, dict) and error.get("code") is not None:
        return "server"
    if any(k in text for k in ("500", "502", "503", "429", "rate limit", "overloaded")):
        return "server"
    return "unknown"


def _error_message(error: Any) -> str:
    if isinstance(error, dict):
        msg = error.get("message") or error.get("error") or ""
        return str(msg) if msg else json.dumps(error, ensure_ascii=False)[:300]
    return str(error)


class CodexError(RuntimeError):
    """Categorised error: `.category`, `.hint` (next step), `.error` (raw detail)."""

    def __init__(self, method: str, error: Any, category: Optional[str] = None):
        self.method = method
        self.error = error
        self.category = category or classify_error(method, error)
        self.hint = _ERROR_HINTS[self.category]
        super().__init__(f"[{self.category}] {method}: {_error_message(error)}")

    def friendly(self, verbose: bool = False) -> str:
        lines = [f"error ({self.category}): {_error_message(self.error)}",
                 f"next step: {self.hint}"]
        if verbose:
            lines.append(f"raw: method={self.method} error={json.dumps(self.error, ensure_ascii=False, default=str)[:2000]}")
        return "\n".join(lines)


class CodexTimeoutError(CodexError, TimeoutError):
    """Timeout that is both a CodexError (category/hint) and a TimeoutError."""

    def __init__(self, method: str, error: Any):
        CodexError.__init__(self, method, error, category="timeout")


@dataclass
class TurnResult:
    thread_id: str
    turn_id: str
    status: str  # completed | interrupted | failed | ...
    final_text: str = ""
    items: list = field(default_factory=list)
    error: Any = None
    duration_ms: Optional[int] = None
    notifications: int = 0
    plan: list = field(default_factory=list)      # last turn/plan/updated steps
    diff: str = ""                                 # last turn/diff/updated unified diff
    token_usage: dict = field(default_factory=dict)  # last thread/tokenUsage/updated
    @property
    def changed_files(self) -> list:
        files=[]
        for it in self.items:
            if isinstance(it,dict) and it.get("type")=="fileChange":
                files += [c.get("path","") for c in it.get("changes",[])]
        return sorted(set(f for f in files if f))


def _text_input(text: str) -> list:
    return [{"type": "text", "text": text, "text_elements": []}]


class CodexAppServer:
    def __init__(
        self,
        codex_bin: str = DEFAULT_CODEX,
        cwd: Optional[str] = None,
        approval_policy: str = "never",
        sandbox: str = "workspace-write",
        on_notification: Optional[Callable[[str, dict], None]] = None,
        on_server_request: Optional[Callable[[str, dict], Any]] = None,
        env: Optional[dict] = None,
    ):
        self.codex_bin = codex_bin
        self.cwd = cwd
        self.approval_policy = approval_policy
        self.sandbox = sandbox
        self.on_notification = on_notification
        # Return a result dict to answer a server request; raise/None -> decline.
        self.on_server_request = on_server_request
        self.env = env
        self.proc: Optional[subprocess.Popen] = None
        self._next_id = 0
        self._lock = threading.Lock()
        self._pending: dict[Any, tuple[threading.Event, dict]] = {}
        self.notifications: "queue.Queue[tuple[str, dict]]" = queue.Queue()
        self._reader: Optional[threading.Thread] = None
        self._stderr_lines: list[str] = []
        self.initialize_result: Optional[dict] = None

    # -- lifecycle ---------------------------------------------------------
    def start(self) -> dict:
        if self.proc:
            return self.initialize_result or {}
        try:
            self.proc = subprocess.Popen(
                [self.codex_bin, "app-server", "--listen", "stdio://"],
                stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                text=True, bufsize=1, cwd=self.cwd,
                env={**os.environ, **(self.env or {})},
            )
        except OSError as e:
            raise CodexError("app-server/start",
                             f"cannot launch {self.codex_bin!r}: {e}",
                             category="connection") from e
        self._reader = threading.Thread(target=self._read_loop, daemon=True)
        self._reader.start()
        threading.Thread(target=self._drain_stderr, daemon=True).start()
        self.initialize_result = self.request("initialize", {
            "clientInfo": {"name": "miyune-codex-client", "title": "Miyune Codex Client", "version": "0.3.0"},
            "capabilities": {"experimentalApi": True, "requestAttestation": False},
        }, timeout=30)
        self.notify("initialized")
        return self.initialize_result

    def close(self) -> None:
        if self.proc:
            try:
                self.proc.stdin.close()
                self.proc.wait(timeout=5)
            except Exception:
                self.proc.kill()
            self.proc = None

    def __enter__(self):
        self.start()
        return self

    def __exit__(self, *exc):
        self.close()

    # -- transport ---------------------------------------------------------
    def _send(self, obj: dict) -> None:
        line = json.dumps(obj, ensure_ascii=False)
        with self._lock:
            assert self.proc and self.proc.stdin
            self.proc.stdin.write(line + "\n")
            self.proc.stdin.flush()

    def notify(self, method: str, params: Optional[dict] = None) -> None:
        msg: dict[str, Any] = {"method": method}
        if params is not None:
            msg["params"] = params
        self._send(msg)

    def request(self, method: str, params: Optional[dict] = None, timeout: float = 120) -> Any:
        with self._lock:
            self._next_id += 1
            rid = self._next_id
        event = threading.Event()
        slot: dict[str, Any] = {}
        self._pending[rid] = (event, slot)
        msg: dict[str, Any] = {"method": method, "id": rid}
        if params is not None:
            msg["params"] = params
        self._send(msg)
        if not event.wait(timeout):
            self._pending.pop(rid, None)
            raise CodexTimeoutError(method, {"message": f"timed out after {timeout}s",
                                             "stderr": self._stderr_lines[-5:]})
        if "error" in slot:
            raise CodexError(method, slot["error"])
        return slot.get("result")

    def _drain_stderr(self) -> None:
        assert self.proc and self.proc.stderr
        for line in self.proc.stderr:
            self._stderr_lines.append(line.rstrip())
            del self._stderr_lines[:-200]

    def _read_loop(self) -> None:
        assert self.proc and self.proc.stdout
        for line in self.proc.stdout:
            line = line.strip()
            if not line:
                continue
            try:
                msg = json.loads(line)
            except json.JSONDecodeError:
                continue
            if "method" in msg and "id" in msg:
                self._handle_server_request(msg)
            elif "method" in msg:
                method, params = msg["method"], msg.get("params") or {}
                self.notifications.put((method, params))
                if self.on_notification:
                    try:
                        self.on_notification(method, params)
                    except Exception:
                        pass
            elif "id" in msg:
                entry = self._pending.pop(msg["id"], None)
                if entry:
                    event, slot = entry
                    slot.update(msg)
                    event.set()
        # EOF: fail everything pending
        for event, slot in list(self._pending.values()):
            slot["error"] = {"message": "app-server exited", "stderr": self._stderr_lines[-10:]}
            event.set()
        self._pending.clear()
        self.notifications.put(("__eof__", {}))

    def _handle_server_request(self, msg: dict) -> None:
        method, params, rid = msg["method"], msg.get("params") or {}, msg["id"]
        result = None
        if self.on_server_request:
            try:
                result = self.on_server_request(method, params)
            except Exception:
                result = None
        if result is None:
            # Safe defaults: decline approvals, empty answers elsewhere.
            if method in ("item/commandExecution/requestApproval", "item/fileChange/requestApproval",
                          "execCommandApproval", "applyPatchApproval"):
                result = {"decision": "decline"}
            elif method == "item/permissions/requestApproval":
                result = {"permissions": {}, "scope": "turn"}
            elif method == "item/tool/requestUserInput":
                result = {"answers": {}}
            else:
                self._send({"id": rid, "error": {"code": -32601, "message": f"unhandled: {method}"}})
                return
        self._send({"id": rid, "result": result})

    # -- high level --------------------------------------------------------
    def thread_start(self, cwd: Optional[str] = None, model: Optional[str] = None,
                     ephemeral: bool = False, **extra) -> dict:
        params: dict[str, Any] = {
            "cwd": cwd or self.cwd or os.getcwd(),
            "approvalPolicy": self.approval_policy,
            "sandbox": self.sandbox,
            "ephemeral": ephemeral,
        }
        if model:
            params["model"] = model
        params.update(extra)
        return self.request("thread/start", params)

    def thread_resume(self, thread_id: str, **extra) -> dict:
        return self.request("thread/resume", {"threadId": thread_id, **extra})

    def turn_start(self, thread_id: str, prompt: str, effort: Optional[str] = None,
                   model: Optional[str] = None, cwd: Optional[str] = None,
                   plan_mode: bool = False, output_schema: Optional[dict] = None, **extra) -> str:
        params: dict[str, Any] = {"threadId": thread_id, "input": _text_input(prompt)}
        if plan_mode:
            # collaborationMode settings.model is required; resolve from preset/config.
            m = model or self._plan_model()
            if not m:
                raise CodexError("turn/start", "plan_mode needs a model (pass model= or set one in config)")
            params["collaborationMode"] = {"mode": "plan", "settings": {
                "model": m, "reasoning_effort": effort, "developer_instructions": None}}
        if output_schema is not None:
            params["outputSchema"] = output_schema
        if effort:
            params["effort"] = effort
        if model:
            params["model"] = model
        if cwd:
            params["cwd"] = cwd
        params.update(extra)
        resp = self.request("turn/start", params)
        return resp["turn"]["id"]

    def steer(self, thread_id: str, turn_id: str, text: str) -> Any:
        """Inject guidance into the active turn (turn/steer)."""
        return self.request("turn/steer", {
            "threadId": thread_id, "expectedTurnId": turn_id, "input": _text_input(text)})

    def interrupt(self, thread_id: str, turn_id: str) -> Any:
        return self.request("turn/interrupt", {"threadId": thread_id, "turnId": turn_id})

    def _plan_model(self) -> Optional[str]:
        try:
            for preset in (self.collaboration_modes().get("data") or []):
                if preset.get("mode") == "plan" and preset.get("model"):
                    return preset["model"]
        except Exception:
            pass
        try:
            cfg = (self.config_read().get("config") or {})
            return cfg.get("model")
        except Exception:
            return None

    # -- threads / review / introspection (methods Miyune actually uses) --
    def thread_list(self, limit: int = 20, cwd: Optional[str] = None,
                    search: Optional[str] = None, archived: Optional[bool] = None, **extra) -> dict:
        params: dict[str, Any] = {"limit": limit, **extra}
        if cwd: params["cwd"] = cwd
        if search: params["searchTerm"] = search
        if archived is not None: params["archived"] = archived
        return self.request("thread/list", params)
    def thread_read(self, thread_id: str, include_turns: bool = False) -> dict:
        return self.request("thread/read", {"threadId": thread_id, "includeTurns": include_turns})
    def thread_turns(self, thread_id: str, limit: int = 20, **extra) -> dict:
        return self.request("thread/turns/list", {"threadId": thread_id, "limit": limit, **extra})
    def thread_fork(self, thread_id: str, **extra) -> dict:
        return self.request("thread/fork", {"threadId": thread_id, **extra})
    def thread_archive(self, thread_id: str) -> Any:
        return self.request("thread/archive", {"threadId": thread_id})
    def thread_unarchive(self, thread_id: str) -> Any:
        return self.request("thread/unarchive", {"threadId": thread_id})
    def thread_set_name(self, thread_id: str, name: str) -> Any:
        return self.request("thread/name/set", {"threadId": thread_id, "name": name})
    def thread_compact(self, thread_id: str) -> Any:
        """Compact a long thread's context (thread/compact/start)."""
        return self.request("thread/compact/start", {"threadId": thread_id})
    def review_start(self, thread_id: str, target: Optional[dict] = None, *,
                     base_branch: Optional[str] = None, commit: Optional[str] = None,
                     instructions: Optional[str] = None) -> str:
        """Start a code review turn; returns turn id. Default: uncommitted changes."""
        if target is None:
            if base_branch: target = {"type": "baseBranch", "branch": base_branch}
            elif commit: target = {"type": "commit", "sha": commit, "title": None}
            elif instructions: target = {"type": "custom", "instructions": instructions}
            else: target = {"type": "uncommittedChanges"}
        resp = self.request("review/start", {"threadId": thread_id, "target": target})
        return resp["turn"]["id"]
    def run_review(self, cwd: Optional[str] = None, timeout: float = 3600,
                   on_event=None, **target_kw) -> TurnResult:
        """Fresh thread + review, blocking. Review thread is separate so it
        doesn't pollute a working thread's context."""
        tid = self.thread_start(cwd=cwd)["thread"]["id"]
        turn_id = self.review_start(tid, **target_kw)
        return self.wait_turn(tid, turn_id, timeout=timeout, on_event=on_event)
    def model_list(self, include_hidden: bool = False, **extra) -> dict:
        return self.request("model/list", {"includeHidden": include_hidden, **extra})
    def collaboration_modes(self) -> dict:
        return self.request("collaborationMode/list", {})
    def account_rate_limits(self) -> dict:
        return self.request("account/rateLimits/read", {})
    def account_usage(self, thread_id: Optional[str] = None) -> dict:
        return self.request("account/usage/read", {"threadId": thread_id} if thread_id else {})
    def config_read(self, cwd: Optional[str] = None) -> dict:
        return self.request("config/read", {"cwd": cwd} if cwd else {})
    def skills_list(self, cwd: Optional[str] = None) -> dict:
        return self.request("skills/list", {"cwds": [cwd]} if cwd else {})
    def mcp_status(self, **extra) -> dict:
        return self.request("mcpServerStatus/list", extra)
    def git_diff_to_remote(self, cwd: str) -> dict:
        return self.request("gitDiffToRemote", {"cwd": cwd})
    def fuzzy_file_search(self, query: str, roots: list) -> dict:
        return self.request("fuzzyFileSearch", {"query": query, "roots": roots, "cancellationToken": None})

    def resolve_thread(self, ref: str, cwd: Optional[str] = None) -> str:
        """Resolve 'last'/'latest', a full id, or a unique id prefix to a thread id."""
        if ref in ("last", "latest"):
            data = self.thread_list(limit=50, cwd=cwd).get("data") or []
            if not data:
                raise CodexError("thread/resolve", "no threads found to resume",
                                 category="unknown")
            return max(data, key=lambda t: t.get("updatedAt") or 0)["id"]
        data = self.thread_list(limit=100, cwd=cwd).get("data") or []
        ids = [t["id"] for t in data if t.get("id")]
        if ref in ids:
            return ref
        matches = [i for i in ids if i.startswith(ref)]
        if len(matches) == 1:
            return matches[0]
        if len(matches) > 1:
            raise CodexError("thread/resolve",
                             f"ambiguous thread prefix {ref!r}: {', '.join(matches[:5])}",
                             category="unknown")
        return ref  # unknown to list (maybe archived/other cwd): let server decide

    def thread_resume_latest(self, cwd: Optional[str] = None, **extra) -> dict:
        """Resume the most recently updated thread (optionally in `cwd`)."""
        return self.thread_resume(self.resolve_thread("last", cwd=cwd), **extra)

    def run_turn(self, thread_id: str, prompt: str, effort: Optional[str] = None,
                 model: Optional[str] = None, cwd: Optional[str] = None,
                 timeout: float = 3600, plan_mode: bool = False,
                 output_schema: Optional[dict] = None,
                 on_event: Optional[Callable[[str, dict], None]] = None,
                 control: Optional[Callable[[str, "CodexAppServer", str, str], None]] = None,
                 on_progress: Optional[Callable[[str], None]] = None,
                 heartbeat_interval: float = 15,
                 ) -> TurnResult:
        """Start a turn and block until turn/completed, streaming events.

        on_event(method, params) fires for every notification of this turn —
        this is the live progress feed. `control` is called with each event
        too and may call steer()/interrupt() (from another thread is also fine).
        """
        turn_id = self.turn_start(thread_id, prompt, effort=effort, model=model, cwd=cwd, plan_mode=plan_mode, output_schema=output_schema)
        return self.wait_turn(thread_id, turn_id, timeout=timeout, on_event=on_event,
                              on_progress=on_progress, heartbeat_interval=heartbeat_interval)

    def wait_turn(self, thread_id: str, turn_id: str, timeout: float = 3600,
                  on_event: Optional[Callable[[str, dict], None]] = None,
                  on_progress: Optional[Callable[[str], None]] = None,
                  heartbeat_interval: float = 15) -> TurnResult:
        """Block until turn/completed.

        on_progress(line) receives milestone lines (stage, elapsed, plan
        progress) plus a heartbeat line every `heartbeat_interval` seconds of
        silence (0 disables), so long turns never look hung.
        """
        deadline = time.time() + timeout
        tracker = ProgressTracker() if on_progress else None
        agent_text: list[str] = []
        items: list = []
        count = 0
        plan: list = []
        diff = ""
        token_usage: dict = {}
        while True:
            remaining = deadline - time.time()
            if remaining <= 0:
                raise CodexTimeoutError("turn/wait", {
                    "message": f"turn {turn_id} not completed in {timeout}s; "
                               f"resume thread {thread_id} to continue"})
            wait_slice = min(remaining, heartbeat_interval) if heartbeat_interval else min(remaining, 5)
            try:
                method, params = self.notifications.get(timeout=max(wait_slice, 0.05))
            except queue.Empty:
                if tracker and on_progress:
                    line = tracker.heartbeat()
                    if line:
                        on_progress(line)
                continue
            if method == "__eof__":
                raise CodexError("turn/wait", {"message": "app-server exited", "stderr": self._stderr_lines[-10:]})
            # Only this thread's events; others stay observable via on_notification.
            if params.get("threadId") not in (None, thread_id):
                continue
            count += 1
            if on_event:
                on_event(method, params)
            if tracker and on_progress:
                line = tracker.feed(method, params)
                if line:
                    on_progress(line)
            if method == "turn/plan/updated":
                plan = params.get("plan") or plan
            elif method == "turn/diff/updated":
                diff = params.get("diff") or diff
            elif method == "thread/tokenUsage/updated":
                token_usage = params.get("tokenUsage") or token_usage
            elif method == "item/agentMessage/delta" and params.get("turnId") == turn_id:
                agent_text.append(params.get("delta", ""))
            elif method == "item/completed":
                item = params.get("item") or {}
                items.append(item)
                if item.get("type") == "agentMessage" and item.get("text"):
                    # Completed item carries full text; prefer it over deltas.
                    agent_text = [item["text"]]
            elif method == "turn/completed":
                turn = params.get("turn") or {}
                if turn.get("id") != turn_id:
                    continue
                return TurnResult(
                    thread_id=thread_id, turn_id=turn_id,
                    status=turn.get("status", "unknown"),
                    final_text="".join(agent_text).strip(),
                    items=turn.get("items") or items,
                    error=turn.get("error"),
                    duration_ms=turn.get("durationMs"),
                    notifications=count, plan=plan, diff=diff, token_usage=token_usage,
                )


def summarize_event(method: str, params: dict) -> Optional[str]:
    """One-line human progress for a notification (None = too noisy)."""
    if method == "item/started":
        item = params.get("item") or {}
        t = item.get("type", "?")
        if t == "commandExecution":
            return f"▶ command: {str(item.get('command',''))[:160]}"
        if t == "fileChange":
            paths = [c.get("path", "") for c in item.get("changes", [])]
            return f"▶ fileChange: {', '.join(paths)[:160]}"
        if t in ("agentMessage", "reasoning", "userMessage"):
            return None
        return f"▶ {t}"
    if method == "item/completed":
        item = params.get("item") or {}
        t = item.get("type", "?")
        if t == "commandExecution":
            return f"✔ command exit={item.get('exitCode')} {str(item.get('command',''))[:120]}"
        if t in ("agentMessage", "reasoning", "userMessage"):
            return None
        return f"✔ {t}"
    if method == "turn/plan/updated":
        steps = params.get("plan") or []
        done = sum(1 for s in steps if s.get("status") == "completed")
        cur = next((s.get("step","") for s in steps if s.get("status") == "inProgress"), "")
        return f"☰ plan {done}/{len(steps)}" + (f" · {cur[:100]}" if cur else "")
    if method == "turn/diff/updated":
        diff = params.get("diff") or ""
        return f"± diff {len(diff.splitlines())} lines"
    if method == "thread/tokenUsage/updated":
        usage = (params.get("tokenUsage") or {}).get("total") or {}
        if usage:
            return f"◔ tokens in={usage.get('inputTokens')} out={usage.get('outputTokens')}"
        return None
    if method in ("turn/started", "thread/started"):
        return f"● {method}"
    if method == "error":
        return f"✖ error: {json.dumps(params)[:200]}"
    return None


def format_elapsed(seconds: float) -> str:
    s = max(0, int(seconds))
    return f"{s // 60:02d}:{s % 60:02d}" if s < 3600 else f"{s // 3600}:{(s % 3600) // 60:02d}:{s % 60:02d}"


def progress_bar(done: int, total: int, width: int = 10) -> str:
    if total <= 0:
        return ""
    filled = round(width * done / total)
    return "█" * filled + "░" * (width - filled) + f" {done}/{total} ({round(100 * done / total)}%)"


class ProgressTracker:
    """Milestone progress lines: [elapsed] stage · plan bar · last activity.

    feed(method, params) -> line or None (noisy events suppressed);
    heartbeat() -> line when nothing has been reported for a while.
    Lines are plain text, easy to relay as a progress update.
    """

    def __init__(self, heartbeat_interval: float = 15, clock: Callable[[], float] = time.monotonic):
        self.heartbeat_interval = heartbeat_interval
        self._clock = clock
        self.started = clock()
        self.last_report = self.started
        self.stage = "starting"
        self.last_activity = ""
        self.plan_done = 0
        self.plan_total = 0
        self.commands = 0
        self.files = 0

    def _line(self, what: str) -> str:
        self.last_report = self._clock()
        parts = [f"[{format_elapsed(self._clock() - self.started)}] {what}"]
        if self.plan_total:
            parts.append(progress_bar(self.plan_done, self.plan_total))
        return " · ".join(parts)

    def feed(self, method: str, params: dict) -> Optional[str]:
        if method == "turn/started":
            self.stage = "running"
            return self._line("● turn started")
        if method == "turn/plan/updated":
            steps = params.get("plan") or []
            self.plan_total = len(steps)
            self.plan_done = sum(1 for s in steps if s.get("status") == "completed")
            cur = next((s.get("step", "") for s in steps if s.get("status") == "inProgress"), "")
            self.stage = cur or self.stage
            self.last_activity = cur
            return self._line(f"☰ plan" + (f": {cur[:100]}" if cur else ""))
        if method == "item/started":
            item = params.get("item") or {}
            t = item.get("type", "")
            if t == "commandExecution":
                self.commands += 1
                self.last_activity = f"command: {str(item.get('command', ''))[:100]}"
                return self._line(f"▶ {self.last_activity}")
            if t == "fileChange":
                paths = [c.get("path", "") for c in item.get("changes", [])]
                self.files += len(paths)
                self.last_activity = f"editing {', '.join(paths)[:100]}"
                return self._line(f"▶ {self.last_activity}")
            if t == "agentMessage":
                self.stage = "writing reply"
            return None
        if method == "item/completed":
            item = params.get("item") or {}
            if item.get("type") == "commandExecution":
                self.last_activity = f"command exit={item.get('exitCode')}"
                return self._line(f"✔ {self.last_activity} ({self.commands} commands so far)")
            return None
        if method == "turn/diff/updated":
            n = len((params.get("diff") or "").splitlines())
            self.last_activity = f"diff {n} lines"
            return self._line(f"± {self.last_activity}")
        if method == "turn/completed":
            turn = params.get("turn") or {}
            return self._line(f"■ turn {turn.get('status', 'completed')} "
                              f"({self.commands} commands, {self.files} file changes)")
        if method == "error":
            return self._line(f"✖ error: {_error_message(params.get('error') or params)[:160]}")
        return None

    def heartbeat(self) -> Optional[str]:
        now = self._clock()
        if not self.heartbeat_interval or now - self.last_report < self.heartbeat_interval:
            return None
        what = f"… still working: {self.stage}"
        if self.last_activity:
            what += f" · last: {self.last_activity[:100]}"
        return self._line(what)


def format_thread_row(thread: dict, now: Optional[float] = None) -> str:
    """One-line thread summary: short id, updated, status, cwd, title."""
    import datetime as _dt
    tid = str(thread.get("id", ""))
    updated = thread.get("updatedAt") or thread.get("createdAt") or 0
    when = _dt.datetime.fromtimestamp(updated).strftime("%m-%d %H:%M") if updated else "    --:--"
    status = "archived" if thread.get("archived") else str(
        (thread.get("status") or {}).get("type") if isinstance(thread.get("status"), dict)
        else thread.get("status") or "active")
    title = (thread.get("name") or thread.get("preview") or "").replace("\n", " ")[:80]
    return f"{tid[:13]}  {when}  {status:<9} {thread.get('cwd', '')}  {title}".rstrip()
