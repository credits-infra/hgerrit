package gitx

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func initTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Tester",
			"GIT_AUTHOR_EMAIL=tester@example.com",
			"GIT_COMMITTER_NAME=Tester",
			"GIT_COMMITTER_EMAIL=tester@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("init")
	runGit("config", "user.name", "Tester")
	runGit("config", "user.email", "tester@example.com")
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("ignored.log\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".gitignore", "tracked.txt")
	runGit("commit", "-m", "initial")
	return dir
}

func TestCheckMinGitVersion(t *testing.T) {
	if err := checkMinGitVersion("git version 2.19.9", 2, 20); err == nil {
		t.Fatal("expected 2.19.9 to fail")
	}
	if err := checkMinGitVersion("git version 2.20.0", 2, 20); err != nil {
		t.Fatalf("expected 2.20.0 to pass, got %v", err)
	}
	if err := checkMinGitVersion("git version 2.47.3", 2, 20); err != nil {
		t.Fatalf("expected 2.47.3 to pass, got %v", err)
	}
}

func TestOpenCommonDirAcrossWorktree(t *testing.T) {
	repo := initTestRepo(t)
	wtDir := filepath.Join(t.TempDir(), "linked-wt")
	cmd := exec.Command("git", "worktree", "add", "-b", "feature/test", wtDir)
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git worktree add failed: %v\n%s", err, string(out))
	}

	cMain, err := Open(repo)
	if err != nil {
		t.Fatalf("Open main failed: %v", err)
	}
	cWt, err := Open(wtDir)
	if err != nil {
		t.Fatalf("Open worktree failed: %v", err)
	}
	if cMain.GitCommonDir != cWt.GitCommonDir {
		t.Fatalf("common dir mismatch: main=%q wt=%q", cMain.GitCommonDir, cWt.GitCommonDir)
	}
}

func TestLosslessSnapshot(t *testing.T) {
	repo := initTestRepo(t)
	ctx := context.Background()
	c, err := Open(repo)
	if err != nil {
		t.Fatal(err)
	}

	baseRef, baseSHA, err := c.InitBaseRef(ctx, "chg-1")
	if err != nil {
		t.Fatalf("InitBaseRef failed: %v", err)
	}
	if baseSHA == "" {
		t.Fatal("empty baseSHA")
	}

	// Create staged change, unstaged edit, untracked file, and gitignored file.
	if err := os.WriteFile(filepath.Join(repo, "staged.txt"), []byte("staged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCmd := exec.Command("git", "add", "staged.txt")
	runCmd.Dir = repo
	if out, err := runCmd.CombinedOutput(); err != nil {
		t.Fatalf("git add failed: %v\n%s", err, string(out))
	}

	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("v2-unstaged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "untracked.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "ignored.log"), []byte("secret-noise\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	idxPath := filepath.Join(repo, ".git", "index")
	idxBefore, err := os.ReadFile(idxPath)
	if err != nil {
		t.Fatal(err)
	}
	statusBefore, err := c.run(ctx, repo, nil, "status", "--porcelain=v2", "-z")
	if err != nil {
		t.Fatal(err)
	}

	snap, err := c.CaptureSnapshot(ctx, "chg-1", 1, baseRef)
	if err != nil {
		t.Fatalf("CaptureSnapshot failed: %v", err)
	}

	idxAfter, err := os.ReadFile(idxPath)
	if err != nil {
		t.Fatal(err)
	}
	statusAfter, err := c.run(ctx, repo, nil, "status", "--porcelain=v2", "-z")
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(idxBefore, idxAfter) {
		t.Fatal("host .git/index was mutated by CaptureSnapshot")
	}
	if !bytes.Equal(statusBefore, statusAfter) {
		t.Fatalf("git status changed: before=%q after=%q", statusBefore, statusAfter)
	}

	// Verify snapshot tree contents: staged, tracked, untracked present; ignored.log absent.
	lsTree, err := c.run(ctx, repo, nil, "ls-tree", "-r", "--name-only", snap.CommitSHA)
	if err != nil {
		t.Fatal(err)
	}
	treeFiles := string(lsTree)
	for _, want := range []string{"staged.txt", "tracked.txt", "untracked.txt"} {
		if !strings.Contains(treeFiles, want) {
			t.Fatalf("expected %s in snapshot tree, got:\n%s", want, treeFiles)
		}
	}
	if strings.Contains(treeFiles, "ignored.log") {
		t.Fatalf("ignored.log should not be in snapshot tree, got:\n%s", treeFiles)
	}

	// Verify refs exist under refs/hgerrit/chg-1/
	refs, err := c.ListRefs(ctx, "refs/hgerrit/chg-1/")
	if err != nil {
		t.Fatal(err)
	}
	if refs[baseRef] != baseSHA || refs[snap.RefName] != snap.CommitSHA {
		t.Fatalf("unexpected refs map: %+v", refs)
	}
}
