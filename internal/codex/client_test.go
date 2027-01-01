package codex

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Offline fake app-server (no model calls), ported from test_client.py.
const fakeServer = `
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
        send({"id": rid, "result": {"data": [
            {"id": "t1aaaaaa", "updatedAt": 100, "cwd": "/repo", "name": "first"},
            {"id": "t19bbbbb", "updatedAt": 200, "cwd": "/repo", "preview": "newer"},
            {"id": "abc12345", "updatedAt": 150, "cwd": "/other", "archived": True},
        ], "nextCursor": None}})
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
        assert m["result"]["decision"] == "decline", m
`

func fakeClient(t *testing.T) *Client {
	t.Helper()
	// Keep status files out of the real state dir during tests.
	t.Setenv("MCODEX_STATE_DIR", t.TempDir())
	dir := t.TempDir()
	fake := filepath.Join(dir, "fake-codex")
	if err := os.WriteFile(fake, []byte("#!/usr/bin/env python3\n"+fakeServer), 0o700); err != nil {
		t.Fatal(err)
	}
	cx := New(Options{CodexBin: fake, Cwd: dir})
	if _, err := cx.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cx.Close)
	return cx
}

func TestFakeProtocolSteerInterrupt(t *testing.T) {
	cx := fakeClient(t)
	resp, err := cx.ThreadStart("", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	tid := threadIDOf(resp)
	turn, err := cx.TurnStart(tid, "do thing", TurnOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cx.Steer(tid, turn, "change direction"); err != nil {
		t.Fatal(err)
	}
	if _, err := cx.Interrupt(tid, turn); err != nil {
		t.Fatal(err)
	}
	var seen []string
	res, err := cx.WaitTurn(tid, turn, WaitOptions{
		Timeout: 10 * time.Second,
		OnEvent: func(m string, p map[string]any) { seen = append(seen, m) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != "interrupted" || res.FinalText != "STEERED_OK" {
		t.Fatalf("unexpected result: %+v", res)
	}
	joined := strings.Join(seen, ",")
	if !strings.Contains(joined, "item/started") || !strings.Contains(joined, "turn/completed") {
		t.Fatalf("missing events: %v", seen)
	}
}

// Close leaves the old session's __eof__ queued; a restarted client must
// not let that stale marker kill the new session's first WaitTurn.
func TestClientRestartAfterClose(t *testing.T) {
	cx := fakeClient(t)
	cx.Close()
	deadline := time.Now().Add(5 * time.Second)
	for len(cx.notifs) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if len(cx.notifs) == 0 {
		t.Fatal("expected queued __eof__ from closed session")
	}
	if _, err := cx.Start(); err != nil {
		t.Fatal(err)
	}
	resp, err := cx.ThreadStart("", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	tid := threadIDOf(resp)
	turn, err := cx.ReviewStart(tid, ReviewTarget{BaseBranch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := cx.WaitTurn(tid, turn, WaitOptions{Timeout: 10 * time.Second})
	if err != nil {
		t.Fatalf("WaitTurn after restart: %v", err)
	}
	if res.Status != "completed" {
		t.Fatalf("unexpected result after restart: %+v", res)
	}
}

func TestResolveThreadAndReview(t *testing.T) {
	cx := fakeClient(t)
	list, err := cx.ThreadList(5, "", "", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	data := getList(list, "data")
	if getStr(data[0].(map[string]any), "id") != "t1aaaaaa" {
		t.Fatalf("unexpected list: %v", data)
	}
	for ref, want := range map[string]string{
		"abc": "abc12345", "last": "t19bbbbb", "t1aaaaaa": "t1aaaaaa",
	} {
		got, err := cx.ResolveThread(ref, "")
		if err != nil || got != want {
			t.Fatalf("ResolveThread(%q) = %q, %v; want %q", ref, got, err, want)
		}
	}
	if _, err := cx.ResolveThread("t1", ""); err == nil ||
		!strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("prefix t1 should be ambiguous, got %v", err)
	}
	fork, err := cx.ThreadFork("t1", nil)
	if err != nil || threadIDOf(fork) != "t2" {
		t.Fatalf("fork: %v %v", fork, err)
	}
	if _, err := cx.ThreadCompact("t1"); err != nil {
		t.Fatal(err)
	}
	if _, err := cx.ModelList(false, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := cx.AccountUsage(""); err != nil {
		t.Fatal(err)
	}
	resp, err := cx.ThreadStart("", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	tid := threadIDOf(resp)
	turn, err := cx.ReviewStart(tid, ReviewTarget{BaseBranch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := cx.WaitTurn(tid, turn, WaitOptions{Timeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != "completed" || len(res.Plan) == 0 || res.Diff != "+x\n" {
		t.Fatalf("unexpected review result: %+v", res)
	}
}

func TestProgressTracker(t *testing.T) {
	now := time.Unix(1000, 0)
	tr := NewProgressTracker(15 * time.Second)
	tr.Clock = func() time.Time { return now }
	tr.started, tr.lastReport = now, now
	if line := tr.Feed("turn/started", map[string]any{}); !strings.Contains(line, "turn started") {
		t.Fatalf("line: %q", line)
	}
	now = now.Add(30 * time.Second)
	line := tr.Feed("turn/plan/updated", map[string]any{"plan": []any{
		map[string]any{"step": "a", "status": "completed"},
		map[string]any{"step": "b", "status": "inProgress"},
	}})
	if !strings.Contains(line, "[00:30]") || !strings.Contains(line, "1/2 (50%)") || !strings.Contains(line, "b") {
		t.Fatalf("plan line: %q", line)
	}
	if tr.Heartbeat() != "" {
		t.Fatal("heartbeat right after report should be empty")
	}
	now = now.Add(16 * time.Second)
	hb := tr.Heartbeat()
	if !strings.Contains(hb, "still working") || !strings.Contains(hb, "[00:46]") {
		t.Fatalf("heartbeat: %q", hb)
	}
	if ProgressBar(0, 0) != "" || !strings.Contains(ProgressBar(1, 2), "█") {
		t.Fatal("progress bar")
	}
	if tr.Feed("item/agentMessage/delta", map[string]any{"delta": "x"}) != "" {
		t.Fatal("noisy delta should be suppressed")
	}
}

// Corrupt/hand-edited status records can carry planDone outside
// [0, planTotal]; rendering must clamp, not panic.
func TestProgressBarOutOfRange(t *testing.T) {
	if got := ProgressBar(5, 4); got != "██████████ 5/4 (100%)" {
		t.Fatalf("over-total: %q", got)
	}
	if got := ProgressBar(-1, 4); got != "░░░░░░░░░░ -1/4 (0%)" {
		t.Fatalf("negative: %q", got)
	}
	if got := ProgressBar(1<<62, 4); !strings.HasSuffix(got, "(100%)") {
		t.Fatalf("huge done: %q", got)
	}
}

func TestErrorClassification(t *testing.T) {
	cases := []struct {
		raw  any
		want string
	}{
		{map[string]any{"code": float64(401), "message": "Unauthorized"}, CategoryAuth},
		{"request timed out", CategoryTimeout},
		{map[string]any{"message": "app-server exited"}, CategoryConnection},
		{map[string]any{"code": float64(-32601), "message": "method not found"}, CategoryProtocol},
		{map[string]any{"code": float64(503), "message": "overloaded"}, CategoryServer},
	}
	for _, tc := range cases {
		if got := ClassifyError(tc.raw); got != tc.want {
			t.Fatalf("ClassifyError(%v) = %q, want %q", tc.raw, got, tc.want)
		}
	}
	e := NewError("turn/start", map[string]any{"code": float64(401), "message": "Unauthorized"})
	if e.Category != CategoryAuth || !strings.Contains(e.Friendly(false), "next step:") {
		t.Fatalf("friendly: %q", e.Friendly(false))
	}
	if strings.Contains(e.Friendly(false), "raw:") || !strings.Contains(e.Friendly(true), "raw:") {
		t.Fatal("verbose raw detail")
	}
	if !IsTimeout(NewTimeoutError("m", "x")) {
		t.Fatal("IsTimeout")
	}
}

func TestFormatThreadRow(t *testing.T) {
	row := FormatThreadRow(map[string]any{
		"id": "abcdef123456", "updatedAt": float64(1767225600),
		"cwd": "/repo", "name": "fix bug"})
	if !strings.HasPrefix(row, "abcdef123456") || !strings.Contains(row, "active") ||
		!strings.Contains(row, "fix bug") {
		t.Fatalf("row: %q", row)
	}
	if !strings.Contains(FormatThreadRow(map[string]any{"id": "x", "archived": true}), "archived") {
		t.Fatal("archived row")
	}
}
