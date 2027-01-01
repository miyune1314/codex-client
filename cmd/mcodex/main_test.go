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
