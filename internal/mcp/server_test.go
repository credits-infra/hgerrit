package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/endcredits/hgerrit/internal/actions"
	"github.com/endcredits/hgerrit/internal/config"
	"github.com/endcredits/hgerrit/internal/core"
	"github.com/endcredits/hgerrit/internal/daemon"
	"github.com/endcredits/hgerrit/internal/gitx"
	"github.com/endcredits/hgerrit/internal/runner"
	"github.com/endcredits/hgerrit/internal/store"
)

func initMCPTestRepo(t *testing.T) string {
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
	return repo
}

func setupTestMCP(t *testing.T) (*core.Engine, *actions.Registry, string) {
	t.Helper()
	repo := initMCPTestRepo(t)

	g, err := gitx.Open(repo)
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(g.GitCommonDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Quorum:    2,
		MaxRounds: 3,
		Reviewers: []config.ReviewerConfig{
			{Actor: "r1", Driver: config.DriverSubagent},
			{Actor: "r2", Driver: config.DriverSubagent},
		},
	}
	eng := core.NewEngine(cfg, g, s, runner.NewBroker())
	t.Cleanup(func() { _ = eng.Close() })
	return eng, actions.NewRegistry(eng), repo
}

func TestMCPToolsListFilteringAndStdoutPurity(t *testing.T) {
	_, reg, _ := setupTestMCP(t)
	var outBuf, errBuf bytes.Buffer
	in := strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}` + "\n" +
			`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n" +
			`{"jsonrpc":"2.0","id":2,"method":"tools/list"}` + "\n" +
			`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"human_override","arguments":{"change_id":"chg-1","score":1,"description":"try"}}}` + "\n",
	)

	srv := NewServer(reg, core.RoleHuman, "human", in, &outBuf, &errBuf)
	if err := srv.Serve(context.Background()); err != nil {
		t.Fatalf("Serve failed: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(outBuf.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 pure JSON-RPC response lines, got %d:\n%s", len(lines), outBuf.String())
	}
	for _, line := range lines {
		var check map[string]any
		if err := json.Unmarshal([]byte(line), &check); err != nil {
			t.Fatalf("stdout emitted non-JSON line %q: %v", line, err)
		}
	}

	// Ensure HumanOnly tools are absent from tools/list even when role=human.
	var listResp struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[1]), &listResp); err != nil {
		t.Fatal(err)
	}
	for _, tool := range listResp.Result.Tools {
		if tool.Name == "human_override" || tool.Name == "reviewer_skip" || tool.Name == "close_change" || tool.Name == "gc" {
			t.Fatalf("HumanOnly tool %s leaked into MCP tools/list", tool.Name)
		}
	}

	// Ensure tools/call on HumanOnly fails with isError=true and logs to errBuf.
	var callResp struct {
		Result struct {
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	_ = json.Unmarshal([]byte(lines[2]), &callResp)
	if !callResp.Result.IsError {
		t.Fatalf("expected isError=true for HumanOnly call, got %s", lines[2])
	}
	if !strings.Contains(errBuf.String(), "HumanOnly") {
		t.Fatalf("expected error log in errOut, got %q", errBuf.String())
	}
}

func TestWaitForTriageProgressAndTimeout(t *testing.T) {
	eng, reg, repo := setupTestMCP(t)
	ctx := context.Background()
	ch, err := eng.CreateChange(ctx, "orch", "Wait test")
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\nfunc main(){ println(1) }\n"), 0o644)
	if _, err := eng.UploadPatchset(ctx, "exec", ch.ID); err != nil {
		t.Fatal(err)
	}

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	srv := NewServer(reg, core.RoleOrchestrator, "orch", inR, outW, io.Discard)

	done := make(chan error, 1)
	go func() {
		done <- srv.Serve(ctx)
	}()

	// 1. Bounded timeout returns ready=false with next_poll_hint.
	_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"wait_for_triage","arguments":{"change_id":"`+ch.ID+`","timeout_sec":1},"_meta":{"progressToken":"tok-1"}}}`+"\n")

	scanner := bufio.NewScanner(outR)
	var sawProgress, sawTimeoutResp bool
	for scanner.Scan() {
		line := scanner.Text()
		if strings.Contains(line, `"notifications/progress"`) && strings.Contains(line, `"tok-1"`) {
			sawProgress = true
		}
		if strings.Contains(line, `"id":1`) {
			if !strings.Contains(line, `"ready":false`) || !strings.Contains(line, `"next_poll_hint"`) {
				t.Fatalf("unexpected timeout response: %s", line)
			}
			sawTimeoutResp = true
			break
		}
	}
	if !sawProgress || !sawTimeoutResp {
		t.Fatalf("sawProgress=%v sawTimeoutResp=%v", sawProgress, sawTimeoutResp)
	}

	// 2. Early wakeup when quorum votes arrive while waiting.
	_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"wait_for_triage","arguments":{"change_id":"`+ch.ID+`","timeout_sec":5},"_meta":{"progressToken":"tok-2"}}}`+"\n")
	time.Sleep(100 * time.Millisecond)
	_, _ = eng.Vote(ctx, "r1", ch.ID, 1, "ok")
	_, _ = eng.Vote(ctx, "r2", ch.ID, 2, "lgtm")

	sawReady := false
	for scanner.Scan() {
		line := scanner.Text()
		if strings.Contains(line, `"id":2`) {
			if !strings.Contains(line, `"ready":true`) || !strings.Contains(line, `"CODE_ORCHESTRATOR_TRIAGE"`) {
				t.Fatalf("unexpected early wakeup response: %s", line)
			}
			sawReady = true
			break
		}
	}
	if !sawReady {
		t.Fatal("did not receive ready=true response on quorum")
	}

	_ = inW.Close()
	_ = outW.Close()
	<-done
}

func TestMCPDaemonProxyForwardingAndProgress(t *testing.T) {
	repo := initMCPTestRepo(t)
	cfgYAML := `
quorum: 2
max_rounds: 3
reviewers:
  - actor: "r1"
    driver: "subagent"
  - actor: "r2"
    driver: "subagent"
`
	if err := os.WriteFile(filepath.Join(repo, ".hgerrit.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	sock := filepath.Join("/tmp", fmt.Sprintf("hg-mcp-%d.sock", time.Now().UnixNano()))
	t.Cleanup(func() { _ = os.Remove(sock) })

	pool := daemon.NewPool(filepath.Join(t.TempDir(), "repos.json"), time.Minute)
	t.Cleanup(func() { _ = pool.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	udsSrv := daemon.NewUDSServer(pool, sock, nil)
	if err := udsSrv.Start(ctx); err != nil {
		t.Fatalf("UDSServer Start failed: %v", err)
	}
	t.Cleanup(func() { _ = udsSrv.Shutdown() })

	client := daemon.NewClient(sock)
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	var errBuf bytes.Buffer

	proxy := NewDaemonProxy(client, repo, "", core.RoleHuman, "orch", inR, outW, &errBuf)
	done := make(chan error, 1)
	go func() {
		done <- proxy.Serve(ctx)
	}()

	scanner := bufio.NewScanner(outR)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	nextLine := func() string {
		t.Helper()
		if !scanner.Scan() {
			t.Fatalf("unexpected EOF reading proxy stdout (err=%v)", scanner.Err())
		}
		line := scanner.Text()
		var check map[string]any
		if err := json.Unmarshal([]byte(line), &check); err != nil {
			t.Fatalf("proxy emitted non-JSON line %q: %v", line, err)
		}
		return line
	}

	// 1. initialize + notifications/initialized + ping.
	_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`+"\n")
	initLine := nextLine()
	var initResp struct {
		ID     int `json:"id"`
		Result struct {
			ProtocolVersion string `json:"protocolVersion"`
			Capabilities    struct {
				Tools struct {
					ListChanged bool `json:"listChanged"`
				} `json:"tools"`
			} `json:"capabilities"`
			ServerInfo struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"serverInfo"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(initLine), &initResp); err != nil {
		t.Fatal(err)
	}
	if initResp.ID != 1 || initResp.Result.ProtocolVersion != "2024-11-05" ||
		initResp.Result.ServerInfo.Name != "hgerrit" || initResp.Result.ServerInfo.Version != "1.2.0" {
		t.Fatalf("unexpected initialize response: %s", initLine)
	}

	_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n")
	_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":2,"method":"ping"}`+"\n")
	pingLine := nextLine()
	var pingResp struct {
		ID     int            `json:"id"`
		Result map[string]any `json:"result"`
	}
	if err := json.Unmarshal([]byte(pingLine), &pingResp); err != nil {
		t.Fatal(err)
	}
	if pingResp.ID != 2 || pingResp.Result == nil || len(pingResp.Result) != 0 {
		t.Fatalf("unexpected ping response (or notification leaked): %s", pingLine)
	}

	// 2. tools/list must filter HumanOnly tools.
	_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`+"\n")
	listLine := nextLine()
	var listResp struct {
		ID     int `json:"id"`
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(listLine), &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Result.Tools) == 0 {
		t.Fatalf("expected non-empty tools list, got %s", listLine)
	}
	for _, tool := range listResp.Result.Tools {
		if tool.Name == "human_override" || tool.Name == "reviewer_skip" || tool.Name == "close_change" || tool.Name == "gc" {
			t.Fatalf("HumanOnly tool %s leaked into proxy tools/list", tool.Name)
		}
	}

	// 3. tools/call create_change.
	_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"create_change","arguments":{"title":"Proxy change"}}}`+"\n")
	createLine := nextLine()
	var createResp struct {
		ID     int `json:"id"`
		Result struct {
			IsError           bool `json:"isError"`
			StructuredContent struct {
				ID string `json:"id"`
			} `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(createLine), &createResp); err != nil {
		t.Fatal(err)
	}
	if createResp.ID != 4 || createResp.Result.IsError || createResp.Result.StructuredContent.ID == "" {
		t.Fatalf("unexpected create_change response: %s", createLine)
	}
	changeID := createResp.Result.StructuredContent.ID

	// 4. tools/call upload_patchset.
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\nfunc main(){ println(42) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"upload_patchset","arguments":{"change_id":"`+changeID+`"}}}`+"\n")
	uploadLine := nextLine()
	var uploadResp struct {
		ID     int `json:"id"`
		Result struct {
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(uploadLine), &uploadResp); err != nil {
		t.Fatal(err)
	}
	if uploadResp.ID != 5 || uploadResp.Result.IsError {
		t.Fatalf("unexpected upload_patchset response: %s", uploadLine)
	}

	// 5. tools/call human_override blocked with isError=true.
	_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"human_override","arguments":{"change_id":"`+changeID+`","score":1,"description":"try"}}}`+"\n")
	overrideLine := nextLine()
	var overrideResp struct {
		ID     int `json:"id"`
		Result struct {
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(overrideLine), &overrideResp); err != nil {
		t.Fatal(err)
	}
	if overrideResp.ID != 6 || !overrideResp.Result.IsError {
		t.Fatalf("expected isError=true for human_override, got %s", overrideLine)
	}

	// 6. tools/call wait_for_triage receives notifications/progress and wakes on quorum votes.
	_, _ = io.WriteString(inW, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"wait_for_triage","arguments":{"change_id":"`+changeID+`","timeout_sec":5},"_meta":{"progressToken":"tok-proxy-1"}}}`+"\n")

	go func() {
		time.Sleep(100 * time.Millisecond)
		for _, r := range []string{"r1", "r2"} {
			if _, err := client.CallAction(ctx, daemon.RPCRequest{
				Cwd:       repo,
				Channel:   actions.ChannelMCP,
				Role:      core.RoleReviewer,
				Actor:     r,
				Action:    "vote",
				Arguments: json.RawMessage(`{"change_id":"` + changeID + `","score":1,"description":"lgtm"}`),
			}, nil); err != nil {
				t.Errorf("vote by %s failed: %v", r, err)
			}
		}
	}()

	var sawProgress, sawReady bool
	for {
		line := nextLine()
		if strings.Contains(line, `"notifications/progress"`) && strings.Contains(line, `"tok-proxy-1"`) {
			sawProgress = true
			continue
		}
		var waitResp struct {
			ID     int `json:"id"`
			Result struct {
				IsError           bool `json:"isError"`
				StructuredContent struct {
					Ready bool   `json:"ready"`
					State string `json:"state"`
				} `json:"structuredContent"`
			} `json:"result"`
		}
		if err := json.Unmarshal([]byte(line), &waitResp); err == nil && waitResp.ID == 7 {
			if waitResp.Result.IsError || !waitResp.Result.StructuredContent.Ready || waitResp.Result.StructuredContent.State != core.StateTriage {
				t.Fatalf("unexpected wait_for_triage response: %s", line)
			}
			sawReady = true
			break
		}
	}
	if !sawProgress || !sawReady {
		t.Fatalf("sawProgress=%v sawReady=%v", sawProgress, sawReady)
	}

	_ = inW.Close()
	if err := <-done; err != nil {
		t.Fatalf("proxy Serve returned error: %v", err)
	}
	_ = outW.Close()
	if !strings.Contains(errBuf.String(), "HumanOnly") {
		t.Fatalf("expected HumanOnly error log in errOut, got %q", errBuf.String())
	}
}
