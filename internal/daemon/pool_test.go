package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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
