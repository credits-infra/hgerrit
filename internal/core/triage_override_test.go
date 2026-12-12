package core

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/endcredits/hgerrit/internal/config"
)

func TestTriageGuardrailsVetoLockAndMaxRounds(t *testing.T) {
	cfg := &config.Config{
		Quorum:    2,
		MaxRounds: 2,
		Reviewers: []config.ReviewerConfig{
			{Actor: "r1", Driver: config.DriverSubagent},
			{Actor: "r2", Driver: config.DriverSubagent},
		},
	}
	eng, repo := setupTestEngine(t, cfg)
	ctx := context.Background()

	ch, err := eng.CreateChange(ctx, "orch", "Veto lock test")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\nfunc main() { panic(1) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.UploadPatchset(ctx, "exec", ch.ID); err != nil {
		t.Fatal(err)
	}

	th, err := eng.AddThread(ctx, "r1", ch.ID, "app.go", 2, "unhandled panic")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Vote(ctx, "r1", ch.ID, -2, "blocking panic"); err != nil {
		t.Fatal(err)
	}
	ch, err = eng.Vote(ctx, "r2", ch.ID, -2, "confirmed blocking panic")
	if err != nil {
		t.Fatal(err)
	}
	if ch.State != StateTriage {
		t.Fatalf("expected CODE_ORCHESTRATOR_TRIAGE, got %s", ch.State)
	}

	inbox, err := eng.GetTriageInbox(ctx, ch.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !inbox.VetoLocked || len(inbox.VetoActors) != 2 {
		t.Fatalf("expected veto lock active with 2 actors, got %+v", inbox)
	}

	// DISPUTE without evidence must fail.
	if _, err := eng.TriageThread(ctx, "orch", th.ID, DecisionDispute, "not a bug", "", ""); err == nil {
		t.Fatal("expected DISPUTE without evidence to fail")
	}

	// WONTFIX must be blocked when >= 2 reviewers voted -2.
	if _, err := eng.TriageThread(ctx, "orch", th.ID, DecisionWontFix, "ignore", "", ""); err == nil {
		t.Fatal("expected WONTFIX to be blocked by -2 veto lock")
	}

	// DISPUTE with evidence succeeds, and FinalizeTriage escalates to NEEDS_HUMAN because veto lock is active.
	if _, err := eng.TriageThread(ctx, "orch", th.ID, DecisionDispute, "unreachable", "line 2 guarded", ""); err != nil {
		t.Fatalf("expected DISPUTE with evidence to succeed, got %v", err)
	}
	ch, err = eng.FinalizeTriage(ctx, "orch", ch.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ch.State != StateNeedsHuman {
		t.Fatalf("expected NEEDS_HUMAN on veto lock, got %s", ch.State)
	}

	// HumanOverride -1 forces EXECUTOR_FIXING with P0 TODO_FIX.
	if _, err := eng.HumanOverride(ctx, "human", ch.ID, -1, ""); err == nil {
		t.Fatal("expected empty description on HumanOverride to fail")
	}
	ch, err = eng.HumanOverride(ctx, "human", ch.ID, -1, "replace panic with error return")
	if err != nil {
		t.Fatal(err)
	}
	if ch.State != StateExecutorFixing {
		t.Fatalf("expected EXECUTOR_FIXING after HumanOverride -1, got %s", ch.State)
	}
	todo, err := eng.GetTodoFix(ctx, ch.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(todo.Items) != 1 || todo.Items[0].Priority != "P0" || todo.Items[0].Source != "human_override" {
		t.Fatalf("unexpected P0 override todo: %+v", todo.Items)
	}

	// PS2 reaches max_rounds=2 -> ACCEPT in triage still triggers NEEDS_HUMAN breaker.
	if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\nfunc main() { println(99) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.UploadPatchset(ctx, "exec", ch.ID); err != nil {
		t.Fatal(err)
	}
	th2, err := eng.AddThread(ctx, "r1", ch.ID, "app.go", 2, "style tweak")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = eng.Vote(ctx, "r1", ch.ID, -1, "nit")
	_, _ = eng.Vote(ctx, "r2", ch.ID, 1, "ok")
	if _, err := eng.TriageThread(ctx, "orch", th2.ID, DecisionAccept, "fix nit", "", "use logger"); err != nil {
		t.Fatal(err)
	}
	ch, err = eng.FinalizeTriage(ctx, "orch", ch.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ch.State != StateNeedsHuman {
		t.Fatalf("expected NEEDS_HUMAN when round >= max_rounds, got %s", ch.State)
	}

	// HumanOverride +1 resolves everything and advances to LGTM.
	ch, err = eng.HumanOverride(ctx, "human", ch.ID, 1, "acceptable for V1")
	if err != nil {
		t.Fatal(err)
	}
	if ch.State != StateLGTM {
		t.Fatalf("expected LGTM after HumanOverride +1, got %s", ch.State)
	}

	md, err := eng.ExportMarkdown(ctx, ch.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(md, "acceptable for V1") || !strings.Contains(md, "LGTM") {
		t.Fatalf("unexpected exported markdown:\n%s", md)
	}

	ch, err = eng.CloseChange(ctx, "human", ch.ID)
	if err != nil || ch.State != StateClosed {
		t.Fatalf("expected CLOSED, got %s err=%v", ch.State, err)
	}
	if _, err := eng.GC(ctx); err != nil {
		t.Fatalf("GC failed: %v", err)
	}
}
