// Package codex is a client for `codex app-server` (JSON-RPC over stdio,
// newline-delimited) — the same interface the Codex editor extensions use.
//
// Why not `codex exec`: app-server streams every item/notification as it
// happens and supports turn/steer (inject guidance mid-turn),
// turn/interrupt, thread resume/fork, review/start, model/list, etc.;
// exec is fire-and-wait.
//
// Protocol shapes verified against codex-cli 0.179.0 generated TS bindings
// (`codex app-server generate-ts`): initialize -> initialized notification
// -> thread/start -> turn/start; progress arrives as notifications
// (item/started, item/agentMessage/delta,
// item/commandExecution/outputDelta, turn/plan/updated, turn/diff/updated,
// thread/tokenUsage/updated, turn/completed). Server->client requests
// (approvals etc.) are answered, decline-by-default.
package codex

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Version is reported to the app-server in clientInfo.
const Version = "1.4.0"

// DefaultCodexBin locates the codex binary: CODEX_BIN env, then known
// install locations, then `codex` on PATH.
func DefaultCodexBin() string {
	if v := os.Getenv("CODEX_BIN"); v != "" {
		return v
	}
	home, _ := os.UserHomeDir()
	for _, cand := range []string{
		filepath.Join(home, ".local/bin/codex"),
	} {
		if st, err := os.Stat(cand); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return cand
		}
	}
	if p, err := exec.LookPath("codex"); err == nil {
		return p
	}
	return "codex"
}

// Notification is one server->client notification.
type Notification struct {
	Method string
	Params map[string]any
}

// TurnResult is the outcome of a completed/interrupted/failed turn.
type TurnResult struct {
	ThreadID      string
	TurnID        string
	Status        string // completed | interrupted | failed | ...
	FinalText     string
	Items         []any
	Error         any
	DurationMs    *int64
	Notifications int
	Plan          []any          // last turn/plan/updated steps
	Diff          string         // last turn/diff/updated unified diff
	TokenUsage    map[string]any // last thread/tokenUsage/updated
	TimedOut      bool           // turn was interrupted by WaitOptions.Timeout
	AnswerPath    string         // persisted final-answer file (status dir)
	DiffPath      string         // persisted diff file (status dir)
}

// ChangedFiles lists sorted unique paths from fileChange items.
func (r *TurnResult) ChangedFiles() []string {
	seen := map[string]bool{}
	var files []string
	for _, it := range r.Items {
		item, ok := it.(map[string]any)
		if !ok || getStr(item, "type") != "fileChange" {
			continue
		}
		for _, p := range changePaths(item) {
			if p != "" && !seen[p] {
				seen[p] = true
				files = append(files, p)
			}
		}
	}
	sort.Strings(files)
	return files
}

// Options configure a Client. Zero values get the Python client's defaults:
// approvalPolicy=never, sandbox=workspace-write.
type Options struct {
	CodexBin       string
	Cwd            string
	ApprovalPolicy string
	Sandbox        string
	Env            map[string]string
	// OnNotification fires for every notification (from the reader goroutine).
	OnNotification func(method string, params map[string]any)
	// OnServerRequest may answer a server->client request; returning
	// (nil, false) declines with the safe defaults.
	OnServerRequest func(method string, params map[string]any) (result any, handled bool)
}

type pendingCall struct {
	done chan struct{}
	msg  map[string]any
}

// Client is a persistent app-server connection. Safe for concurrent use:
// Request/Steer/Interrupt may be called from other goroutines while
// WaitTurn blocks.
type Client struct {
	opts Options

	mu       sync.Mutex // guards stdin writes and nextID/pending
	nextID   int64
	pending  map[int64]*pendingCall
	cmd      *exec.Cmd
	stdin    *bufio.Writer
	closer   func() error
	notifs   chan Notification
	stderrMu sync.Mutex
	stderr   []string

	InitializeResult map[string]any
}

func New(opts Options) *Client {
	if opts.CodexBin == "" {
		opts.CodexBin = DefaultCodexBin()
	}
	if opts.ApprovalPolicy == "" {
		opts.ApprovalPolicy = "never"
	}
	if opts.Sandbox == "" {
		opts.Sandbox = "workspace-write"
	}
	return &Client{opts: opts, pending: map[int64]*pendingCall{}, notifs: make(chan Notification, 1024)}
}

// Start launches app-server and performs the initialize handshake.
func (c *Client) Start() (map[string]any, error) {
	if c.cmd != nil {
		return c.InitializeResult, nil
	}
	cmd := exec.Command(c.opts.CodexBin, "app-server", "--listen", "stdio://")
	cmd.Dir = c.opts.Cwd
	env := os.Environ()
	for k, v := range c.opts.Env {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, NewCategorisedError("app-server/start", err.Error(), CategoryConnection)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, NewCategorisedError("app-server/start", err.Error(), CategoryConnection)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, NewCategorisedError("app-server/start", err.Error(), CategoryConnection)
	}
	if err := cmd.Start(); err != nil {
		return nil, NewCategorisedError("app-server/start",
			fmt.Sprintf("cannot launch %q: %v", c.opts.CodexBin, err), CategoryConnection)
	}
	c.cmd = cmd
	c.stdin = bufio.NewWriter(stdin)
	c.closer = stdin.Close
	// Fresh notification channel per session: a previous session's
	// queued __eof__/notifications must not leak into this one when
	// the client is restarted after Close. Under mu: the old
	// session's readLoop compares c.notifs in its EOF handler.
	c.mu.Lock()
	c.notifs = make(chan Notification, 1024)
	c.mu.Unlock()
	go c.drainStderr(stderr)
	go c.readLoop(stdout, c.notifs)

	res, err := c.Request("initialize", map[string]any{
		"clientInfo":   map[string]any{"name": "miyune-codex-client", "title": "Miyune Codex Client", "version": Version},
		"capabilities": map[string]any{"experimentalApi": true, "requestAttestation": false},
	}, 30*time.Second)
	if err != nil {
		c.Close()
		return nil, err
	}
	if m, ok := res.(map[string]any); ok {
		c.InitializeResult = m
	}
	c.Notify("initialized", nil)
	return c.InitializeResult, nil
}

// Close ends the app-server process.
func (c *Client) Close() {
	if c.cmd == nil {
		return
	}
	_ = c.closer()
	done := make(chan struct{})
	go func() { _ = c.cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		_ = c.cmd.Process.Kill()
		<-done
	}
	c.cmd = nil
}

func (c *Client) send(obj map[string]any) error {
	line, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, err := c.stdin.Write(append(line, '\n')); err != nil {
		return err
	}
	return c.stdin.Flush()
}

// Notify sends a notification (no response expected).
func (c *Client) Notify(method string, params map[string]any) {
	msg := map[string]any{"method": method}
	if params != nil {
		msg["params"] = params
	}
	_ = c.send(msg)
}

// Request sends a JSON-RPC request and waits for its response.
func (c *Client) Request(method string, params map[string]any, timeout time.Duration) (any, error) {
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	c.mu.Lock()
	c.nextID++
	rid := c.nextID
	call := &pendingCall{done: make(chan struct{})}
	c.pending[rid] = call
	c.mu.Unlock()

	msg := map[string]any{"method": method, "id": rid}
	if params != nil {
		msg["params"] = params
	}
	if err := c.send(msg); err != nil {
		c.mu.Lock()
		delete(c.pending, rid)
		c.mu.Unlock()
		return nil, NewCategorisedError(method, "app-server exited: "+err.Error(), CategoryConnection)
	}
	select {
	case <-call.done:
	case <-time.After(timeout):
		c.mu.Lock()
		delete(c.pending, rid)
		c.mu.Unlock()
		return nil, NewTimeoutError(method, map[string]any{
			"message": fmt.Sprintf("timed out after %s", timeout),
			"stderr":  c.stderrTail(5),
		})
	}
	if rawErr, ok := call.msg["error"]; ok {
		return nil, NewError(method, rawErr)
	}
	return call.msg["result"], nil
}

func (c *Client) stderrTail(n int) []string {
	c.stderrMu.Lock()
	defer c.stderrMu.Unlock()
	if len(c.stderr) <= n {
		return append([]string{}, c.stderr...)
	}
	return append([]string{}, c.stderr[len(c.stderr)-n:]...)
}

func (c *Client) drainStderr(r interface{ Read([]byte) (int, error) }) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		c.stderrMu.Lock()
		c.stderr = append(c.stderr, sc.Text())
		if len(c.stderr) > 200 {
			c.stderr = c.stderr[len(c.stderr)-200:]
		}
		c.stderrMu.Unlock()
	}
}

// readLoop pumps one app-server session's stdout. notifs is that
// session's channel, captured so a restarted client's new session is
// never fed this session's notifications or __eof__.
func (c *Client) readLoop(r interface{ Read([]byte) (int, error) }, notifs chan Notification) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 64*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var msg map[string]any
		if json.Unmarshal([]byte(line), &msg) != nil {
			continue
		}
		method, hasMethod := msg["method"].(string)
		_, hasID := msg["id"]
		switch {
		case hasMethod && hasID:
			c.handleServerRequest(msg)
		case hasMethod:
			params := getMap(msg, "params")
			if params == nil {
				params = map[string]any{}
			}
			notifs <- Notification{Method: method, Params: params}
			if c.opts.OnNotification != nil {
				func() {
					defer func() { _ = recover() }()
					c.opts.OnNotification(method, params)
				}()
			}
		case hasID:
			idf, _ := msg["id"].(float64)
			c.mu.Lock()
			call := c.pending[int64(idf)]
			delete(c.pending, int64(idf))
			c.mu.Unlock()
			if call != nil {
				call.msg = msg
				close(call.done)
			}
		}
	}
	// EOF: fail everything pending — unless the client was already
	// restarted, in which case c.pending belongs to the new session
	// (request ids are monotonic, so stale responses cannot collide).
	c.mu.Lock()
	var pending map[int64]*pendingCall
	if c.notifs == notifs {
		pending = c.pending
		c.pending = map[int64]*pendingCall{}
	}
	c.mu.Unlock()
	for _, call := range pending {
		call.msg = map[string]any{"error": map[string]any{
			"message": "app-server exited", "stderr": c.stderrTail(10)}}
		close(call.done)
	}
	notifs <- Notification{Method: "__eof__", Params: map[string]any{}}
}

func (c *Client) handleServerRequest(msg map[string]any) {
	method := getStr(msg, "method")
	params := getMap(msg, "params")
	if params == nil {
		params = map[string]any{}
	}
	rid := msg["id"]
	if c.opts.OnServerRequest != nil {
		if result, handled := func() (any, bool) {
			defer func() { _ = recover() }()
			return c.opts.OnServerRequest(method, params)
		}(); handled {
			_ = c.send(map[string]any{"id": rid, "result": result})
			return
		}
	}
	// Safe defaults: decline approvals, empty answers elsewhere.
	switch method {
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval",
		"execCommandApproval", "applyPatchApproval":
		_ = c.send(map[string]any{"id": rid, "result": map[string]any{"decision": "decline"}})
	case "item/permissions/requestApproval":
		_ = c.send(map[string]any{"id": rid, "result": map[string]any{"permissions": map[string]any{}, "scope": "turn"}})
	case "item/tool/requestUserInput":
		_ = c.send(map[string]any{"id": rid, "result": map[string]any{"answers": map[string]any{}}})
	default:
		_ = c.send(map[string]any{"id": rid, "error": map[string]any{
			"code": -32601, "message": "unhandled: " + method}})
	}
}

// --- high level -----------------------------------------------------------

func textInput(text string) []any {
	return []any{map[string]any{"type": "text", "text": text, "text_elements": []any{}}}
}

func (c *Client) requestMap(method string, params map[string]any) (map[string]any, error) {
	res, err := c.Request(method, params, 0)
	if err != nil {
		return nil, err
	}
	if m, ok := res.(map[string]any); ok {
		return m, nil
	}
	return map[string]any{}, nil
}

func merge(dst, extra map[string]any) map[string]any {
	for k, v := range extra {
		dst[k] = v
	}
	return dst
}

// ThreadStart starts a thread; extra params pass through.
func (c *Client) ThreadStart(cwd, model string, ephemeral bool, extra map[string]any) (map[string]any, error) {
	if cwd == "" {
		cwd = c.opts.Cwd
	}
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	params := map[string]any{
		"cwd": cwd, "approvalPolicy": c.opts.ApprovalPolicy,
		"sandbox": c.opts.Sandbox, "ephemeral": ephemeral,
	}
	if model != "" {
		params["model"] = model
	}
	return c.requestMap("thread/start", merge(params, extra))
}

func threadIDOf(resp map[string]any) string {
	return getStr(getMap(resp, "thread"), "id")
}

// ThreadResume resumes a thread by id.
func (c *Client) ThreadResume(threadID string, extra map[string]any) (map[string]any, error) {
	return c.requestMap("thread/resume", merge(map[string]any{"threadId": threadID}, extra))
}

// TurnOptions for TurnStart/RunTurn.
type TurnOptions struct {
	Effort       string
	Model        string
	Cwd          string
	PlanMode     bool
	OutputSchema map[string]any
	Extra        map[string]any
}

// TurnStart starts a turn and returns its id.
func (c *Client) TurnStart(threadID, prompt string, opts TurnOptions) (string, error) {
	params := map[string]any{"threadId": threadID, "input": textInput(prompt)}
	if opts.PlanMode {
		// collaborationMode settings.model is required; resolve from preset/config.
		m := opts.Model
		if m == "" {
			m = c.planModel()
		}
		if m == "" {
			return "", NewCategorisedError("turn/start",
				"plan_mode needs a model (pass model or set one in config)", CategoryUnknown)
		}
		var effort any
		if opts.Effort != "" {
			effort = opts.Effort
		}
		params["collaborationMode"] = map[string]any{"mode": "plan", "settings": map[string]any{
			"model": m, "reasoning_effort": effort, "developer_instructions": nil}}
	}
	if opts.OutputSchema != nil {
		params["outputSchema"] = opts.OutputSchema
	}
	if opts.Effort != "" {
		params["effort"] = opts.Effort
	}
	if opts.Model != "" {
		params["model"] = opts.Model
	}
	if opts.Cwd != "" {
		params["cwd"] = opts.Cwd
	}
	resp, err := c.requestMap("turn/start", merge(params, opts.Extra))
	if err != nil {
		return "", err
	}
	return getStr(getMap(resp, "turn"), "id"), nil
}

// Steer injects guidance into the active turn (turn/steer).
func (c *Client) Steer(threadID, turnID, text string) (any, error) {
	return c.Request("turn/steer", map[string]any{
		"threadId": threadID, "expectedTurnId": turnID, "input": textInput(text)}, 0)
}

// Interrupt stops the active turn (turn/interrupt).
func (c *Client) Interrupt(threadID, turnID string) (any, error) {
	return c.Request("turn/interrupt", map[string]any{"threadId": threadID, "turnId": turnID}, 0)
}

func (c *Client) planModel() string {
	if modes, err := c.CollaborationModes(); err == nil {
		for _, p := range getList(modes, "data") {
			if pm, ok := p.(map[string]any); ok && getStr(pm, "mode") == "plan" && getStr(pm, "model") != "" {
				return getStr(pm, "model")
			}
		}
	}
	if cfg, err := c.ConfigRead(""); err == nil {
		return getStr(getMap(cfg, "config"), "model")
	}
	return ""
}

// --- threads / review / introspection -------------------------------------

func (c *Client) ThreadList(limit int, cwd, search string, archived *bool, extra map[string]any) (map[string]any, error) {
	params := map[string]any{"limit": limit}
	if cwd != "" {
		params["cwd"] = cwd
	}
	if search != "" {
		params["searchTerm"] = search
	}
	if archived != nil {
		params["archived"] = *archived
	}
	return c.requestMap("thread/list", merge(params, extra))
}

func (c *Client) ThreadRead(threadID string, includeTurns bool) (map[string]any, error) {
	return c.requestMap("thread/read", map[string]any{"threadId": threadID, "includeTurns": includeTurns})
}

func (c *Client) ThreadTurns(threadID string, limit int, extra map[string]any) (map[string]any, error) {
	return c.requestMap("thread/turns/list", merge(map[string]any{"threadId": threadID, "limit": limit}, extra))
}

func (c *Client) ThreadFork(threadID string, extra map[string]any) (map[string]any, error) {
	return c.requestMap("thread/fork", merge(map[string]any{"threadId": threadID}, extra))
}

func (c *Client) ThreadArchive(threadID string) (any, error) {
	return c.Request("thread/archive", map[string]any{"threadId": threadID}, 0)
}

func (c *Client) ThreadUnarchive(threadID string) (any, error) {
	return c.Request("thread/unarchive", map[string]any{"threadId": threadID}, 0)
}

func (c *Client) ThreadSetName(threadID, name string) (any, error) {
	return c.Request("thread/name/set", map[string]any{"threadId": threadID, "name": name}, 0)
}

// ThreadCompact compacts a long thread's context (thread/compact/start).
func (c *Client) ThreadCompact(threadID string) (any, error) {
	return c.Request("thread/compact/start", map[string]any{"threadId": threadID}, 0)
}

// ReviewTarget selects what review/start reviews; zero value = uncommitted.
type ReviewTarget struct {
	BaseBranch   string
	Commit       string
	Instructions string
	Raw          map[string]any // explicit target, wins over the fields above
}

// ReviewStart starts a code review turn and returns its id.
func (c *Client) ReviewStart(threadID string, target ReviewTarget) (string, error) {
	t := target.Raw
	if t == nil {
		switch {
		case target.BaseBranch != "":
			t = map[string]any{"type": "baseBranch", "branch": target.BaseBranch}
		case target.Commit != "":
			t = map[string]any{"type": "commit", "sha": target.Commit, "title": nil}
		case target.Instructions != "":
			t = map[string]any{"type": "custom", "instructions": target.Instructions}
		default:
			t = map[string]any{"type": "uncommittedChanges"}
		}
	}
	resp, err := c.requestMap("review/start", map[string]any{"threadId": threadID, "target": t})
	if err != nil {
		return "", err
	}
	return getStr(getMap(resp, "turn"), "id"), nil
}

// WaitOptions for WaitTurn/RunTurn/RunReview.
type WaitOptions struct {
	Timeout    time.Duration // default 1h
	OnEvent    func(method string, params map[string]any)
	OnProgress func(line string)
	Heartbeat  time.Duration // silence before a heartbeat line; default 15s, negative disables
	// Status recording: progress is persisted to a per-thread status
	// file (see StateDir) so `mcodex status` can query it mid-flight.
	StatusDir     string   // "" = StateDir()
	DisableStatus bool     // opt out of status recording
	Label         string   // prompt/review preview shown in status lists
	Tags          []string // user labels for `mcodex status --label` filtering
	Attempt       int      // queue attempt number recorded in status (0/1 = first)
	Cwd           string   // recorded in the status file
	Model         string   // effective model recorded in status ("" = config.toml default)
	Effort        string   // effective reasoning effort recorded in status
}

// RunReview runs a review on a fresh thread, blocking. The review thread is
// separate so it doesn't pollute a working thread's context.
func (c *Client) RunReview(cwd string, target ReviewTarget, wait WaitOptions) (*TurnResult, error) {
	resp, err := c.ThreadStart(cwd, "", false, nil)
	if err != nil {
		return nil, err
	}
	tid := threadIDOf(resp)
	turnID, err := c.ReviewStart(tid, target)
	if err != nil {
		return nil, err
	}
	return c.WaitTurn(tid, turnID, wait)
}

func (c *Client) ModelList(includeHidden bool, extra map[string]any) (map[string]any, error) {
	return c.requestMap("model/list", merge(map[string]any{"includeHidden": includeHidden}, extra))
}

func (c *Client) CollaborationModes() (map[string]any, error) {
	return c.requestMap("collaborationMode/list", map[string]any{})
}

func (c *Client) AccountRateLimits() (map[string]any, error) {
	return c.requestMap("account/rateLimits/read", map[string]any{})
}

func (c *Client) AccountUsage(threadID string) (map[string]any, error) {
	params := map[string]any{}
	if threadID != "" {
		params["threadId"] = threadID
	}
	return c.requestMap("account/usage/read", params)
}

func (c *Client) ConfigRead(cwd string) (map[string]any, error) {
	params := map[string]any{}
	if cwd != "" {
		params["cwd"] = cwd
	}
	return c.requestMap("config/read", params)
}

func (c *Client) SkillsList(cwd string) (map[string]any, error) {
	params := map[string]any{}
	if cwd != "" {
		params["cwds"] = []any{cwd}
	}
	return c.requestMap("skills/list", params)
}

func (c *Client) MCPStatus(extra map[string]any) (map[string]any, error) {
	if extra == nil {
		extra = map[string]any{}
	}
	return c.requestMap("mcpServerStatus/list", extra)
}

func (c *Client) GitDiffToRemote(cwd string) (map[string]any, error) {
	return c.requestMap("gitDiffToRemote", map[string]any{"cwd": cwd})
}

func (c *Client) FuzzyFileSearch(query string, roots []string) (map[string]any, error) {
	rootsAny := make([]any, len(roots))
	for i, r := range roots {
		rootsAny[i] = r
	}
	return c.requestMap("fuzzyFileSearch", map[string]any{
		"query": query, "roots": rootsAny, "cancellationToken": nil})
}

// ResolveThread resolves "last"/"latest", a full id, or a unique id prefix.
func (c *Client) ResolveThread(ref, cwd string) (string, error) {
	if ref == "last" || ref == "latest" {
		resp, err := c.ThreadList(50, cwd, "", nil, nil)
		if err != nil {
			return "", err
		}
		data := getList(resp, "data")
		if len(data) == 0 {
			return "", NewCategorisedError("thread/resolve", "no threads found to resume", CategoryUnknown)
		}
		best, bestUpdated := "", -1.0
		for _, t := range data {
			tm, ok := t.(map[string]any)
			if !ok {
				continue
			}
			updated, _ := tm["updatedAt"].(float64)
			if updated > bestUpdated {
				best, bestUpdated = getStr(tm, "id"), updated
			}
		}
		return best, nil
	}
	resp, err := c.ThreadList(100, cwd, "", nil, nil)
	if err != nil {
		return "", err
	}
	var ids, matches []string
	for _, t := range getList(resp, "data") {
		if tm, ok := t.(map[string]any); ok && getStr(tm, "id") != "" {
			id := getStr(tm, "id")
			ids = append(ids, id)
			if strings.HasPrefix(id, ref) {
				matches = append(matches, id)
			}
		}
	}
	for _, id := range ids {
		if id == ref {
			return ref, nil
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		shown := matches
		if len(shown) > 5 {
			shown = shown[:5]
		}
		return "", NewCategorisedError("thread/resolve",
			fmt.Sprintf("ambiguous thread prefix %q: %s", ref, strings.Join(shown, ", ")), CategoryUnknown)
	}
	return ref, nil // unknown to list (maybe archived/other cwd): let server decide
}

// ThreadResumeLatest resumes the most recently updated thread.
func (c *Client) ThreadResumeLatest(cwd string, extra map[string]any) (map[string]any, error) {
	id, err := c.ResolveThread("last", cwd)
	if err != nil {
		return nil, err
	}
	return c.ThreadResume(id, extra)
}

// RunTurn starts a turn and blocks until turn/completed, streaming events.
// OnEvent is the live progress feed; Steer/Interrupt may be called from
// another goroutine while waiting.
func (c *Client) RunTurn(threadID, prompt string, turn TurnOptions, wait WaitOptions) (*TurnResult, error) {
	turnID, err := c.TurnStart(threadID, prompt, turn)
	if err != nil {
		return nil, err
	}
	return c.WaitTurn(threadID, turnID, wait)
}

// WaitTurn blocks until turn/completed. OnProgress receives milestone lines
// plus a heartbeat line after Heartbeat of silence, so long turns never
// look hung.
func (c *Client) WaitTurn(threadID, turnID string, opts WaitOptions) (*TurnResult, error) {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = time.Hour
	}
	heartbeat := opts.Heartbeat
	if heartbeat == 0 {
		heartbeat = 15 * time.Second
	}
	deadline := time.Now().Add(timeout)
	timedOut := false
	// Bind to the current session's channel: if the client is closed
	// and restarted mid-wait, this wait still sees its own __eof__.
	c.mu.Lock()
	notifs := c.notifs
	c.mu.Unlock()
	// Tracker always runs: it feeds both OnProgress lines and the
	// persisted status file.
	tracker := NewProgressTracker(heartbeat)
	var recorder *statusRecorder
	if !opts.DisableStatus {
		recorder = newStatusRecorder(opts.StatusDir, threadID, turnID, opts.Cwd, opts.Label, opts.Tags, opts.Attempt, ResolveTaskMeta(opts.Model, opts.Effort))
	}
	var agentText []string
	var items []any
	count := 0
	var plan []any
	diff := ""
	var tokenUsage map[string]any

	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			if !timedOut {
				// Timeout: interrupt the turn and give it a grace
				// window to report turn/completed (interrupted), so
				// the result/status say exactly what happened.
				timedOut = true
				if opts.OnProgress != nil {
					opts.OnProgress(fmt.Sprintf("■ timeout after %s — interrupting turn", timeout))
				}
				_, _ = c.Interrupt(threadID, turnID)
				deadline = time.Now().Add(15 * time.Second)
				continue
			}
			recorder.finish(tracker, StateFailed,
				fmt.Sprintf("timeout after %s; interrupt sent but turn did not stop", timeout))
			return nil, NewTimeoutError("turn/wait", map[string]any{
				"message": fmt.Sprintf("turn %s timed out after %s and did not stop after interrupt; resume thread %s to continue",
					turnID, timeout, threadID)})
		}
		waitSlice := remaining
		if heartbeat > 0 && heartbeat < waitSlice {
			waitSlice = heartbeat
		} else if heartbeat <= 0 && waitSlice > 5*time.Second {
			waitSlice = 5 * time.Second
		}
		if waitSlice < 50*time.Millisecond {
			waitSlice = 50 * time.Millisecond
		}
		var notif Notification
		select {
		case notif = <-notifs:
		case <-time.After(waitSlice):
			// Refresh the status file even in silence so `mcodex
			// status` sees a fresh UpdatedAt (and not "stale").
			recorder.update(tracker)
			if line := tracker.Heartbeat(); line != "" && opts.OnProgress != nil {
				opts.OnProgress(line)
			}
			continue
		}
		if notif.Method == "__eof__" {
			recorder.finish(tracker, StateFailed, "app-server exited")
			return nil, NewError("turn/wait", map[string]any{
				"message": "app-server exited", "stderr": c.stderrTail(10)})
		}
		params := notif.Params
		// Only this thread's events; others stay observable via OnNotification.
		if tid, ok := params["threadId"].(string); ok && tid != threadID {
			continue
		}
		count++
		if opts.OnEvent != nil {
			opts.OnEvent(notif.Method, params)
		}
		if line := tracker.Feed(notif.Method, params); line != "" {
			recorder.update(tracker)
			if opts.OnProgress != nil {
				opts.OnProgress(line)
			}
		}
		switch notif.Method {
		case "turn/plan/updated":
			if p := getList(params, "plan"); p != nil {
				plan = p
			}
		case "turn/diff/updated":
			if d := getStr(params, "diff"); d != "" {
				diff = d
			}
		case "thread/tokenUsage/updated":
			if u := getMap(params, "tokenUsage"); u != nil {
				tokenUsage = u
			}
		case "item/agentMessage/delta":
			if getStr(params, "turnId") == turnID {
				agentText = append(agentText, getStr(params, "delta"))
			}
		case "item/completed":
			item := getMap(params, "item")
			items = append(items, item)
			if getStr(item, "type") == "agentMessage" && getStr(item, "text") != "" {
				// Completed item carries full text; prefer it over deltas.
				agentText = []string{getStr(item, "text")}
			}
		case "turn/completed":
			turn := getMap(params, "turn")
			if getStr(turn, "id") != turnID {
				continue
			}
			res := &TurnResult{
				ThreadID:      threadID,
				TurnID:        turnID,
				Status:        getStr(turn, "status"),
				FinalText:     strings.TrimSpace(strings.Join(agentText, "")),
				Items:         items,
				Error:         turn["error"],
				Notifications: count,
				Plan:          plan,
				Diff:          diff,
				TokenUsage:    tokenUsage,
			}
			if res.Status == "" {
				res.Status = "unknown"
			}
			if turnItems := getList(turn, "items"); len(turnItems) > 0 {
				res.Items = turnItems
			}
			if d, ok := turn["durationMs"].(float64); ok {
				ms := int64(d)
				res.DurationMs = &ms
			}
			res.TimedOut = timedOut
			state := StateCompleted
			errText := ""
			if timedOut {
				state = StateInterrupted
				errText = fmt.Sprintf("timeout after %s; turn interrupted", timeout)
			}
			if !timedOut {
				switch res.Status {
				case "interrupted":
					state = StateInterrupted
				case "completed":
				default:
					state = StateFailed
					if res.Error != nil {
						errText = truncate(ErrorMessage(res.Error), 200)
					}
				}
			}
			if recorder != nil {
				res.AnswerPath, res.DiffPath = recorder.finishWithResult(tracker, state, errText, res)
			}
			return res, nil
		}
	}
}
