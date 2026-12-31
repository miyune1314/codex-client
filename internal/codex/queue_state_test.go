package codex

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestQueueStateRecorderRoundTripAndTransitions(t *testing.T) {
	dir := t.TempDir()
	tasks := []QueueTask{
		{Prompt: "first\nqueue task", Tags: []string{"one"}},
		{Prompt: strings.Repeat("long prompt ", 12), Tags: []string{"two"}},
	}
	r, err := NewQueueStateRecorder(dir, 1, "/repo", []string{"batch"}, tasks)
	if err != nil {
		t.Fatal(err)
	}
	initial := r.Snapshot()
	if initial.ID == "" || initial.PID != os.Getpid() || initial.Concurrency != 1 || initial.Cwd != "/repo" || len(initial.Tasks) != 2 {
		t.Fatalf("initial queue state: %+v", initial)
	}
	if initial.Tasks[0].State != QueueStateQueued || initial.Tasks[0].Index != 1 ||
		strings.Contains(initial.Tasks[0].PromptPreview, "\n") || strings.Join(initial.Tasks[0].Tags, ",") != "batch,one" {
		t.Fatalf("initial task state: %+v", initial.Tasks[0])
	}
	if len([]rune(initial.Tasks[1].PromptPreview)) > 72 {
		t.Fatalf("prompt was not truncated: %q", initial.Tasks[1].PromptPreview)
	}

	started := time.Now().Add(-time.Minute).Round(time.Second)
	finished := started.Add(30 * time.Second)
	r.Transition(QueueTransition{Index: 0, State: QueueStateRunning, Attempts: 1, ThreadID: "thread-one", StartedAt: &started})
	r.Transition(QueueTransition{Index: 0, State: QueueStateCompleted, Attempts: 1, ThreadID: "thread-one", StartedAt: &started, FinishedAt: &finished})
	loaded, err := LoadQueue(dir, initial.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.ID != initial.ID || loaded.Cwd != "/repo" || loaded.Labels[0] != "batch" ||
		loaded.Tasks[0].State != QueueStateCompleted || loaded.Tasks[0].Attempts != 1 ||
		loaded.Tasks[0].ThreadID != "thread-one" || loaded.Tasks[0].StartedAt == nil ||
		loaded.Tasks[0].FinishedAt == nil || !loaded.Tasks[0].FinishedAt.Equal(finished) {
		t.Fatalf("round trip: %+v", loaded)
	}
	queues, err := ListQueues(dir)
	if err != nil || len(queues) != 1 || queues[0].ID != initial.ID {
		t.Fatalf("list queues: %+v %v", queues, err)
	}
}

func TestQueuePositionEstimates(t *testing.T) {
	serial := QueueRecord{Concurrency: 1, Tasks: []QueueTaskRecord{
		{Index: 1, State: QueueStateRunning},
		{Index: 2, State: QueueStateQueued},
		{Index: 3, State: QueueStateQueued},
	}}
	first, ok := serial.PositionInQueue(2)
	if !ok || first.Order != 1 || first.Completions != 1 || !first.Next {
		t.Fatalf("serial first queued position: %+v %v", first, ok)
	}
	second, ok := serial.PositionInQueue(3)
	if !ok || second.Order != 2 || second.Completions != 2 || second.Next {
		t.Fatalf("serial second queued position: %+v %v", second, ok)
	}

	parallel := QueueRecord{Concurrency: 2, Tasks: []QueueTaskRecord{
		{Index: 1, State: QueueStateRunning},
		{Index: 2, State: QueueStateRunning},
		{Index: 3, State: QueueStateQueued},
		{Index: 4, State: QueueStateQueued},
	}}
	first, ok = parallel.PositionInQueue(3)
	if !ok || first.Order != 1 || first.Completions != 1 {
		t.Fatalf("parallel first queued position: %+v %v", first, ok)
	}
	second, ok = parallel.PositionInQueue(4)
	if !ok || second.Order != 2 || second.Completions != 2 {
		t.Fatalf("parallel second queued position: %+v %v", second, ok)
	}
	if _, ok := parallel.PositionInQueue(1); ok {
		t.Fatal("running task should not have a queued position")
	}
}

func TestQueueStateRecorderTracksRetryTransitions(t *testing.T) {
	dir := t.TempDir()
	tasks := []QueueTask{{Prompt: "retry once"}}
	recorder, err := NewQueueStateRecorder(dir, 1, "/repo", nil, tasks)
	if err != nil {
		t.Fatal(err)
	}
	results := RunQueueTracked(tasks, 1, func(_ QueueTask, attempt int, onThreadID func(string)) (*TurnResult, error) {
		id := "thread-attempt-1"
		if attempt == 2 {
			id = "thread-attempt-2"
		}
		onThreadID(id)
		if attempt == 1 {
			return nil, errors.New("retry")
		}
		return &TurnResult{Status: "completed", ThreadID: id}, nil
	}, recorder.Transition)
	if len(results) != 1 || !results[0].OK() || results[0].Attempts != 2 {
		t.Fatalf("tracked results: %+v", results)
	}
	state := recorder.Snapshot().Tasks[0]
	if state.State != QueueStateCompleted || state.Attempts != 2 || state.ThreadID != "thread-attempt-2" || state.StartedAt == nil || state.FinishedAt == nil {
		t.Fatalf("tracked queue task: %+v", state)
	}
}

func TestQueueStaleDetectionAndPruning(t *testing.T) {
	dir := t.TempDir()
	stale, err := NewQueueStateRecorder(dir, 1, "/repo", nil, []QueueTask{{Prompt: "waiting"}})
	if err != nil {
		t.Fatal(err)
	}
	stale.mu.Lock()
	stale.state.PID = 1 << 30
	err = stale.writeLocked()
	stale.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadQueue(dir, stale.Snapshot().ID)
	if err != nil || !loaded.Stale {
		t.Fatalf("stale queue: %+v %v", loaded, err)
	}
	if removed, err := PruneQueueStates(dir, false); err != nil || removed != 1 {
		t.Fatalf("prune stale: removed=%d err=%v", removed, err)
	}

	finished, err := NewQueueStateRecorder(dir, 1, "/repo", nil, []QueueTask{{Prompt: "done"}})
	if err != nil {
		t.Fatal(err)
	}
	started, ended := time.Now().Add(-time.Minute), time.Now()
	finished.Transition(QueueTransition{Index: 0, State: QueueStateRunning, Attempts: 1, StartedAt: &started})
	finished.Transition(QueueTransition{Index: 0, State: QueueStateCompleted, Attempts: 1, StartedAt: &started, FinishedAt: &ended})
	if removed, err := PruneQueueStates(dir, false); err != nil || removed != 0 {
		t.Fatalf("finished queue pruned without --finished: removed=%d err=%v", removed, err)
	}
	if removed, err := PruneQueueStates(dir, true); err != nil || removed != 1 {
		t.Fatalf("prune finished queue: removed=%d err=%v", removed, err)
	}
}

func TestFormatQueueStatus(t *testing.T) {
	now := time.Now()
	q := QueueRecord{
		ID: "queue-test", PID: os.Getpid(), StartedAt: now.Add(-2 * time.Minute), UpdatedAt: now,
		Concurrency: 1, Tasks: []QueueTaskRecord{
			{Index: 1, PromptPreview: "currently running", State: QueueStateRunning, Attempts: 1, StartedAt: timePtr(now.Add(-time.Minute))},
			{Index: 2, PromptPreview: "next prompt", State: QueueStateQueued, Tags: []string{"ci"}},
			{Index: 3, PromptPreview: "later prompt", State: QueueStateQueued},
		},
	}
	formatted := FormatQueueStatus([]QueueRecord{q}, now)
	for _, want := range []string{"queue queue-test", "running 1/1", "queued 2", "POSITION", "#1 next", "#2 after ~2 completions", "next prompt", "wait 02:00"} {
		if !strings.Contains(formatted, want) {
			t.Fatalf("queue status missing %q:\n%s", want, formatted)
		}
	}
}

func TestFormatQueueStatusStaleFreezesElapsed(t *testing.T) {
	now := time.Now()
	// Queue process died 5 minutes in, 2h ago: header elapsed, the
	// running task's elapsed, and the queued wait all freeze at the
	// last update instead of counting to now.
	q := QueueRecord{
		ID: "queue-dead", PID: 1 << 30, Stale: true,
		StartedAt: now.Add(-2*time.Hour - 5*time.Minute), UpdatedAt: now.Add(-2 * time.Hour),
		Concurrency: 1, Tasks: []QueueTaskRecord{
			{Index: 1, PromptPreview: "was running", State: QueueStateRunning, Attempts: 1,
				StartedAt: timePtr(now.Add(-2*time.Hour - 4*time.Minute))},
			{Index: 2, PromptPreview: "never started", State: QueueStateQueued},
		},
	}
	formatted := FormatQueueStatus([]QueueRecord{q}, now)
	for _, want := range []string{"stale", "elapsed 05:00", "04:00", "wait 05:00"} {
		if !strings.Contains(formatted, want) {
			t.Fatalf("stale queue status missing %q:\n%s", want, formatted)
		}
	}
	if strings.Contains(formatted, "2:05:00") || strings.Contains(formatted, "2:04:00") {
		t.Fatalf("stale queue elapsed kept counting to now:\n%s", formatted)
	}
}

func timePtr(t time.Time) *time.Time { return &t }
