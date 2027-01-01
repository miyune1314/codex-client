// mcodex — drive Codex via app-server with live progress + steer/interrupt.
//
//	mcodex run [--cwd DIR] [--effort E] [--model M] [--plan] [--thread ID]
//	           [--events F.jsonl] [--diff-out F] [--json] PROMPT...
//	mcodex review [--cwd DIR] [--base BRANCH | --commit SHA | --instructions TEXT]
//	mcodex threads [--cwd DIR] [--search TEXT] [--limit N] [--archived]
//	mcodex thread show|fork|archive|unarchive|compact ID | name ID NAME
//	mcodex models | usage | limits | config | skills | mcp
//	mcodex diff [--cwd DIR]            # gitDiffToRemote unified diff
//	mcodex search-files QUERY [--cwd DIR]
//
// run/review: milestone progress (elapsed, plan bar, heartbeat) -> stderr
// live, final answer -> stdout. --thread accepts a full id, unique prefix,
// or 'last'. While running, stdin lines control the turn: /steer <text>,
// /interrupt. Errors print a category + next step; MCODEX_VERBOSE=1 adds
// the raw detail.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/miyune1314/codex-client/internal/codex"
)

const usage = `mcodex — drive Codex via app-server with live progress + steer/interrupt.

  mcodex run [--cwd DIR] [--effort E] [--model M] [--plan] [--thread ID]
             [--label TAG]... [--timeout 90s|10m|600]
             [--events F.jsonl] [--diff-out F] [--json] PROMPT...
  mcodex queue [--concurrency N] [--cwd DIR] [--label TAG]...
             [--timeout 10m] FILE   # one prompt per line, or JSON lines
  mcodex queue --status [--json]    # inspect saved queue runs
  mcodex review [--cwd DIR] [--base BRANCH | --commit SHA | --instructions TEXT]
  mcodex status [--json] [--limit N] [--label TAG]... [--running]
             [THREAD_ID|PREFIX|last]
  mcodex status --prune [--finished]   # delete stale (and finished) task/queue records
  mcodex threads [--cwd DIR] [--search TEXT] [--limit N] [--archived]
  mcodex thread show|fork|archive|unarchive|compact ID | name ID NAME
  mcodex models | usage | limits | config | skills | mcp
  mcodex diff [--cwd DIR]
  mcodex search-files QUERY [--cwd DIR]
  mcodex version
`

func main() {
	os.Exit(run(os.Args[1:]))
}

func fail(err error) int {
	if ce, ok := err.(*codex.CodexError); ok {
		fmt.Fprintln(os.Stderr, ce.Friendly(os.Getenv("MCODEX_VERBOSE") != ""))
	} else if te, ok := err.(*codex.TimeoutError); ok {
		fmt.Fprintln(os.Stderr, te.Friendly(os.Getenv("MCODEX_VERBOSE") != ""))
	} else {
		fmt.Fprintln(os.Stderr, "error:", err)
	}
	return 1
}

func progress(line string) { fmt.Fprintln(os.Stderr, line) }

// labelList collects repeatable --label flags (comma-separated ok).
type labelList []string

func (l *labelList) String() string { return strings.Join(*l, ",") }
func (l *labelList) Set(v string) error {
	for _, part := range strings.Split(v, ",") {
		if part = strings.TrimSpace(part); part != "" {
			*l = append(*l, part)
		}
	}
	return nil
}

// statusCmd reads persisted task progress; it never starts the
// app-server, so it is safe to poll while tasks run elsewhere.
func statusCmd(args []string) int {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	jsonOut := fs.Bool("json", false, "")
	limit := fs.Int("limit", 10, "")
	running := fs.Bool("running", false, "")
	prune := fs.Bool("prune", false, "")
	finished := fs.Bool("finished", false, "")
	var labels labelList
	fs.Var(&labels, "label", "")
	// Accept flags after the positional ref too (`status last --json`):
	// flag.Parse stops at the first non-flag, so loop until exhausted.
	var positional []string
	for len(args) > 0 {
		if err := fs.Parse(args); err != nil {
			return 2
		}
		if fs.NArg() == 0 {
			break
		}
		positional = append(positional, fs.Arg(0))
		args = fs.Args()[1:]
	}
	// Reject arguments that would otherwise be silently ignored:
	// a second ref, --finished without --prune (it deletes nothing
	// on its own), a ref alongside --prune (pruning ignores it),
	// and a non-positive --limit (previously meant "no limit").
	if len(positional) > 1 {
		fmt.Fprintf(os.Stderr, "mcodex status: unexpected argument %q\n", positional[1])
		return 2
	}
	if *finished && !*prune {
		fmt.Fprintln(os.Stderr, "mcodex status: --finished only applies with --prune")
		return 2
	}
	if *prune && len(positional) > 0 {
		fmt.Fprintf(os.Stderr, "mcodex status: --prune takes no task ref (got %q)\n", positional[0])
		return 2
	}
	if *limit <= 0 {
		fmt.Fprintln(os.Stderr, "mcodex status: --limit must be a positive number")
		return 2
	}
	now := time.Now()
	if *prune {
		n, err := codex.PruneStatuses("", *finished)
		if err != nil {
			fmt.Fprintln(os.Stderr, "mcodex status --prune:", err)
			return 1
		}
		queuesRemoved, err := codex.PruneQueueStates("", *finished)
		if err != nil {
			fmt.Fprintln(os.Stderr, "mcodex status --prune:", err)
			return 1
		}
		fmt.Fprintf(os.Stderr, "pruned %d task record(s), %d queue record(s)\n", n, queuesRemoved)
		return 0
	}
	if len(positional) > 0 {
		ref := positional[0]
		s, err := codex.ResolveStatus("", ref)
		if err != nil {
			fmt.Fprintln(os.Stderr, "mcodex status:", err)
			return 1
		}
		if *jsonOut {
			printJSON(s, 1<<20)
			return 0
		}
		state := s.State
		if s.Stale {
			state += " (stale: process gone or stopped reporting)"
		}
		fmt.Printf("thread   %s\n", s.ThreadID)
		fmt.Printf("state    %s\n", state)
		fmt.Printf("elapsed  %s  (started %s, updated %s)\n",
			codex.FormatElapsed(s.Elapsed(now).Seconds()),
			s.StartedAt.Format("15:04:05"), s.UpdatedAt.Format("15:04:05"))
		if s.PlanTotal > 0 {
			fmt.Printf("plan     %s\n", codex.ProgressBar(s.PlanDone, s.PlanTotal))
		}
		if s.Stage != "" {
			fmt.Printf("stage    %s\n", s.Stage)
		}
		if s.LastActivity != "" {
			fmt.Printf("last     %s\n", s.LastActivity)
		}
		fmt.Printf("counts   %d commands, %d file changes\n", s.Commands, s.Files)
		if s.Model != "" {
			fmt.Printf("model    %s\n", s.Model)
		}
		if s.Effort != "" {
			fmt.Printf("effort   %s\n", s.Effort)
		}
		if s.Provider != "" {
			fmt.Printf("provider %s\n", s.Provider)
		}
		if s.BaseURL != "" {
			fmt.Printf("base_url %s\n", s.BaseURL)
		}
		if s.Label != "" {
			fmt.Printf("task     %s\n", s.Label)
		}
		if len(s.Tags) > 0 {
			fmt.Printf("labels   %s\n", strings.Join(s.Tags, ", "))
		}
		if s.Attempts > 1 {
			fmt.Printf("attempts %d\n", s.Attempts)
		}
		if s.TimedOut {
			fmt.Println("timeout  yes (turn interrupted by --timeout)")
		}
		if s.AnswerPath != "" {
			fmt.Printf("answer   %s\n", s.AnswerPath)
		}
		if s.DiffPath != "" {
			fmt.Printf("diff     %s\n", s.DiffPath)
		}
		if s.Cwd != "" {
			fmt.Printf("cwd      %s\n", s.Cwd)
		}
		if s.Error != "" {
			fmt.Printf("error    %s\n", s.Error)
		}
		if len(s.Milestones) > 0 {
			fmt.Println("milestones:")
			for _, m := range s.Milestones {
				fmt.Println("  " + m.Line)
			}
		}
		return 0
	}
	all, err := codex.ListStatuses("")
	if err != nil {
		fmt.Fprintln(os.Stderr, "mcodex status:", err)
		return 1
	}
	all = codex.FilterStatuses(all, labels, *running)
	if *limit > 0 && len(all) > *limit {
		all = all[:*limit]
	}
	if *jsonOut {
		if all == nil {
			all = []codex.TaskStatus{}
		}
		printJSON(all, 1<<20)
		return 0
	}
	queues, err := codex.ListQueues("")
	if err != nil {
		fmt.Fprintln(os.Stderr, "mcodex status:", err)
		return 1
	}
	queueSummary := codex.FormatActiveQueueSummary(queues)
	if len(queueSummary) > 0 {
		fmt.Println("active queues:")
		for _, line := range queueSummary {
			fmt.Println(line)
		}
	}
	if len(all) == 0 {
		fmt.Fprintf(os.Stderr, "no mcodex tasks recorded yet (state dir: %s)\n", codex.StateDir())
		return 0
	}
	runningCount := 0
	for _, s := range all {
		if s.State == codex.StateRunning && !s.Stale {
			runningCount++
		}
	}
	fmt.Fprintf(os.Stderr, "%d task(s), %d running\n", len(all), runningCount)
	fmt.Println(codex.FormatStatusTable(all, now))
	fmt.Fprintln(os.Stderr, `detail: mcodex status <short-id|last>`)
	return 0
}

// queueCmd runs prompts from a file with bounded concurrency; failed
// tasks retry once. Progress per task is in `mcodex status`.
func queueCmd(args []string) int {
	fs := flag.NewFlagSet("queue", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	status := fs.Bool("status", false, "")
	jsonOut := fs.Bool("json", false, "")
	concurrency := fs.Int("concurrency", 2, "")
	cwdFlag := fs.String("cwd", "", "")
	effort := fs.String("effort", "", "")
	model := fs.String("model", "", "")
	sandbox := fs.String("sandbox", "workspace-write", "")
	timeout := fs.String("timeout", "3600", "")
	heartbeat := fs.Float64("heartbeat", 15, "")
	var labels labelList
	fs.Var(&labels, "label", "")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	// A non-positive concurrency used to be silently clamped to 1, so
	// `--concurrency 0` (or a typo'd negative) ran serially with no
	// hint the value was not what was asked for.
	if *concurrency < 1 {
		fmt.Fprintln(os.Stderr, "mcodex queue: --concurrency must be a positive number")
		return 2
	}
	if *status {
		if fs.NArg() != 0 {
			fmt.Fprintln(os.Stderr, "usage: mcodex queue --status [--json]")
			return 2
		}
		queues, err := codex.ListQueues("")
		if err != nil {
			fmt.Fprintln(os.Stderr, "mcodex queue --status:", err)
			return 1
		}
		if *jsonOut {
			if queues == nil {
				queues = []codex.QueueRecord{}
			}
			printJSON(queues, 1<<20)
		} else {
			fmt.Println(codex.FormatQueueStatus(queues, time.Now()))
		}
		return 0
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: mcodex queue [--concurrency N] [--cwd DIR] [--label TAG]... [--timeout 10m] FILE")
		return 2
	}
	timeoutDur, err := codex.ParseTimeoutValue(*timeout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "mcodex queue:", err)
		return 2
	}
	if math.IsNaN(*heartbeat) || math.IsInf(*heartbeat, 0) {
		fmt.Fprintln(os.Stderr, "mcodex queue: --heartbeat must be a finite number of seconds")
		return 2
	}
	f, err := os.Open(fs.Arg(0))
	if err != nil {
		fmt.Fprintln(os.Stderr, "mcodex queue:", err)
		return 1
	}
	defer f.Close()
	tasks, err := codex.ParseQueue(f)
	if err != nil {
		fmt.Fprintln(os.Stderr, "mcodex queue:", err)
		return 1
	}
	if len(tasks) == 0 {
		fmt.Fprintln(os.Stderr, "mcodex queue: no tasks in file")
		return 1
	}
	wd, _ := os.Getwd()
	queueCwd := *cwdFlag
	if queueCwd == "" {
		queueCwd = wd
	}
	queueConcurrency := *concurrency
	recorder, err := codex.NewQueueStateRecorder("", queueConcurrency, queueCwd, labels, tasks)
	if err != nil {
		fmt.Fprintln(os.Stderr, "mcodex queue: cannot persist queue state:", err)
		return 1
	}
	fmt.Fprintf(os.Stderr, "queue %s: %d task(s), concurrency %d\n", recorder.Snapshot().ID, len(tasks), queueConcurrency)
	results := codex.RunQueueTracked(tasks, queueConcurrency, func(task codex.QueueTask, attempt int, onThreadID func(string)) (*codex.TurnResult, error) {
		cwd := task.Cwd
		if cwd == "" {
			cwd = *cwdFlag
		}
		if cwd == "" {
			cwd = wd
		}
		cx := codex.New(codex.Options{Cwd: cwd, Sandbox: *sandbox})
		if _, err := cx.Start(); err != nil {
			return nil, err
		}
		defer cx.Close()
		resp, err := cx.ThreadStart(cwd, *model, false, nil)
		if err != nil {
			return nil, err
		}
		tid := threadID(resp)
		onThreadID(tid)
		turn, err := cx.TurnStart(tid, task.Prompt, codex.TurnOptions{
			Effort: *effort, Model: *model, Cwd: cwd})
		if err != nil {
			return nil, err
		}
		to := task.Timeout
		if to <= 0 {
			to = timeoutDur
		}
		hb := time.Duration(*heartbeat * float64(time.Second))
		if *heartbeat == 0 {
			hb = -1
		}
		return cx.WaitTurn(tid, turn, codex.WaitOptions{
			Timeout: to, OnProgress: progress, Heartbeat: hb,
			Label: task.Prompt, Tags: append(append([]string{}, labels...), task.Tags...),
			Attempt: attempt, Cwd: cwd, Model: *model, Effort: *effort})
	}, func(transition codex.QueueTransition) {
		recorder.Transition(transition)
		if transition.State == codex.QueueStateRunning && transition.ThreadID != "" {
			return
		}
		q := recorder.Snapshot()
		running, queued, done := q.QueueCounts()
		switch transition.State {
		case codex.QueueStateQueued:
			position, _ := q.PositionInQueue(transition.Index + 1)
			p := position.Completions
			if p < 1 {
				p = position.Order
			}
			fmt.Fprintf(os.Stderr, "[queue] #%d queued (position %d, concurrency %d)\n", transition.Index+1, p, queueConcurrency)
		case codex.QueueStateRunning:
			fmt.Fprintf(os.Stderr, "[queue] #%d running (%d/%d done, %d running, %d queued)\n",
				transition.Index+1, done, len(tasks), running, queued)
		case codex.QueueStateRetrying:
			fmt.Fprintf(os.Stderr, "[queue] #%d retrying (attempt %d)\n", transition.Index+1, transition.Attempts)
		case codex.QueueStateCompleted, codex.QueueStateFailed:
			duration := time.Duration(0)
			if transition.StartedAt != nil && transition.FinishedAt != nil {
				duration = transition.FinishedAt.Sub(*transition.StartedAt)
			}
			fmt.Fprintf(os.Stderr, "[queue] #%d %s in %s (attempt %d)\n",
				transition.Index+1, transition.State, formatQueueDuration(duration), transition.Attempts)
		}
	})
	failed := 0
	for _, r := range results {
		if !r.OK() {
			failed++
		}
		if r.Result != nil && r.Result.FinalText != "" {
			fmt.Printf("--- task %d (attempts %d) ---\n%s\n", r.Index+1, r.Attempts, r.Result.FinalText)
		}
		if r.Err != nil {
			fmt.Fprintf(os.Stderr, "task %d error: %v\n", r.Index+1, r.Err)
		}
	}
	fmt.Fprintf(os.Stderr, "queue done: %d/%d completed\n", len(tasks)-failed, len(tasks))
	if err := recorder.Err(); err != nil {
		fmt.Fprintln(os.Stderr, "mcodex queue: queue state write failed:", err)
		return 1
	}
	if failed > 0 {
		return 1
	}
	return 0
}

func formatQueueDuration(d time.Duration) string {
	seconds := int64(d.Round(time.Second).Seconds())
	if seconds < 0 {
		seconds = 0
	}
	if seconds >= 3600 {
		return fmt.Sprintf("%dh%02dm%02ds", seconds/3600, seconds/60%60, seconds%60)
	}
	if seconds >= 60 {
		return fmt.Sprintf("%dm%02ds", seconds/60, seconds%60)
	}
	return fmt.Sprintf("%ds", seconds)
}

func truncateLine(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len([]rune(s)) > n {
		return string([]rune(s)[:n]) + "…"
	}
	return s
}

func eventsHandler(path string) func(string, map[string]any) {
	if path == "" {
		return nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		fmt.Fprintln(os.Stderr, "events:", err)
		return nil
	}
	return func(method string, params map[string]any) {
		b, _ := json.Marshal(map[string]any{"method": method, "params": params})
		_, _ = f.Write(append(b, '\n'))
	}
}

// control reads stdin lines while a turn runs: /steer <text>, /interrupt.
// Skipped on a TTY (prompt would fight the terminal), same as the Python CLI.
func control(cx *codex.Client, threadID, turnID string) {
	if st, err := os.Stdin.Stat(); err == nil && st.Mode()&os.ModeCharDevice != 0 {
		return
	}
	go func() {
		sc := bufio.NewScanner(os.Stdin)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for sc.Scan() {
			raw := strings.TrimSpace(sc.Text())
			var err error
			switch {
			case strings.HasPrefix(raw, "/steer "):
				_, err = cx.Steer(threadID, turnID, raw[len("/steer "):])
				if err == nil {
					fmt.Fprintln(os.Stderr, "↪ steered")
				}
			case raw == "/interrupt":
				_, err = cx.Interrupt(threadID, turnID)
				if err == nil {
					fmt.Fprintln(os.Stderr, "■ interrupt sent")
				}
			}
			if err != nil {
				fmt.Fprintln(os.Stderr, "control error:", err)
			}
		}
	}()
}

type finishOpts struct {
	diffOut string
	jsonOut bool
}

func finish(result *codex.TurnResult, opts finishOpts) int {
	duration := "<nil>"
	if result.DurationMs != nil {
		duration = fmt.Sprintf("%d", *result.DurationMs)
	}
	fmt.Fprintf(os.Stderr, "status=%s notifications=%d duration_ms=%s changed=%v\n",
		result.Status, result.Notifications, duration, result.ChangedFiles())
	if result.TimedOut {
		fmt.Fprintln(os.Stderr, "timed out: turn interrupted by --timeout")
	}
	if result.AnswerPath != "" {
		fmt.Fprintln(os.Stderr, "answer saved:", result.AnswerPath)
	}
	if result.DiffPath != "" {
		fmt.Fprintln(os.Stderr, "diff saved:", result.DiffPath)
	}
	if opts.diffOut != "" && result.Diff != "" {
		_ = os.WriteFile(opts.diffOut, []byte(result.Diff), 0o644)
	}
	if opts.jsonOut {
		out := map[string]any{
			"threadId": result.ThreadID, "turnId": result.TurnID, "status": result.Status,
			"finalText": result.FinalText, "plan": result.Plan, "diff": result.Diff,
			"changedFiles": result.ChangedFiles(), "tokenUsage": result.TokenUsage,
			"durationMs": result.DurationMs,
		}
		b, _ := json.Marshal(out)
		fmt.Println(string(b))
	} else if result.FinalText != "" {
		fmt.Println(result.FinalText)
	}
	if result.Status != "completed" || result.TimedOut {
		fmt.Fprintf(os.Stderr, "resume with: mcodex run --thread %s \"continue...\"\n", result.ThreadID)
		return 1
	}
	return 0
}

func printJSON(v any, limit int) {
	b, _ := json.MarshalIndent(v, "", "  ")
	s := string(b)
	if len(s) > limit {
		s = s[:limit]
	}
	fmt.Println(s)
}

func run(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	cmd, rest := args[0], args[1:]
	if cmd == "version" || cmd == "--version" || cmd == "-version" {
		fmt.Println("mcodex", codex.Version)
		return 0
	}
	if cmd == "help" || cmd == "--help" || cmd == "-h" {
		fmt.Print(usage)
		return 0
	}
	if cmd == "status" {
		return statusCmd(rest)
	}
	if cmd == "queue" {
		return queueCmd(rest)
	}

	wd, _ := os.Getwd()

	// Parse per-command flags first so --cwd/--sandbox can configure the client.
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var (
		cwdFlag      = fs.String("cwd", "", "")
		effort       = fs.String("effort", "", "")
		model        = fs.String("model", "", "")
		sandbox      = fs.String("sandbox", "workspace-write", "")
		threadRef    = fs.String("thread", "", "")
		heartbeat    = fs.Float64("heartbeat", 15, "")
		events       = fs.String("events", "", "")
		diffOut      = fs.String("diff-out", "", "")
		plan         = fs.Bool("plan", false, "")
		jsonOut      = fs.Bool("json", false, "")
		timeout      = fs.String("timeout", "3600", "")
		base         = fs.String("base", "", "")
		commit       = fs.String("commit", "", "")
		instructions = fs.String("instructions", "", "")
		search       = fs.String("search", "", "")
		limit        = fs.Int("limit", 20, "")
		archived     = fs.Bool("archived", false, "")
	)
	var labels labelList
	fs.Var(&labels, "label", "")
	// Python argparse put --cwd default=cwd for run/review/diff/search-files,
	// and default=None for threads. Preserve that.
	cwdDefault := wd
	if cmd == "threads" {
		cwdDefault = ""
	}
	*cwdFlag = cwdDefault
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	positional := fs.Args()
	cwd := *cwdFlag
	if cwd == "" {
		cwd = wd
	}

	// Validate the invocation before launching the app-server, so a
	// usage error is reported as one (exit 2) instead of spawning
	// codex first — or, when codex cannot launch, being masked as a
	// connection failure.
	switch cmd {
	case "run", "review", "threads", "thread", "diff", "search-files",
		"models", "usage", "limits", "config", "skills", "mcp":
	default:
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	timeoutDur, err := codex.ParseTimeoutValue(*timeout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "mcodex:", err)
		return 2
	}
	if math.IsNaN(*heartbeat) || math.IsInf(*heartbeat, 0) {
		fmt.Fprintln(os.Stderr, "mcodex: --heartbeat must be a finite number of seconds")
		return 2
	}
	if cmd == "threads" && *limit <= 0 {
		fmt.Fprintln(os.Stderr, "mcodex threads: --limit must be a positive number")
		return 2
	}
	// Positional arguments a command does not take must not be silently
	// dropped: `mcodex review fix the bug` used to discard the words and
	// start a default review anyway, and `mcodex thread name ID` (no
	// NAME) cleared the thread's name.
	unexpected := func(arg string) int {
		fmt.Fprintf(os.Stderr, "mcodex %s: unexpected argument %q\n", cmd, arg)
		return 2
	}
	switch cmd {
	case "run":
		if len(positional) == 0 {
			fmt.Fprintln(os.Stderr, "mcodex run: prompt required")
			return 2
		}
	case "search-files":
		if len(positional) == 0 {
			fmt.Fprintln(os.Stderr, "mcodex search-files: query required")
			return 2
		}
		if len(positional) > 1 {
			return unexpected(positional[1])
		}
	case "thread":
		if len(positional) < 2 {
			fmt.Fprintln(os.Stderr, "usage: mcodex thread show|fork|archive|unarchive|compact ID | name ID NAME")
			return 2
		}
		switch positional[0] {
		case "show", "fork", "archive", "unarchive", "compact":
			if len(positional) > 2 {
				return unexpected(positional[2])
			}
		case "name":
			if len(positional) < 3 {
				fmt.Fprintln(os.Stderr, "usage: mcodex thread name ID NAME")
				return 2
			}
			if len(positional) > 3 {
				return unexpected(positional[3])
			}
		default:
			fmt.Fprintln(os.Stderr, "mcodex thread: unknown action", positional[0])
			return 2
		}
	default: // review, threads, diff, models, usage, limits, config, skills, mcp
		if len(positional) > 0 {
			return unexpected(positional[0])
		}
	}

	cx := codex.New(codex.Options{Cwd: cwd, Sandbox: *sandbox})
	if _, err := cx.Start(); err != nil {
		return fail(err)
	}
	defer cx.Close()
	waitOpts := codex.WaitOptions{
		Model:      *model,
		Effort:     *effort,
		Timeout:    timeoutDur,
		Tags:       labels,
		OnEvent:    eventsHandler(*events),
		OnProgress: progress,
		Heartbeat:  time.Duration(*heartbeat * float64(time.Second)),
	}
	if *heartbeat == 0 {
		waitOpts.Heartbeat = -1 // disabled
	}

	switch cmd {
	case "run":
		var tid string
		if *threadRef != "" {
			id, err := cx.ResolveThread(*threadRef, *cwdFlag)
			if err != nil {
				return fail(err)
			}
			resp, err := cx.ThreadResume(id, nil)
			if err != nil {
				return fail(err)
			}
			tid = threadID(resp)
		} else {
			resp, err := cx.ThreadStart(*cwdFlag, *model, false, nil)
			if err != nil {
				return fail(err)
			}
			tid = threadID(resp)
		}
		fmt.Fprintf(os.Stderr, "thread=%s\n", tid)
		turn, err := cx.TurnStart(tid, strings.Join(positional, " "), codex.TurnOptions{
			Effort: *effort, Model: *model, Cwd: *cwdFlag, PlanMode: *plan})
		if err != nil {
			return fail(err)
		}
		fmt.Fprintf(os.Stderr, "turn=%s\n", turn)
		control(cx, tid, turn)
		waitOpts.Label = strings.Join(positional, " ")
		waitOpts.Cwd = *cwdFlag
		result, err := cx.WaitTurn(tid, turn, waitOpts)
		if err != nil {
			return fail(err)
		}
		return finish(result, finishOpts{diffOut: *diffOut, jsonOut: *jsonOut})

	case "review":
		resp, err := cx.ThreadStart(*cwdFlag, "", false, nil)
		if err != nil {
			return fail(err)
		}
		tid := threadID(resp)
		turn, err := cx.ReviewStart(tid, codex.ReviewTarget{
			BaseBranch: *base, Commit: *commit, Instructions: *instructions})
		if err != nil {
			return fail(err)
		}
		fmt.Fprintf(os.Stderr, "thread=%s turn=%s\n", tid, turn)
		control(cx, tid, turn)
		waitOpts.Label = "review"
		if *base != "" {
			waitOpts.Label = "review vs " + *base
		} else if *instructions != "" {
			waitOpts.Label = "review: " + *instructions
		}
		waitOpts.Cwd = *cwdFlag
		result, err := cx.WaitTurn(tid, turn, waitOpts)
		if err != nil {
			return fail(err)
		}
		return finish(result, finishOpts{jsonOut: *jsonOut})

	case "threads":
		var arch *bool
		if *archived {
			t := true
			arch = &t
		}
		resp, err := cx.ThreadList(*limit, *cwdFlag, *search, arch, nil)
		if err != nil {
			return fail(err)
		}
		data, _ := resp["data"].([]any)
		sort.SliceStable(data, func(i, j int) bool {
			return updatedAt(data[i]) > updatedAt(data[j])
		})
		for _, t := range data {
			if tm, ok := t.(map[string]any); ok {
				fmt.Println(codex.FormatThreadRow(tm))
			}
		}
		fmt.Fprintln(os.Stderr, `resume: mcodex run --thread <short-id|last> "..."`)
		return 0

	case "thread":
		action, id := positional[0], positional[1]
		rid, err := cx.ResolveThread(id, "")
		if err != nil {
			return fail(err)
		}
		var out any
		switch action {
		case "show":
			out, err = cx.ThreadRead(rid, true)
		case "fork":
			out, err = cx.ThreadFork(rid, nil)
		case "archive":
			out, err = cx.ThreadArchive(rid)
		case "unarchive":
			out, err = cx.ThreadUnarchive(rid)
		case "compact":
			out, err = cx.ThreadCompact(rid)
		case "name":
			name := ""
			if len(positional) > 2 {
				name = positional[2]
			}
			out, err = cx.ThreadSetName(rid, name)
		default:
			fmt.Fprintln(os.Stderr, "mcodex thread: unknown action", action)
			return 2
		}
		if err != nil {
			return fail(err)
		}
		printJSON(out, 8000)
		return 0

	case "diff":
		resp, err := cx.GitDiffToRemote(*cwdFlag)
		if err != nil {
			return fail(err)
		}
		if d, ok := resp["diff"].(string); ok {
			fmt.Println(d)
		}
		return 0

	case "search-files":
		resp, err := cx.FuzzyFileSearch(positional[0], []string{*cwdFlag})
		if err != nil {
			return fail(err)
		}
		printJSON(resp, 8000)
		return 0

	case "models", "usage", "limits", "config", "skills", "mcp":
		var out any
		var err error
		switch cmd {
		case "models":
			out, err = cx.ModelList(false, nil)
		case "usage":
			out, err = cx.AccountUsage("")
		case "limits":
			out, err = cx.AccountRateLimits()
		case "config":
			out, err = cx.ConfigRead(cwd)
		case "skills":
			out, err = cx.SkillsList(cwd)
		case "mcp":
			out, err = cx.MCPStatus(nil)
		}
		if err != nil {
			return fail(err)
		}
		printJSON(out, 12000)
		return 0
	}

	fmt.Fprint(os.Stderr, usage)
	return 2
}

func threadID(resp map[string]any) string {
	if t, ok := resp["thread"].(map[string]any); ok {
		if id, ok := t["id"].(string); ok {
			return id
		}
	}
	return ""
}

func updatedAt(v any) float64 {
	if m, ok := v.(map[string]any); ok {
		if u, ok := m["updatedAt"].(float64); ok {
			return u
		}
	}
	return 0
}
