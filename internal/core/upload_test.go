package core

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/endcredits/hgerrit/internal/config"
	"github.com/endcredits/hgerrit/internal/gitx"
	"github.com/endcredits/hgerrit/internal/runner"
	"github.com/endcredits/hgerrit/internal/store"
)

func setupTestEngine(t *testing.T, cfg *config.Config) (*Engine, string) {
	t.Helper()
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
	runGit("add", "app.go")
	runGit("commit", "-m", "init")

	gitClient, err := gitx.Open(repo)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(gitClient.GitCommonDir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg == nil {
		cfg = config.Default()
	}
	eng := NewEngine(cfg, gitClient, st, runner.NewBroker())
	t.Cleanup(func() {
		_ = eng.Close()
	})
	return eng, repo
}

func TestUploadPatchsetVerifiedFailAndRecovery(t *testing.T) {
	cfg := &config.Config{
		Quorum:    1,
		MaxRounds: 3,
		Verified:  []string{"test -f pass.flag"},
		Reviewers: []config.ReviewerConfig{
			{Actor: "qwen", Driver: config.DriverSubagent},
		},
	}
	eng, repo := setupTestEngine(t, cfg)
	ctx := context.Background()

	ch, err := eng.CreateChange(ctx, "orch", "Add feature")
	if err != nil {
		t.Fatal(err)
	}
	if ch.State != StateInit {
		t.Fatalf("expected INIT, got %s", ch.State)
	}

	// PS1: missing pass.flag -> Verified -1 -> EXECUTOR_FIXING, zero reviewer runs.
	if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\nfunc main() { println(1) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res1, err := eng.UploadPatchset(ctx, "exec", ch.ID)
	if err != nil {
		t.Fatal(err)
	}
	if res1.VerifiedScore != -1 || res1.Change.State != StateExecutorFixing {
		t.Fatalf("expected Verified -1 and EXECUTOR_FIXING, got score=%d state=%s", res1.VerifiedScore, res1.Change.State)
	}
	if len(res1.PendingSubagents) != 0 {
		t.Fatalf("expected zero reviewers dispatched on verified failure, got %+v", res1.PendingSubagents)
	}

	todo, err := eng.GetTodoFix(ctx, ch.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(todo.Items) != 1 || todo.Items[0].Priority != "P0" || todo.Items[0].Source != "verified" {
		t.Fatalf("unexpected todo items: %+v", todo.Items)
	}

	// PS2: fix by creating pass.flag -> Verified +1 -> IN_REVIEW + subagent returned.
	if err := os.WriteFile(filepath.Join(repo, "pass.flag"), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res2, err := eng.UploadPatchset(ctx, "exec", ch.ID)
	if err != nil {
		t.Fatal(err)
	}
	if res2.VerifiedScore != 1 || res2.Change.State != StateInReview || res2.Change.Round != 1 {
		t.Fatalf("unexpected PS2 result: %+v", res2)
	}
	if len(res2.PendingSubagents) != 1 || res2.PendingSubagents[0].Actor != "qwen" {
		t.Fatalf("expected qwen pending subagent, got %+v", res2.PendingSubagents)
	}

	// Idempotent retry in IN_REVIEW with identical working tree.
	retry, err := eng.UploadPatchset(ctx, "exec", ch.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !retry.Idempotent || retry.Patchset.PSNum != 2 {
		t.Fatalf("expected idempotent retry on ps2, got %+v", retry)
	}

	// Verify Executor TODO_FIX view contains zero raw threads even if a thread exists.
	_, err = eng.Store.CreateThread(ctx, store.Thread{
		ChangeID: ch.ID,
		PSNum:    2,
		Author:   "qwen",
		FilePath: "app.go",
		Line:     2,
		Body:     "raw reviewer comment that executor must not see",
		Status:   ThreadOpen,
	})
	if err != nil {
		t.Fatal(err)
	}
	todoAfter, err := eng.GetTodoFix(ctx, ch.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(todoAfter.Items) != 0 {
		t.Fatalf("expected open todo items cleared after PS2, got %+v", todoAfter.Items)
	}
	_ = strings.Contains("", "")
}

func TestExecReviewerFailedWhenMissingVote(t *testing.T) {
	cfg := &config.Config{
		Quorum:    1,
		MaxRounds: 3,
		Reviewers: []config.ReviewerConfig{
			{
				Actor:      "exec-rev",
				Driver:     config.DriverExec,
				Cmd:        []string{"sh", "-c", "echo ran without voting"},
				TimeoutSec: 10,
			},
		},
	}
	eng, repo := setupTestEngine(t, cfg)
	ctx := context.Background()

	ch, err := eng.CreateChange(ctx, "orch", "Missing vote run")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package main\nfunc main() { println(2) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.UploadPatchset(ctx, "exec", ch.ID); err != nil {
		t.Fatal(err)
	}
	eng.Wait()

	runs, err := eng.Store.ListReviewerRuns(ctx, ch.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || runs[0].Status != "FAILED" {
		t.Fatalf("expected FAILED status when exec reviewer exits 0 without voting, got %+v", runs)
	}
}
