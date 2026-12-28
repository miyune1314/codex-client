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


class CodexError(RuntimeError):
    def __init__(self, method: str, error: Any):
        super().__init__(f"{method}: {error}")
        self.method = method
        self.error = error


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
        self.proc = subprocess.Popen(
            [self.codex_bin, "app-server", "--listen", "stdio://"],
            stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
            text=True, bufsize=1, cwd=self.cwd,
            env={**os.environ, **(self.env or {})},
        )
        self._reader = threading.Thread(target=self._read_loop, daemon=True)
        self._reader.start()
        threading.Thread(target=self._drain_stderr, daemon=True).start()
        self.initialize_result = self.request("initialize", {
            "clientInfo": {"name": "miyune-codex-client", "title": "Miyune Codex Client", "version": "0.1.0"},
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
            raise TimeoutError(f"{method} timed out after {timeout}s; stderr tail: {self._stderr_lines[-5:]}")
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
                   model: Optional[str] = None, cwd: Optional[str] = None, **extra) -> str:
        params: dict[str, Any] = {"threadId": thread_id, "input": _text_input(prompt)}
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

    def run_turn(self, thread_id: str, prompt: str, effort: Optional[str] = None,
                 model: Optional[str] = None, cwd: Optional[str] = None,
                 timeout: float = 3600,
                 on_event: Optional[Callable[[str, dict], None]] = None,
                 control: Optional[Callable[[str, "CodexAppServer", str, str], None]] = None,
                 ) -> TurnResult:
        """Start a turn and block until turn/completed, streaming events.

        on_event(method, params) fires for every notification of this turn —
        this is the live progress feed. `control` is called with each event
        too and may call steer()/interrupt() (from another thread is also fine).
        """
        turn_id = self.turn_start(thread_id, prompt, effort=effort, model=model, cwd=cwd)
        return self.wait_turn(thread_id, turn_id, timeout=timeout, on_event=on_event)

    def wait_turn(self, thread_id: str, turn_id: str, timeout: float = 3600,
                  on_event: Optional[Callable[[str, dict], None]] = None) -> TurnResult:
        deadline = time.time() + timeout
        agent_text: list[str] = []
        items: list = []
        count = 0
        while True:
            remaining = deadline - time.time()
            if remaining <= 0:
                raise TimeoutError(f"turn {turn_id} not completed in {timeout}s")
            try:
                method, params = self.notifications.get(timeout=min(remaining, 5))
            except queue.Empty:
                continue
            if method == "__eof__":
                raise CodexError("turn/wait", {"message": "app-server exited", "stderr": self._stderr_lines[-10:]})
            # Only this thread's events; others stay observable via on_notification.
            if params.get("threadId") not in (None, thread_id):
                continue
            count += 1
            if on_event:
                on_event(method, params)
            if method == "item/agentMessage/delta" and params.get("turnId") == turn_id:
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
                    notifications=count,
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
        return f"☰ plan {done}/{len(steps)}"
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
