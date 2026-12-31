package codex

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
)

// QueueTask is one entry of a `mcodex queue` file.
type QueueTask struct {
	Prompt  string        `json:"prompt"`
	Cwd     string        `json:"cwd,omitempty"`
	Tags    []string      `json:"tags,omitempty"`
	Timeout time.Duration `json:"-"`
}

// ParseQueue reads a queue file: one task per line. Plain lines are
// prompts; lines starting with '{' are JSON objects
// {"prompt": "...", "cwd": "...", "tags": ["a"], "timeout": "10m"|600}.
// Blank lines and '#' comments are skipped.
func ParseQueue(r io.Reader) ([]QueueTask, error) {
	var tasks []QueueTask
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "{") {
			var raw struct {
				Prompt  string          `json:"prompt"`
				Cwd     string          `json:"cwd"`
				Tags    []string        `json:"tags"`
				Label   string          `json:"label"`
				Timeout json.RawMessage `json:"timeout"`
			}
			if err := json.Unmarshal([]byte(line), &raw); err != nil {
				return nil, fmt.Errorf("queue line %d: %w", lineNo, err)
			}
			if strings.TrimSpace(raw.Prompt) == "" {
				return nil, fmt.Errorf("queue line %d: prompt required", lineNo)
			}
			t := QueueTask{Prompt: raw.Prompt, Cwd: raw.Cwd, Tags: raw.Tags}
			if raw.Label != "" {
				t.Tags = append(t.Tags, raw.Label)
			}
			if len(raw.Timeout) > 0 {
				d, err := ParseTimeoutValue(string(raw.Timeout))
				if err != nil {
					return nil, fmt.Errorf("queue line %d: %w", lineNo, err)
				}
				t.Timeout = d
			}
			tasks = append(tasks, t)
			continue
		}
		tasks = append(tasks, QueueTask{Prompt: line})
	}
	return tasks, sc.Err()
}

// ParseTimeoutValue accepts a Go duration ("90s", "10m"), plain seconds
// ("600", 600), or a quoted duration ("\"10m\""). The value must be
// positive: zero/negative timeouts used to fall through to the 1h
// default in WaitTurn, silently ignoring what was asked for.
func ParseTimeoutValue(v string) (time.Duration, error) {
	v = strings.Trim(strings.TrimSpace(v), `"`)
	if v == "" {
		return 0, fmt.Errorf("empty timeout")
	}
	if secs, err := strconv.ParseFloat(v, 64); err == nil {
		// ParseFloat also accepts NaN/+Inf, and huge values overflow
		// time.Duration; reject anything that is not a usable timeout.
		if math.IsNaN(secs) || math.IsInf(secs, 0) ||
			secs > float64(math.MaxInt64)/float64(time.Second) {
			return 0, fmt.Errorf("invalid timeout %q (use seconds or e.g. 90s/10m/1h)", v)
		}
		d := time.Duration(secs * float64(time.Second))
		if d <= 0 {
			return 0, fmt.Errorf("timeout must be positive, got %q", v)
		}
		return d, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("invalid timeout %q (use seconds or e.g. 90s/10m/1h)", v)
	}
	if d <= 0 {
		return 0, fmt.Errorf("timeout must be positive, got %q", v)
	}
	return d, nil
}

// QueueResult is the outcome of one queued task (after any retry).
type QueueResult struct {
	Index    int
	Task     QueueTask
	Attempts int
	Result   *TurnResult
	Err      error
}

// OK reports whether the task completed successfully.
func (r QueueResult) OK() bool {
	return r.Err == nil && r.Result != nil && r.Result.Status == "completed" && !r.Result.TimedOut
}

// QueueRunner runs one task attempt (attempt starts at 1).
type QueueRunner func(task QueueTask, attempt int) (*TurnResult, error)

// QueueAttemptRunner runs one attempt and can report the thread id as soon
// as it becomes available. The callback may be called before the attempt
// finishes and is useful for durable queue progress.
type QueueAttemptRunner func(task QueueTask, attempt int, onThreadID func(string)) (*TurnResult, error)

// Queue task states used by QueueTransition.
const (
	QueueStateQueued    = "queued"
	QueueStateRunning   = "running"
	QueueStateRetrying  = "retrying"
	QueueStateCompleted = "completed"
	QueueStateFailed    = "failed"
)

// QueueTransition describes one task state change. Index is zero-based, like
// QueueResult.Index. StartedAt and FinishedAt are set when known.
type QueueTransition struct {
	Index      int        `json:"index"`
	State      string     `json:"state"`
	Attempts   int        `json:"attempts,omitempty"`
	ThreadID   string     `json:"threadId,omitempty"`
	StartedAt  *time.Time `json:"startedAt,omitempty"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`
}

// RunQueue runs tasks with at most concurrency in flight (<=0 means 1).
// A failed task (error, non-completed status, or timeout) is retried
// once; Attempts records how many tries it took. Results keep input
// order. onDone, if set, fires as each task finishes (any goroutine).
func RunQueue(tasks []QueueTask, concurrency int, run QueueRunner, onDone func(QueueResult)) []QueueResult {
	return runQueueTracked(tasks, concurrency, func(task QueueTask, attempt int, _ func(string)) (*TurnResult, error) {
		return run(task, attempt)
	}, onDone, nil)
}

// RunQueueTracked executes tasks in input order with at most concurrency
// attempts active at once. Failed attempts are retried once. onTransition is
// called for the queued, running, retry, thread-id, and terminal transitions.
// The returned result slice remains in input order.
func RunQueueTracked(tasks []QueueTask, concurrency int, run QueueAttemptRunner, onTransition func(QueueTransition)) []QueueResult {
	return runQueueTracked(tasks, concurrency, run, nil, onTransition)
}

// runQueueTracked shares the worker implementation between the tracked API
// and RunQueue's result-bearing completion callback.
func runQueueTracked(tasks []QueueTask, concurrency int, run QueueAttemptRunner, onDone func(QueueResult), onTransition func(QueueTransition)) []QueueResult {
	if concurrency <= 0 {
		concurrency = 1
	}
	results := make([]QueueResult, len(tasks))
	for i := range tasks {
		if onTransition != nil {
			onTransition(QueueTransition{Index: i, State: QueueStateQueued})
		}
	}
	work := make(chan int)
	var wg sync.WaitGroup
	workers := concurrency
	if workers > len(tasks) {
		workers = len(tasks)
	}
	for worker := 0; worker < workers; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range work {
				task := tasks[i]
				res := QueueResult{Index: i, Task: task}
				startedAt := time.Now()
				var threadID string
				for attempt := 1; attempt <= 2; attempt++ {
					res.Attempts = attempt
					if onTransition != nil {
						state := QueueStateRunning
						if attempt > 1 {
							state = QueueStateRetrying
							threadID = ""
						}
						onTransition(QueueTransition{Index: i, State: state,
							Attempts: attempt, ThreadID: threadID, StartedAt: &startedAt})
					}
					currentAttempt := attempt
					res.Result, res.Err = run(task, currentAttempt, func(id string) {
						threadID = id
						if onTransition != nil {
							onTransition(QueueTransition{Index: i, State: QueueStateRunning,
								Attempts: currentAttempt, ThreadID: id, StartedAt: &startedAt})
						}
					})
					if res.Result != nil && res.Result.ThreadID != "" {
						threadID = res.Result.ThreadID
					}
					if res.OK() {
						break
					}
				}
				results[i] = res
				finishedAt := time.Now()
				state := QueueStateFailed
				if res.OK() {
					state = QueueStateCompleted
				}
				if onTransition != nil {
					onTransition(QueueTransition{Index: i, State: state, Attempts: res.Attempts,
						ThreadID: threadID, StartedAt: &startedAt, FinishedAt: &finishedAt})
				}
				if onDone != nil {
					onDone(res)
				}
			}
		}()
	}
	for i := range tasks {
		work <- i
	}
	close(work)
	wg.Wait()
	return results
}
