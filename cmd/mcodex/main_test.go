package main

import "testing"

// Invalid invocations must be rejected with a usage error (exit 2)
// before the app-server is launched: with CODEX_BIN pointing nowhere,
// a validation error must not be masked as a connection failure (exit 1).
func TestRunValidatesBeforeStartingAppServer(t *testing.T) {
	t.Setenv("CODEX_BIN", "/nonexistent/mcodex-test-codex")
	cases := [][]string{
		{"bogus"},
		{"run"},
		{"run", "--timeout", "abc", "hi"},
		{"run", "--heartbeat", "NaN", "hi"},
		{"search-files"},
		{"thread"},
		{"thread", "bogus", "some-id"},
		// Positional arguments the command does not take used to be
		// silently dropped: `review fix the bug` started a default
		// review, `thread name ID` cleared the name.
		{"review", "fix", "the", "bug"},
		{"threads", "extra"},
		{"diff", "extra"},
		{"models", "extra"},
		{"usage", "extra"},
		{"search-files", "query", "extra"},
		{"thread", "show", "some-id", "extra"},
		{"thread", "name", "some-id"},
		{"thread", "name", "some-id", "two", "words"},
		// A non-positive threads --limit used to be forwarded to the
		// app-server as-is instead of failing as a usage error.
		{"threads", "--limit", "0"},
		{"threads", "--limit", "-1"},
	}
	for _, args := range cases {
		if got := run(args); got != 2 {
			t.Errorf("run(%q) = %d, want 2 (usage error before app-server start)", args, got)
		}
	}
}

func TestQueueValidatesHeartbeatBeforeOpeningFile(t *testing.T) {
	if got := queueCmd([]string{"--heartbeat", "+Inf", "/nonexistent/queue.txt"}); got != 2 {
		t.Errorf("queueCmd(--heartbeat +Inf ...) = %d, want 2", got)
	}
}

// A non-positive --concurrency used to be silently clamped to 1; it
// is a usage error now, rejected before the queue file is opened
// (and alongside --status, which ignores the value entirely).
func TestQueueRejectsNonPositiveConcurrency(t *testing.T) {
	cases := [][]string{
		{"--concurrency", "0", "/nonexistent/queue.txt"},
		{"--concurrency", "-3", "/nonexistent/queue.txt"},
		{"--status", "--concurrency", "0"},
	}
	for _, args := range cases {
		if got := queueCmd(args); got != 2 {
			t.Errorf("queueCmd(%q) = %d, want 2", args, got)
		}
	}
}

// status arguments that used to be silently ignored are usage
// errors now. None of these may prune or list anything.
func TestStatusCmdValidatesArgs(t *testing.T) {
	cases := [][]string{
		{"last", "extra"},
		{"--finished"},
		{"--prune", "last"},
		{"--limit", "0"},
		{"--limit", "-1"},
	}
	for _, args := range cases {
		if got := statusCmd(args); got != 2 {
			t.Errorf("statusCmd(%q) = %d, want 2", args, got)
		}
	}
}
