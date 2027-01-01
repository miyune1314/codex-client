package codex

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Task states recorded in status files.
const (
	StateRunning     = "running"
	StateCompleted   = "completed"
	StateFailed      = "failed"
	StateInterrupted = "interrupted"
)

// staleAfter: a running task whose status file has not been touched for
// this long is reported stale even if its pid still exists (pid reuse,
// wedged process). WaitTurn refreshes the file at least every heartbeat
// slice (<=15s by default), so 90s of silence means something is wrong.
const staleAfter = 90 * time.Second

// maxStatusFiles caps how many task status files are kept.
const maxStatusFiles = 50

// TaskStatus is the persisted progress of one run/review turn, queryable
// at any time via `mcodex status` while the task is still running.
type TaskStatus struct {
	ThreadID     string      `json:"threadId"`
	TurnID       string      `json:"turnId,omitempty"`
	PID          int         `json:"pid"`
	Cwd          string      `json:"cwd,omitempty"`
	Model        string      `json:"model,omitempty"`    // effective model (flag or config.toml)
	Effort       string      `json:"effort,omitempty"`   // effective reasoning effort
	Provider     string      `json:"provider,omitempty"` // model_provider from config.toml
	BaseURL      string      `json:"baseUrl,omitempty"`  // provider endpoint, credentials stripped
	Label        string      `json:"label,omitempty"`    // prompt/review preview
	Tags         []string    `json:"tags,omitempty"`     // user labels (--label)
	Attempts     int         `json:"attempts,omitempty"`
	TimedOut     bool        `json:"timedOut,omitempty"`
	AnswerPath   string      `json:"answerPath,omitempty"`
	DiffPath     string      `json:"diffPath,omitempty"`
	State        string      `json:"state"` // running|completed|failed|interrupted
	Stage        string      `json:"stage,omitempty"`
	LastActivity string      `json:"lastActivity,omitempty"`
	PlanDone     int         `json:"planDone"`
	PlanTotal    int         `json:"planTotal"`
	Commands     int         `json:"commands"`
	Files        int         `json:"files"`
	StartedAt    time.Time   `json:"startedAt"`
	UpdatedAt    time.Time   `json:"updatedAt"`
	FinishedAt   *time.Time  `json:"finishedAt,omitempty"`
	Error        string      `json:"error,omitempty"`
	Milestones   []Milestone `json:"milestones,omitempty"`

	// Stale is computed on read, never persisted: running on paper but
	// the owning process is gone or has stopped reporting.
	Stale bool `json:"stale,omitempty"`
}

// Elapsed is wall time from start to finish (or to now while running).
// A stale task freezes at its last update: the owning process is gone or
// wedged, so counting to now would report hours for a task that died
// minutes in.
func (s *TaskStatus) Elapsed(now time.Time) time.Duration {
	end := now
	if s.FinishedAt != nil {
		end = *s.FinishedAt
	} else if s.Stale || s.IsStale(now) {
		end = s.UpdatedAt
	}
	if end.Before(s.StartedAt) {
		return 0
	}
	return end.Sub(s.StartedAt)
}

// IsStale reports whether a "running" status can no longer be trusted.
func (s *TaskStatus) IsStale(now time.Time) bool {
	if s.State != StateRunning {
		return false
	}
	if now.Sub(s.UpdatedAt) > staleAfter {
		return true
	}
	return s.PID > 0 && !pidAlive(s.PID)
}

// StateDir is where task status files live: $MCODEX_STATE_DIR, else
// $XDG_STATE_HOME/mcodex, else ~/.local/state/mcodex.
func StateDir() string {
	if d := os.Getenv("MCODEX_STATE_DIR"); d != "" {
		return d
	}
	if d := os.Getenv("XDG_STATE_HOME"); d != "" {
		return filepath.Join(d, "mcodex")
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(os.TempDir(), "mcodex-state")
	}
	return filepath.Join(home, ".local", "state", "mcodex")
}

// statusRecorder persists one task's progress as events arrive. Writes
// are atomic (tmp file + rename) so a concurrent `mcodex status` never
// reads a torn file. All errors are swallowed: status reporting must
// never break the task itself.
type statusRecorder struct {
	dir    string
	status TaskStatus
	now    func() time.Time
}

// TaskMeta is the effective model configuration recorded with a task.
type TaskMeta struct {
	Model    string
	Effort   string
	Provider string
	BaseURL  string
}

// ResolveTaskMeta fills empty model/effort from config.toml so status
// always shows what actually ran, not just what was passed on the CLI.
func ResolveTaskMeta(model, effort string) TaskMeta {
	cfg := ReadCodexConfig()
	if model == "" {
		model = cfg.Model
	}
	if effort == "" {
		effort = cfg.Effort
	}
	return TaskMeta{Model: model, Effort: effort, Provider: cfg.Provider, BaseURL: cfg.BaseURL}
}

func newStatusRecorder(dir, threadID, turnID, cwd, label string, tags []string, attempt int, meta ...TaskMeta) *statusRecorder {
	if dir == "" {
		dir = StateDir()
	}
	now := time.Now()
	var m TaskMeta
	if len(meta) > 0 {
		m = meta[0]
	}
	r := &statusRecorder{dir: dir, now: time.Now, status: TaskStatus{
		Model: m.Model, Effort: m.Effort, Provider: m.Provider, BaseURL: m.BaseURL,
		ThreadID: threadID, TurnID: turnID, PID: os.Getpid(),
		Cwd: cwd, Label: truncate(strings.ReplaceAll(label, "\n", " "), 120),
		Tags: normaliseTags(tags), Attempts: attempt,
		State: StateRunning, Stage: "starting",
		StartedAt: now, UpdatedAt: now,
	}}
	r.write()
	pruneStatusDir(dir)
	return r
}

// update refreshes the file from the tracker (called on every milestone
// and on heartbeat ticks so UpdatedAt stays fresh during silence).
func (r *statusRecorder) update(t *ProgressTracker) {
	if r == nil {
		return
	}
	snap := t.Snapshot()
	r.status.Stage = snap.Stage
	r.status.LastActivity = snap.LastActivity
	r.status.PlanDone = snap.PlanDone
	r.status.PlanTotal = snap.PlanTotal
	r.status.Commands = snap.Commands
	r.status.Files = snap.Files
	r.status.Milestones = snap.Milestones
	r.status.UpdatedAt = r.now()
	r.write()
}

// finish writes the terminal state.
func (r *statusRecorder) finish(t *ProgressTracker, state, errText string) {
	if r == nil {
		return
	}
	if t != nil {
		snap := t.Snapshot()
		r.status.Stage = snap.Stage
		r.status.LastActivity = snap.LastActivity
		r.status.PlanDone = snap.PlanDone
		r.status.PlanTotal = snap.PlanTotal
		r.status.Commands = snap.Commands
		r.status.Files = snap.Files
		r.status.Milestones = snap.Milestones
	}
	now := r.now()
	r.status.State = state
	r.status.Error = errText
	r.status.UpdatedAt = now
	r.status.FinishedAt = &now
	r.write()
}

// finishWithResult persists the final answer and diff next to the status
// file (<thread>.answer.txt / <thread>.diff) and records their paths.
func (r *statusRecorder) finishWithResult(t *ProgressTracker, state, errText string, res *TurnResult) (string, string) {
	if r == nil {
		return "", ""
	}
	if res != nil {
		r.status.TimedOut = res.TimedOut
		base := strings.TrimSuffix(r.path(), ".json")
		if err := os.MkdirAll(r.dir, 0o755); err == nil {
			if res.FinalText != "" {
				p := base + ".answer.txt"
				if os.WriteFile(p, []byte(res.FinalText+"\n"), 0o644) == nil {
					r.status.AnswerPath = p
				}
			}
			if res.Diff != "" {
				p := base + ".diff"
				if os.WriteFile(p, []byte(res.Diff), 0o644) == nil {
					r.status.DiffPath = p
				}
			}
		}
	}
	r.finish(t, state, errText)
	return r.status.AnswerPath, r.status.DiffPath
}

func normaliseTags(tags []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, t := range tags {
		for _, part := range strings.Split(t, ",") {
			part = strings.TrimSpace(part)
			if part != "" && !seen[part] {
				seen[part] = true
				out = append(out, part)
			}
		}
	}
	return out
}

// FilterStatuses keeps tasks matching all given labels (empty = all) and,
// if runningOnly, only state=running (stale included, marked as such).
func FilterStatuses(all []TaskStatus, labels []string, runningOnly bool) []TaskStatus {
	want := normaliseTags(labels)
	var out []TaskStatus
	for _, s := range all {
		if runningOnly && s.State != StateRunning {
			continue
		}
		ok := true
		for _, w := range want {
			found := false
			for _, t := range s.Tags {
				if t == w {
					found = true
				}
			}
			if !found {
				ok = false
			}
		}
		if ok {
			out = append(out, s)
		}
	}
	return out
}

func (r *statusRecorder) path() string {
	// Thread ids are uuid-like; sanitise anyway before using as filename.
	return filepath.Join(r.dir, statusFileBase(r.status.ThreadID)+".json")
}

func (r *statusRecorder) write() {
	if err := os.MkdirAll(r.dir, 0o755); err != nil {
		return
	}
	b, err := json.MarshalIndent(r.status, "", "  ")
	if err != nil {
		return
	}
	tmp := r.path() + fmt.Sprintf(".tmp%d", os.Getpid())
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return
	}
	if err := os.Rename(tmp, r.path()); err != nil {
		_ = os.Remove(tmp)
	}
}

// pruneStatusDir keeps only the newest maxStatusFiles status files and
// sweeps side files whose status file is gone. Retention used to delete
// only the .json, leaving every pruned task's .answer.txt/.diff behind
// forever; a crash mid-write likewise orphaned .json.tmp<PID> files.
// Side files are only swept once older than staleAfter so a task that
// is finishing right now is never raced.
func pruneStatusDir(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type f struct {
		name string
		mod  time.Time
	}
	var files []f
	jsonBases := map[string]bool{}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if strings.HasSuffix(e.Name(), ".json") {
			jsonBases[strings.TrimSuffix(e.Name(), ".json")] = true
		}
	}
	now := time.Now()
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.Contains(name, ".json.tmp") {
			if info, err := e.Info(); err == nil && now.Sub(info.ModTime()) > staleAfter {
				_ = os.Remove(filepath.Join(dir, name))
			}
			continue
		}
		if base, ok := strings.CutSuffix(name, ".answer.txt"); ok {
			if !jsonBases[base] {
				removeIfOld(dir, name, e, now)
			}
			continue
		}
		if base, ok := strings.CutSuffix(name, ".diff"); ok {
			if !jsonBases[base] {
				removeIfOld(dir, name, e, now)
			}
			continue
		}
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		var status TaskStatus
		if json.Unmarshal(b, &status) != nil || status.ThreadID == "" {
			continue
		}
		if info, err := e.Info(); err == nil {
			files = append(files, f{name, info.ModTime()})
		}
	}
	if len(files) <= maxStatusFiles {
		return
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod.After(files[j].mod) })
	for _, old := range files[maxStatusFiles:] {
		base := filepath.Join(dir, strings.TrimSuffix(old.name, ".json"))
		_ = os.Remove(base + ".json")
		_ = os.Remove(base + ".answer.txt")
		_ = os.Remove(base + ".diff")
	}
}

func removeIfOld(dir, name string, e os.DirEntry, now time.Time) {
	if info, err := e.Info(); err == nil && now.Sub(info.ModTime()) > staleAfter {
		_ = os.Remove(filepath.Join(dir, name))
	}
}

// ListStatuses reads all task statuses in dir ("" = StateDir), newest
// update first, with Stale computed.
func ListStatuses(dir string) ([]TaskStatus, error) {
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
	now := time.Now()
	var out []TaskStatus
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		var s TaskStatus
		if json.Unmarshal(b, &s) != nil || s.ThreadID == "" {
			continue
		}
		s.Stale = s.IsStale(now)
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	return out, nil
}

// ResolveStatus finds one task by full thread id, unique prefix, or
// "last"/"latest" (most recently updated).
func ResolveStatus(dir, ref string) (*TaskStatus, error) {
	all, err := ListStatuses(dir)
	if err != nil {
		return nil, err
	}
	if len(all) == 0 {
		return nil, fmt.Errorf("no mcodex task status recorded yet (state dir: %s)", stateDirOr(dir))
	}
	if ref == "last" || ref == "latest" {
		return &all[0], nil
	}
	var matches []*TaskStatus
	for i := range all {
		if all[i].ThreadID == ref {
			return &all[i], nil
		}
		if strings.HasPrefix(all[i].ThreadID, ref) {
			matches = append(matches, &all[i])
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return nil, fmt.Errorf("no task status matches %q (try `mcodex status` to list)", ref)
	default:
		var ids []string
		for _, m := range matches {
			ids = append(ids, m.ThreadID)
		}
		if len(ids) > 5 {
			ids = ids[:5]
		}
		return nil, fmt.Errorf("ambiguous thread prefix %q: %s", ref, strings.Join(ids, ", "))
	}
}

func stateDirOr(dir string) string {
	if dir != "" {
		return dir
	}
	return StateDir()
}

// PruneStatuses deletes status files (plus saved answer/diff) for stale
// running tasks; with finished=true also completed/failed/interrupted
// ones. Returns how many tasks were removed.
func PruneStatuses(dir string, finished bool) (int, error) {
	if dir == "" {
		dir = StateDir()
	}
	all, err := ListStatuses(dir)
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, s := range all {
		if !s.Stale && !(finished && s.State != StateRunning) {
			continue
		}
		base := filepath.Join(dir, statusFileBase(s.ThreadID))
		ok := os.Remove(base+".json") == nil
		_ = os.Remove(base + ".answer.txt")
		_ = os.Remove(base + ".diff")
		if ok {
			removed++
		}
	}
	return removed, nil
}

func statusFileBase(threadID string) string {
	return strings.Map(func(c rune) rune {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' {
			return c
		}
		return '_'
	}, threadID)
}

var statusTableHeaders = []string{"ID", "STATE", "ELAPSED", "LABEL / TAGS", "MODEL / EFFORT", "STAGE", "PROMPT PREVIEW"}

func statusDisplayCells(s TaskStatus, now time.Time) []string {
	state := s.State
	if s.Stale {
		state = "stale"
	}
	id := truncate(s.ThreadID, 13)
	tags := "-"
	if len(s.Tags) > 0 {
		tags = "[" + strings.Join(s.Tags, ",") + "]"
	}
	model := "-"
	if s.Model != "" && s.Effort != "" {
		model = s.Model + "/" + s.Effort
	} else if s.Model != "" {
		model = s.Model
	} else if s.Effort != "" {
		model = "- / " + s.Effort
	}
	stage := s.Stage
	if stage == "" {
		stage = s.LastActivity
	}
	if s.PlanTotal > 0 {
		if stage != "" {
			stage += " · "
		}
		stage += fmt.Sprintf("plan %d/%d", s.PlanDone, s.PlanTotal)
	}
	if stage == "" {
		stage = "-"
	}
	prompt := strings.Join(strings.Fields(s.Label), " ")
	if prompt == "" {
		prompt = "-"
	}
	return []string{id, state, FormatElapsed(s.Elapsed(now).Seconds()),
		truncate(tags, 40), truncate(model, 32), truncate(stage, 48), truncate(prompt, 60)}
}

// FormatStatusTable renders a header and aligned task rows for `mcodex status`.
func FormatStatusTable(statuses []TaskStatus, now time.Time) string {
	widths := make([]int, len(statusTableHeaders))
	for i, header := range statusTableHeaders {
		widths[i] = len([]rune(header))
	}
	rows := make([][]string, len(statuses))
	for i, status := range statuses {
		rows[i] = statusDisplayCells(status, now)
		for column, value := range rows[i] {
			if width := len([]rune(value)); width > widths[column] {
				widths[column] = width
			}
		}
	}
	var out strings.Builder
	write := func(row []string) {
		for i, cell := range row {
			if i > 0 {
				out.WriteString("  ")
			}
			fmt.Fprintf(&out, "%-*s", widths[i], cell)
		}
		out.WriteByte('\n')
	}
	write(statusTableHeaders)
	for _, row := range rows {
		write(row)
	}
	return strings.TrimRight(out.String(), "\n")
}

// FormatStatusRow is a one-line task summary for callers that need one row.
// The CLI uses FormatStatusTable so widths are computed across all rows.
func FormatStatusRow(s TaskStatus, now time.Time) string {
	return strings.TrimRight(formatOneStatusRow(statusDisplayCells(s, now)), " ")
}

func formatOneStatusRow(row []string) string {
	widths := make([]int, len(statusTableHeaders))
	for i, header := range statusTableHeaders {
		widths[i] = len([]rune(header))
	}
	var out strings.Builder
	for i, cell := range row {
		if i > 0 {
			out.WriteString("  ")
		}
		fmt.Fprintf(&out, "%-*s", widths[i], cell)
	}
	return out.String()
}
