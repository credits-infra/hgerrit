package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/endcredits/hgerrit/internal/config"
	"github.com/endcredits/hgerrit/internal/core"
	"github.com/endcredits/hgerrit/internal/daemon"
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

func setupTestRepoDir(t *testing.T, verifiedCmd string) string {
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
	if verifiedCmd != "" {
		cfgYAML := "quorum: 1\nmax_rounds: 3\nverified:\n  - " + verifiedCmd + "\n"
		_ = os.WriteFile(filepath.Join(repo, ".hgerrit.yaml"), []byte(cfgYAML), 0o644)
		runGit("add", "main.go", ".hgerrit.yaml")
	} else {
		runGit("add", "main.go")
	}
	runGit("commit", "-m", "init")
	return repo
}

func startTestUDSServer(t *testing.T, tokenPath, httpAddr string) (*daemon.Pool, string) {
	t.Helper()
	cfgDir := t.TempDir()
	reposPath := filepath.Join(cfgDir, "repos.json")
	sockPath := filepath.Join(cfgDir, "d.sock")
	pool := daemon.NewPool(reposPath, 5*time.Minute)
	t.Cleanup(func() { _ = pool.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	srv := daemon.NewUDSServer(pool, sockPath, func() daemon.StatusInfo {
		return daemon.StatusInfo{
			PID:          os.Getpid(),
			SocketPath:   sockPath,
			HTTPAddr:     httpAddr,
			TokenPath:    tokenPath,
			MountedRepos: pool.MountedRepoNames(),
		}
	})
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("start test UDS server: %v", err)
	}
	t.Cleanup(func() {
		_ = srv.Shutdown()
		<-srv.Done()
	})
	return pool, sockPath
}

func TestCLIThinClientUDSActionsLogsAndHumanGuard(t *testing.T) {
	t.Setenv("HGERRIT_NO_BROWSER", "1")
	repo := setupTestRepoDir(t, "echo uds-verified-ok")
	tokenPath := filepath.Join(t.TempDir(), "ui.token")
	if err := os.WriteFile(tokenPath, []byte("test-token-hex\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, sockPath := startTestUDSServer(t, tokenPath, "127.0.0.1:18080")

	var outBuf, errBuf bytes.Buffer
	app := NewClientApp(sockPath, strings.NewReader(""), &outBuf, &errBuf)
	ctx := context.Background()

	// 1. create-change via thin-client UDS with --repo and --json.
	if err := app.Run(ctx, []string{"--repo", repo, "--role", "orchestrator", "--actor", "orch", "create-change", "--title", "UDS Change", "--json"}); err != nil {
		t.Fatalf("thin-client create-change failed: %v", err)
	}
	var ch store.Change
	if err := json.Unmarshal(outBuf.Bytes(), &ch); err != nil {
		t.Fatalf("expected JSON change, got %q: %v", outBuf.String(), err)
	}
	if ch.Title != "UDS Change" {
		t.Fatalf("unexpected change title: %+v", ch)
	}

	// 2. upload-patchset + logs via UDS.
	outBuf.Reset()
	_ = os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\nfunc main(){ println(99) }\n"), 0o644)
	if err := app.Run(ctx, []string{"--repo=" + repo, "--role=executor", "--actor=exec", "upload-patchset", "--change-id", ch.ID, "--json"}); err != nil {
		t.Fatalf("thin-client upload-patchset failed: %v", err)
	}
	outBuf.Reset()
	if err := app.Run(ctx, []string{"--repo", repo, "logs", ch.ID, "verified"}); err != nil {
		t.Fatalf("thin-client logs failed: %v", err)
	}
	if !strings.Contains(outBuf.String(), "uds-verified-ok") {
		t.Fatalf("expected verified log from UDS daemon, got %q", outBuf.String())
	}

	// 3. HumanGuard MUST block locally BEFORE dialing UDS (even if socket doesn't exist).
	downSock := filepath.Join(t.TempDir(), "missing.sock")
	guardApp := NewClientApp(downSock, strings.NewReader("y\n"), &outBuf, &errBuf)
	guardApp.Guard = &HumanGuard{
		IsTTY:  func(int) bool { return true },
		Getenv: func(string) string { return "1" },
	}
	err := guardApp.Run(ctx, []string{"human-override", "--change-id", ch.ID, "--score", "1", "--description", "ok"})
	if err == nil || !strings.Contains(err.Error(), "HGERRIT_AGENT") {
		t.Fatalf("expected HumanGuard HGERRIT_AGENT error before UDS dial, got %v", err)
	}
	if errors.Is(err, daemon.ErrDaemonUnavailable) {
		t.Fatalf("expected HumanGuard to fail before dialing UDS, got %v", err)
	}

	// 4. ErrDaemonUnavailable produces actionable error message when daemon is down.
	downApp := NewClientApp(downSock, strings.NewReader(""), &outBuf, &errBuf)
	err = downApp.Run(ctx, []string{"--repo", repo, "--role", "orchestrator", "list-changes"})
	if err == nil || !errors.Is(err, daemon.ErrDaemonUnavailable) {
		t.Fatalf("expected ErrDaemonUnavailable, got %v", err)
	}
	if !strings.Contains(err.Error(), "hgerrit daemon") || !strings.Contains(err.Error(), "--standalone") {
		t.Fatalf("expected actionable message mentioning 'hgerrit daemon' and '--standalone', got %q", err.Error())
	}

	// 5. Thin-client UI prints tokenized URL with repo/change hash.
	outBuf.Reset()
	if err := app.Run(ctx, []string{"--repo", repo, "ui", "--change", ch.ID}); err != nil {
		t.Fatalf("thin-client ui failed: %v", err)
	}
	gotUI := outBuf.String()
	if !strings.Contains(gotUI, "http://127.0.0.1:18080/?token=test-token-hex#/repo/") || !strings.Contains(gotUI, "/change/"+ch.ID) {
		t.Fatalf("unexpected thin-client UI URL: %q", gotUI)
	}
}

func TestCLIDaemonStatusAgainstUDSServer(t *testing.T) {
	tokenPath := filepath.Join(t.TempDir(), "ui.token")
	_, sockPath := startTestUDSServer(t, tokenPath, "127.0.0.1:18080")

	var outBuf, errBuf bytes.Buffer
	app := NewClientApp("", strings.NewReader(""), &outBuf, &errBuf)
	ctx := context.Background()

	// Human-readable daemon status.
	if err := app.Run(ctx, []string{"daemon", "status", "--socket", sockPath}); err != nil {
		t.Fatalf("daemon status failed: %v", err)
	}
	out := outBuf.String()
	for _, want := range []string{"PID:", "SocketPath:", sockPath, "HTTPAddr:", "127.0.0.1:18080", "TokenPath:", tokenPath, "MountedRepos:"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in daemon status output, got %q", want, out)
		}
	}

	// JSON daemon status via global --socket=... and trailing --json.
	outBuf.Reset()
	if err := app.Run(ctx, []string{"--socket=" + sockPath, "daemon", "status", "--json"}); err != nil {
		t.Fatalf("daemon status --json failed: %v", err)
	}
	var info daemon.StatusInfo
	if err := json.Unmarshal(outBuf.Bytes(), &info); err != nil {
		t.Fatalf("expected JSON StatusInfo, got %q: %v", outBuf.String(), err)
	}
	if info.SocketPath != sockPath || info.HTTPAddr != "127.0.0.1:18080" || info.TokenPath != tokenPath || info.PID <= 0 {
		t.Fatalf("unexpected daemon StatusInfo: %+v", info)
	}
}

func TestCLIMCPServeTrailingFlagsAndStandaloneRepo(t *testing.T) {
	tokenPath := filepath.Join(t.TempDir(), "ui.token")
	_, sockPath := startTestUDSServer(t, tokenPath, "127.0.0.1:18080")

	// Prepare another repo in a separate temp dir.
	otherRepo := t.TempDir()
	runGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = otherRepo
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
	_ = os.WriteFile(filepath.Join(otherRepo, "a.txt"), []byte("a\n"), 0o644)
	runGit("add", "a.txt")
	runGit("commit", "-m", "init")

	// 1. Trailing flags after `mcp serve` must configure role=reviewer (allowing vote, hiding create_change).
	var outBuf, errBuf bytes.Buffer
	mcpIn := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}` + "\n")
	app := NewClientApp("", mcpIn, &outBuf, &errBuf)
	if err := app.Run(context.Background(), []string{"mcp", "serve", "--socket", sockPath, "--repo", otherRepo, "--role", "reviewer", "--actor", "neon"}); err != nil {
		t.Fatalf("mcp serve with trailing flags failed: %v", err)
	}
	out := outBuf.String()
	if !strings.Contains(out, `"vote"`) || strings.Contains(out, `"create_change"`) {
		t.Fatalf("expected reviewer-scoped tools/list (has vote, no create_change), got: %s", out)
	}

	// 2. --standalone --repo <otherRepo> operates on otherRepo lazily even when process cwd is non-git.
	outBuf.Reset()
	appStandalone := NewClientApp("", strings.NewReader(""), &outBuf, &errBuf)
	if err := appStandalone.Run(context.Background(), []string{"--standalone", "--repo", otherRepo, "--role", "orchestrator", "create-change", "--title", "Standalone Repo Flag", "--json"}); err != nil {
		t.Fatalf("standalone --repo create-change failed: %v", err)
	}
	var ch store.Change
	if err := json.Unmarshal(outBuf.Bytes(), &ch); err != nil {
		t.Fatalf("expected JSON change, got %q: %v", outBuf.String(), err)
	}
	if ch.Title != "Standalone Repo Flag" {
		t.Fatalf("unexpected change title: %+v", ch)
	}
}

func TestCLIDaemonForegroundReadinessAfterWebBindAndToken(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("HGERRIT_CONFIG_DIR", cfgDir)
	sockPath := filepath.Join(cfgDir, "daemon.sock")

	var outBuf, errBuf bytes.Buffer
	app := NewClientApp("", strings.NewReader(""), &outBuf, &errBuf)

	daemonCtx, cancelDaemon := context.WithCancel(context.Background())
	defer cancelDaemon()

	errCh := make(chan error, 1)
	go func() {
		errCh <- app.Run(daemonCtx, []string{"daemon", "--foreground", "--socket", sockPath, "--listen", "127.0.0.1:0"})
	}()

	client := daemon.NewClient(sockPath)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		pingCtx, cancelPing := context.WithTimeout(context.Background(), 150*time.Millisecond)
		err := client.Ping(pingCtx)
		cancelPing()
		if err == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	info, err := client.Status(context.Background())
	if err != nil {
		t.Fatalf("Status after first Ping succeeded failed: %v", err)
	}
	if info.HTTPAddr == "" || info.HTTPAddr == "127.0.0.1:0" {
		t.Fatalf("expected resolved bound HTTPAddr immediately upon UDS readiness, got %q", info.HTTPAddr)
	}
	tokenBytes, err := os.ReadFile(info.TokenPath)
	if err != nil || len(strings.TrimSpace(string(tokenBytes))) != 64 {
		t.Fatalf("expected 64-char ui.token immediately upon UDS readiness, err=%v token=%q", err, string(tokenBytes))
	}

	cancelDaemon()
	select {
	case runErr := <-errCh:
		if runErr != nil {
			t.Fatalf("daemon foreground exited with error: %v", runErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("daemon foreground did not exit cleanly after cancel")
	}
}
