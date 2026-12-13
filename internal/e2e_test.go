package internal_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cookiejar"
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
	"github.com/endcredits/hgerrit/internal/web"
)

func initE2ERepo(t *testing.T, yamlCfg string) string {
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
	if err := os.WriteFile(filepath.Join(repo, "app.txt"), []byte("initial\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".hgerrit.yaml"), []byte(yamlCfg), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "app.txt", ".hgerrit.yaml")
	runGit("commit", "-m", "initial commit")
	return repo
}

func TestE2EMultiRoundConvergenceFlow(t *testing.T) {
	yamlCfg := `
quorum: 2
max_rounds: 3
verified:
  - "grep -q FIXED app.txt"
reviewers:
  - actor: "rev-a"
    driver: "subagent"
  - actor: "rev-b"
    driver: "subagent"
`
	repo := initE2ERepo(t, yamlCfg)
	eng, err := core.OpenEngine(repo)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	reg := actions.NewRegistry(eng)
	ctx := context.Background()

	// 1. Orchestrator creates change.
	rawCh, err := reg.InvokeJSON(ctx, actions.Invocation{
		Channel: actions.ChannelMCP,
		Role:    core.RoleOrchestrator,
		Actor:   "orch",
	}, "create_change", json.RawMessage(`{"title":"Multi-round E2E"}`))
	if err != nil {
		t.Fatal(err)
	}
	ch := rawCh.(store.Change)

	// 2. PS1 fails verified gate -> EXECUTOR_FIXING.
	_ = os.WriteFile(filepath.Join(repo, "app.txt"), []byte("broken draft\n"), 0o644)
	rawPS1, err := reg.InvokeJSON(ctx, actions.Invocation{
		Channel: actions.ChannelMCP,
		Role:    core.RoleExecutor,
		Actor:   "exec",
	}, "upload_patchset", json.RawMessage(`{"change_id":"`+ch.ID+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	ps1 := rawPS1.(core.UploadPatchsetResult)
	if ps1.VerifiedScore != -1 || ps1.Change.State != core.StateExecutorFixing {
		t.Fatalf("expected PS1 verified fail -> EXECUTOR_FIXING, got %+v", ps1)
	}

	// 3. PS2 passes verified gate -> IN_REVIEW -> rev-a flags bug, rev-b +1 -> Triage ACCEPT.
	_ = os.WriteFile(filepath.Join(repo, "app.txt"), []byte("FIXED\ntodo_bug\n"), 0o644)
	rawPS2, err := reg.InvokeJSON(ctx, actions.Invocation{
		Channel: actions.ChannelMCP,
		Role:    core.RoleExecutor,
		Actor:   "exec",
	}, "upload_patchset", json.RawMessage(`{"change_id":"`+ch.ID+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	ps2 := rawPS2.(core.UploadPatchsetResult)
	if ps2.VerifiedScore != 1 || ps2.Change.State != core.StateInReview || len(ps2.PendingSubagents) != 2 {
		t.Fatalf("unexpected PS2 result: %+v", ps2)
	}

	rawTh, err := reg.InvokeJSON(ctx, actions.Invocation{
		Channel: actions.ChannelMCP,
		Role:    core.RoleReviewer,
		Actor:   "rev-a",
	}, "add_thread", json.RawMessage(`{"change_id":"`+ch.ID+`","file_path":"app.txt","line":2,"body":"remove todo_bug"}`))
	if err != nil {
		t.Fatal(err)
	}
	th := rawTh.(store.Thread)

	if _, err := reg.InvokeJSON(ctx, actions.Invocation{
		Channel: actions.ChannelMCP,
		Role:    core.RoleReviewer,
		Actor:   "rev-a",
	}, "vote", json.RawMessage(`{"change_id":"`+ch.ID+`","score":-1,"description":"fix todo_bug"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.InvokeJSON(ctx, actions.Invocation{
		Channel: actions.ChannelMCP,
		Role:    core.RoleReviewer,
		Actor:   "rev-b",
	}, "vote", json.RawMessage(`{"change_id":"`+ch.ID+`","score":1,"description":"ok"}`)); err != nil {
		t.Fatal(err)
	}

	if _, err := reg.InvokeJSON(ctx, actions.Invocation{
		Channel: actions.ChannelMCP,
		Role:    core.RoleOrchestrator,
		Actor:   "orch",
	}, "triage_thread", json.RawMessage(`{"thread_id":`+jsonInt(th.ID)+`,"decision":"ACCEPT","fix_instruction":"remove todo_bug line"}`)); err != nil {
		t.Fatal(err)
	}
	rawFin, err := reg.InvokeJSON(ctx, actions.Invocation{
		Channel: actions.ChannelMCP,
		Role:    core.RoleOrchestrator,
		Actor:   "orch",
	}, "finalize_triage", json.RawMessage(`{"change_id":"`+ch.ID+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	if rawFin.(store.Change).State != core.StateExecutorFixing {
		t.Fatalf("expected EXECUTOR_FIXING after ACCEPT, got %+v", rawFin)
	}

	// 4. PS3 fixes todo_bug -> both reviewers vote +2 -> finalize -> LGTM.
	_ = os.WriteFile(filepath.Join(repo, "app.txt"), []byte("FIXED\nclean\n"), 0o644)
	if _, err := reg.InvokeJSON(ctx, actions.Invocation{
		Channel: actions.ChannelMCP,
		Role:    core.RoleExecutor,
		Actor:   "exec",
	}, "upload_patchset", json.RawMessage(`{"change_id":"`+ch.ID+`"}`)); err != nil {
		t.Fatal(err)
	}
	for _, rev := range []string{"rev-a", "rev-b"} {
		if _, err := reg.InvokeJSON(ctx, actions.Invocation{
			Channel: actions.ChannelMCP,
			Role:    core.RoleReviewer,
			Actor:   rev,
		}, "vote", json.RawMessage(`{"change_id":"`+ch.ID+`","score":2,"description":"LGTM"}`)); err != nil {
			t.Fatal(err)
		}
	}
	rawLGTM, err := reg.InvokeJSON(ctx, actions.Invocation{
		Channel: actions.ChannelMCP,
		Role:    core.RoleOrchestrator,
		Actor:   "orch",
	}, "finalize_triage", json.RawMessage(`{"change_id":"`+ch.ID+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	if rawLGTM.(store.Change).State != core.StateLGTM {
		t.Fatalf("expected LGTM, got %+v", rawLGTM)
	}

	mdRes, err := reg.InvokeJSON(ctx, actions.Invocation{
		Channel: actions.ChannelCLI,
		Role:    core.RoleHuman,
		Actor:   "human",
	}, "export_md", json.RawMessage(`{"change_id":"`+ch.ID+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	md := mdRes.(map[string]any)["markdown"].(string)
	if !strings.Contains(md, "LGTM") || !strings.Contains(md, "PS3") {
		t.Fatalf("unexpected markdown summary:\n%s", md)
	}
}

func TestE2EVetoLockAndWebArbitration(t *testing.T) {
	yamlCfg := `
quorum: 2
max_rounds: 3
reviewers:
  - actor: "rev-a"
    driver: "subagent"
  - actor: "rev-b"
    driver: "subagent"
`
	repo := initE2ERepo(t, yamlCfg)
	eng, err := core.OpenEngine(repo)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ch, err := eng.CreateChange(ctx, "orch", "Veto Web Arbitration")
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(repo, "app.txt"), []byte("risky change\n"), 0o644)
	if _, err := eng.UploadPatchset(ctx, "exec", ch.ID); err != nil {
		t.Fatal(err)
	}
	th, err := eng.AddThread(ctx, "rev-a", ch.ID, "app.txt", 1, "unsafe pattern")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Vote(ctx, "rev-a", ch.ID, -2, "blocking issue"); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Vote(ctx, "rev-b", ch.ID, -2, "second -2"); err != nil {
		t.Fatal(err)
	}

	// WONTFIX blocked by 2x -2 veto lock; DISPUTE -> FinalizeTriage escalates to NEEDS_HUMAN.
	if _, err := eng.TriageThread(ctx, "orch", th.ID, core.DecisionWontFix, "skip", "", ""); err == nil {
		t.Fatal("expected WONTFIX blocked by veto lock")
	}
	if _, err := eng.TriageThread(ctx, "orch", th.ID, core.DecisionDispute, "safe in practice", "line 1", ""); err != nil {
		t.Fatal(err)
	}
	ch, err = eng.FinalizeTriage(ctx, "orch", ch.ID)
	if err != nil || ch.State != core.StateNeedsHuman {
		t.Fatalf("expected NEEDS_HUMAN, got %s err=%v", ch.State, err)
	}

	// Launch Daemon Web UI and submit Human-Override +1 with valid token.
	pool := daemon.NewPool(filepath.Join(t.TempDir(), "repos.json"), time.Minute)
	defer pool.Close()
	re, err := pool.GetOrLoad(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := web.NewDaemonServer(pool, web.DaemonOptions{
		ListenAddr: "127.0.0.1:0",
		TokenPath:  filepath.Join(t.TempDir(), "ui.token"),
	})
	if err != nil {
		t.Fatal(err)
	}
	baseURL, err := srv.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}

	req, _ := http.NewRequest(http.MethodPost, baseURL+"/api/repos/"+re.RepoID+"/changes/"+ch.ID+"/override", bytes.NewBufferString(`{"score":1,"description":"approved by human"}`))
	req.Header.Set("X-HGerrit-Token", srv.Token())
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK from Web override, got %d", resp.StatusCode)
	}

	finalCh, err := re.Engine.Store.GetChange(ctx, ch.ID)
	if err != nil || finalCh.State != core.StateLGTM {
		t.Fatalf("expected final state LGTM, got %s err=%v", finalCh.State, err)
	}
}

func jsonInt(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func initE2ERepoAt(t *testing.T, dir, yamlCfg string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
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
	_ = os.WriteFile(filepath.Join(dir, "app.txt"), []byte("init\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, ".hgerrit.yaml"), []byte(yamlCfg), 0o644)
	runGit("add", "app.txt", ".hgerrit.yaml")
	runGit("commit", "-m", "initial")
	return dir
}

func TestE2EV12MultiRepoDaemonFlow(t *testing.T) {
	yamlCfg := `
quorum: 2
max_rounds: 3
reviewers:
  - actor: "rev-a"
    driver: "subagent"
  - actor: "rev-b"
    driver: "subagent"
`
	base := t.TempDir()
	repoA := initE2ERepoAt(t, filepath.Join(base, "teamA", "service"), yamlCfg)
	repoB := initE2ERepoAt(t, filepath.Join(base, "teamB", "service"), yamlCfg)
	repoGone := initE2ERepoAt(t, filepath.Join(base, "temp", "deleted-service"), yamlCfg)

	reposPath := filepath.Join(t.TempDir(), "repos.json")
	tokenPath := filepath.Join(t.TempDir(), "ui.token")
	sockPath := filepath.Join("/tmp", fmt.Sprintf("hg-e2e-%d.sock", time.Now().UnixNano()))
	t.Cleanup(func() { _ = os.Remove(sockPath) })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pool := daemon.NewPool(reposPath, time.Minute)
	webSrv, err := web.NewDaemonServer(pool, web.DaemonOptions{
		ListenAddr: "127.0.0.1:0",
		TokenPath:  tokenPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	baseURL, err := webSrv.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	udsSrv := daemon.NewUDSServer(pool, sockPath, nil)
	if err := udsSrv.Start(ctx); err != nil {
		t.Fatal(err)
	}

	client := daemon.NewClient(sockPath)

	// Create change in repoA -> 2x -2 veto -> NEEDS_HUMAN.
	rawChA, err := client.CallAction(ctx, daemon.RPCRequest{
		Cwd: repoA, Channel: actions.ChannelMCP, Role: core.RoleOrchestrator, Actor: "orch",
		Action: "create_change", Arguments: json.RawMessage(`{"title":"Service A fix"}`),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var chA store.Change
	_ = json.Unmarshal(rawChA, &chA)
	_ = os.WriteFile(filepath.Join(repoA, "app.txt"), []byte("a-v1\n"), 0o644)
	_, _ = client.CallAction(ctx, daemon.RPCRequest{
		Cwd: repoA, Channel: actions.ChannelMCP, Role: core.RoleExecutor, Actor: "exec",
		Action: "upload_patchset", Arguments: json.RawMessage(`{"change_id":"` + chA.ID + `"}`),
	}, nil)
	_, _ = client.CallAction(ctx, daemon.RPCRequest{
		Cwd: repoA, Channel: actions.ChannelMCP, Role: core.RoleReviewer, Actor: "rev-a",
		Action: "add_thread", Arguments: json.RawMessage(`{"change_id":"` + chA.ID + `","file_path":"app.txt","line":1,"body":"panic"}`),
	}, nil)
	for _, rev := range []string{"rev-a", "rev-b"} {
		_, _ = client.CallAction(ctx, daemon.RPCRequest{
			Cwd: repoA, Channel: actions.ChannelMCP, Role: core.RoleReviewer, Actor: rev,
			Action: "vote", Arguments: json.RawMessage(`{"change_id":"` + chA.ID + `","score":-2,"description":"veto"}`),
		}, nil)
	}
	_, _ = client.CallAction(ctx, daemon.RPCRequest{
		Cwd: repoA, Channel: actions.ChannelMCP, Role: core.RoleOrchestrator, Actor: "orch",
		Action: "triage_thread", Arguments: json.RawMessage(`{"thread_id":1,"decision":"DISPUTE","evidence":"line 1"}`),
	}, nil)
	_, _ = client.CallAction(ctx, daemon.RPCRequest{
		Cwd: repoA, Channel: actions.ChannelMCP, Role: core.RoleOrchestrator, Actor: "orch",
		Action: "finalize_triage", Arguments: json.RawMessage(`{"change_id":"` + chA.ID + `"}`),
	}, nil)

	// Create newer change in repoB -> IN_REVIEW, and touch repoGone.
	rawChB, err := client.CallAction(ctx, daemon.RPCRequest{
		Cwd: repoB, Channel: actions.ChannelMCP, Role: core.RoleOrchestrator, Actor: "orch",
		Action: "create_change", Arguments: json.RawMessage(`{"title":"Service B feat"}`),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var chB store.Change
	_ = json.Unmarshal(rawChB, &chB)
	_ = os.WriteFile(filepath.Join(repoB, "app.txt"), []byte("b-v1\n"), 0o644)
	_, _ = client.CallAction(ctx, daemon.RPCRequest{
		Cwd: repoB, Channel: actions.ChannelMCP, Role: core.RoleExecutor, Actor: "exec",
		Action: "upload_patchset", Arguments: json.RawMessage(`{"change_id":"` + chB.ID + `"}`),
	}, nil)
	_, _ = client.CallAction(ctx, daemon.RPCRequest{
		Cwd: repoGone, Channel: actions.ChannelMCP, Role: core.RoleOrchestrator, Actor: "orch",
		Action: "create_change", Arguments: json.RawMessage(`{"title":"Gone feat"}`),
	}, nil)

	// Verify /api/changes pins repoA NEEDS_HUMAN first and disambiguates colliding basenames.
	resp, err := http.Get(baseURL + "/api/changes")
	if err != nil {
		t.Fatal(err)
	}
	var listResp struct {
		Mode    string                    `json:"mode"`
		Changes []daemon.AggregatedChange `json:"changes"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&listResp)
	resp.Body.Close()
	if listResp.Mode != "daemon" || len(listResp.Changes) != 3 {
		t.Fatalf("unexpected /api/changes response: %+v", listResp)
	}
	if listResp.Changes[0].ChangeID != chA.ID || listResp.Changes[0].State != core.StateNeedsHuman {
		t.Fatalf("expected NEEDS_HUMAN pinned first, got %+v", listResp.Changes)
	}
	if listResp.Changes[0].RepoName != filepath.Join("teamA", "service") {
		t.Fatalf("expected disambiguated repo name teamA/service, got %q", listResp.Changes[0].RepoName)
	}
	repoAID := listResp.Changes[0].RepoID

	// Token -> HttpOnly Cookie exchange, then override using ONLY Cookie.
	tokBytes, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	jar, _ := cookiejar.New(nil)
	httpClient := &http.Client{Jar: jar}
	loginResp, err := httpClient.Get(baseURL + "/?token=" + strings.TrimSpace(string(tokBytes)))
	if err != nil {
		t.Fatal(err)
	}
	loginResp.Body.Close()

	ovResp, err := httpClient.Post(
		baseURL+"/api/repos/"+repoAID+"/changes/"+chA.ID+"/override",
		"application/json",
		strings.NewReader(`{"score":1,"description":"cookie approved"}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	ovResp.Body.Close()
	if ovResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK using HttpOnly Cookie only, got %d", ovResp.StatusCode)
	}

	// Simulate daemon restart after deleting repoGone: repos.json auto-prunes deleted directory.
	_ = udsSrv.Shutdown()
	_ = webSrv.Shutdown(context.Background())
	_ = pool.Close()
	if err := os.RemoveAll(repoGone); err != nil {
		t.Fatal(err)
	}

	pool2 := daemon.NewPool(reposPath, time.Minute)
	defer pool2.Close()
	rowsAfterRestart, err := pool2.AggregateChanges(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(rowsAfterRestart) != 2 {
		t.Fatalf("expected 2 surviving repos after deleted repo pruned on restart, got %d", len(rowsAfterRestart))
	}
	for _, r := range rowsAfterRestart {
		if r.ChangeID == chA.ID && r.State != core.StateLGTM {
			t.Fatalf("expected chA state LGTM persisted across restart, got %s", r.State)
		}
	}
}
