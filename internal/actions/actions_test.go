package actions

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/endcredits/hgerrit/internal/config"
	"github.com/endcredits/hgerrit/internal/core"
	"github.com/endcredits/hgerrit/internal/gitx"
	"github.com/endcredits/hgerrit/internal/runner"
	"github.com/endcredits/hgerrit/internal/store"
)

func setupTestRegistry(t *testing.T) *Registry {
	t.Helper()
	repo := t.TempDir()
	runGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Tester",
			"GIT_AUTHOR_EMAIL=tester@example.com",
			"GIT_COMMITTER_NAME=Tester",
			"GIT_COMMITTER_EMAIL=tester@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit("init")
	runGit("config", "user.name", "Tester")
	runGit("config", "user.email", "tester@example.com")
	_ = os.WriteFile(filepath.Join(repo, "f.txt"), []byte("v1\n"), 0o644)
	runGit("add", "f.txt")
	runGit("commit", "-m", "init")

	g, err := gitx.Open(repo)
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(g.GitCommonDir)
	if err != nil {
		t.Fatal(err)
	}
	eng := core.NewEngine(config.Default(), g, s, runner.NewBroker())
	t.Cleanup(func() { _ = eng.Close() })
	return NewRegistry(eng)
}

func TestSchemaAndFlagBindingConsistency(t *testing.T) {
	reg := setupTestRegistry(t)
	def, ok := reg.GetByName("human_override")
	if !ok {
		t.Fatal("missing human_override action")
	}
	if def.CLIName != "human-override" || !def.HumanOnly {
		t.Fatalf("unexpected action metadata: %+v", def)
	}

	props, _ := def.InputSchema["properties"].(map[string]any)
	if _, ok := props["score"]; !ok {
		t.Fatalf("expected score in JSON schema: %+v", def.InputSchema)
	}

	parsed, err := BindFlags(def.InputType, []string{"--change-id", "chg-1", "--score", "1", "--description", "ok"})
	if err != nil {
		t.Fatalf("BindFlags failed: %v", err)
	}
	in := parsed.(*humanOverrideInput)
	if in.ChangeID != "chg-1" || in.Score != 1 || in.Description != "ok" {
		t.Fatalf("unexpected bound flags: %+v", in)
	}

	// Missing required flag must error.
	if _, err := BindFlags(def.InputType, []string{"--change-id", "chg-1", "--score", "1"}); err == nil {
		t.Fatal("expected missing required parameter error")
	}

	// Default value in DecodeJSON for wait_for_triage.
	wDef, _ := reg.GetByName("wait_for_triage")
	wVal, err := DecodeJSON(wDef.InputType, json.RawMessage(`{"change_id":"chg-1"}`))
	if err != nil {
		t.Fatal(err)
	}
	if wVal.(*waitForTriageInput).TimeoutSec != 90 {
		t.Fatalf("expected default timeout_sec=90, got %d", wVal.(*waitForTriageInput).TimeoutSec)
	}
}

func TestRBACAndHumanOnlyEnforcement(t *testing.T) {
	reg := setupTestRegistry(t)
	ctx := context.Background()

	// HumanOnly must be blocked on MCP even for role=human.
	for _, actionName := range []string{"human_override", "reviewer_skip", "close_change", "gc"} {
		_, err := reg.InvokeJSON(ctx, Invocation{
			Channel: ChannelMCP,
			Role:    core.RoleHuman,
			Actor:   "human",
		}, actionName, json.RawMessage(`{"change_id":"chg-1","score":1,"description":"bypass","actor":"r1"}`))
		if err == nil {
			t.Fatalf("expected MCP invocation of HumanOnly %s to be rejected", actionName)
		}
	}

	// Executor cannot call get_inbox, vote, get_triage_inbox, or create_change.
	for _, forbidden := range []string{"get_inbox", "vote", "get_triage_inbox", "create_change"} {
		_, err := reg.InvokeJSON(ctx, Invocation{
			Channel: ChannelMCP,
			Role:    core.RoleExecutor,
			Actor:   "exec",
		}, forbidden, json.RawMessage(`{"change_id":"chg-1","title":"x","score":1}`))
		if err == nil {
			t.Fatalf("expected executor invocation of %s to be rejected", forbidden)
		}
	}

	// Orchestrator cannot call vote or add_thread.
	for _, forbidden := range []string{"vote", "add_thread"} {
		_, err := reg.InvokeJSON(ctx, Invocation{
			Channel: ChannelMCP,
			Role:    core.RoleOrchestrator,
			Actor:   "orch",
		}, forbidden, json.RawMessage(`{"change_id":"chg-1","score":1,"file_path":"a","body":"b"}`))
		if err == nil {
			t.Fatalf("expected orchestrator invocation of %s to be rejected", forbidden)
		}
	}

	// Reviewer cannot call triage_thread or get_todo_fix.
	for _, forbidden := range []string{"triage_thread", "get_todo_fix"} {
		_, err := reg.InvokeJSON(ctx, Invocation{
			Channel: ChannelMCP,
			Role:    core.RoleReviewer,
			Actor:   "rev",
		}, forbidden, json.RawMessage(`{"change_id":"chg-1","thread_id":1,"decision":"ACCEPT"}`))
		if err == nil {
			t.Fatalf("expected reviewer invocation of %s to be rejected", forbidden)
		}
	}

	// Happy path through Registry.InvokeJSON: orchestrator creates change and lists it.
	res, err := reg.InvokeJSON(ctx, Invocation{
		Channel: ChannelCLI,
		Role:    core.RoleOrchestrator,
		Actor:   "orch",
	}, "create_change", json.RawMessage(`{"title":"via registry"}`))
	if err != nil {
		t.Fatalf("create_change via registry failed: %v", err)
	}
	if res == nil {
		t.Fatal("nil create_change result")
	}
}
