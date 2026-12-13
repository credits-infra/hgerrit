package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/endcredits/hgerrit/internal/actions"
	"github.com/endcredits/hgerrit/internal/core"
	"github.com/endcredits/hgerrit/internal/store"
)

func tempSockPath(t *testing.T, tag string) string {
	t.Helper()
	p := filepath.Join("/tmp", fmt.Sprintf("hg-%s-%d.sock", tag, time.Now().UnixNano()))
	t.Cleanup(func() { _ = os.Remove(p) })
	return p
}

func TestUDSServerAndStreamingProgressWakeup(t *testing.T) {
	repo := initTestGitRepo(t, filepath.Join(t.TempDir(), "demo"))
	cfgYAML := `
quorum: 2
max_rounds: 3
verified:
  - "echo verified-uds-log"
reviewers:
  - actor: "r1"
    driver: "subagent"
  - actor: "r2"
    driver: "subagent"
`
	if err := os.WriteFile(filepath.Join(repo, ".hgerrit.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	sock := tempSockPath(t, "uds")
	// Pre-create stale socket file to verify cleanup on Start.
	if err := os.WriteFile(sock, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}

	pool := NewPool(filepath.Join(t.TempDir(), "repos.json"), time.Minute)
	defer pool.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv := NewUDSServer(pool, sock, func() StatusInfo {
		return StatusInfo{
			PID:        os.Getpid(),
			SocketPath: sock,
			HTTPAddr:   "127.0.0.1:18080",
			TokenPath:  "/tmp/ui.token",
		}
	})
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer srv.Shutdown()

	// Duplicate server on same live socket must fail.
	dup := NewUDSServer(pool, sock, nil)
	if err := dup.Start(ctx); err == nil {
		t.Fatal("expected duplicate daemon Start to fail")
	}

	// Verify socket permissions 0600.
	info, err := os.Stat(sock)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected socket mode 0600, got %v err=%v", info.Mode().Perm(), err)
	}

	client := NewClient(sock)
	if err := client.Ping(ctx); err != nil {
		t.Fatalf("Ping failed: %v", err)
	}
	st, err := client.Status(ctx)
	if err != nil || st.HTTPAddr != "127.0.0.1:18080" {
		t.Fatalf("unexpected Status: %+v err=%v", st, err)
	}

	// tools_list must filter HumanOnly.
	tools, err := client.ToolsList(ctx, core.RoleHuman)
	if err != nil || len(tools) == 0 {
		t.Fatalf("ToolsList failed: %v", err)
	}
	for _, tool := range tools {
		if tool["name"] == "human_override" {
			t.Fatal("HumanOnly tool leaked into tools_list")
		}
	}

	// Create change & upload patchset via UDS.
	rawCh, err := client.CallAction(ctx, RPCRequest{
		Cwd:       repo,
		Channel:   actions.ChannelMCP,
		Role:      core.RoleOrchestrator,
		Actor:     "orch",
		Action:    "create_change",
		Arguments: json.RawMessage(`{"title":"UDS change"}`),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var ch store.Change
	_ = json.Unmarshal(rawCh, &ch)

	_ = os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\nfunc main(){ println(7) }\n"), 0o644)
	if _, err := client.CallAction(ctx, RPCRequest{
		Cwd:       repo,
		Channel:   actions.ChannelMCP,
		Role:      core.RoleExecutor,
		Actor:     "exec",
		Action:    "upload_patchset",
		Arguments: json.RawMessage(`{"change_id":"` + ch.ID + `"}`),
	}, nil); err != nil {
		t.Fatal(err)
	}

	// Logs retrieval via UDS.
	logText, err := client.GetLogs(ctx, repo, ch.ID, "verified", 0)
	if err != nil || !strings.Contains(logText, "verified-uds-log") {
		t.Fatalf("GetLogs mismatch: %q err=%v", logText, err)
	}

	// Streaming wait_for_triage wakes immediately when quorum votes arrive via UDS.
	var progMu sync.Mutex
	var progressMsgs []string
	waitDone := make(chan json.RawMessage, 1)
	waitErr := make(chan error, 1)
	go func() {
		res, err := client.CallAction(ctx, RPCRequest{
			Cwd:       repo,
			Channel:   actions.ChannelMCP,
			Role:      core.RoleOrchestrator,
			Actor:     "orch",
			Action:    "wait_for_triage",
			Arguments: json.RawMessage(`{"change_id":"` + ch.ID + `","timeout_sec":5}`),
		}, func(p, tot float64, msg string) {
			progMu.Lock()
			progressMsgs = append(progressMsgs, msg)
			progMu.Unlock()
		})
		if err != nil {
			waitErr <- err
			return
		}
		waitDone <- res
	}()

	time.Sleep(100 * time.Millisecond)
	for _, r := range []string{"r1", "r2"} {
		if _, err := client.CallAction(ctx, RPCRequest{
			Cwd:       repo,
			Channel:   actions.ChannelMCP,
			Role:      core.RoleReviewer,
			Actor:     r,
			Action:    "vote",
			Arguments: json.RawMessage(`{"change_id":"` + ch.ID + `","score":1,"description":"ok"}`),
		}, nil); err != nil {
			t.Fatal(err)
		}
	}

	select {
	case err := <-waitErr:
		t.Fatalf("wait_for_triage failed: %v", err)
	case rawWait := <-waitDone:
		var wRes actions.WaitForTriageResult
		if err := json.Unmarshal(rawWait, &wRes); err != nil {
			t.Fatal(err)
		}
		if !wRes.Ready || wRes.State != core.StateTriage {
			t.Fatalf("expected Ready=true CODE_ORCHESTRATOR_TRIAGE, got %+v", wRes)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for wait_for_triage wakeup over UDS")
	}

	progMu.Lock()
	count := len(progressMsgs)
	progMu.Unlock()
	if count == 0 {
		t.Fatal("expected at least one streamed progress frame over UDS")
	}

	// Unreachable socket returns ErrDaemonUnavailable.
	bad := NewClient(filepath.Join("/tmp", fmt.Sprintf("hg-missing-%d.sock", time.Now().UnixNano())))
	if err := bad.Ping(ctx); !errors.Is(err, ErrDaemonUnavailable) {
		t.Fatalf("expected ErrDaemonUnavailable, got %v", err)
	}
}

func TestUDSRelativeRepoTrailingBytesAndShutdownCancel(t *testing.T) {
	parentDir := t.TempDir()
	repo := initTestGitRepo(t, filepath.Join(parentDir, "relrepo"))
	_ = os.WriteFile(filepath.Join(repo, ".hgerrit.yaml"), []byte("quorum: 2\nmax_rounds: 3\n"), 0o644)

	sock := tempSockPath(t, "uds-rel")
	pool := NewPool(filepath.Join(t.TempDir(), "repos.json"), time.Minute)
	defer pool.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv := NewUDSServer(pool, sock, nil)
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}

	// 1. Relative --repo resolves against req.Cwd rather than daemon process cwd.
	client := NewClient(sock)
	rawCh, err := client.CallAction(ctx, RPCRequest{
		Cwd:       parentDir,
		Repo:      "./relrepo",
		Channel:   actions.ChannelCLI,
		Role:      core.RoleOrchestrator,
		Actor:     "orch",
		Action:    "create_change",
		Arguments: json.RawMessage(`{"title":"Relative Repo"}`),
	}, nil)
	if err != nil {
		t.Fatalf("relative repo create_change failed: %v", err)
	}
	var ch store.Change
	_ = json.Unmarshal(rawCh, &ch)

	_, err = client.CallAction(ctx, RPCRequest{
		Cwd:       parentDir,
		Repo:      "./relrepo",
		Channel:   actions.ChannelCLI,
		Role:      core.RoleExecutor,
		Actor:     "exec",
		Action:    "upload_patchset",
		Arguments: json.RawMessage(`{"change_id":"` + ch.ID + `"}`),
	}, nil)
	if err != nil {
		t.Fatalf("relative repo upload_patchset failed: %v", err)
	}

	// 2. Trailing bytes (\r\n or extra newline) after request must not falsely trigger disconnect cancel;
	// and srv.Shutdown() must cancel in-flight wait_for_triage promptly.
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	reqJSON, _ := json.Marshal(RPCRequest{
		Op:           "action",
		Cwd:          repo,
		Channel:      actions.ChannelMCP,
		Role:         core.RoleOrchestrator,
		Actor:        "orch",
		Action:       "wait_for_triage",
		Arguments:    json.RawMessage(`{"change_id":"` + ch.ID + `","timeout_sec":30}`),
		WantProgress: true,
	})
	_, _ = conn.Write(append(reqJSON, '\n', '\r', '\n'))

	// Read initial progress frame (confirming wait_for_triage stayed alive past trailing \r\n).
	scanner := bufio.NewScanner(conn)
	if !scanner.Scan() {
		t.Fatalf("expected initial progress frame despite trailing bytes, err=%v", scanner.Err())
	}
	if !strings.Contains(scanner.Text(), `"progress"`) {
		t.Fatalf("expected progress frame, got %q", scanner.Text())
	}

	shutDone := make(chan error, 1)
	go func() {
		shutDone <- srv.Shutdown()
	}()
	select {
	case err := <-shutDone:
		if err != nil {
			t.Fatalf("Shutdown failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Shutdown blocked waiting for in-flight wait_for_triage")
	}
}

func TestClientRelativePathResolveRepoIDLogsAndTraversal(t *testing.T) {
	parentDir := t.TempDir()
	repo := initTestGitRepo(t, filepath.Join(parentDir, "relrepo"))
	cfgYAML := "quorum: 2\nmax_rounds: 3\nverified:\n  - \"echo rel-log-ok\"\n"
	if err := os.WriteFile(filepath.Join(repo, ".hgerrit.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	sock := tempSockPath(t, "uds-client-rel")
	pool := NewPool(filepath.Join(t.TempDir(), "repos.json"), time.Minute)
	defer pool.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv := NewUDSServer(pool, sock, nil)
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer srv.Shutdown()

	t.Chdir(parentDir)
	client := NewClient(sock)

	repoID, repoName, err := client.ResolveRepoID(ctx, "./relrepo")
	if err != nil {
		t.Fatalf("ResolveRepoID with relative path failed: %v", err)
	}
	if repoID == "" || repoName != "relrepo" {
		t.Fatalf("unexpected ResolveRepoID result: id=%q name=%q", repoID, repoName)
	}

	rawCh, err := client.CallAction(ctx, RPCRequest{
		Cwd:       parentDir,
		Repo:      "./relrepo",
		Channel:   actions.ChannelCLI,
		Role:      core.RoleOrchestrator,
		Actor:     "orch",
		Action:    "create_change",
		Arguments: json.RawMessage(`{"title":"Client Rel Logs"}`),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var ch store.Change
	_ = json.Unmarshal(rawCh, &ch)

	_, err = client.CallAction(ctx, RPCRequest{
		Cwd:       parentDir,
		Repo:      "./relrepo",
		Channel:   actions.ChannelCLI,
		Role:      core.RoleExecutor,
		Actor:     "exec",
		Action:    "upload_patchset",
		Arguments: json.RawMessage(`{"change_id":"` + ch.ID + `"}`),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	logText, err := client.GetLogs(ctx, "./relrepo", ch.ID, "verified", 0)
	if err != nil || !strings.Contains(logText, "rel-log-ok") {
		t.Fatalf("GetLogs with relative path failed: err=%v log=%q", err, logText)
	}

	if _, err := client.GetLogs(ctx, "./relrepo", "../secret", "verified", 1); err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Fatalf("expected invalid error for change_id traversal, got %v", err)
	}
	if _, err := client.GetLogs(ctx, "./relrepo", ch.ID, "foo/bar", 1); err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Fatalf("expected invalid error for log_actor traversal, got %v", err)
	}
}

func TestUDSListenShutdownWithoutServeAndConcurrentShutdown(t *testing.T) {
	sock := tempSockPath(t, "uds-listen-only")
	pool := NewPool(filepath.Join(t.TempDir(), "repos.json"), time.Minute)
	defer pool.Close()

	srv := NewUDSServer(pool, sock, nil)
	if err := srv.Listen(); err != nil {
		t.Fatalf("Listen failed: %v", err)
	}
	shutDone := make(chan error, 1)
	go func() {
		shutDone <- srv.Shutdown()
	}()
	select {
	case err := <-shutDone:
		if err != nil {
			t.Fatalf("Shutdown after Listen-only failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Shutdown after Listen-only deadlocked")
	}

	// Start + concurrent Ping + Shutdown must be race-free.
	sock2 := tempSockPath(t, "uds-race-shut")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv2 := NewUDSServer(pool, sock2, nil)
	if err := srv2.Start(ctx); err != nil {
		t.Fatal(err)
	}
	client := NewClient(sock2)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = client.Ping(ctx)
		}()
	}
	if err := srv2.Shutdown(); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}
	wg.Wait()
}
