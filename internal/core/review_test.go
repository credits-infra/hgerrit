package core

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/endcredits/hgerrit/internal/config"
	"github.com/endcredits/hgerrit/internal/store"
)

func TestReviewerMutualVisibilityAndCounterexample(t *testing.T) {
	cfg := &config.Config{
		Quorum:                   2,
		MaxRounds:                3,
		ReviewerMutualVisibility: false,
		Reviewers: []config.ReviewerConfig{
			{Actor: "kimi", Driver: config.DriverSubagent},
			{Actor: "qwen", Driver: config.DriverSubagent},
		},
	}
	eng, repo := setupTestEngine(t, cfg)
	ctx := context.Background()

	ch, err := eng.CreateChange(ctx, "orch", "Visibility test")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\nfunc main() { println(10) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.UploadPatchset(ctx, "exec", ch.ID); err != nil {
		t.Fatal(err)
	}

	thKimi, err := eng.AddThread(ctx, "kimi", ch.ID, "app.go", 2, "kimi concern")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.AddThread(ctx, "qwen", ch.ID, "app.go", 2, "qwen concern"); err != nil {
		t.Fatal(err)
	}

	inboxKimi, err := eng.GetInbox(ctx, "kimi", ch.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(inboxKimi.Threads) != 1 || inboxKimi.Threads[0].Author != "kimi" {
		t.Fatalf("expected isolated inbox with only kimi thread, got %+v", inboxKimi.Threads)
	}

	// Enable mutual visibility and verify both threads appear.
	eng.Config.ReviewerMutualVisibility = true
	inboxBoth, err := eng.GetInbox(ctx, "kimi", ch.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(inboxBoth.Threads) != 2 {
		t.Fatalf("expected 2 threads with mutual visibility enabled, got %d", len(inboxBoth.Threads))
	}

	// Mark kimi's thread DISPUTED and ensure reviewer reply requires counterexample.
	if err := eng.Store.UpdateThreadTriage(ctx, thKimi.ID, ThreadDisputed, DecisionDispute, "works fine", "line 2"); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.ReplyThread(ctx, "kimi", RoleReviewer, thKimi.ID, "still broken", ""); err == nil {
		t.Fatal("expected error when reviewer replies to DISPUTED thread without counterexample")
	}
	if _, err := eng.ReplyThread(ctx, "kimi", RoleReviewer, thKimi.ID, "still broken", "input x=-1 panics"); err != nil {
		t.Fatalf("expected reply with counterexample to succeed, got %v", err)
	}
}

func TestQuorumAndSkipReviewerUnblocking(t *testing.T) {
	cfg := &config.Config{
		Quorum:    2,
		MaxRounds: 3,
		Reviewers: []config.ReviewerConfig{
			{Actor: "r1", Driver: config.DriverSubagent},
			{Actor: "r2", Driver: config.DriverSubagent},
			{Actor: "r3", Driver: config.DriverSubagent},
		},
	}
	eng, repo := setupTestEngine(t, cfg)
	ctx := context.Background()

	ch, err := eng.CreateChange(ctx, "orch", "Quorum test")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\nfunc main() { println(20) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.UploadPatchset(ctx, "exec", ch.ID); err != nil {
		t.Fatal(err)
	}

	// First vote stays IN_REVIEW.
	ch, err = eng.Vote(ctx, "r1", ch.ID, 1, "looks ok")
	if err != nil {
		t.Fatal(err)
	}
	if ch.State != StateInReview {
		t.Fatalf("expected IN_REVIEW after 1/2 quorum vote, got %s", ch.State)
	}

	// Second vote reaches quorum=2 -> CODE_ORCHESTRATOR_TRIAGE.
	ch, err = eng.Vote(ctx, "r2", ch.ID, 2, "ship it")
	if err != nil {
		t.Fatal(err)
	}
	if ch.State != StateTriage {
		t.Fatalf("expected CODE_ORCHESTRATOR_TRIAGE after 2/2 quorum, got %s", ch.State)
	}

	// FileDiff check.
	diff, err := eng.GetFileDiff(ctx, ch.ID, "app.go", 0, 1)
	if err != nil || !strings.Contains(diff, "println(20)") {
		t.Fatalf("unexpected FileDiff: err=%v diff=%s", err, diff)
	}

	// Test SkipReviewer unblocking when quorum=2 and only 2 reviewers remain where 1 is skipped.
	cfg2 := &config.Config{
		Quorum:    2,
		MaxRounds: 3,
		Reviewers: []config.ReviewerConfig{
			{Actor: "r1", Driver: config.DriverSubagent},
			{Actor: "r2", Driver: config.DriverSubagent},
		},
	}
	eng2, repo2 := setupTestEngine(t, cfg2)
	ch2, _ := eng2.CreateChange(ctx, "orch", "Skip test")
	_ = os.WriteFile(filepath.Join(repo2, "app.go"), []byte("package main\nfunc main() { println(30) }\n"), 0o644)
	_, _ = eng2.UploadPatchset(ctx, "exec", ch2.ID)
	ch2, err = eng2.Vote(ctx, "r1", ch2.ID, 1, "good")
	if err != nil || ch2.State != StateInReview {
		t.Fatalf("expected IN_REVIEW, got %s err=%v", ch2.State, err)
	}
	ch2, err = eng2.SkipReviewer(ctx, "human", ch2.ID, "r2")
	if err != nil || ch2.State != StateTriage {
		t.Fatalf("expected SkipReviewer to unblock into CODE_ORCHESTRATOR_TRIAGE, got %s err=%v", ch2.State, err)
	}
}

func TestSubagentVoteMarksReviewerRunDone(t *testing.T) {
	cfg := &config.Config{
		Quorum:    2,
		MaxRounds: 3,
		Reviewers: []config.ReviewerConfig{
			{Actor: "neon", Driver: config.DriverSubagent},
			{Actor: "hydrogen", Driver: config.DriverSubagent},
			{Actor: "sub3", Driver: config.DriverSubagent},
		},
	}
	eng, repo := setupTestEngine(t, cfg)
	ctx := context.Background()

	ch, err := eng.CreateChange(ctx, "orch", "Subagent status test")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\nfunc main() { println(42) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.UploadPatchset(ctx, "exec", ch.ID); err != nil {
		t.Fatal(err)
	}

	if _, err := eng.Vote(ctx, "neon", ch.ID, 2, "lgtm"); err != nil {
		t.Fatal(err)
	}
	runs, err := eng.Store.ListReviewerRuns(ctx, ch.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	byActor := make(map[string]string, len(runs))
	for _, r := range runs {
		byActor[r.Actor] = r.Status
		if r.Actor == "neon" && r.FinishedAt == "" {
			t.Fatalf("expected finished_at to be populated for neon, got empty")
		}
	}
	if byActor["neon"] != "DONE" {
		t.Fatalf("expected neon subagent run status DONE after Vote, got %q", byActor["neon"])
	}
	if byActor["hydrogen"] != "PENDING" {
		t.Fatalf("expected hydrogen subagent run status PENDING before Vote, got %q", byActor["hydrogen"])
	}

	// Skipping a subagent run must NOT be overwritten if Vote/markSubagentRunDone runs afterward.
	if err := eng.Store.MarkReviewerSkipped(ctx, ch.ID, 1, "hydrogen"); err != nil {
		t.Fatal(err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	eng.markSubagentRunDone(canceledCtx, ch.ID, 1, "hydrogen")
	runsAfterSkip, err := eng.Store.ListReviewerRuns(ctx, ch.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range runsAfterSkip {
		if r.Actor == "hydrogen" && (!r.Skipped || r.Status != "SKIPPED") {
			t.Fatalf("expected skipped hydrogen run not to be resurrected by markSubagentRunDone, got %+v", r)
		}
	}

	// Verify canceled caller context still transitions an unskipped pending subagent run to DONE.
	eng.markSubagentRunDone(canceledCtx, ch.ID, 1, "sub3")
	runsAfterCanceled, err := eng.Store.ListReviewerRuns(ctx, ch.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	foundSub3Done := false
	for _, r := range runsAfterCanceled {
		if r.Actor == "sub3" && r.Status == "DONE" {
			foundSub3Done = true
		}
	}
	if !foundSub3Done {
		t.Fatalf("expected canceled caller context to still mark sub3 DONE, got %+v", runsAfterCanceled)
	}

	// FAILED runs must NOT be rewritten to DONE.
	if _, err := eng.Store.UpsertReviewerRun(ctx, store.ReviewerRun{
		ChangeID: ch.ID, PSNum: 1, Actor: "failedsub", Driver: config.DriverSubagent, Status: "FAILED", ExitCode: 1,
	}); err != nil {
		t.Fatal(err)
	}
	eng.markSubagentRunDone(ctx, ch.ID, 1, "failedsub")
	runsAfterFail, err := eng.Store.ListReviewerRuns(ctx, ch.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range runsAfterFail {
		if r.Actor == "failedsub" && r.Status != "FAILED" {
			t.Fatalf("expected FAILED run not to be overwritten by markSubagentRunDone, got %+v", r)
		}
	}
}
