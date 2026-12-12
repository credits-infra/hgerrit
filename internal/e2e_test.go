package internal_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/endcredits/hgerrit/internal/actions"
	"github.com/endcredits/hgerrit/internal/core"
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

	// Launch on-demand arbitration Web UI and submit Human-Override +1 with valid token.
	srv, err := web.NewServer(eng, web.Options{ChangeID: ch.ID, Watch: false})
	if err != nil {
		t.Fatal(err)
	}
	url, err := srv.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	baseURL := strings.Split(url, "/?")[0]

	req, _ := http.NewRequest(http.MethodPost, baseURL+"/api/changes/"+ch.ID+"/override", bytes.NewBufferString(`{"score":1,"description":"approved by human"}`))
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

	select {
	case <-srv.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("expected arbitration Web server to exit after Human-Override")
	}

	finalCh, err := eng.Store.GetChange(ctx, ch.ID)
	if err != nil || finalCh.State != core.StateLGTM {
		t.Fatalf("expected final state LGTM, got %s err=%v", finalCh.State, err)
	}
}

func jsonInt(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}
