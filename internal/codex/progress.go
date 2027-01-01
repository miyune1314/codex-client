package codex

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"
)

// FormatElapsed renders seconds as MM:SS (or H:MM:SS past an hour).
func FormatElapsed(seconds float64) string {
	s := int(seconds)
	if s < 0 {
		s = 0
	}
	if s < 3600 {
		return fmt.Sprintf("%02d:%02d", s/60, s%60)
	}
	return fmt.Sprintf("%d:%02d:%02d", s/3600, (s%3600)/60, s%60)
}

// ProgressBar renders "██████░░░░ 2/4 (50%)"; empty when total <= 0.
func ProgressBar(done, total int) string {
	return progressBarWidth(done, total, 10)
}

func progressBarWidth(done, total, width int) string {
	if total <= 0 || width <= 0 {
		return ""
	}
	// done comes from persisted status records, which may be corrupt or
	// hand-edited (done > total, negative): clamp the bar and percent
	// instead of panicking on a negative Repeat count. The raw counts
	// stay visible so the inconsistency is not hidden. Float math also
	// avoids width*done overflowing on absurd values.
	ratio := min(max(float64(done)/float64(total), 0), 1)
	filled := int(math.Round(float64(width) * ratio))
	pct := int(math.Round(100 * ratio))
	return strings.Repeat("█", filled) + strings.Repeat("░", width-filled) +
		fmt.Sprintf(" %d/%d (%d%%)", done, total, pct)
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

func getMap(m map[string]any, key string) map[string]any {
	if v, ok := m[key].(map[string]any); ok {
		return v
	}
	return nil
}

func getStr(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func getList(m map[string]any, key string) []any {
	if v, ok := m[key].([]any); ok {
		return v
	}
	return nil
}

// SummarizeEvent is a one-line human progress summary ("" = too noisy).
func SummarizeEvent(method string, params map[string]any) string {
	switch method {
	case "item/started":
		item := getMap(params, "item")
		switch getStr(item, "type") {
		case "commandExecution":
			return "▶ command: " + truncate(getStr(item, "command"), 160)
		case "fileChange":
			return "▶ fileChange: " + truncate(strings.Join(changePaths(item), ", "), 160)
		case "agentMessage", "reasoning", "userMessage":
			return ""
		default:
			t := getStr(item, "type")
			if t == "" {
				t = "?"
			}
			return "▶ " + t
		}
	case "item/completed":
		item := getMap(params, "item")
		switch getStr(item, "type") {
		case "commandExecution":
			return fmt.Sprintf("✔ command exit=%v %s", item["exitCode"], truncate(getStr(item, "command"), 120))
		case "agentMessage", "reasoning", "userMessage":
			return ""
		default:
			t := getStr(item, "type")
			if t == "" {
				t = "?"
			}
			return "✔ " + t
		}
	case "turn/plan/updated":
		steps := getList(params, "plan")
		done, cur := planProgress(steps)
		line := fmt.Sprintf("☰ plan %d/%d", done, len(steps))
		if cur != "" {
			line += " · " + truncate(cur, 100)
		}
		return line
	case "turn/diff/updated":
		return fmt.Sprintf("± diff %d lines", len(strings.Split(getStr(params, "diff"), "\n")))
	case "thread/tokenUsage/updated":
		usage := getMap(getMap(params, "tokenUsage"), "total")
		if len(usage) > 0 {
			return fmt.Sprintf("◔ tokens in=%v out=%v", usage["inputTokens"], usage["outputTokens"])
		}
		return ""
	case "turn/started", "thread/started":
		return "● " + method
	case "error":
		b, _ := json.Marshal(params)
		return "✖ error: " + truncate(string(b), 200)
	}
	return ""
}

func changePaths(item map[string]any) []string {
	var paths []string
	for _, c := range getList(item, "changes") {
		if cm, ok := c.(map[string]any); ok {
			paths = append(paths, getStr(cm, "path"))
		}
	}
	return paths
}

func planProgress(steps []any) (done int, current string) {
	for _, s := range steps {
		sm, ok := s.(map[string]any)
		if !ok {
			continue
		}
		switch getStr(sm, "status") {
		case "completed":
			done++
		case "inProgress":
			if current == "" {
				current = getStr(sm, "step")
			}
		}
	}
	return done, current
}

// ProgressTracker turns notifications into milestone lines:
// "[elapsed] stage · plan bar". Feed returns "" for noisy events;
// Heartbeat returns a line when nothing was reported for a while.
type ProgressTracker struct {
	HeartbeatInterval time.Duration
	Clock             func() time.Time

	started      time.Time
	lastReport   time.Time
	stage        string
	lastActivity string
	planDone     int
	planTotal    int
	commands     int
	files        int
	milestones   []Milestone
}

// Milestone is one recorded progress line, kept for status queries.
type Milestone struct {
	At      time.Time `json:"at"`
	Elapsed string    `json:"elapsed"`
	Line    string    `json:"line"`
}

// maxMilestones caps the recorded history so status files stay small.
const maxMilestones = 20

// ProgressSnapshot is a point-in-time view of a tracker, for persistence.
type ProgressSnapshot struct {
	StartedAt    time.Time
	Stage        string
	LastActivity string
	PlanDone     int
	PlanTotal    int
	Commands     int
	Files        int
	Milestones   []Milestone
}

// Snapshot returns the tracker's current state.
func (t *ProgressTracker) Snapshot() ProgressSnapshot {
	ms := make([]Milestone, len(t.milestones))
	copy(ms, t.milestones)
	return ProgressSnapshot{
		StartedAt: t.started, Stage: t.stage, LastActivity: t.lastActivity,
		PlanDone: t.planDone, PlanTotal: t.planTotal,
		Commands: t.commands, Files: t.files, Milestones: ms,
	}
}

func NewProgressTracker(heartbeat time.Duration) *ProgressTracker {
	now := time.Now()
	return &ProgressTracker{
		HeartbeatInterval: heartbeat,
		Clock:             time.Now,
		started:           now,
		lastReport:        now,
		stage:             "starting",
	}
}

func (t *ProgressTracker) line(what string) string {
	now := t.Clock()
	t.lastReport = now
	elapsed := FormatElapsed(now.Sub(t.started).Seconds())
	parts := []string{fmt.Sprintf("[%s] %s", elapsed, what)}
	if t.planTotal > 0 {
		parts = append(parts, ProgressBar(t.planDone, t.planTotal))
	}
	out := strings.Join(parts, " · ")
	t.milestones = append(t.milestones, Milestone{At: now, Elapsed: elapsed, Line: out})
	if len(t.milestones) > maxMilestones {
		t.milestones = t.milestones[len(t.milestones)-maxMilestones:]
	}
	return out
}

func (t *ProgressTracker) Feed(method string, params map[string]any) string {
	switch method {
	case "turn/started":
		t.stage = "running"
		return t.line("● turn started")
	case "turn/plan/updated":
		steps := getList(params, "plan")
		t.planTotal = len(steps)
		t.planDone, _ = planProgress(steps)
		_, cur := planProgress(steps)
		if cur != "" {
			t.stage = cur
		}
		t.lastActivity = cur
		what := "☰ plan"
		if cur != "" {
			what += ": " + truncate(cur, 100)
		}
		return t.line(what)
	case "item/started":
		item := getMap(params, "item")
		switch getStr(item, "type") {
		case "commandExecution":
			t.commands++
			t.lastActivity = "command: " + truncate(getStr(item, "command"), 100)
			return t.line("▶ " + t.lastActivity)
		case "fileChange":
			paths := changePaths(item)
			t.files += len(paths)
			t.lastActivity = "editing " + truncate(strings.Join(paths, ", "), 100)
			return t.line("▶ " + t.lastActivity)
		case "agentMessage":
			t.stage = "writing reply"
		}
		return ""
	case "item/completed":
		item := getMap(params, "item")
		if getStr(item, "type") == "commandExecution" {
			t.lastActivity = fmt.Sprintf("command exit=%v", item["exitCode"])
			return t.line(fmt.Sprintf("✔ %s (%d commands so far)", t.lastActivity, t.commands))
		}
		return ""
	case "turn/diff/updated":
		n := len(strings.Split(getStr(params, "diff"), "\n"))
		t.lastActivity = fmt.Sprintf("diff %d lines", n)
		return t.line("± " + t.lastActivity)
	case "turn/completed":
		turn := getMap(params, "turn")
		status := getStr(turn, "status")
		if status == "" {
			status = "completed"
		}
		return t.line(fmt.Sprintf("■ turn %s (%d commands, %d file changes)", status, t.commands, t.files))
	case "error":
		raw := params["error"]
		if raw == nil {
			raw = params
		}
		return t.line("✖ error: " + truncate(ErrorMessage(raw), 160))
	}
	return ""
}

func (t *ProgressTracker) Heartbeat() string {
	now := t.Clock()
	if t.HeartbeatInterval <= 0 || now.Sub(t.lastReport) < t.HeartbeatInterval {
		return ""
	}
	what := "… still working: " + t.stage
	if t.lastActivity != "" {
		what += " · last: " + truncate(t.lastActivity, 100)
	}
	return t.line(what)
}

// FormatThreadRow is a one-line thread summary: short id, updated, status,
// cwd, title.
func FormatThreadRow(thread map[string]any) string {
	tid := getStr(thread, "id")
	updated, _ := thread["updatedAt"].(float64)
	if updated == 0 {
		updated, _ = thread["createdAt"].(float64)
	}
	when := "    --:--"
	if updated != 0 {
		when = time.Unix(int64(updated), 0).Format("01-02 15:04")
	}
	status := "active"
	if archived, _ := thread["archived"].(bool); archived {
		status = "archived"
	} else if sm := getMap(thread, "status"); sm != nil {
		if s := getStr(sm, "type"); s != "" {
			status = s
		}
	} else if s := getStr(thread, "status"); s != "" {
		status = s
	}
	title := getStr(thread, "name")
	if title == "" {
		title = getStr(thread, "preview")
	}
	title = truncate(strings.ReplaceAll(title, "\n", " "), 80)
	if len([]rune(tid)) > 13 {
		tid = string([]rune(tid)[:13])
	}
	return strings.TrimRight(fmt.Sprintf("%s  %s  %-9s %s  %s", tid, when, status, getStr(thread, "cwd"), title), " ")
}
