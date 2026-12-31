package codex

import (
	"errors"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseQueue(t *testing.T) {
	tasks, err := ParseQueue(strings.NewReader(`
# comment
fix the tests
{"prompt": "write docs", "cwd": "/repo", "tags": ["docs"], "timeout": "10m"}
{"prompt": "third", "label": "ci", "timeout": 600}
`))
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 3 || tasks[0].Prompt != "fix the tests" {
		t.Fatalf("tasks: %+v", tasks)
	}
	if tasks[1].Cwd != "/repo" || tasks[1].Timeout != 10*time.Minute || tasks[1].Tags[0] != "docs" {
		t.Fatalf("json task: %+v", tasks[1])
	}
	if tasks[2].Timeout != 600*time.Second || tasks[2].Tags[0] != "ci" {
		t.Fatalf("label/timeout: %+v", tasks[2])
	}
	if _, err := ParseQueue(strings.NewReader(`{"cwd": "/x"}`)); err == nil {
		t.Fatal("missing prompt should error")
	}
	for v, want := range map[string]time.Duration{
		"90s": 90 * time.Second, "10m": 10 * time.Minute,
		"600": 600 * time.Second, `"45s"`: 45 * time.Second,
	} {
		got, err := ParseTimeoutValue(v)
		if err != nil || got != want {
			t.Fatalf("ParseTimeoutValue(%q) = %v, %v; want %v", v, got, err, want)
		}
	}
	if _, err := ParseTimeoutValue("soon"); err == nil {
		t.Fatal("invalid timeout should error")
	}
	// Non-positive / non-finite timeouts must not silently become the
	// 1h default.
	for _, v := range []string{"0", "-5", "0s", "-10m", "NaN", "+Inf", "1e30"} {
		if _, err := ParseTimeoutValue(v); err == nil {
			t.Fatalf("ParseTimeoutValue(%q) should error", v)
		}
	}
	if _, err := ParseQueue(strings.NewReader(
		`{"prompt": "x", "timeout": -5}`)); err == nil {
		t.Fatal("negative queue timeout should error")
	}
}

func TestRunQueueConcurrencyAndRetry(t *testing.T) {
	tasks := []QueueTask{{Prompt: "a"}, {Prompt: "b"}, {Prompt: "c"}, {Prompt: "d"}}
	var inFlight, maxInFlight atomic.Int32
	attempts := map[string]*atomic.Int32{}
	for _, task := range tasks {
		attempts[task.Prompt] = &atomic.Int32{}
	}
	results := RunQueue(tasks, 2, func(task QueueTask, attempt int) (*TurnResult, error) {
		n := inFlight.Add(1)
		for {
			m := maxInFlight.Load()
			if n <= m || maxInFlight.CompareAndSwap(m, n) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		inFlight.Add(-1)
		attempts[task.Prompt].Add(1)
		if task.Prompt == "b" && attempt == 1 {
			return nil, errors.New("boom") // retried once, then succeeds
		}
		if task.Prompt == "d" {
			return &TurnResult{Status: "failed"}, nil // fails both attempts
		}
		return &TurnResult{Status: "completed", FinalText: "ok " + task.Prompt}, nil
	}, nil)
	if maxInFlight.Load() > 2 {
		t.Fatalf("concurrency exceeded: %d", maxInFlight.Load())
	}
	if len(results) != 4 || results[0].Task.Prompt != "a" || results[3].Task.Prompt != "d" {
		t.Fatalf("order: %+v", results)
	}
	if !results[1].OK() || results[1].Attempts != 2 {
		t.Fatalf("retry-then-ok: %+v", results[1])
	}
	if results[3].OK() || results[3].Attempts != 2 {
		t.Fatalf("always-fails should stop after one retry: %+v", results[3])
	}
}

func TestFilterStatusesByLabelAndRunning(t *testing.T) {
	dir := t.TempDir()
	tr := NewProgressTracker(15 * time.Second)
	r1 := newStatusRecorder(dir, "thread-aaaa1111", "t1", "/repo", "one", []string{"ci", "urgent"}, 1)
	r2 := newStatusRecorder(dir, "thread-bbbb2222", "t2", "/repo", "two", []string{"docs"}, 1)
	r2.finish(tr, StateCompleted, "")
	_ = r1
	all, err := ListStatuses(dir)
	if err != nil || len(all) != 2 {
		t.Fatalf("list: %+v %v", all, err)
	}
	if got := FilterStatuses(all, []string{"ci"}, false); len(got) != 1 || got[0].ThreadID != "thread-aaaa1111" {
		t.Fatalf("label filter: %+v", got)
	}
	if got := FilterStatuses(all, []string{"ci", "docs"}, false); len(got) != 0 {
		t.Fatalf("all-labels filter: %+v", got)
	}
	if got := FilterStatuses(all, nil, true); len(got) != 1 || got[0].State != StateRunning {
		t.Fatalf("running filter: %+v", got)
	}
	row := FormatStatusRow(all[1], time.Now())
	if !strings.Contains(row, "[ci,urgent]") {
		t.Fatalf("row should show tags: %q", row)
	}
}

func TestWaitTurnTimeoutInterruptsAndSavesResult(t *testing.T) {
	dir := t.TempDir()
	cx := fakeClient(t)
	resp, err := cx.ThreadStart("", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	tid := threadIDOf(resp)
	turn, err := cx.TurnStart(tid, "sleep forever", TurnOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// Fake server never completes the turn on its own; the 300ms
	// timeout must interrupt it and report timed out.
	res, err := cx.WaitTurn(tid, turn, WaitOptions{
		Timeout: 300 * time.Millisecond, StatusDir: dir,
		Label: "sleep forever", Tags: []string{"smoke"}})
	if err != nil {
		t.Fatal(err)
	}
	if !res.TimedOut || res.Status != "interrupted" {
		t.Fatalf("timeout result: %+v", res)
	}
	s, err := ResolveStatus(dir, tid)
	if err != nil {
		t.Fatal(err)
	}
	if s.State != StateInterrupted || !s.TimedOut ||
		!strings.Contains(s.Error, "timeout") || len(s.Tags) != 1 {
		t.Fatalf("recorded timeout status: %+v", s)
	}
}

func TestFinishWithResultSavesAnswerAndDiff(t *testing.T) {
	dir := t.TempDir()
	tr := NewProgressTracker(15 * time.Second)
	r := newStatusRecorder(dir, "thread-cccc3333", "t3", "/repo", "job", nil, 2)
	answer, diff := r.finishWithResult(tr, StateCompleted, "",
		&TurnResult{Status: "completed", FinalText: "the answer", Diff: "+line\n"})
	if answer == "" || diff == "" {
		t.Fatalf("paths: %q %q", answer, diff)
	}
	if b, _ := os.ReadFile(answer); string(b) != "the answer\n" {
		t.Fatalf("answer file: %q", b)
	}
	if b, _ := os.ReadFile(diff); string(b) != "+line\n" {
		t.Fatalf("diff file: %q", b)
	}
	s, err := ResolveStatus(dir, "thread-cccc")
	if err != nil || s.AnswerPath != answer || s.DiffPath != diff || s.Attempts != 2 {
		t.Fatalf("status paths: %+v %v", s, err)
	}
}
