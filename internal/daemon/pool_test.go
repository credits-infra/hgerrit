package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/endcredits/hgerrit/internal/actions"
	"github.com/endcredits/hgerrit/internal/core"
	"github.com/endcredits/hgerrit/internal/store"
)

func initTestGitRepo(t *testing.T, dir string) string {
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
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\nfunc main(){}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "main.go")
	runGit("commit", "-m", "init")
	return dir
}

func TestPoolWorktreeRoutingAndSingleWriter(t *testing.T) {
	repo := initTestGitRepo(t, filepath.Join(t.TempDir(), "alpha"))
	subDir := filepath.Join(repo, "sub", "dir")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wtDir := filepath.Join(t.TempDir(), "wt-alpha")
	cmd := exec.Command("git", "worktree", "add", "-b", "wt-branch", wtDir)
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("worktree add: %v\n%s", err, string(out))
	}

	pool := NewPool(filepath.Join(t.TempDir(), "repos.json"), time.Minute)
	defer pool.Close()
	ctx := context.Background()

	reMain, err := pool.GetOrLoad(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	reSub, err := pool.GetOrLoad(ctx, subDir)
	if err != nil {
		t.Fatal(err)
	}
	reWt, err := pool.GetOrLoad(ctx, wtDir)
	if err != nil {
		t.Fatal(err)
	}
	if reMain != reSub || reMain != reWt {
		t.Fatalf("expected identical RepoEngine across main/subdir/worktree")
	}
	if reMain.RepoName != "alpha" {
		t.Fatalf("expected display name alpha, got %q", reMain.RepoName)
	}

	// Concurrent write actions must serialize cleanly under writeMu.
	const n = 8
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, err := reMain.InvokeJSON(ctx, actions.Invocation{
				Channel: actions.ChannelMCP,
				Role:    core.RoleOrchestrator,
				Actor:   "orch",
			}, "create_change", json.RawMessage(fmt.Sprintf(`{"title":"chg-%d"}`, idx)))
			if err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent InvokeJSON failed: %v", err)
	}
	changes, err := reMain.Engine.ListChanges(ctx)
	if err != nil || len(changes) != n {
		t.Fatalf("expected %d changes, got %d err=%v", n, len(changes), err)
	}
}

func TestRepoRegistryPruningDisambiguationAndSorting(t *testing.T) {
	base := t.TempDir()
	repoA := initTestGitRepo(t, filepath.Join(base, "teamA", "service"))
	repoB := initTestGitRepo(t, filepath.Join(base, "teamB", "service"))
	repoGone := initTestGitRepo(t, filepath.Join(base, "gone-repo"))

	reposFile := filepath.Join(t.TempDir(), "repos.json")
	pool := NewPool(reposFile, time.Minute)
	defer pool.Close()
	ctx := context.Background()

	reA, err := pool.GetOrLoad(ctx, repoA)
	if err != nil {
		t.Fatal(err)
	}
	reB, err := pool.GetOrLoad(ctx, repoB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.GetOrLoad(ctx, repoGone); err != nil {
		t.Fatal(err)
	}

	// Delete gone-repo on disk and check ListAndPrune.
	if err := os.RemoveAll(repoGone); err != nil {
		t.Fatal(err)
	}
	entries, err := pool.RepoRegistry().ListAndPrune()
	if err != nil || len(entries) != 2 {
		t.Fatalf("expected 2 pruned entries, got %d err=%v", len(entries), err)
	}
	names := ComputeDisplayNames(entries)
	if names[reA.RepoID] != filepath.Join("teamA", "service") || names[reB.RepoID] != filepath.Join("teamB", "service") {
		t.Fatalf("unexpected disambiguated names: %+v", names)
	}

	// Create NEEDS_HUMAN in repoA (older) and LGTM in repoB (newer); NEEDS_HUMAN must pin first.
	chA, err := reA.Engine.CreateChange(ctx, "orch", "Needs human issue")
	if err != nil {
		t.Fatal(err)
	}
	if err := reA.Engine.Store.UpdateChangeState(ctx, chA.ID, core.StateNeedsHuman, 1, 0); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	chB, err := reB.Engine.CreateChange(ctx, "orch", "Newer LGTM")
	if err != nil {
		t.Fatal(err)
	}
	if err := reB.Engine.Store.UpdateChangeState(ctx, chB.ID, core.StateLGTM, 1, 0); err != nil {
		t.Fatal(err)
	}

	rows, err := pool.AggregateChanges(ctx)
	if err != nil || len(rows) != 2 {
		t.Fatalf("expected 2 aggregated rows, got %d err=%v", len(rows), err)
	}
	if rows[0].ChangeID != chA.ID || rows[0].State != core.StateNeedsHuman {
		t.Fatalf("expected NEEDS_HUMAN pinned first, got %+v", rows)
	}
	if rows[0].RepoName != filepath.Join("teamA", "service") {
		t.Fatalf("expected disambiguated RepoName, got %q", rows[0].RepoName)
	}
}

func TestPoolIdleEvictionRespectsSubscribersAndRunningRuns(t *testing.T) {
	repo1 := initTestGitRepo(t, filepath.Join(t.TempDir(), "r1"))
	repo2 := initTestGitRepo(t, filepath.Join(t.TempDir(), "r2"))
	repo3 := initTestGitRepo(t, filepath.Join(t.TempDir(), "r3"))

	pool := NewPool(filepath.Join(t.TempDir(), "repos.json"), 20*time.Millisecond)
	defer pool.Close()
	ctx := context.Background()

	re1, _ := pool.GetOrLoad(ctx, repo1)
	re2, _ := pool.GetOrLoad(ctx, repo2)
	re3, _ := pool.GetOrLoad(ctx, repo3)

	// repo2 has an active subscriber -> must NOT be evicted.
	_, unsub := re2.Engine.Broker.Subscribe("chg-any")
	defer unsub()

	// repo3 has a RUNNING reviewer_run -> must NOT be evicted.
	ch3, err := re3.Engine.CreateChange(ctx, "orch", "Running job")
	if err != nil {
		t.Fatal(err)
	}
	_, err = re3.Engine.Store.UpsertReviewerRun(ctx, store.ReviewerRun{
		ChangeID: ch3.ID,
		PSNum:    1,
		Actor:    "kimi",
		Driver:   "exec",
		Status:   "RUNNING",
	})
	if err != nil {
		t.Fatal(err)
	}

	time.Sleep(35 * time.Millisecond)
	evicted := pool.EvictIdle(ctx)
	if len(evicted) != 1 || evicted[0] != re1.RepoID {
		t.Fatalf("expected only idle repo1 (%s) evicted, got %v", re1.RepoID, evicted)
	}
	if pool.MountedCount() != 2 {
		t.Fatalf("expected 2 mounted repos remaining, got %d", pool.MountedCount())
	}

	// After subscriber closes and re-touching? Wait: re2 becomes idle once unsub is called.
	unsub()
	re2.lastUsed.Store(time.Now().Add(-time.Second).UnixNano())
	evicted2 := pool.EvictIdle(ctx)
	if len(evicted2) != 1 || evicted2[0] != re2.RepoID {
		t.Fatalf("expected repo2 evicted after unsub, got %v", evicted2)
	}
}

func TestPoolConcurrentAggregateAndEvictIdle(t *testing.T) {
	repo := initTestGitRepo(t, filepath.Join(t.TempDir(), "conc"))
	pool := NewPool(filepath.Join(t.TempDir(), "repos.json"), 10*time.Millisecond)
	defer pool.Close()
	ctx := context.Background()

	re, err := pool.GetOrLoad(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := re.Engine.CreateChange(ctx, "orch", "Concurrent change"); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			rows, err := pool.AggregateChanges(ctx)
			if err != nil || len(rows) != 1 {
				t.Errorf("AggregateChanges during eviction race failed: rows=%d err=%v", len(rows), err)
			}
		}()
		go func() {
			defer wg.Done()
			time.Sleep(12 * time.Millisecond)
			pool.EvictIdle(ctx)
		}()
	}
	wg.Wait()
}

func TestPoolHotReloadConfigAcrossGetOrLoadAndGetByID(t *testing.T) {
	repo := initTestGitRepo(t, filepath.Join(t.TempDir(), "hotreload"))
	cfgPath := filepath.Join(repo, ".hgerrit.yaml")
	if err := os.WriteFile(cfgPath, []byte("quorum: 2\nmax_rounds: 3\nreviewers:\n  - actor: r1\n    driver: subagent\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	pool := NewPool(filepath.Join(t.TempDir(), "repos.json"), time.Minute)
	defer pool.Close()
	ctx := context.Background()

	re, release, err := pool.GetOrLoadAcquired(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	if !re.Engine.CurrentConfig().HasReviewer("r1") || re.Engine.CurrentConfig().Quorum != 2 {
		t.Fatalf("unexpected initial config: %+v", re.Engine.CurrentConfig())
	}
	release()

	// Same-length rewrite r1 -> r2 and quorum 2 -> 1 must reload on GetOrLoadAcquired.
	if err := os.WriteFile(cfgPath, []byte("quorum: 1\nmax_rounds: 3\nreviewers:\n  - actor: r2\n    driver: subagent\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	re2, release2, err := pool.GetOrLoadAcquired(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	if re2 != re {
		t.Fatalf("expected cached RepoEngine instance on reload")
	}
	if re2.Engine.CurrentConfig().HasReviewer("r1") || !re2.Engine.CurrentConfig().HasReviewer("r2") || re2.Engine.CurrentConfig().Quorum != 1 {
		t.Fatalf("expected reloaded config on GetOrLoadAcquired, got %+v", re2.Engine.CurrentConfig())
	}
	release2()

	// Rewrite r2 -> r3 and quorum 1 -> 3 must reload on GetByIDAcquired.
	if err := os.WriteFile(cfgPath, []byte("quorum: 3\nmax_rounds: 3\nreviewers:\n  - actor: r3\n    driver: subagent\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	reByID, releaseID, err := pool.GetByIDAcquired(ctx, re.RepoID)
	if err != nil {
		t.Fatal(err)
	}
	if !reByID.Engine.CurrentConfig().HasReviewer("r3") || reByID.Engine.CurrentConfig().Quorum != 3 {
		t.Fatalf("expected reloaded config on GetByIDAcquired, got %+v", reByID.Engine.CurrentConfig())
	}
	releaseID()

	// Create a change so AggregateChanges can exercise mounted dashboard listing during invalid config.
	if _, err := re.Engine.CreateChange(ctx, "orch", "Hot reload change"); err != nil {
		t.Fatal(err)
	}

	// Invalid config must fail GetOrLoadAcquired cleanly without leaking activeOps, while AggregateChanges keeps working.
	if err := os.WriteFile(cfgPath, []byte("quorum: 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := pool.GetOrLoadAcquired(ctx, repo); err == nil {
		t.Fatal("expected GetOrLoadAcquired to fail on invalid YAML config")
	}
	if gotOps := re.activeOps.Load(); gotOps != 0 {
		t.Fatalf("expected activeOps == 0 after failed reload (no leak), got %d", gotOps)
	}
	rows, err := pool.AggregateChanges(ctx)
	if err != nil || len(rows) != 1 {
		t.Fatalf("expected AggregateChanges to succeed despite broken config, rows=%d err=%v", len(rows), err)
	}

	// Fix config and verify recovery.
	if err := os.WriteFile(cfgPath, []byte("quorum: 2\nmax_rounds: 3\nreviewers:\n  - actor: r4\n    driver: subagent\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	reRecovered, releaseRec, err := pool.GetOrLoadAcquired(ctx, repo)
	if err != nil {
		t.Fatalf("expected recovery after fixing config: %v", err)
	}
	if !reRecovered.Engine.CurrentConfig().HasReviewer("r4") || reRecovered.Engine.CurrentConfig().Quorum != 2 {
		t.Fatalf("unexpected recovered config: %+v", reRecovered.Engine.CurrentConfig())
	}
	releaseRec()

	// Concurrent GetOrLoadAcquired + AggregateChanges + config writes under -race.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(3)
		go func(idx int) {
			defer wg.Done()
			actor := "r4"
			if idx%2 == 1 {
				actor = "r5"
			}
			_ = os.WriteFile(cfgPath, []byte("quorum: 2\nmax_rounds: 3\nreviewers:\n  - actor: "+actor+"\n    driver: subagent\n"), 0o644)
		}(i)
		go func() {
			defer wg.Done()
			got, rel, gErr := pool.GetOrLoadAcquired(ctx, repo)
			if gErr == nil {
				_ = got.Engine.CurrentConfig().ReviewerActors()
				rel()
			}
		}()
		go func() {
			defer wg.Done()
			_, _ = pool.AggregateChanges(ctx)
		}()
	}
	wg.Wait()
	if !strings.Contains(strings.Join(re.Engine.CurrentConfig().ReviewerActors(), ","), "r") {
		t.Fatalf("expected valid reviewer config after concurrent updates, got %v", re.Engine.CurrentConfig().ReviewerActors())
	}
}

func TestPoolReloadReevaluatesInReviewQuorum(t *testing.T) {
	repo := initTestGitRepo(t, filepath.Join(t.TempDir(), "reeval"))
	cfgPath := filepath.Join(repo, ".hgerrit.yaml")
	if err := os.WriteFile(cfgPath, []byte("quorum: 2\nmax_rounds: 3\nreviewers:\n  - actor: r1\n    driver: subagent\n  - actor: r2\n    driver: subagent\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	pool := NewPool(filepath.Join(t.TempDir(), "repos.json"), time.Minute)
	defer pool.Close()
	ctx := context.Background()

	re, release, err := pool.GetOrLoadAcquired(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	ch, err := re.Engine.CreateChange(ctx, "orch", "Lower quorum on reload")
	if err != nil {
		release()
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\nfunc main(){ println(1) }\n"), 0o644); err != nil {
		release()
		t.Fatal(err)
	}
	if _, err := re.Engine.UploadPatchset(ctx, "exec", ch.ID); err != nil {
		release()
		t.Fatal(err)
	}
	chAfterVote, err := re.Engine.Vote(ctx, "r1", ch.ID, 1, "r1 ok")
	if err != nil {
		release()
		t.Fatal(err)
	}
	if chAfterVote.State != core.StateInReview {
		release()
		t.Fatalf("expected IN_REVIEW with 1/2 votes, got %s", chAfterVote.State)
	}
	release()

	// Lower quorum from 2 to 1 in .hgerrit.yaml with an async OnTriageReady hook;
	// next GetOrLoadAcquired reload must immediately advance to TRIAGE and NOT kill the async hook.
	markerPath := filepath.Join(t.TempDir(), "hook-fired.txt")
	hookCfg := fmt.Sprintf("quorum: 1\nmax_rounds: 3\nreviewers:\n  - actor: r1\n    driver: subagent\n  - actor: r2\n    driver: subagent\nhooks:\n  on_triage_ready:\n    - sh\n    - -c\n    - \"sleep 0.15 && echo fired > %s\"\n", markerPath)
	if err := os.WriteFile(cfgPath, []byte(hookCfg), 0o644); err != nil {
		t.Fatal(err)
	}
	re2, release2, err := pool.GetOrLoadAcquired(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	defer release2()

	updated, err := re2.Engine.Store.GetChange(ctx, ch.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.State != core.StateTriage {
		t.Fatalf("expected immediate transition to CODE_ORCHESTRATOR_TRIAGE after lowering quorum on reload, got %s", updated.State)
	}

	re2.Engine.Wait()
	markerBytes, err := os.ReadFile(markerPath)
	if err != nil || !strings.Contains(string(markerBytes), "fired") {
		t.Fatalf("expected async OnTriageReady hook to survive reloadConfig return, err=%v data=%q", err, string(markerBytes))
	}

	// Verify pending reconciliation retry (#69, #71):
	// Lower quorum for a new change via ReloadConfig, fail ReevaluateInReviewChanges with canceled ctx,
	// confirm PendingConfigReeval + NeedsConfigReload stay true, then verify GetOrLoadAcquired retries and succeeds.
	if err := os.WriteFile(cfgPath, []byte("quorum: 2\nmax_rounds: 3\nreviewers:\n  - actor: r1\n    driver: subagent\n  - actor: r2\n    driver: subagent\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	re3, release3, err := pool.GetOrLoadAcquired(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	ch2, err := re3.Engine.CreateChange(ctx, "orch", "Retry pending reeval")
	if err != nil {
		release3()
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\nfunc main(){ println(2) }\n"), 0o644); err != nil {
		release3()
		t.Fatal(err)
	}
	if _, err := re3.Engine.UploadPatchset(ctx, "exec", ch2.ID); err != nil {
		release3()
		t.Fatal(err)
	}
	if _, err := re3.Engine.Vote(ctx, "r1", ch2.ID, 1, "r1 ok"); err != nil {
		release3()
		t.Fatal(err)
	}
	release3()

	var logMu sync.Mutex
	var reevalLogs []string
	re3.Engine.Logf = func(format string, args ...any) {
		logMu.Lock()
		defer logMu.Unlock()
		reevalLogs = append(reevalLogs, fmt.Sprintf(format, args...))
	}

	if err := os.WriteFile(cfgPath, []byte("quorum: 1\nmax_rounds: 3\nreviewers:\n  - actor: r1\n    driver: subagent\n  - actor: r2\n    driver: subagent\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	changed, err := re3.Engine.ReloadConfig()
	if err != nil || !changed {
		t.Fatalf("expected ReloadConfig to detect quorum change, changed=%v err=%v", changed, err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := re3.Engine.ReevaluateInReviewChanges(canceledCtx); err == nil {
		t.Fatal("expected ReevaluateInReviewChanges to fail with canceled context")
	}
	logMu.Lock()
	hasReevalLog := len(reevalLogs) > 0
	logMu.Unlock()
	if !hasReevalLog {
		t.Fatal("expected ReevaluateInReviewChanges failure to be logged via Logf")
	}
	if !re3.Engine.PendingConfigReeval() || !re3.Engine.NeedsConfigReload() {
		t.Fatal("expected PendingConfigReeval and NeedsConfigReload to remain true after failed reconciliation")
	}

	// Next GetOrLoadAcquired sees PendingConfigReeval=true even with unchanged file fingerprint and retries reconciliation.
	re4, release4, err := pool.GetOrLoadAcquired(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	defer release4()
	if re4.Engine.PendingConfigReeval() {
		t.Fatal("expected PendingConfigReeval to clear after successful retry")
	}
	ch2After, err := re4.Engine.Store.GetChange(ctx, ch2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ch2After.State != core.StateTriage {
		t.Fatalf("expected retried reconciliation to advance ch2 to CODE_ORCHESTRATOR_TRIAGE, got %s", ch2After.State)
	}
}
