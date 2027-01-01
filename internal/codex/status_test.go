package codex

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStatusRecorderAndResolve(t *testing.T) {
	dir := t.TempDir()
	tr := NewProgressTracker(15 * time.Second)
	r := newStatusRecorder(dir, "thread-aaaa1111", "turn1", "/repo", "fix the tests\nplease", []string{"ci", "urgent,ci"}, 1)
	tr.Feed("turn/started", map[string]any{})
	tr.Feed("turn/plan/updated", map[string]any{"plan": []any{
		map[string]any{"step": "a", "status": "completed"},
		map[string]any{"step": "b", "status": "inProgress"},
	}})
	tr.Feed("item/started", map[string]any{"item": map[string]any{
		"type": "commandExecution", "command": "go test ./..."}})
	r.update(tr)

	s, err := ResolveStatus(dir, "thread-aaaa")
	if err != nil {
		t.Fatal(err)
	}
	if s.State != StateRunning || s.Stale {
		t.Fatalf("state: %+v", s)
	}
	if s.PlanDone != 1 || s.PlanTotal != 2 || s.Commands != 1 || s.Stage != "b" {
		t.Fatalf("progress: %+v", s)
	}
	if s.Label != "fix the tests please" || len(s.Milestones) != 3 {
		t.Fatalf("label/milestones: %+v", s)
	}
	if s.PID != os.Getpid() {
		t.Fatalf("pid: %d", s.PID)
	}

	// Second, newer task: `last` resolves to it; shared prefix is ambiguous.
	r2 := newStatusRecorder(dir, "thread-bbbb2222", "turn2", "/repo", "other", []string{"docs"}, 1)
	r2.finish(tr, StateCompleted, "")
	last, err := ResolveStatus(dir, "last")
	if err != nil || last.ThreadID != "thread-bbbb2222" || last.State != StateCompleted {
		t.Fatalf("last: %+v %v", last, err)
	}
	if last.FinishedAt == nil {
		t.Fatal("finishedAt not set")
	}
	if _, err := ResolveStatus(dir, "thread-"); err == nil ||
		!strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("shared prefix should be ambiguous, got %v", err)
	}
	if _, err := ResolveStatus(dir, "nope"); err == nil {
		t.Fatal("unknown ref should error")
	}
	all, err := ListStatuses(dir)
	if err != nil || len(all) != 2 || all[0].ThreadID != "thread-bbbb2222" {
		t.Fatalf("list: %+v %v", all, err)
	}
	row := FormatStatusRow(all[1], time.Now())
	if !strings.Contains(row, "running") || !strings.Contains(row, "plan 1/2") {
		t.Fatalf("row: %q", row)
	}
}

func TestStatusStale(t *testing.T) {
	now := time.Now()
	base := TaskStatus{State: StateRunning, PID: os.Getpid(),
		StartedAt: now.Add(-time.Minute), UpdatedAt: now}
	if base.IsStale(now) {
		t.Fatal("fresh running task with live pid must not be stale")
	}
	dead := base
	dead.PID = 999999 // almost certainly not a live pid
	if !dead.IsStale(now) {
		t.Fatal("running task with dead pid should be stale")
	}
	silent := base
	silent.UpdatedAt = now.Add(-10 * time.Minute)
	if !silent.IsStale(now) {
		t.Fatal("running task silent for 10m should be stale")
	}
	done := silent
	done.State = StateCompleted
	if done.IsStale(now) {
		t.Fatal("completed task is never stale")
	}
}

func TestStaleElapsedFreezesAtLastUpdate(t *testing.T) {
	now := time.Now()
	// Died 3 minutes in, last reported 2h ago: elapsed must stay 3m,
	// not grow to 2h3m.
	dead := TaskStatus{State: StateRunning, PID: 999999, Stale: true,
		StartedAt: now.Add(-2*time.Hour - 3*time.Minute), UpdatedAt: now.Add(-2 * time.Hour)}
	if got := dead.Elapsed(now); got != 3*time.Minute {
		t.Fatalf("stale elapsed = %v, want 3m", got)
	}
	// Same freeze when Stale was not precomputed but IsStale(now) holds
	// (silent past staleAfter, pid still alive).
	silent := TaskStatus{State: StateRunning, PID: os.Getpid(),
		StartedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-10 * time.Minute)}
	if got := silent.Elapsed(now); got != 50*time.Minute {
		t.Fatalf("silent elapsed = %v, want 50m", got)
	}
	// A live running task still counts to now.
	live := TaskStatus{State: StateRunning, PID: os.Getpid(),
		StartedAt: now.Add(-time.Minute), UpdatedAt: now}
	if got := live.Elapsed(now); got != time.Minute {
		t.Fatalf("live elapsed = %v, want 1m", got)
	}
	// Table row for the stale task shows the frozen value.
	dead.ThreadID = "thread-dead"
	if row := FormatStatusRow(dead, now); !strings.Contains(row, "stale") || !strings.Contains(row, "03:00") {
		t.Fatalf("stale row: %q", row)
	}
}

func TestFormatStatusTableAlignmentAndHeader(t *testing.T) {
	now := time.Now()
	statuses := []TaskStatus{
		{ThreadID: "short-id", State: StateRunning, StartedAt: now.Add(-time.Minute), UpdatedAt: now,
			Label: "simple prompt", Stage: "reading files"},
		{ThreadID: "thread-with-long-id", State: StateCompleted, StartedAt: now.Add(-2 * time.Minute),
			UpdatedAt: now, Model: "gpt-5.2", Effort: "high", Tags: []string{"ci", "docs"}, Label: "another prompt"},
	}
	table := FormatStatusTable(statuses, now)
	lines := strings.Split(table, "\n")
	if len(lines) != 3 || !strings.Contains(lines[0], "ID") || !strings.Contains(lines[0], "PROMPT PREVIEW") {
		t.Fatalf("status table header/rows:\n%s", table)
	}
	if strings.Index(lines[0], "STATE") != strings.Index(lines[1], "running") ||
		strings.Index(lines[0], "PROMPT PREVIEW") != strings.Index(lines[1], "simple prompt") {
		t.Fatalf("status columns do not align:\n%s", table)
	}
	if !strings.Contains(lines[1], "-") || !strings.Contains(lines[2], "[ci,docs]") || !strings.Contains(lines[2], "gpt-5.2/high") {
		t.Fatalf("status placeholders or metadata missing:\n%s", table)
	}
}

func TestPruneStatusRetentionKeepsQueueFiles(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < maxStatusFiles+1; i++ {
		name := filepath.Join(dir, fmt.Sprintf("queue-test-%02d.json", i))
		if err := os.WriteFile(name, []byte(fmt.Sprintf(`{"id":"test-%02d","pid":1,"tasks":[{"index":1,"promptPreview":"waiting","state":"queued"}]}`, i)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	pruneStatusDir(dir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != maxStatusFiles+1 {
		t.Fatalf("queue files removed by task retention: found %d, want %d", len(entries), maxStatusFiles+1)
	}
}

func TestPruneStatusDirRemovesSideFilesAndOrphans(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	write := func(name string, mod time.Time) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
	// maxStatusFiles+2 tasks, oldest first; each with answer+diff.
	for i := 0; i < maxStatusFiles+2; i++ {
		id := fmt.Sprintf("thread-%03d", i)
		mod := now.Add(-time.Duration(maxStatusFiles+2-i) * time.Minute)
		p := filepath.Join(dir, id+".json")
		body := fmt.Sprintf(`{"threadId":%q,"state":"completed"}`, id)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatal(err)
		}
		write(id+".answer.txt", mod)
		write(id+".diff", mod)
	}
	// Orphans from an earlier retention pass, a fresh orphan that may
	// still be racing a finishing task, and crash-leftover tmp files.
	write("gone.answer.txt", now.Add(-time.Hour))
	write("gone.diff", now.Add(-time.Hour))
	write("fresh.answer.txt", now)
	write("thread-000.json.tmp123", now.Add(-time.Hour))
	write("thread-001.json.tmp456", now)

	pruneStatusDir(dir)

	exists := func(name string) bool {
		_, err := os.Stat(filepath.Join(dir, name))
		return err == nil
	}
	for _, name := range []string{
		"thread-000.json", "thread-000.answer.txt", "thread-000.diff",
		"thread-001.json", "thread-001.answer.txt", "thread-001.diff",
		"gone.answer.txt", "gone.diff", "thread-000.json.tmp123",
	} {
		if exists(name) {
			t.Errorf("%s should have been pruned", name)
		}
	}
	for _, name := range []string{
		"thread-002.json", "thread-002.answer.txt", "thread-002.diff",
		"fresh.answer.txt", "thread-001.json.tmp456",
	} {
		if !exists(name) {
			t.Errorf("%s should have been kept", name)
		}
	}
}

func TestWaitTurnRecordsStatus(t *testing.T) {
	dir := t.TempDir()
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
	if _, err := cx.Interrupt(tid, turn); err != nil {
		t.Fatal(err)
	}
	res, err := cx.WaitTurn(tid, turn, WaitOptions{
		Timeout: 10 * time.Second, StatusDir: dir, Label: "do thing"})
	if err != nil || res.Status != "interrupted" {
		t.Fatalf("wait: %+v %v", res, err)
	}
	s, err := ResolveStatus(dir, tid)
	if err != nil {
		t.Fatal(err)
	}
	if s.State != StateInterrupted || s.Commands != 1 || s.FinishedAt == nil {
		t.Fatalf("recorded status: %+v", s)
	}
}

func TestStateDirEnv(t *testing.T) {
	t.Setenv("MCODEX_STATE_DIR", "/tmp/mcodex-state-test")
	if StateDir() != "/tmp/mcodex-state-test" {
		t.Fatalf("StateDir: %s", StateDir())
	}
	t.Setenv("MCODEX_STATE_DIR", "")
	t.Setenv("XDG_STATE_HOME", "/tmp/xdg-state")
	if StateDir() != "/tmp/xdg-state/mcodex" {
		t.Fatalf("StateDir xdg: %s", StateDir())
	}
}
