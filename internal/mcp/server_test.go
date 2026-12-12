package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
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
	"github.com/endcredits/hgerrit/internal/gitx"
	"github.com/endcredits/hgerrit/internal/runner"
	"github.com/endcredits/hgerrit/internal/store"
)

func setupTestMCP(t *testing.T) (*core.Engine, *actions.Registry, string) {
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
