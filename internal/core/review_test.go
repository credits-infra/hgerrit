package core

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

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
	cfgCopy := *eng.CurrentConfig()
	cfgCopy.ReviewerMutualVisibility = true
	eng.SetConfig(&cfgCopy)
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

func TestReviewerActorWhitelistValidation(t *testing.T) {
	ctx := context.Background()

	captureLogs := func(e *Engine) *[]string {
		var mu sync.Mutex
		var logs []string
		e.Logf = func(format string, args ...any) {
			mu.Lock()
			defer mu.Unlock()
			logs = append(logs, fmt.Sprintf(format, args...))
		}
		return &logs
	}

	// 1. Engine with empty reviewers list returns generic caller error and logs diagnostic detail.
	emptyEng, emptyRepo := setupTestEngine(t, config.Default())
	emptyLogs := captureLogs(emptyEng)
	err := emptyEng.ValidateReviewerActor("r1")
	wantEmptyErr := `reviewer actor "r1" is not configured for this repository`
	if err == nil || err.Error() != wantEmptyErr {
		t.Fatalf("expected error %q, got %v", wantEmptyErr, err)
	}
	if strings.Contains(err.Error(), "no reviewers configured") || strings.Contains(err.Error(), "configured:") {
		t.Fatalf("expected generic error without roster disclosure, got %v", err)
	}
	if len(*emptyLogs) != 1 || !strings.Contains((*emptyLogs)[0], `"r1"`) || !strings.Contains((*emptyLogs)[0], emptyRepo) || !strings.Contains((*emptyLogs)[0], "configured reviewers: none") {
		t.Fatalf("unexpected server log entries for empty config: %+v", *emptyLogs)
	}

	// 2. Engine with configured reviewers validates exact matches, rejects others without roster echo, and logs full roster.
	cfg := &config.Config{
		Quorum:    1,
		MaxRounds: 3,
		Reviewers: []config.ReviewerConfig{
			{Actor: "r1", Driver: config.DriverSubagent},
			{Actor: "r2", Driver: config.DriverSubagent},
		},
	}
	eng, repo := setupTestEngine(t, cfg)
	logs := captureLogs(eng)

	if err := eng.ValidateReviewerActor("r1"); err != nil {
		t.Fatalf("expected configured actor r1 to pass, got %v", err)
	}
	if len(*logs) != 0 {
		t.Fatalf("expected no rejection log for configured actor, got %+v", *logs)
	}
	for _, bad := range []string{"", "   "} {
		if err := eng.ValidateReviewerActor(bad); err == nil || !strings.Contains(err.Error(), "must not be empty") {
			t.Fatalf("expected empty actor error for %q, got %v", bad, err)
		}
	}

	err = eng.ValidateReviewerActor("unknown")
	wantUnknownErr := `reviewer actor "unknown" is not configured for this repository`
	if err == nil || err.Error() != wantUnknownErr {
		t.Fatalf("expected error %q, got %v", wantUnknownErr, err)
	}
	if strings.Contains(err.Error(), "r1") || strings.Contains(err.Error(), "r2") || strings.Contains(err.Error(), "configured:") {
		t.Fatalf("expected generic error without roster disclosure, got %v", err)
	}
	if len(*logs) == 0 || !strings.Contains((*logs)[len(*logs)-1], `"unknown"`) || !strings.Contains((*logs)[len(*logs)-1], repo) || !strings.Contains((*logs)[len(*logs)-1], "configured reviewers: r1, r2") {
		t.Fatalf("unexpected server log for unknown actor: %+v", *logs)
	}

	err = eng.ValidateReviewerActor(" r1 ")
	wantPaddedErr := `reviewer actor " r1 " is not configured for this repository`
	if err == nil || err.Error() != wantPaddedErr {
		t.Fatalf("expected error %q, got %v", wantPaddedErr, err)
	}
	if strings.Contains(err.Error(), "r2") || strings.Contains(err.Error(), "configured:") {
		t.Fatalf("expected generic error without roster disclosure, got %v", err)
	}
	if !strings.Contains((*logs)[len(*logs)-1], `" r1 "`) || !strings.Contains((*logs)[len(*logs)-1], "configured reviewers: r1, r2") {
		t.Fatalf("unexpected server log for whitespace-padded actor: %+v", *logs)
	}

	ch, err := eng.CreateChange(ctx, "orch", "Whitelist test")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\nfunc main() { println(100) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.UploadPatchset(ctx, "exec", ch.ID); err != nil {
		t.Fatal(err)
	}

	th, err := eng.AddThread(ctx, "r1", ch.ID, "app.go", 2, "note")
	if err != nil {
		t.Fatal(err)
	}

	// Unconfigured reviewer cannot Vote (even with valid score or before score check), leaving no vote and state IN_REVIEW.
	if _, err := eng.Vote(ctx, "rogue", ch.ID, 2, "spoof"); err == nil || !strings.Contains(err.Error(), "not configured for this repository") {
		t.Fatalf("expected Vote to reject unconfigured actor, got %v", err)
	}
	votes, err := eng.Store.ListVotes(ctx, ch.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range votes {
		if v.Axis == AxisCodeReview {
			t.Fatalf("unexpected Code-Review vote persisted for unconfigured actor: %+v", v)
		}
	}
	curCh, err := eng.Store.GetChange(ctx, ch.ID)
	if err != nil || curCh.State != StateInReview {
		t.Fatalf("expected state to remain IN_REVIEW, got %s err=%v", curCh.State, err)
	}

	// Unconfigured reviewer cannot ReplyThread, while orchestrator and human remain allowed.
	if _, err := eng.ReplyThread(ctx, "rogue", RoleReviewer, th.ID, "unauth reply", ""); err == nil || !strings.Contains(err.Error(), "not configured for this repository") {
		t.Fatalf("expected ReplyThread to reject unconfigured reviewer actor, got %v", err)
	}
	if _, err := eng.ReplyThread(ctx, "orch", RoleOrchestrator, th.ID, "orchestrator follow-up", ""); err != nil {
		t.Fatalf("expected orchestrator ReplyThread to succeed, got %v", err)
	}
	if _, err := eng.ReplyThread(ctx, "human", RoleHuman, th.ID, "human follow-up", ""); err != nil {
		t.Fatalf("expected human ReplyThread to succeed, got %v", err)
	}
}

func TestReloadConfigAndConcurrency(t *testing.T) {
	repo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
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
	if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rootCfgPath := filepath.Join(repo, ".hgerrit.yaml")
	if err := os.WriteFile(rootCfgPath, []byte("quorum: 2\nmax_rounds: 3\nreviewers:\n  - actor: r1\n    driver: subagent\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "app.go", ".hgerrit.yaml")
	runGit("commit", "-m", "init")

	eng, err := OpenEngine(repo)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	var logMu sync.Mutex
	var reloadLogs []string
	eng.Logf = func(format string, args ...any) {
		logMu.Lock()
		defer logMu.Unlock()
		reloadLogs = append(reloadLogs, fmt.Sprintf(format, args...))
	}

	if !eng.CurrentConfig().HasReviewer("r1") {
		t.Fatal("expected initial config to include r1")
	}
	if changed, err := eng.ReloadConfig(); err != nil || changed {
		t.Fatalf("expected no-op reload, got changed=%v err=%v", changed, err)
	}

	// Same-length edit in .hgerrit.yaml (r1 -> r2).
	if err := os.WriteFile(rootCfgPath, []byte("quorum: 2\nmax_rounds: 3\nreviewers:\n  - actor: r2\n    driver: subagent\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if changed, err := eng.ReloadConfig(); err != nil || !changed {
		t.Fatalf("ReloadConfig root edit failed: changed=%v err=%v", changed, err)
	}
	if eng.CurrentConfig().HasReviewer("r1") || !eng.CurrentConfig().HasReviewer("r2") {
		t.Fatalf("expected r2 after root reload, got %+v", eng.CurrentConfig().Reviewers)
	}

	// Higher-precedence .git/hgerrit/config.yaml overrides .hgerrit.yaml.
	gitCfgPath := filepath.Join(eng.Git.GitCommonDir, "hgerrit", "config.yaml")
	if err := os.WriteFile(gitCfgPath, []byte("quorum: 1\nreviewers:\n  - actor: r3\n    driver: subagent\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if changed, err := eng.ReloadConfig(); err != nil || !changed {
		t.Fatalf("ReloadConfig git override failed: changed=%v err=%v", changed, err)
	}
	if !eng.CurrentConfig().HasReviewer("r3") || eng.CurrentConfig().HasReviewer("r2") || eng.CurrentConfig().Quorum != 1 {
		t.Fatalf("expected git config override, got %+v", eng.CurrentConfig())
	}

	// Invalid YAML returns an error, logs via Logf, and preserves the last valid config until fixed.
	if err := os.WriteFile(gitCfgPath, []byte("quorum: 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if changed, err := eng.ReloadConfig(); err == nil || changed {
		t.Fatalf("expected ReloadConfig to fail with changed=false on invalid config, got changed=%v err=%v", changed, err)
	}
	if !eng.CurrentConfig().HasReviewer("r3") || eng.CurrentConfig().Quorum != 1 {
		t.Fatalf("expected last valid config preserved on reload error, got %+v", eng.CurrentConfig())
	}
	logMu.Lock()
	hasReloadErrLog := len(reloadLogs) == 1 && strings.Contains(reloadLogs[0], "config reload failed")
	logMu.Unlock()
	if !hasReloadErrLog {
		t.Fatalf("expected server reload failure log, got %+v", reloadLogs)
	}

	// Deleting .git/hgerrit/config.yaml falls back to .hgerrit.yaml.
	if err := os.Remove(gitCfgPath); err != nil {
		t.Fatal(err)
	}
	if changed, err := eng.ReloadConfig(); err != nil || !changed {
		t.Fatalf("ReloadConfig fallback failed: changed=%v err=%v", changed, err)
	}
	if !eng.CurrentConfig().HasReviewer("r2") || eng.CurrentConfig().Quorum != 2 {
		t.Fatalf("expected fallback to .hgerrit.yaml, got %+v", eng.CurrentConfig())
	}

	// Concurrent ReloadConfig + CurrentConfig + ValidateReviewerActor under -race.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func(idx int) {
			defer wg.Done()
			actor := "r2"
			if idx%2 == 1 {
				actor = "r4"
			}
			_ = os.WriteFile(rootCfgPath, []byte("quorum: 2\nreviewers:\n  - actor: "+actor+"\n    driver: subagent\n"), 0o644)
			_, _ = eng.ReloadConfig()
		}(i)
		go func() {
			defer wg.Done()
			_ = eng.CurrentConfig().ReviewerActors()
			_ = eng.ValidateReviewerActor("r2")
		}()
	}
	wg.Wait()
}

func TestQuorumIgnoresStaleVotesFromRemovedReviewers(t *testing.T) {
	repo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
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
	if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(repo, ".hgerrit.yaml")
	if err := os.WriteFile(cfgPath, []byte("quorum: 2\nmax_rounds: 3\nreviewers:\n  - actor: old-rev\n    driver: subagent\n  - actor: keep-1\n    driver: subagent\n  - actor: keep-2\n    driver: subagent\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "app.go", ".hgerrit.yaml")
	runGit("commit", "-m", "init")

	eng, err := OpenEngine(repo)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	ctx := context.Background()
	ch, err := eng.CreateChange(ctx, "orch", "Stale vote quorum test")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\nfunc main() { println(1) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.UploadPatchset(ctx, "exec", ch.ID); err != nil {
		t.Fatal(err)
	}

	// 1. old-rev votes +1 before config edit, then old-rev is removed.
	if _, err := eng.Vote(ctx, "old-rev", ch.ID, 1, "old ok"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte("quorum: 2\nmax_rounds: 3\nreviewers:\n  - actor: keep-1\n    driver: subagent\n  - actor: keep-2\n    driver: subagent\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.ReloadConfig(); err != nil {
		t.Fatal(err)
	}
	if err := eng.ValidateReviewerActor("old-rev"); err == nil {
		t.Fatal("expected removed reviewer old-rev to be rejected after reload")
	}

	// keep-1 votes +1: stale old-rev vote must NOT count, so state remains IN_REVIEW and progress is 1/2.
	chAfterKeep1, err := eng.Vote(ctx, "keep-1", ch.ID, 1, "keep-1 ok")
	if err != nil {
		t.Fatal(err)
	}
	if chAfterKeep1.State != StateInReview {
		t.Fatalf("expected IN_REVIEW when only 1 active configured reviewer voted, got %s", chAfterKeep1.State)
	}
	validVotes, activeConfigured, quorum, err := eng.QuorumProgress(ctx, ch.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if validVotes != 1 || activeConfigured != 2 || quorum != 2 {
		t.Fatalf("expected QuorumProgress(1, 2, 2), got (%d, %d, %d)", validVotes, activeConfigured, quorum)
	}

	// keep-2 votes +1 -> reaches 2/2 and advances to CODE_ORCHESTRATOR_TRIAGE.
	chFinal, err := eng.Vote(ctx, "keep-2", ch.ID, 1, "keep-2 ok")
	if err != nil {
		t.Fatal(err)
	}
	if chFinal.State != StateTriage {
		t.Fatalf("expected CODE_ORCHESTRATOR_TRIAGE after 2/2 active votes, got %s", chFinal.State)
	}

	// 2. Hot-added never-dispatched reviewer (#64) does not stall fallback validVotes >= activeConfigured.
	if err := os.WriteFile(cfgPath, []byte("quorum: 3\nmax_rounds: 3\nreviewers:\n  - actor: r1\n    driver: subagent\n  - actor: r2\n    driver: subagent\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.ReloadConfig(); err != nil {
		t.Fatal(err)
	}
	ch2, err := eng.CreateChange(ctx, "orch", "Hot-added reviewer fallback")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\nfunc main() { println(2) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.UploadPatchset(ctx, "exec", ch2.ID); err != nil {
		t.Fatal(err)
	}
	// Hot-add r3 (never dispatched for ch2 PS1).
	if err := os.WriteFile(cfgPath, []byte("quorum: 3\nmax_rounds: 3\nreviewers:\n  - actor: r1\n    driver: subagent\n  - actor: r2\n    driver: subagent\n  - actor: r3\n    driver: subagent\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.ReloadConfig(); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Vote(ctx, "r1", ch2.ID, 1, "r1 ok"); err != nil {
		t.Fatal(err)
	}
	ch2AfterR2, err := eng.Vote(ctx, "r2", ch2.ID, 1, "r2 ok")
	if err != nil {
		t.Fatal(err)
	}
	if ch2AfterR2.State != StateTriage {
		t.Fatalf("expected CODE_ORCHESTRATOR_TRIAGE when all dispatched configured reviewers voted (ignoring never-dispatched r3), got %s", ch2AfterR2.State)
	}

	// 3. computeVetoLock ignores removed -2 voters (#68).
	if err := os.WriteFile(cfgPath, []byte("quorum: 2\nmax_rounds: 3\nreviewers:\n  - actor: r1\n    driver: subagent\n  - actor: r2\n    driver: subagent\n  - actor: r3\n    driver: subagent\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.ReloadConfig(); err != nil {
		t.Fatal(err)
	}
	ch3, err := eng.CreateChange(ctx, "orch", "Veto lock stale voter test")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\nfunc main() { println(3) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.UploadPatchset(ctx, "exec", ch3.ID); err != nil {
		t.Fatal(err)
	}
	th3, err := eng.AddThread(ctx, "r1", ch3.ID, "app.go", 2, "potential issue")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Vote(ctx, "r1", ch3.ID, -2, "veto 1"); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Vote(ctx, "r2", ch3.ID, -2, "veto 2"); err != nil {
		t.Fatal(err)
	}
	inboxLocked, err := eng.GetTriageInbox(ctx, ch3.ID)
	if err != nil || !inboxLocked.VetoLocked {
		t.Fatalf("expected VetoLocked=true before removing r2, got %+v err=%v", inboxLocked, err)
	}
	// Remove r2 from config and reload -> veto lock clears and WONTFIX succeeds.
	if err := os.WriteFile(cfgPath, []byte("quorum: 2\nmax_rounds: 3\nreviewers:\n  - actor: r1\n    driver: subagent\n  - actor: r3\n    driver: subagent\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.ReloadConfig(); err != nil {
		t.Fatal(err)
	}
	inboxUnlocked, err := eng.GetTriageInbox(ctx, ch3.ID)
	if err != nil || inboxUnlocked.VetoLocked || len(inboxUnlocked.VetoActors) != 1 {
		t.Fatalf("expected VetoLocked=false with only r1 after removing r2, got %+v err=%v", inboxUnlocked, err)
	}
	if _, err := eng.TriageThread(ctx, "orch", th3.ID, DecisionWontFix, "not applicable", "", ""); err != nil {
		t.Fatalf("expected WONTFIX to succeed once removed -2 voter no longer counts, got %v", err)
	}
}

func TestRunHookBoundedByCloseAndTimeout(t *testing.T) {
	// 1. Timeout bound kills hung hook promptly so Wait returns within bound.
	eng, repo := setupTestEngine(t, config.Default())
	eng.hookTimeout = 100 * time.Millisecond
	eng.runHook(context.Background(), []string{"sh", "-c", "sleep 30"}, "chg-hook", 1, repo)

	waitDone := make(chan struct{})
	go func() {
		defer close(waitDone)
		eng.Wait()
	}()
	select {
	case <-waitDone:
	case <-time.After(2 * time.Second):
		t.Fatal("expected hung hook to be bounded by hookTimeout")
	}

	// 2. Close cancels active hooks promptly and post-Close runHook is a clean no-op.
	eng2, repo2 := setupTestEngine(t, config.Default())
	eng2.hookTimeout = 30 * time.Second
	eng2.runHook(context.Background(), []string{"sh", "-c", "sleep 30"}, "chg-hook2", 1, repo2)

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- eng2.Close()
	}()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected Close to cancel active hook promptly")
	}

	eng2.runHook(context.Background(), []string{"sh", "-c", "sleep 1"}, "chg-hook2", 1, repo2)
}
