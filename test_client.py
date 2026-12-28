#!/usr/bin/env python3
"""Offline protocol test with a fake app-server (no model calls)."""
import json
import os
import stat
import sys
import tempfile

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from codex_client import CodexAppServer

FAKE = r'''
import json, sys
def send(o): print(json.dumps(o), flush=True)
for line in sys.stdin:
    m = json.loads(line)
    method, rid, p = m.get("method"), m.get("id"), m.get("params") or {}
    if method == "initialize":
        send({"id": rid, "result": {"userAgent": "fake"}})
    elif method == "thread/start":
        send({"method": "thread/started", "params": {"threadId": "t1"}})
        send({"id": rid, "result": {"thread": {"id": "t1"}}})
    elif method == "turn/start":
        send({"id": rid, "result": {"turn": {"id": "turn1", "status": "inProgress"}}})
        send({"method": "item/started", "params": {"threadId": "t1", "turnId": "turn1",
              "item": {"type": "commandExecution", "command": "sleep 9"}}})
        # server->client approval request; client must decline by default
        send({"method": "item/commandExecution/requestApproval", "id": 900,
              "params": {"threadId": "t1", "turnId": "turn1"}})
    elif method == "turn/steer":
        assert p["expectedTurnId"] == "turn1"
        send({"id": rid, "result": {"turnId": "turn1"}})
        send({"method": "item/agentMessage/delta", "params":
              {"threadId": "t1", "turnId": "turn1", "itemId": "i1", "delta": "STEERED_OK"}})
    elif method == "turn/interrupt":
        send({"id": rid, "result": {}})
        send({"method": "turn/completed", "params": {"threadId": "t1",
              "turn": {"id": "turn1", "status": "interrupted", "items": [], "durationMs": 5}}})
    elif method == "thread/list":
        send({"id": rid, "result": {"data": [{"id": "t1"}], "nextCursor": None}})
    elif method == "review/start":
        assert p["target"]["type"] == "baseBranch" and p["target"]["branch"] == "main"
        send({"id": rid, "result": {"turn": {"id": "turnR"}, "reviewThreadId": "t1"}})
        send({"method": "turn/plan/updated", "params": {"threadId": "t1", "turnId": "turnR",
              "plan": [{"step": "look", "status": "completed"}]}})
        send({"method": "turn/diff/updated", "params": {"threadId": "t1", "turnId": "turnR", "diff": "+x\n"}})
        send({"method": "turn/completed", "params": {"threadId": "t1",
              "turn": {"id": "turnR", "status": "completed", "items": [], "durationMs": 1}}})
    elif method in ("model/list","account/usage/read","thread/fork","thread/compact/start"):
        send({"id": rid, "result": {"data": [], "thread": {"id": "t2"}}})
    elif rid is not None and method is None:
        assert m["result"]["decision"] == "decline", m  # approval answer
'''

with tempfile.TemporaryDirectory() as d:
    fake = os.path.join(d, "fake-codex")
    open(fake, "w").write("#!/usr/bin/env python3\n" + FAKE)
    os.chmod(fake, stat.S_IRWXU)
    seen = []
    with CodexAppServer(codex_bin=fake, cwd=d) as cx:
        tid = cx.thread_start(cwd=d)["thread"]["id"]
        turn = cx.turn_start(tid, "do thing")
        cx.steer(tid, turn, "change direction")
        cx.interrupt(tid, turn)
        res = cx.wait_turn(tid, turn, timeout=10,
                           on_event=lambda m, p: seen.append(m))
    assert res.status == "interrupted", res
    assert res.final_text == "STEERED_OK", res
    assert "item/started" in seen and "turn/completed" in seen, seen
    with CodexAppServer(codex_bin=fake, cwd=d) as cx:
        assert cx.thread_list(limit=5)["data"][0]["id"] == "t1"
        assert cx.thread_fork("t1")["thread"]["id"] == "t2"
        cx.thread_compact("t1"); cx.model_list(); cx.account_usage()
        tid = cx.thread_start(cwd=d)["thread"]["id"]
        turn = cx.review_start(tid, base_branch="main")
        res = cx.wait_turn(tid, turn, timeout=10)
        assert res.status == "completed" and res.plan and res.diff == "+x\n", res
print("FAKE_PROTOCOL_TEST_OK", seen)
