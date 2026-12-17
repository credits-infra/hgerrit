package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/endcredits/hgerrit/internal/actions"
	"github.com/endcredits/hgerrit/internal/core"
	"github.com/endcredits/hgerrit/internal/daemon"
	"github.com/endcredits/hgerrit/internal/store"
)

func initHTTPTestRepo(t *testing.T, name string) string {
	t.Helper()
	repo := filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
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
	if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package app\nfunc Hello() int { return 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := "quorum: 2\nmax_rounds: 3\nverified:\n  - \"echo ok\"\nreviewers:\n  - actor: r1\n    driver: subagent\n  - actor: r2\n    driver: subagent\n"
	if err := os.WriteFile(filepath.Join(repo, ".hgerrit.yaml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "app.go", ".hgerrit.yaml")
	runGit("commit", "-m", "init")
	return repo
}

func postMCP(t *testing.T, url, accept string, payload any) (*http.Response, []byte) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s failed: %v", url, err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	return resp, body
}

func TestHTTPMCPEndpointValidationAndSessionLifecycle(t *testing.T) {
	pool := daemon.NewPool(filepath.Join(t.TempDir(), "repos.json"), time.Minute)
	defer pool.Close()

	srv := httptest.NewServer(NewHTTPHandler(context.Background(), pool))
	defer srv.Close()

	// 1. Human role rejected with 403; invalid actors rejected with 400; GET rejected with 405.
	resp, _ := postMCP(t, srv.URL+"/mcp/human/alice", "", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "ping"})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for human role, got %d", resp.StatusCode)
	}
	resp, _ = postMCP(t, srv.URL+"/mcp/reviewer/a..b", "", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "ping"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid actor, got %d", resp.StatusCode)
	}
	resp, _ = postMCP(t, srv.URL+"/mcp/reviewer/%20pi%20", "", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "ping"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for whitespace-padded actor, got %d", resp.StatusCode)
	}
	getResp, err := http.Get(srv.URL + "/mcp/reviewer/pi")
	if err != nil {
		t.Fatal(err)
	}
	getResp.Body.Close()
	if getResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for GET, got %d", getResp.StatusCode)
	}

	// 1b. Security & protocol negotiation checks: Origin 403, non-loopback Host 403, Content-Type 415, unsupported protocolVersion.
	originReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp/reviewer/pi", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	originReq.Header.Set("Content-Type", "application/json")
	originReq.Header.Set("Origin", "https://evil.example")
	originResp, err := http.DefaultClient.Do(originReq)
	if err != nil {
		t.Fatal(err)
	}
	originResp.Body.Close()
	if originResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for Origin header, got %d", originResp.StatusCode)
	}

	hostReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp/reviewer/pi", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	hostReq.Header.Set("Content-Type", "application/json")
	hostReq.Host = "evil.example:18080"
	hostResp, err := http.DefaultClient.Do(hostReq)
	if err != nil {
		t.Fatal(err)
	}
	hostResp.Body.Close()
	if hostResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for non-loopback Host header, got %d", hostResp.StatusCode)
	}

	for _, validHost := range []string{"[::1]", "[::1]:18080", "localhost:18080", "127.0.0.1"} {
		if !IsLoopbackHostHeader(validHost) {
			t.Fatalf("expected IsLoopbackHostHeader(%q) to return true", validHost)
		}
	}
	for _, invalidHost := range []string{"", "   ", "evil.example:18080", "[::1", "192.168.1.10:18080"} {
		if IsLoopbackHostHeader(invalidHost) {
			t.Fatalf("expected IsLoopbackHostHeader(%q) to return false", invalidHost)
		}
	}

	ctReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp/reviewer/pi", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	ctReq.Header.Set("Content-Type", "text/plain")
	ctResp, err := http.DefaultClient.Do(ctReq)
	if err != nil {
		t.Fatal(err)
	}
	ctResp.Body.Close()
	if ctResp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 for text/plain Content-Type, got %d", ctResp.StatusCode)
	}

	// 2. initialize returns Mcp-Session-Id and negotiates protocolVersion; notifications/initialized returns 202; DELETE returns 204.
	initResp, initBody := postMCP(t, srv.URL+"/mcp/reviewer/pi", "", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{"protocolVersion": "2024-11-05"},
	})
	if initResp.StatusCode != http.StatusOK || !strings.Contains(string(initBody), defaultHTTPProtocolVersion) {
		t.Fatalf("expected 200 with negotiated protocolVersion %s, got %d (%s)", defaultHTTPProtocolVersion, initResp.StatusCode, string(initBody))
	}
	sid := initResp.Header.Get("Mcp-Session-Id")
	if sid == "" {
		t.Fatal("expected non-empty Mcp-Session-Id header")
	}

	notifResp, notifBody := postMCP(t, srv.URL+"/mcp/reviewer/pi", "", map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
	})
	if notifResp.StatusCode != http.StatusAccepted || len(notifBody) != 0 {
		t.Fatalf("expected 202 empty body on notification, got %d (%q)", notifResp.StatusCode, string(notifBody))
	}

	delReq, _ := http.NewRequest(http.MethodDelete, srv.URL+"/mcp/reviewer/pi", nil)
	delReq.Header.Set("Mcp-Session-Id", sid)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatal(err)
	}
	delResp.Body.Close()
	if delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected 204 on DELETE, got %d", delResp.StatusCode)
	}

	// 3. tools/list injects required cwd property without mutating ActionDef.InputSchema.
	_, listBody := postMCP(t, srv.URL+"/mcp/reviewer/pi", "", map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/list",
	})
	var listRPC struct {
		Result struct {
			Tools []struct {
				Name        string         `json:"name"`
				InputSchema map[string]any `json:"inputSchema"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(listBody, &listRPC); err != nil {
		t.Fatal(err)
	}
	seenVote := false
	for _, tool := range listRPC.Result.Tools {
		if tool.Name == "human_override" || tool.Name == "create_change" {
			t.Fatalf("unexpected non-reviewer tool exposed: %s", tool.Name)
		}
		if tool.Name == "vote" {
			seenVote = true
		}
		props, _ := tool.InputSchema["properties"].(map[string]any)
		if _, ok := props["cwd"]; !ok {
			t.Fatalf("tool %s missing injected cwd property", tool.Name)
		}
	}
	if !seenVote {
		t.Fatal("expected vote tool for reviewer role")
	}
	reg := actions.NewRegistry(nil)
	voteDef, _ := reg.GetByName("vote")
	origProps, _ := voteDef.InputSchema["properties"].(map[string]any)
	if _, mutated := origProps["cwd"]; mutated {
		t.Fatal("ActionDef.InputSchema was mutated in-place")
	}
}

func TestHTTPMCPMultiRepoCWDRoutingAndSSEProgress(t *testing.T) {
	pool := daemon.NewPool(filepath.Join(t.TempDir(), "repos.json"), time.Minute)
	defer pool.Close()

	repoA := initHTTPTestRepo(t, "repo-a")
	repoB := initHTTPTestRepo(t, "repo-b")

	srv := httptest.NewServer(NewHTTPHandler(context.Background(), pool))
	defer srv.Close()

	// 1. Missing cwd returns actionable isError: true with pwd/git status hint.
	_, missingBody := postMCP(t, srv.URL+"/mcp/orchestrator/orch", "", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "list_changes",
			"arguments": map[string]any{},
		},
	})
	if !strings.Contains(string(missingBody), `"isError":true`) || !strings.Contains(string(missingBody), "pwd") {
		t.Fatalf("expected missing cwd error hint, got %s", string(missingBody))
	}
	_, relBody := postMCP(t, srv.URL+"/mcp/orchestrator/orch", "", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "list_changes",
			"arguments": map[string]any{"cwd": "."},
		},
	})
	if !strings.Contains(string(relBody), `"isError":true`) || !strings.Contains(string(relBody), "absolute path") {
		t.Fatalf("expected relative cwd rejection, got %s", string(relBody))
	}

	// 2. Create change in repoA, upload patchset, and verify repoB remains isolated.
	_, chBody := postMCP(t, srv.URL+"/mcp/orchestrator/orch", "", map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "create_change",
			"arguments": map[string]any{"cwd": repoA, "title": "HTTP MCP Repo A"},
		},
	})
	var chResp struct {
		Result struct {
			StructuredContent store.Change `json:"structuredContent"`
			IsError           bool         `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal(chBody, &chResp); err != nil || chResp.Result.IsError || chResp.Result.StructuredContent.ID == "" {
		t.Fatalf("create_change failed: err=%v body=%s", err, string(chBody))
	}
	chID := chResp.Result.StructuredContent.ID

	_, listBBody := postMCP(t, srv.URL+"/mcp/orchestrator/orch", "", map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "list_changes",
			"arguments": map[string]any{"cwd": repoB},
		},
	})
	if strings.Contains(string(listBBody), chID) {
		t.Fatalf("repoB unexpectedly contains repoA change %s: %s", chID, string(listBBody))
	}
	if strings.Contains(string(listBBody), `"structuredContent"`) {
		t.Fatalf("expected list_changes array result to omit structuredContent, got %s", string(listBBody))
	}

	_, psBody := postMCP(t, srv.URL+"/mcp/executor/exec", "", map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "upload_patchset",
			"arguments": map[string]any{"cwd": repoA, "change_id": chID},
		},
	})
	if strings.Contains(string(psBody), `"isError":true`) {
		t.Fatalf("upload_patchset failed: %s", string(psBody))
	}

	// 3. Streamable SSE wait_for_triage wakes up cleanly when r1 and r2 vote via HTTP MCP.
	waitReqBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "wait_for_triage",
			"arguments": map[string]any{"cwd": repoA, "change_id": chID, "timeout_sec": 15},
			"_meta":     map[string]any{"progressToken": "tok-http-1"},
		},
	})
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp/orchestrator/orch", bytes.NewReader(waitReqBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")

	sseResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer sseResp.Body.Close()
	if !strings.Contains(sseResp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("expected text/event-stream response, got %q", sseResp.Header.Get("Content-Type"))
	}

	go func() {
		time.Sleep(150 * time.Millisecond)
		postMCP(t, srv.URL+"/mcp/reviewer/r1", "", map[string]any{
			"jsonrpc": "2.0",
			"id":      10,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "vote",
				"arguments": map[string]any{"cwd": repoA, "change_id": chID, "score": 2, "description": "r1 ok"},
			},
		})
		time.Sleep(100 * time.Millisecond)
		postMCP(t, srv.URL+"/mcp/reviewer/r2", "", map[string]any{
			"jsonrpc": "2.0",
			"id":      11,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "vote",
				"arguments": map[string]any{"cwd": repoA, "change_id": chID, "score": 2, "description": "r2 ok"},
			},
		})
	}()

	var sseLines []string
	scanner := bufio.NewScanner(sseResp.Body)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "data: ") {
			sseLines = append(sseLines, strings.TrimPrefix(line, "data: "))
		}
	}
	if len(sseLines) < 2 {
		t.Fatalf("expected progress notifications + final response in SSE stream, got %d frames: %v", len(sseLines), sseLines)
	}
	last := sseLines[len(sseLines)-1]
	if !strings.Contains(last, core.StateTriage) || !strings.Contains(last, `"ready":true`) {
		t.Fatalf("expected final wait_for_triage SSE result ready=true, got %s", last)
	}
}

func TestHTTPMCPWaitForTriageCancelsOnDaemonShutdown(t *testing.T) {
	pool := daemon.NewPool(filepath.Join(t.TempDir(), "repos.json"), time.Minute)
	defer pool.Close()

	repo := initHTTPTestRepo(t, "repo-cancel")
	daemonCtx, cancelDaemon := context.WithCancel(context.Background())

	srv := httptest.NewServer(NewHTTPHandler(daemonCtx, pool))
	defer srv.Close()

	_, chBody := postMCP(t, srv.URL+"/mcp/orchestrator/orch", "", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "create_change",
			"arguments": map[string]any{"cwd": repo, "title": "Daemon Cancel Wait"},
		},
	})
	var chResp struct {
		Result struct {
			StructuredContent store.Change `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal(chBody, &chResp); err != nil || chResp.Result.StructuredContent.ID == "" {
		t.Fatalf("create_change failed: err=%v body=%s", err, string(chBody))
	}
	chID := chResp.Result.StructuredContent.ID
	_, psBody := postMCP(t, srv.URL+"/mcp/executor/exec", "", map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "upload_patchset",
			"arguments": map[string]any{"cwd": repo, "change_id": chID},
		},
	})
	if strings.Contains(string(psBody), `"isError":true`) {
		t.Fatalf("upload_patchset failed: %s", string(psBody))
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		postMCP(t, srv.URL+"/mcp/orchestrator/orch", "", map[string]any{
			"jsonrpc": "2.0",
			"id":      3,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "wait_for_triage",
				"arguments": map[string]any{"cwd": repo, "change_id": chID, "timeout_sec": 30},
			},
		})
	}()

	time.Sleep(120 * time.Millisecond)
	cancelDaemon()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("wait_for_triage did not abort promptly on daemonCtx cancellation")
	}
}

func initHTTPTestRepoWithConfig(t *testing.T, name, cfgYAML string) string {
	t.Helper()
	repo := filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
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
	if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package app\nfunc Hello() int { return 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".hgerrit.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "app.go", ".hgerrit.yaml")
	runGit("commit", "-m", "init")
	return repo
}

func TestHTTPMCPReviewerActorWhitelistAcrossRepos(t *testing.T) {
	pool := daemon.NewPool(filepath.Join(t.TempDir(), "repos.json"), time.Minute)
	defer pool.Close()

	repoA := initHTTPTestRepoWithConfig(t, "repo-a", "quorum: 1\nmax_rounds: 3\nreviewers:\n  - actor: r1\n    driver: subagent\n  - actor: r2\n    driver: subagent\n")
	repoB := initHTTPTestRepoWithConfig(t, "repo-b", "quorum: 1\nmax_rounds: 3\nreviewers:\n  - actor: r3\n    driver: subagent\n")
	repoC := initHTTPTestRepoWithConfig(t, "repo-c", "quorum: 1\nmax_rounds: 3\n")

	srv := httptest.NewServer(NewHTTPHandler(context.Background(), pool))
	defer srv.Close()

	createAndUpload := func(repo, title string) string {
		t.Helper()
		_, chBody := postMCP(t, srv.URL+"/mcp/orchestrator/orch", "", map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "create_change",
				"arguments": map[string]any{"cwd": repo, "title": title},
			},
		})
		var chResp struct {
			Result struct {
				StructuredContent store.Change `json:"structuredContent"`
				IsError           bool         `json:"isError"`
			} `json:"result"`
		}
		if err := json.Unmarshal(chBody, &chResp); err != nil || chResp.Result.IsError || chResp.Result.StructuredContent.ID == "" {
			t.Fatalf("create_change failed: err=%v body=%s", err, string(chBody))
		}
		chID := chResp.Result.StructuredContent.ID
		_, psBody := postMCP(t, srv.URL+"/mcp/executor/exec", "", map[string]any{
			"jsonrpc": "2.0",
			"id":      2,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "upload_patchset",
				"arguments": map[string]any{"cwd": repo, "change_id": chID},
			},
		})
		if strings.Contains(string(psBody), `"isError":true`) {
			t.Fatalf("upload_patchset failed: %s", string(psBody))
		}
		return chID
	}

	chA := createAndUpload(repoA, "Repo A change")
	chB := createAndUpload(repoB, "Repo B change")
	chC := createAndUpload(repoC, "Repo C change")

	// Calling /mcp/reviewer/r1 with repoB or repoC must be rejected cleanly with JSON-RPC tool error.
	for _, tc := range []struct {
		repo     string
		changeID string
	}{
		{repoB, chB},
		{repoC, chC},
	} {
		for _, call := range []struct {
			name string
			args map[string]any
		}{
			{"list_changes", map[string]any{"cwd": tc.repo}},
			{"get_inbox", map[string]any{"cwd": tc.repo, "change_id": tc.changeID}},
			{"add_thread", map[string]any{"cwd": tc.repo, "change_id": tc.changeID, "file_path": "app.go", "line": 1, "body": "cross-repo leak"}},
			{"vote", map[string]any{"cwd": tc.repo, "change_id": tc.changeID, "score": 2, "description": "cross-repo vote"}},
		} {
			resp, body := postMCP(t, srv.URL+"/mcp/reviewer/r1", "", map[string]any{
				"jsonrpc": "2.0",
				"id":      10,
				"method":  "tools/call",
				"params": map[string]any{
					"name":      call.name,
					"arguments": call.args,
				},
			})
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("expected 200 JSON-RPC response for %s on %s, got %d", call.name, tc.repo, resp.StatusCode)
			}
			if !strings.Contains(string(body), `"isError":true`) || !strings.Contains(string(body), "not configured for this repository") {
				t.Fatalf("expected whitelist tool error for r1 calling %s on %s, got %s", call.name, tc.repo, string(body))
			}
			if strings.Contains(string(body), "r3") || strings.Contains(string(body), "configured:") || strings.Contains(string(body), "no reviewers configured") {
				t.Fatalf("expected no reviewer roster disclosure in MCP error for %s on %s, got %s", call.name, tc.repo, string(body))
			}
		}
	}

	// Verify repoB still has zero threads and zero Code-Review votes.
	_, detailB := postMCP(t, srv.URL+"/mcp/orchestrator/orch", "", map[string]any{
		"jsonrpc": "2.0",
		"id":      20,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "get_change",
			"arguments": map[string]any{"cwd": repoB, "change_id": chB},
		},
	})
	var det struct {
		Result struct {
			StructuredContent core.ChangeDetail `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal(detailB, &det); err != nil {
		t.Fatal(err)
	}
	if len(det.Result.StructuredContent.Threads) != 0 {
		t.Fatalf("expected zero threads in repoB, got %+v", det.Result.StructuredContent.Threads)
	}
	for _, v := range det.Result.StructuredContent.Votes {
		if v.Axis == core.AxisCodeReview {
			t.Fatalf("expected zero Code-Review votes in repoB, got %+v", det.Result.StructuredContent.Votes)
		}
	}

	// Calling /mcp/reviewer/r1 with repoA succeeds.
	_, okABody := postMCP(t, srv.URL+"/mcp/reviewer/r1", "", map[string]any{
		"jsonrpc": "2.0",
		"id":      30,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "vote",
			"arguments": map[string]any{"cwd": repoA, "change_id": chA, "score": 2, "description": "r1 repoA ok"},
		},
	})
	if strings.Contains(string(okABody), `"isError":true`) {
		t.Fatalf("expected r1 vote on repoA to succeed, got %s", string(okABody))
	}

	// Calling /mcp/reviewer/r3 with repoB succeeds.
	_, okBBody := postMCP(t, srv.URL+"/mcp/reviewer/r3", "", map[string]any{
		"jsonrpc": "2.0",
		"id":      31,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "vote",
			"arguments": map[string]any{"cwd": repoB, "change_id": chB, "score": 1, "description": "r3 repoB ok"},
		},
	})
	if strings.Contains(string(okBBody), `"isError":true`) {
		t.Fatalf("expected r3 vote on repoB to succeed, got %s", string(okBBody))
	}
}

func TestHTTPMCPHotReloadReviewerWhitelist(t *testing.T) {
	pool := daemon.NewPool(filepath.Join(t.TempDir(), "repos.json"), time.Minute)
	defer pool.Close()

	repo := initHTTPTestRepoWithConfig(t, "repo-hotreload", "quorum: 1\nmax_rounds: 3\nreviewers:\n  - actor: r1\n    driver: subagent\n")
	srv := httptest.NewServer(NewHTTPHandler(context.Background(), pool))
	defer srv.Close()

	_, chBody := postMCP(t, srv.URL+"/mcp/orchestrator/orch", "", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "create_change",
			"arguments": map[string]any{"cwd": repo, "title": "HTTP MCP hot reload"},
		},
	})
	var chResp struct {
		Result struct {
			StructuredContent store.Change `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal(chBody, &chResp); err != nil || chResp.Result.StructuredContent.ID == "" {
		t.Fatalf("create_change failed: err=%v body=%s", err, string(chBody))
	}
	chID := chResp.Result.StructuredContent.ID

	_, psBody := postMCP(t, srv.URL+"/mcp/executor/exec", "", map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "upload_patchset",
			"arguments": map[string]any{"cwd": repo, "change_id": chID},
		},
	})
	if strings.Contains(string(psBody), `"isError":true`) {
		t.Fatalf("upload_patchset failed: %s", string(psBody))
	}

	// Initially r1 is allowed and r2 is rejected.
	_, inboxR1 := postMCP(t, srv.URL+"/mcp/reviewer/r1", "", map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "get_inbox",
			"arguments": map[string]any{"cwd": repo, "change_id": chID},
		},
	})
	if strings.Contains(string(inboxR1), `"isError":true`) {
		t.Fatalf("expected initial r1 get_inbox to succeed, got %s", string(inboxR1))
	}
	_, inboxR2Before := postMCP(t, srv.URL+"/mcp/reviewer/r2", "", map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "get_inbox",
			"arguments": map[string]any{"cwd": repo, "change_id": chID},
		},
	})
	if !strings.Contains(string(inboxR2Before), `"isError":true`) {
		t.Fatalf("expected initial r2 get_inbox to be rejected, got %s", string(inboxR2Before))
	}

	// Rename r1 -> r2 in .hgerrit.yaml without restarting or evicting pool.
	if err := os.WriteFile(filepath.Join(repo, ".hgerrit.yaml"), []byte("quorum: 1\nmax_rounds: 3\nreviewers:\n  - actor: r2\n    driver: subagent\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Immediately r1 is rejected and r2 succeeds on get_inbox and vote.
	_, inboxR1After := postMCP(t, srv.URL+"/mcp/reviewer/r1", "", map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "get_inbox",
			"arguments": map[string]any{"cwd": repo, "change_id": chID},
		},
	})
	if !strings.Contains(string(inboxR1After), `"isError":true`) || !strings.Contains(string(inboxR1After), "not configured for this repository") {
		t.Fatalf("expected r1 to be rejected immediately after hot reload, got %s", string(inboxR1After))
	}

	_, inboxR2After := postMCP(t, srv.URL+"/mcp/reviewer/r2", "", map[string]any{
		"jsonrpc": "2.0",
		"id":      6,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "get_inbox",
			"arguments": map[string]any{"cwd": repo, "change_id": chID},
		},
	})
	if strings.Contains(string(inboxR2After), `"isError":true`) {
		t.Fatalf("expected r2 get_inbox to succeed immediately after hot reload, got %s", string(inboxR2After))
	}

	_, voteR2 := postMCP(t, srv.URL+"/mcp/reviewer/r2", "", map[string]any{
		"jsonrpc": "2.0",
		"id":      7,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "vote",
			"arguments": map[string]any{"cwd": repo, "change_id": chID, "score": 2, "description": "r2 hot reload ok"},
		},
	})
	if strings.Contains(string(voteR2), `"isError":true`) || !strings.Contains(string(voteR2), core.StateTriage) {
		t.Fatalf("expected r2 vote to succeed and advance to triage after hot reload, got %s", string(voteR2))
	}
}
