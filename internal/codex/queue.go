package codex

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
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
// ("600", 600), or a quoted duration ("\"10m\"").
func ParseTimeoutValue(v string) (time.Duration, error) {
	v = strings.Trim(strings.TrimSpace(v), `"`)
	if v == "" {
		return 0, fmt.Errorf("empty timeout")
	}
	if secs, err := strconv.ParseFloat(v, 64); err == nil {
		return time.Duration(secs * float64(time.Second)), nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("invalid timeout %q (use seconds or e.g. 90s/10m/1h)", v)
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

// RunQueue runs tasks with at most concurrency in flight (<=0 means 1).
// A failed task (error, non-completed status, or timeout) is retried
// once; Attempts records how many tries it took. Results keep input
// order. onDone, if set, fires as each task finishes (any goroutine).
func RunQueue(tasks []QueueTask, concurrency int, run QueueRunner, onDone func(QueueResult)) []QueueResult {
	if concurrency <= 0 {
		concurrency = 1
	}
	results := make([]QueueResult, len(tasks))
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	for i, task := range tasks {
		wg.Add(1)
		go func(i int, task QueueTask) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			res := QueueResult{Index: i, Task: task}
			for attempt := 1; attempt <= 2; attempt++ {
				res.Attempts = attempt
				res.Result, res.Err = run(task, attempt)
				if res.OK() {
					break
				}
			}
			results[i] = res
			if onDone != nil {
				onDone(res)
			}
		}(i, task)
	}
	wg.Wait()
	return results
}
