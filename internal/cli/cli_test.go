package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/endcredits/hgerrit/internal/config"
	"github.com/endcredits/hgerrit/internal/core"
	"github.com/endcredits/hgerrit/internal/gitx"
	"github.com/endcredits/hgerrit/internal/runner"
	"github.com/endcredits/hgerrit/internal/store"
)

func setupTestCLI(t *testing.T, cfg *config.Config) (*App, *bytes.Buffer, *bytes.Buffer, string) {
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
	_ = os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\nfunc main(){}\n"), 0o644)
	runGit("add", "main.go")
	runGit("commit", "-m", "init")

	g, err := gitx.Open(repo)
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(g.GitCommonDir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg == nil {
		cfg = config.Default()
	}
	eng := core.NewEngine(cfg, g, s, runner.NewBroker())
	t.Cleanup(func() { _ = eng.Close() })

	var outBuf, errBuf bytes.Buffer
	app := NewApp(eng, strings.NewReader(""), &outBuf, &errBuf)
	return app, &outBuf, &errBuf, repo
}

func TestCLISubcommandsJSONAndLogs(t *testing.T) {
	cfg := &config.Config{
		Quorum:    1,
		MaxRounds: 3,
		Verified:  []string{"echo verified-ok-line"},
	}
	app, outBuf, _, repo := setupTestCLI(t, cfg)
	ctx := context.Background()

	// Create change via CLI with --json.
	if err := app.Run(ctx, []string{"--role", "orchestrator", "--actor", "orch", "create-change", "--title", "CLI test", "--json"}); err != nil {
		t.Fatalf("create-change failed: %v", err)
	}
	var ch store.Change
	if err := json.Unmarshal(outBuf.Bytes(), &ch); err != nil {
		t.Fatalf("expected valid JSON output, got %q: %v", outBuf.String(), err)
	}
	if ch.Title != "CLI test" {
		t.Fatalf("unexpected change: %+v", ch)
	}

	// Upload patchset -> generates verified log.
	outBuf.Reset()
	_ = os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\nfunc main(){ println(42) }\n"), 0o644)
	if err := app.Run(ctx, []string{"--role", "executor", "--actor", "exec", "upload-patchset", "--change-id", ch.ID, "--json"}); err != nil {
		t.Fatalf("upload-patchset failed: %v", err)
	}

	// hgerrit logs <change-id> verified
	outBuf.Reset()
	if err := app.Run(ctx, []string{"logs", ch.ID, "verified"}); err != nil {
		t.Fatalf("logs failed: %v", err)
	}
	if !strings.Contains(outBuf.String(), "verified-ok-line") {
		t.Fatalf("expected verified log output, got %q", outBuf.String())
	}

	// export --md alias
	outBuf.Reset()
	if err := app.Run(ctx, []string{"export", "--md", "--change-id", ch.ID}); err != nil {
		t.Fatalf("export --md failed: %v", err)
	}
	if !strings.Contains(outBuf.String(), "# hgerrit Summary:") {
		t.Fatalf("expected markdown export, got %q", outBuf.String())
	}
}

func TestHumanGuardBlocksAgentEnvAndNonTTY(t *testing.T) {
	app, outBuf, _, _ := setupTestCLI(t, nil)
	ctx := context.Background()

	if err := app.Run(ctx, []string{"--role", "orchestrator", "create-change", "--title", "Guard test", "--json"}); err != nil {
		t.Fatal(err)
	}
	var ch store.Change
	_ = json.Unmarshal(outBuf.Bytes(), &ch)

	// 1. Block when HGERRIT_AGENT is set even with TTY=true.
	app.Guard = &HumanGuard{
		IsTTY:  func(int) bool { return true },
		Getenv: func(k string) string { return "1" },
	}
	app.In = strings.NewReader("y\n")
	if err := app.Run(ctx, []string{"human-override", "--change-id", ch.ID, "--score", "1", "--description", "ok"}); err == nil || !strings.Contains(err.Error(), "HGERRIT_AGENT") {
		t.Fatalf("expected HGERRIT_AGENT rejection, got %v", err)
	}

	// 2. Block when stdin is non-TTY.
	app.Guard = &HumanGuard{
		IsTTY:  func(int) bool { return false },
		Getenv: func(string) string { return "" },
	}
	app.In = strings.NewReader("y\n")
	if err := app.Run(ctx, []string{"human-override", "--change-id", ch.ID, "--score", "1", "--description", "ok"}); err == nil || !strings.Contains(err.Error(), "isatty") {
		t.Fatalf("expected isatty rejection, got %v", err)
	}

	// 3. Decline when user answers 'n'.
	app.Guard = &HumanGuard{
		IsTTY:  func(int) bool { return true },
		Getenv: func(string) string { return "" },
	}
	app.In = strings.NewReader("n\n")
	if err := app.Run(ctx, []string{"human-override", "--change-id", ch.ID, "--score", "1", "--description", "ok"}); err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("expected cancellation error, got %v", err)
	}

	// 4. Succeed with TTY + 'yes' confirmation + --json pure stdout.
	outBuf.Reset()
	app.In = strings.NewReader("yes\n")
	if err := app.Run(ctx, []string{"human-override", "--change-id", ch.ID, "--score", "1", "--description", "approved", "--json"}); err != nil {
		t.Fatalf("expected human-override to succeed, got %v", err)
	}
	var updated store.Change
	if err := json.Unmarshal(outBuf.Bytes(), &updated); err != nil {
		t.Fatalf("expected pure JSON on stdout, got %q: %v", outBuf.String(), err)
	}
	if updated.State != core.StateLGTM {
		t.Fatalf("expected LGTM, got %s", updated.State)
	}
}

func TestCLIUICommandLaunchesAndExitsOnCancel(t *testing.T) {
	t.Setenv("HGERRIT_NO_BROWSER", "1")
	app, outBuf, _, _ := setupTestCLI(t, nil)
	ctx := context.Background()

	if err := app.Run(ctx, []string{"--role", "orchestrator", "create-change", "--title", "UI launch", "--json"}); err != nil {
		t.Fatal(err)
	}
	var ch store.Change
	_ = json.Unmarshal(outBuf.Bytes(), &ch)
	outBuf.Reset()

	uiCtx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	if err := app.Run(uiCtx, []string{"ui", "--change", ch.ID, "--watch"}); err != nil {
		t.Fatalf("ui command failed: %v", err)
	}
	if !strings.Contains(outBuf.String(), "?change="+ch.ID+"&token=") {
		t.Fatalf("expected tokenized UI URL in stdout, got %q", outBuf.String())
	}
}
