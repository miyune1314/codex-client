package codex

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseCodexConfig(t *testing.T) {
	cfg := ParseCodexConfig(`
model_provider = "OpenAI"
model = "gpt-6.3-astra"
model_reasoning_effort = "xhigh"

[model_providers.OpenAI]
base_url = "https://user:secret@relay.example.com/v1?token=abc"
experimental_bearer_token = "should-not-appear"

[model_providers.Other]
base_url = "https://other.example.com/v1"
`)
	if cfg.Model != "gpt-6.3-astra" || cfg.Effort != "xhigh" || cfg.Provider != "OpenAI" {
		t.Fatalf("unexpected cfg: %+v", cfg)
	}
	if cfg.BaseURL != "https://relay.example.com/v1" {
		t.Fatalf("base_url not sanitised: %q", cfg.BaseURL)
	}
	if strings.Contains(cfg.BaseURL, "secret") {
		t.Fatal("credential leaked into BaseURL")
	}
}

func TestResolveTaskMetaFallsBackToConfig(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.toml"),
		[]byte("model = \"cfg-model\"\nmodel_reasoning_effort = \"low\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", dir)
	if m := ResolveTaskMeta("", ""); m.Model != "cfg-model" || m.Effort != "low" {
		t.Fatalf("config fallback failed: %+v", m)
	}
	if m := ResolveTaskMeta("flag-model", "max"); m.Model != "flag-model" || m.Effort != "max" {
		t.Fatalf("flag override failed: %+v", m)
	}
}

func TestPruneStatuses(t *testing.T) {
	dir := t.TempDir()
	stale := newStatusRecorder(dir, "thread-stale111", "t1", "/repo", "old", nil, 1,
		TaskMeta{Model: "gpt-6.2-sol", Effort: "max"})
	stale.status.UpdatedAt = time.Now().Add(-time.Hour)
	stale.write()
	done := newStatusRecorder(dir, "thread-done2222", "t2", "/repo", "done", nil, 1)
	done.finish(nil, StateCompleted, "")

	// Status row carries model/effort.
	all, _ := ListStatuses(dir)
	found := false
	for _, s := range all {
		if s.ThreadID == "thread-stale111" {
			found = true
			if !s.Stale {
				t.Fatal("expected stale")
			}
			if row := FormatStatusRow(s, time.Now()); !strings.Contains(row, "gpt-6.2-sol/max") {
				t.Fatalf("row missing model/effort: %q", row)
			}
		}
	}
	if !found {
		t.Fatal("stale task not listed")
	}

	n, err := PruneStatuses(dir, false)
	if err != nil || n != 1 {
		t.Fatalf("prune stale: n=%d err=%v", n, err)
	}
	if all, _ = ListStatuses(dir); len(all) != 1 {
		t.Fatalf("finished task should remain, got %d", len(all))
	}
	if n, err = PruneStatuses(dir, true); err != nil || n != 1 {
		t.Fatalf("prune finished: n=%d err=%v", n, err)
	}
}
