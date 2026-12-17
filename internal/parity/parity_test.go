package parity

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/endcredits/hgerrit/internal/actions"
	"github.com/endcredits/hgerrit/internal/cli"
	"github.com/endcredits/hgerrit/internal/core"
	"github.com/endcredits/hgerrit/internal/daemon"
	"github.com/endcredits/hgerrit/internal/gitx"
	"github.com/endcredits/hgerrit/internal/mcp"
	"github.com/endcredits/hgerrit/internal/store"
)

func initParityRepoWithConfig(t *testing.T) string {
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
	cfgYAML := `
quorum: 2
max_rounds: 3
reviewers:
  - actor: "r1"
    driver: "subagent"
  - actor: "r2"
    driver: "subagent"
`
	_ = os.WriteFile(filepath.Join(repo, ".hgerrit.yaml"), []byte(cfgYAML), 0o644)
	runGit("add", "main.go", ".hgerrit.yaml")
	runGit("commit", "-m", "init")
	return repo
}

func TestStaticChannelParity(t *testing.T) {
	ctx := context.Background()
	reg := actions.NewRegistry(nil)

	var helpBuf bytes.Buffer
	app := cli.NewClientApp("", strings.NewReader(""), &helpBuf, io.Discard)
	if err := app.Run(ctx, []string{"--help"}); err != nil {
		t.Fatal(err)
	}
	helpText := helpBuf.String()

	// 1. Every registry action appears in CLI help and matches flag specs <-> inputSchema 1:1.
	for _, def := range reg.List() {
		if !strings.Contains(helpText, def.CLIName) {
			t.Fatalf("CLI help missing action %q", def.CLIName)
		}
		if _, ok := reg.GetByCLI(def.CLIName); !ok {
			t.Fatalf("Registry missing CLI lookup for %q", def.CLIName)
		}

		props, _ := def.InputSchema["properties"].(map[string]any)
		reqSlice, _ := def.InputSchema["required"].([]string)
		reqMap := make(map[string]bool)
		for _, r := range reqSlice {
			reqMap[r] = true
		}
		if len(props) != len(def.FlagSpecs) {
			t.Fatalf("action %s: schema props (%d) != flag specs (%d)", def.Name, len(props), len(def.FlagSpecs))
		}
		for _, spec := range def.FlagSpecs {
			if _, ok := props[spec.JSONName]; !ok {
				t.Fatalf("action %s: flag %s missing in JSON schema", def.Name, spec.JSONName)
			}
			if spec.Required != reqMap[spec.JSONName] {
				t.Fatalf("action %s: required mismatch on %s", def.Name, spec.JSONName)
			}
		}
	}

	// 2. Streamable HTTP MCP tools/list matches ListForChannelRole(ChannelMCP, role) + cwd property,
	//    and forbids HumanOnly role 'human'.
	pool := daemon.NewPool(filepath.Join(t.TempDir(), "repos.json"), time.Minute)
	defer pool.Close()
	mcpSrv := httptest.NewServer(mcp.NewHTTPHandler(ctx, pool))
	defer mcpSrv.Close()

	// human role forbidden on HTTP MCP (403).
	hResp, err := http.Post(mcpSrv.URL+"/mcp/human/alice", "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err != nil {
		t.Fatal(err)
	}
	hResp.Body.Close()
	if hResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for human role on HTTP MCP, got %d", hResp.StatusCode)
	}

	for _, role := range []string{core.RoleOrchestrator, core.RoleExecutor, core.RoleReviewer} {
		resp, err := http.Post(mcpSrv.URL+"/mcp/"+role+"/"+role, "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		if err != nil {
			t.Fatalf("HTTP MCP tools/list for role %s failed: %v", role, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		var rpcResp struct {
			Result struct {
				Tools []struct {
					Name        string         `json:"name"`
					InputSchema map[string]any `json:"inputSchema"`
				} `json:"tools"`
			} `json:"result"`
		}
		if err := json.Unmarshal(body, &rpcResp); err != nil {
			t.Fatal(err)
		}

		var gotNames []string
		for _, tool := range rpcResp.Result.Tools {
			gotNames = append(gotNames, tool.Name)
			def, ok := reg.GetByName(tool.Name)
			if !ok {
				t.Fatalf("unknown MCP tool %s", tool.Name)
			}
			if def.HumanOnly {
				t.Fatalf("HumanOnly tool %s exposed on MCP for role %s", tool.Name, role)
			}
			props, _ := tool.InputSchema["properties"].(map[string]any)
			if _, ok := props["cwd"]; !ok {
				t.Fatalf("HTTP MCP tool %s missing cwd property", tool.Name)
			}
		}
		var wantNames []string
		for _, def := range reg.ListForChannelRole(actions.ChannelMCP, role) {
			wantNames = append(wantNames, def.Name)
		}
		sort.Strings(gotNames)
		sort.Strings(wantNames)
		if !reflect.DeepEqual(gotNames, wantNames) {
			t.Fatalf("role %s HTTP MCP tools/list mismatch: got=%v want=%v", role, gotNames, wantNames)
		}
	}
}

func TestDynamicDaemonHTTPMCPParity(t *testing.T) {
	repoCLI := initParityRepoWithConfig(t)
	repoMCP := initParityRepoWithConfig(t)

	sockPath := filepath.Join("/tmp", fmt.Sprintf("hg-par-%d.sock", time.Now().UnixNano()))
	t.Cleanup(func() { _ = os.Remove(sockPath) })

	pool := daemon.NewPool(filepath.Join(t.TempDir(), "repos.json"), time.Minute)
	defer pool.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	udsSrv := daemon.NewUDSServer(pool, sockPath, nil)
	if err := udsSrv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer udsSrv.Shutdown()

	mcpSrv := httptest.NewServer(mcp.NewHTTPHandler(ctx, pool))
	defer mcpSrv.Close()

	runCLI := func(role, actor string, args ...string) (string, error) {
		var outBuf bytes.Buffer
		app := cli.NewClientApp(sockPath, strings.NewReader(""), &outBuf, io.Discard)
		full := append([]string{"--socket", sockPath, "--repo", repoCLI, "--role", role, "--actor", actor, "--json"}, args...)
		err := app.Run(ctx, full)
		return strings.TrimSpace(outBuf.String()), err
	}

	callMCP := func(role, actor, name string, arguments map[string]any) (string, bool) {
		argsCopy := make(map[string]any, len(arguments)+1)
		for k, v := range arguments {
			argsCopy[k] = v
		}
		argsCopy["cwd"] = repoMCP

		reqBytes, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      name,
				"arguments": argsCopy,
			},
		})
		httpResp, err := http.Post(mcpSrv.URL+"/mcp/"+role+"/"+actor, "application/json", bytes.NewReader(reqBytes))
		if err != nil {
			t.Fatalf("HTTP MCP POST %s failed: %v", name, err)
		}
		body, _ := io.ReadAll(httpResp.Body)
		httpResp.Body.Close()

		var resp struct {
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
				IsError bool `json:"isError"`
			} `json:"result"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			t.Fatalf("unmarshal HTTP MCP response %q: %v", string(body), err)
		}
		if len(resp.Result.Content) == 0 {
			t.Fatalf("empty HTTP MCP content: %s", string(body))
		}
		return resp.Result.Content[0].Text, resp.Result.IsError
	}

	// Step 1: create_change
	cliOut, err := runCLI("orchestrator", "orch", "create-change", "--title", "Daemon HTTP MCP Parity")
	if err != nil {
		t.Fatal(err)
	}
	mcpOut, isErr := callMCP("orchestrator", "orch", "create_change", map[string]any{"title": "Daemon HTTP MCP Parity"})
	if isErr {
		t.Fatalf("MCP create_change error: %s", mcpOut)
	}
	var chCLI, chMCP store.Change
	_ = json.Unmarshal([]byte(cliOut), &chCLI)
	_ = json.Unmarshal([]byte(mcpOut), &chMCP)
	assertNormalizedEqual(t, cliOut, mcpOut, chCLI.ID, chMCP.ID)

	// Step 2: identical edit + upload_patchset
	edit := []byte("package main\nfunc main(){ println(\"daemon-parity\") }\n")
	_ = os.WriteFile(filepath.Join(repoCLI, "main.go"), edit, 0o644)
	_ = os.WriteFile(filepath.Join(repoMCP, "main.go"), edit, 0o644)

	cliOut, err = runCLI("executor", "exec", "upload-patchset", "--change-id", chCLI.ID)
	if err != nil {
		t.Fatal(err)
	}
	mcpOut, isErr = callMCP("executor", "exec", "upload_patchset", map[string]any{"change_id": chMCP.ID})
	if isErr {
		t.Fatalf("MCP upload_patchset error: %s", mcpOut)
	}
	assertNormalizedEqual(t, cliOut, mcpOut, chCLI.ID, chMCP.ID)

	// Step 3: unauthorized rejections match across CLI UDS and HTTP MCP
	if _, err := runCLI("orchestrator", "orch", "vote", "--change-id", chCLI.ID, "--score", "1"); err == nil {
		t.Fatal("CLI client should reject orchestrator vote")
	}
	if errText, isErr := callMCP("orchestrator", "orch", "vote", map[string]any{"change_id": chMCP.ID, "score": 1}); !isErr {
		t.Fatalf("HTTP MCP should reject orchestrator vote: %s", errText)
	}
	if _, err := runCLI("reviewer", "rogue", "get-inbox", "--change-id", chCLI.ID); err == nil {
		t.Fatal("CLI client should reject unconfigured reviewer get-inbox")
	}
	if errText, isErr := callMCP("reviewer", "rogue", "get_inbox", map[string]any{"change_id": chMCP.ID}); !isErr {
		t.Fatalf("HTTP MCP should reject unconfigured reviewer get_inbox: %s", errText)
	}
	if _, err := runCLI("reviewer", "rogue", "add-thread", "--change-id", chCLI.ID, "--file-path", "main.go", "--line", "2", "--body", "bad"); err == nil {
		t.Fatal("CLI client should reject unconfigured reviewer add-thread")
	}
	if errText, isErr := callMCP("reviewer", "rogue", "add_thread", map[string]any{"change_id": chMCP.ID, "file_path": "main.go", "line": 2, "body": "bad"}); !isErr {
		t.Fatalf("HTTP MCP should reject unconfigured reviewer add_thread: %s", errText)
	}
	if _, err := runCLI("reviewer", "rogue", "vote", "--change-id", chCLI.ID, "--score", "1"); err == nil {
		t.Fatal("CLI client should reject unconfigured reviewer vote")
	}
	if errText, isErr := callMCP("reviewer", "rogue", "vote", map[string]any{"change_id": chMCP.ID, "score": 1}); !isErr {
		t.Fatalf("HTTP MCP should reject unconfigured reviewer vote: %s", errText)
	}

	// Step 4: reviewer get_inbox + get_file_diff + add_thread + votes + triage ACCEPT + finalize
	cliOut, err = runCLI("reviewer", "r1", "get-inbox", "--change-id", chCLI.ID)
	if err != nil {
		t.Fatal(err)
	}
	mcpOut, isErr = callMCP("reviewer", "r1", "get_inbox", map[string]any{"change_id": chMCP.ID})
	if isErr {
		t.Fatal(mcpOut)
	}
	assertNormalizedEqual(t, cliOut, mcpOut, chCLI.ID, chMCP.ID)

	cliOut, err = runCLI("reviewer", "r1", "get-file-diff", "--change-id", chCLI.ID, "--file-path", "main.go")
	if err != nil {
		t.Fatal(err)
	}
	mcpOut, isErr = callMCP("reviewer", "r1", "get_file_diff", map[string]any{"change_id": chMCP.ID, "file_path": "main.go"})
	if isErr {
		t.Fatal(mcpOut)
	}
	assertNormalizedEqual(t, cliOut, mcpOut, chCLI.ID, chMCP.ID)

	cliOut, err = runCLI("reviewer", "r1", "add-thread", "--change-id", chCLI.ID, "--file-path", "main.go", "--line", "2", "--body", "check")
	if err != nil {
		t.Fatal(err)
	}
	mcpOut, isErr = callMCP("reviewer", "r1", "add_thread", map[string]any{"change_id": chMCP.ID, "file_path": "main.go", "line": 2, "body": "check"})
	if isErr {
		t.Fatal(mcpOut)
	}
	var thCLI, thMCP store.Thread
	_ = json.Unmarshal([]byte(cliOut), &thCLI)
	_ = json.Unmarshal([]byte(mcpOut), &thMCP)
	assertNormalizedEqual(t, cliOut, mcpOut, chCLI.ID, chMCP.ID)

	for _, r := range []struct {
		actor string
		score int
	}{{"r1", -1}, {"r2", 1}} {
		if _, err := runCLI("reviewer", r.actor, "vote", "--change-id", chCLI.ID, "--score", fmt.Sprintf("%d", r.score), "--description", "v"); err != nil {
			t.Fatal(err)
		}
		if out, isErr := callMCP("reviewer", r.actor, "vote", map[string]any{"change_id": chMCP.ID, "score": r.score, "description": "v"}); isErr {
			t.Fatal(out)
		}
	}

	if _, err := runCLI("orchestrator", "orch", "triage-thread", "--thread-id", fmt.Sprintf("%d", thCLI.ID), "--decision", "ACCEPT", "--fix-instruction", "fix"); err != nil {
		t.Fatal(err)
	}
	if out, isErr := callMCP("orchestrator", "orch", "triage_thread", map[string]any{"thread_id": thMCP.ID, "decision": "ACCEPT", "fix_instruction": "fix"}); isErr {
		t.Fatal(out)
	}
	cliOut, err = runCLI("orchestrator", "orch", "finalize-triage", "--change-id", chCLI.ID)
	if err != nil {
		t.Fatal(err)
	}
	mcpOut, isErr = callMCP("orchestrator", "orch", "finalize_triage", map[string]any{"change_id": chMCP.ID})
	if isErr {
		t.Fatal(mcpOut)
	}
	assertNormalizedEqual(t, cliOut, mcpOut, chCLI.ID, chMCP.ID)

	// Step 5: get_todo_fix parity + SQLite snapshots + Git tree SHAs via Daemon pool match 1:1
	cliOut, err = runCLI("executor", "exec", "get-todo-fix", "--change-id", chCLI.ID)
	if err != nil {
		t.Fatal(err)
	}
	mcpOut, isErr = callMCP("executor", "exec", "get_todo_fix", map[string]any{"change_id": chMCP.ID})
	if isErr {
		t.Fatal(mcpOut)
	}
	assertNormalizedEqual(t, cliOut, mcpOut, chCLI.ID, chMCP.ID)

	reCLI, err := pool.GetOrLoad(ctx, repoCLI)
	if err != nil {
		t.Fatal(err)
	}
	reMCP, err := pool.GetOrLoad(ctx, repoMCP)
	if err != nil {
		t.Fatal(err)
	}
	snapCLI, _ := reCLI.Engine.Store.SnapshotAllTables(ctx)
	snapMCP, _ := reMCP.Engine.Store.SnapshotAllTables(ctx)
	bCLI, _ := json.Marshal(snapCLI)
	bMCP, _ := json.Marshal(snapMCP)
	assertNormalizedEqual(t, string(bCLI), string(bMCP), chCLI.ID, chMCP.ID)

	treeCLI, _ := reCLI.Engine.Git.TreeSHA(ctx, gitx.PatchsetRef(chCLI.ID, 1))
	treeMCP, _ := reMCP.Engine.Git.TreeSHA(ctx, gitx.PatchsetRef(chMCP.ID, 1))
	if treeCLI != treeMCP {
		t.Fatalf("Git ps1 tree SHA mismatch via daemon: cli=%s mcp=%s", treeCLI, treeMCP)
	}
}

func assertNormalizedEqual(t *testing.T, aJSON, bJSON, idA, idB string) {
	t.Helper()
	var a, b any
	if err := json.Unmarshal([]byte(aJSON), &a); err != nil {
		t.Fatalf("unmarshal A failed: %v\n%s", err, aJSON)
	}
	if err := json.Unmarshal([]byte(bJSON), &b); err != nil {
		t.Fatalf("unmarshal B failed: %v\n%s", err, bJSON)
	}
	na := normalizeValue(a, idA)
	nb := normalizeValue(b, idB)
	if !reflect.DeepEqual(na, nb) {
		ba, _ := json.MarshalIndent(na, "", "  ")
		bb, _ := json.MarshalIndent(nb, "", "  ")
		t.Fatalf("parity mismatch:\n--- CLI ---\n%s\n--- MCP ---\n%s", ba, bb)
	}
}

func normalizeValue(v any, changeID string) any {
	switch val := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, item := range val {
			switch k {
			case "created_at", "updated_at", "started_at", "finished_at",
				"base_sha", "commit_sha", "worktree_path", "log_path", "worktree":
				out[k] = "<NORMALIZED>"
			case "duration_ms":
				if drv, _ := val["driver"].(string); drv == "subagent" {
					out[k] = "<NORMALIZED>"
				} else {
					out[k] = normalizeValue(item, changeID)
				}
			default:
				out[k] = normalizeValue(item, changeID)
			}
		}
		return out
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			out[i] = normalizeValue(item, changeID)
		}
		return out
	case string:
		if changeID != "" {
			return strings.ReplaceAll(val, changeID, "<CHANGE_ID>")
		}
		return val
	default:
		return val
	}
}
