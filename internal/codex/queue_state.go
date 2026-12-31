package codex

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var queueIDCounter atomic.Uint64

// QueueTaskRecord is the persisted view of one task in a queue run.
// Index is one-based for display and stable across reads.
type QueueTaskRecord struct {
	Index         int        `json:"index"`
	PromptPreview string     `json:"promptPreview"`
	Tags          []string   `json:"tags"`
	State         string     `json:"state"`
	Attempts      int        `json:"attempts"`
	ThreadID      string     `json:"threadId,omitempty"`
	StartedAt     *time.Time `json:"startedAt,omitempty"`
	FinishedAt    *time.Time `json:"finishedAt,omitempty"`
}

// QueueRecord is the durable progress record for one mcodex queue run.
// Stale is calculated when loaded and is not persisted.
type QueueRecord struct {
	ID          string            `json:"id"`
	PID         int               `json:"pid"`
	StartedAt   time.Time         `json:"startedAt"`
	UpdatedAt   time.Time         `json:"updatedAt"`
	Concurrency int               `json:"concurrency"`
	Cwd         string            `json:"cwd"`
	Labels      []string          `json:"labels"`
	Tasks       []QueueTaskRecord `json:"tasks"`
	Stale       bool              `json:"stale,omitempty"`
}

// QueueCounts returns the current state totals. Done includes completed and
// failed tasks; queued tasks are not included in running.
func (q QueueRecord) QueueCounts() (running, queued, done int) {
	for _, task := range q.Tasks {
		switch task.State {
		case QueueStateRunning, QueueStateRetrying:
			running++
		case QueueStateQueued:
			queued++
		case QueueStateCompleted, QueueStateFailed:
			done++
		}
	}
	return running, queued, done
}

// IsFinished reports whether every task reached a terminal state.
func (q QueueRecord) IsFinished() bool {
	if len(q.Tasks) == 0 {
		return false
	}
	_, queued, done := q.QueueCounts()
	return queued == 0 && done == len(q.Tasks)
}

// IsActive reports whether the queue has unfinished work owned by a live
// process. A dead process makes the record stale, not active.
func (q QueueRecord) IsActive() bool {
	if q.Stale || q.IsStale() || q.IsFinished() {
		return false
	}
	running, queued, _ := q.QueueCounts()
	return running > 0 || queued > 0
}

// QueueTaskPosition describes a queued task's order and estimated number of
// completions before it can start. Order is one-based among queued tasks.
type QueueTaskPosition struct {
	Order       int
	Completions int
	Next        bool
}

// PositionInQueue computes a queued task's order by its one-based task index.
// Available worker slots are counted as immediate starts; each occupied slot
// ahead of a task requires one completion before that task can be dispatched.
func (q QueueRecord) PositionInQueue(index int) (QueueTaskPosition, bool) {
	if index < 1 || index > len(q.Tasks) || q.Tasks[index-1].State != QueueStateQueued {
		return QueueTaskPosition{}, false
	}
	running, _, _ := q.QueueCounts()
	concurrency := q.Concurrency
	if concurrency < 1 {
		concurrency = 1
	}
	free := concurrency - running
	if free < 0 {
		free = 0
	}
	order := 0
	for i := 0; i < index; i++ {
		if q.Tasks[i].State == QueueStateQueued {
			order++
		}
	}
	completions := order - free
	if completions < 0 {
		completions = 0
	}
	return QueueTaskPosition{Order: order, Completions: completions, Next: order == 1 || completions == 0}, true
}

// QueueStateRecorder persists queue transitions using atomic replace writes.
// It is safe to call Transition from worker goroutines.
type QueueStateRecorder struct {
	mu      sync.Mutex
	dir     string
	path    string
	state   QueueRecord
	lastErr error
}

// NewQueueStateRecorder creates and initially persists a queue record.
func NewQueueStateRecorder(dir string, concurrency int, cwd string, labels []string, tasks []QueueTask) (*QueueStateRecorder, error) {
	if dir == "" {
		dir = StateDir()
	}
	if concurrency < 1 {
		concurrency = 1
	}
	now := time.Now()
	id := fmt.Sprintf("%x-%d-%d", now.UnixNano(), os.Getpid(), queueIDCounter.Add(1))
	labels = normaliseTags(labels)
	if labels == nil {
		labels = []string{}
	}
	record := QueueRecord{
		ID: id, PID: os.Getpid(), StartedAt: now, UpdatedAt: now,
		Concurrency: concurrency, Cwd: cwd, Labels: append([]string{}, labels...),
		Tasks: make([]QueueTaskRecord, len(tasks)),
	}
	for i, task := range tasks {
		tags := normaliseTags(append(append([]string(nil), labels...), task.Tags...))
		if tags == nil {
			tags = []string{}
		}
		record.Tasks[i] = QueueTaskRecord{
			Index: i + 1, PromptPreview: queuePromptPreview(task.Prompt), Tags: append([]string{}, tags...), State: QueueStateQueued,
		}
	}
	r := &QueueStateRecorder{dir: dir, path: filepath.Join(dir, queueFileBase(id)+".json"), state: record}
	if err := r.write(); err != nil {
		return nil, err
	}
	return r, nil
}

// Transition applies and persists a transition from RunQueueTracked.
func (r *QueueStateRecorder) Transition(transition QueueTransition) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if transition.Index < 0 || transition.Index >= len(r.state.Tasks) {
		return
	}
	task := &r.state.Tasks[transition.Index]
	switch transition.State {
	case QueueStateQueued:
		task.State = QueueStateQueued
	case QueueStateRunning, QueueStateRetrying:
		task.State = QueueStateRunning
		if transition.ThreadID == "" && transition.State == QueueStateRetrying {
			task.ThreadID = ""
		} else if transition.ThreadID != "" {
			task.ThreadID = transition.ThreadID
		}
		if task.StartedAt == nil && transition.StartedAt != nil {
			t := *transition.StartedAt
			task.StartedAt = &t
		}
	case QueueStateCompleted, QueueStateFailed:
		task.State = transition.State
		if transition.ThreadID != "" {
			task.ThreadID = transition.ThreadID
		}
		if task.StartedAt == nil && transition.StartedAt != nil {
			t := *transition.StartedAt
			task.StartedAt = &t
		}
		if transition.FinishedAt != nil {
			t := *transition.FinishedAt
			task.FinishedAt = &t
		}
	default:
		return
	}
	if transition.Attempts > 0 {
		task.Attempts = transition.Attempts
	}
	r.state.UpdatedAt = time.Now()
	if err := r.writeLocked(); err != nil {
		r.lastErr = err
	}
}

// Snapshot returns an independent copy of the current queue state.
func (r *QueueStateRecorder) Snapshot() QueueRecord {
	if r == nil {
		return QueueRecord{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return cloneQueueRecord(r.state)
}

// Err returns the most recent persistence error, if any.
func (r *QueueStateRecorder) Err() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastErr
}

func (r *QueueStateRecorder) write() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.writeLocked()
}

func (r *QueueStateRecorder) writeLocked() error {
	if err := os.MkdirAll(r.dir, 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(r.state, "", "  ")
	if err != nil {
		return err
	}
	tmp := r.path + fmt.Sprintf(".tmp%d", os.Getpid())
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, r.path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// LoadQueue loads one queue by id from dir (empty means StateDir).
func LoadQueue(dir, id string) (*QueueRecord, error) {
	if dir == "" {
		dir = StateDir()
	}
	id = strings.TrimSuffix(strings.TrimPrefix(id, "queue-"), ".json")
	b, err := os.ReadFile(filepath.Join(dir, queueFileBase(id)+".json"))
	if err != nil {
		return nil, err
	}
	var q QueueRecord
	if err := json.Unmarshal(b, &q); err != nil {
		return nil, err
	}
	if q.ID == "" {
		q.ID = id
	}
	q.Stale = q.IsStale()
	return &q, nil
}

// ListQueues loads all valid queue state files, newest updated first.
func ListQueues(dir string) ([]QueueRecord, error) {
	if dir == "" {
		dir = StateDir()
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var queues []QueueRecord
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), "queue-") || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			continue
		}
		var q QueueRecord
		if json.Unmarshal(b, &q) != nil || q.ID == "" {
			continue
		}
		q.Stale = q.IsStale()
		queues = append(queues, q)
	}
	sort.Slice(queues, func(i, j int) bool { return queues[i].UpdatedAt.After(queues[j].UpdatedAt) })
	return queues, nil
}

// IsStale reports whether unfinished work belongs to a process that is gone.
func (q QueueRecord) IsStale() bool {
	return !q.IsFinished() && q.PID > 0 && !pidAlive(q.PID)
}

// PruneQueueStates removes stale queue records, and finished records when
// finished is true. It returns the number of queue files removed.
func PruneQueueStates(dir string, finished bool) (int, error) {
	if dir == "" {
		dir = StateDir()
	}
	queues, err := ListQueues(dir)
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, q := range queues {
		if !q.Stale && !(finished && q.IsFinished()) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, queueFileBase(q.ID)+".json")); err == nil {
			removed++
		}
	}
	return removed, nil
}

// FormatQueueStatus formats queue records for `mcodex queue --status`.
func FormatQueueStatus(queues []QueueRecord, now time.Time) string {
	if len(queues) == 0 {
		return "no mcodex queues recorded yet"
	}
	var out strings.Builder
	for qi, q := range queues {
		if qi > 0 {
			out.WriteByte('\n')
		}
		running, queued, done := q.QueueCounts()
		stale := q.Stale || q.IsStale()
		// Finished and stale queues freeze at their last update; only a
		// live queue's elapsed/wait times keep counting to now.
		elapsedEnd := now
		if q.IsFinished() || stale {
			elapsedEnd = q.UpdatedAt
		}
		if elapsedEnd.Before(q.StartedAt) {
			elapsedEnd = q.StartedAt
		}
		state := "active"
		if q.IsFinished() {
			state = "finished"
		} else if stale {
			state = "stale"
		}
		fmt.Fprintf(&out, "queue %s  %s  concurrency %d  running %d/%d  queued %d  done %d/%d  elapsed %s\n",
			q.ID, state, max(1, q.Concurrency), running, max(1, q.Concurrency), queued, done, len(q.Tasks), FormatElapsed(elapsedEnd.Sub(q.StartedAt).Seconds()))
		rows := make([][]string, 0, len(q.Tasks))
		for _, task := range q.Tasks {
			pos := ""
			taskState := task.State
			if stale && (task.State == QueueStateQueued || task.State == QueueStateRunning) {
				taskState = "stale"
			}
			switch task.State {
			case QueueStateQueued:
				if stale {
					pos = "-"
				} else if position, ok := q.PositionInQueue(task.Index); ok {
					if position.Next {
						pos = fmt.Sprintf("#%d next", position.Order)
					} else {
						pos = fmt.Sprintf("#%d after ~%d completion%s", position.Order, position.Completions, plural(position.Completions))
					}
				}
			case QueueStateRunning, QueueStateRetrying:
				pos = "▶"
			case QueueStateCompleted:
				pos = "✓"
			case QueueStateFailed:
				pos = "×"
			default:
				pos = "-"
			}
			elapsed := "-"
			if task.State == QueueStateQueued {
				elapsed = "wait " + FormatElapsed(elapsedEnd.Sub(q.StartedAt).Seconds())
			} else if task.StartedAt != nil {
				end := elapsedEnd
				if task.FinishedAt != nil {
					end = *task.FinishedAt
				}
				if end.Before(*task.StartedAt) {
					end = *task.StartedAt
				}
				elapsed = FormatElapsed(end.Sub(*task.StartedAt).Seconds())
			}
			tags := "-"
			if len(task.Tags) > 0 {
				tags = strings.Join(task.Tags, ",")
			}
			rows = append(rows, []string{pos, fmt.Sprintf("#%d", task.Index), taskState,
				fmt.Sprintf("%d", task.Attempts), elapsed, tags, queuePromptPreview(task.PromptPreview)})
		}
		out.WriteString(formatQueueTaskTable(rows))
	}
	return strings.TrimRight(out.String(), "\n")
}

func formatQueueTaskTable(rows [][]string) string {
	headers := []string{"POSITION", "INDEX", "STATE", "ATTEMPTS", "ELAPSED / WAIT", "TAGS", "PROMPT PREVIEW"}
	widths := make([]int, len(headers))
	for i, h := range headers {
		widths[i] = len([]rune(h))
	}
	for _, row := range rows {
		for i, value := range row {
			if n := len([]rune(value)); n > widths[i] {
				widths[i] = n
			}
		}
	}
	var out strings.Builder
	writeRow := func(row []string) {
		for i, value := range row {
			if i > 0 {
				out.WriteString("  ")
			}
			fmt.Fprintf(&out, "%-*s", widths[i], value)
		}
		out.WriteByte('\n')
	}
	writeRow(headers)
	for _, row := range rows {
		writeRow(row)
	}
	return out.String()
}

// FormatActiveQueueSummary returns compact rows for active, non-stale queues.
func FormatActiveQueueSummary(queues []QueueRecord) []string {
	var out []string
	for _, q := range queues {
		if !q.IsActive() {
			continue
		}
		running, queued, _ := q.QueueCounts()
		next := "-"
		for _, task := range q.Tasks {
			if task.State == QueueStateQueued {
				next = queuePromptPreview(task.PromptPreview)
				break
			}
		}
		out = append(out, fmt.Sprintf("  %s  concurrency %d  %d running, %d queued  next: %s",
			q.ID, q.Concurrency, running, queued, next))
	}
	return out
}

func queuePromptPreview(prompt string) string {
	prompt = strings.Join(strings.Fields(prompt), " ")
	if len([]rune(prompt)) > 72 {
		return string([]rune(prompt)[:71]) + "…"
	}
	if prompt == "" {
		return "-"
	}
	return prompt
}

func queueFileBase(id string) string {
	return "queue-" + statusFileBase(id)
}

func cloneQueueRecord(q QueueRecord) QueueRecord {
	q.Labels = append([]string(nil), q.Labels...)
	q.Tasks = append([]QueueTaskRecord(nil), q.Tasks...)
	for i := range q.Tasks {
		q.Tasks[i].Tags = append([]string(nil), q.Tasks[i].Tags...)
		if q.Tasks[i].StartedAt != nil {
			v := *q.Tasks[i].StartedAt
			q.Tasks[i].StartedAt = &v
		}
		if q.Tasks[i].FinishedAt != nil {
			v := *q.Tasks[i].FinishedAt
			q.Tasks[i].FinishedAt = &v
		}
	}
	return q
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}
