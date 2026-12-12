package gitx

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorktreeIsolationAndCleanup(t *testing.T) {
	repo := initTestRepo(t)
	ctx := context.Background()
	c, err := Open(repo)
	if err != nil {
		t.Fatal(err)
	}

	baseRef, _, err := c.InitBaseRef(ctx, "chg-wt")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("ps1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	snap, err := c.CaptureSnapshot(ctx, "chg-wt", 1, baseRef)
	if err != nil {
		t.Fatal(err)
	}

	wtPath, err := c.EnsureWorktree(ctx, "chg-wt", 1, snap.RefName)
	if err != nil {
		t.Fatalf("EnsureWorktree failed: %v", err)
	}
	info, err := os.Stat(filepath.Join(wtPath, "tracked.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o222 != 0 {
		t.Fatalf("expected readonly worktree file, got mode %v", info.Mode().Perm())
	}

	// Ensure idempotent call returns same path.
	wtPath2, err := c.EnsureWorktree(ctx, "chg-wt", 1, snap.RefName)
	if err != nil || wtPath2 != wtPath {
		t.Fatalf("expected idempotent worktree path %q, got %q err=%v", wtPath, wtPath2, err)
	}

	// GC ignores active change.
	removed, err := c.GC(ctx, map[string]struct{}{"chg-wt": {}})
	if err != nil || len(removed) != 0 {
		t.Fatalf("expected GC to keep active change, removed=%v err=%v", removed, err)
	}

	// GC removes orphan change worktree.
	removed, err = c.GC(ctx, map[string]struct{}{})
	if err != nil || len(removed) != 1 || removed[0] != wtPath {
		t.Fatalf("expected GC to remove %q, got %v err=%v", wtPath, removed, err)
	}
	if _, err := os.Stat(wtPath); !os.IsNotExist(err) {
		t.Fatalf("expected worktree %q removed", wtPath)
	}

	// Re-create and test CloseChange removes worktree + refs.
	if _, err := c.EnsureWorktree(ctx, "chg-wt", 1, snap.RefName); err != nil {
		t.Fatal(err)
	}
	if err := c.CloseChange(ctx, "chg-wt"); err != nil {
		t.Fatalf("CloseChange failed: %v", err)
	}
	refs, err := c.ListRefs(ctx, "refs/hgerrit/chg-wt/")
	if err != nil || len(refs) != 0 {
		t.Fatalf("expected all refs deleted, got %v err=%v", refs, err)
	}
}

func TestDiffInterdiffAndExclude(t *testing.T) {
	repo := initTestRepo(t)
	ctx := context.Background()
	c, err := Open(repo)
	if err != nil {
		t.Fatal(err)
	}

	baseRef, _, err := c.InitBaseRef(ctx, "chg-diff")
	if err != nil {
		t.Fatal(err)
	}

	// PS1: modify tracked.txt and add go.sum + api.pb.go
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("v1\nline2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "go.sum"), []byte("dep v1.0.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "api.pb.go"), []byte("// generated\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ps1, err := c.CaptureSnapshot(ctx, "chg-diff", 1, baseRef)
	if err != nil {
		t.Fatal(err)
	}

	excludes := []string{"go.sum", "*.pb.go"}
	stats, err := c.DiffStat(ctx, baseRef, ps1.RefName, excludes)
	if err != nil {
		t.Fatalf("DiffStat failed: %v", err)
	}
	if len(stats) != 1 || stats[0].Path != "tracked.txt" || stats[0].Added != 1 {
		t.Fatalf("unexpected filtered stats: %+v", stats)
	}

	// PS2: add line3 to tracked.txt
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("v1\nline2\nline3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ps2, err := c.CaptureSnapshot(ctx, "chg-diff", 2, baseRef)
	if err != nil {
		t.Fatal(err)
	}

	interdiff, err := c.FileDiff(ctx, ps1.RefName, ps2.RefName, "tracked.txt", excludes)
	if err != nil {
		t.Fatalf("FileDiff interdiff failed: %v", err)
	}
	if !strings.Contains(interdiff, "+line3") || strings.Contains(interdiff, "+line2") {
		t.Fatalf("unexpected interdiff content:\n%s", interdiff)
	}

	full, err := c.FullDiff(ctx, baseRef, ps2.RefName, excludes)
	if err != nil {
		t.Fatalf("FullDiff failed: %v", err)
	}
	if strings.Contains(full, "go.sum") || strings.Contains(full, "api.pb.go") {
		t.Fatalf("excluded files leaked into FullDiff:\n%s", full)
	}
}
