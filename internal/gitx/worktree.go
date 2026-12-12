package gitx

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// WorktreePath returns the deterministic readonly worktree path for a change patchset.
func (c *Client) WorktreePath(changeID string, psNum int) string {
	return filepath.Join(c.GitCommonDir, "hgerrit", "worktrees", changeID, fmt.Sprintf("ps%d", psNum))
}

// EnsureWorktree creates a detached readonly worktree for ref and returns its path.
func (c *Client) EnsureWorktree(ctx context.Context, changeID string, psNum int, ref string) (string, error) {
	wtPath := c.WorktreePath(changeID, psNum)
	if info, err := os.Stat(filepath.Join(wtPath, ".git")); err == nil && !info.IsDir() {
		return wtPath, nil
	} else if _, err := os.Stat(wtPath); err == nil {
		if rmErr := c.RemoveWorktree(ctx, wtPath); rmErr != nil {
			return "", rmErr
		}
	}

	if err := os.MkdirAll(filepath.Dir(wtPath), 0o755); err != nil {
		return "", fmt.Errorf("create worktree parent: %w", err)
	}
	if _, err := c.run(ctx, c.RepoRoot, nil, "worktree", "add", "--detach", "--force", wtPath, ref); err != nil {
		return "", fmt.Errorf("add worktree %s: %w", wtPath, err)
	}
	if err := setTreeReadOnly(wtPath); err != nil {
		return "", fmt.Errorf("mark worktree readonly %s: %w", wtPath, err)
	}
	return wtPath, nil
}

// RemoveWorktree restores write permissions and removes a worktree directory.
func (c *Client) RemoveWorktree(ctx context.Context, wtPath string) error {
	if _, err := os.Stat(wtPath); os.IsNotExist(err) {
		_, _ = c.run(ctx, c.RepoRoot, nil, "worktree", "prune")
		return nil
	}
	if err := setTreeWritable(wtPath); err != nil {
		return fmt.Errorf("restore write bits on %s: %w", wtPath, err)
	}
	if _, err := c.run(ctx, c.RepoRoot, nil, "worktree", "remove", "--force", wtPath); err != nil {
		// Fall back to direct removal + prune if the directory was detached/orphaned.
		if rmErr := os.RemoveAll(wtPath); rmErr != nil {
			return fmt.Errorf("remove worktree %s: %w (fallback: %v)", wtPath, err, rmErr)
		}
		_, _ = c.run(ctx, c.RepoRoot, nil, "worktree", "prune")
	}
	return nil
}

// CloseChange removes all worktrees and refs/hgerrit/<changeID>/* refs for a change.
func (c *Client) CloseChange(ctx context.Context, changeID string) error {
	changeWtDir := filepath.Join(c.GitCommonDir, "hgerrit", "worktrees", changeID)
	if entries, err := os.ReadDir(changeWtDir); err == nil {
		for _, entry := range entries {
			if err := c.RemoveWorktree(ctx, filepath.Join(changeWtDir, entry.Name())); err != nil {
				return err
			}
		}
		_ = os.RemoveAll(changeWtDir)
	}
	_, _ = c.run(ctx, c.RepoRoot, nil, "worktree", "prune")

	refs, err := c.ListRefs(ctx, fmt.Sprintf("refs/hgerrit/%s/", changeID))
	if err != nil {
		return err
	}
	for ref := range refs {
		if err := c.DeleteRef(ctx, ref); err != nil {
			return err
		}
	}
	return nil
}

// GC removes orphan worktree directories whose changeID is absent from activeChangeIDs.
func (c *Client) GC(ctx context.Context, activeChangeIDs map[string]struct{}) ([]string, error) {
	wtRoot := filepath.Join(c.GitCommonDir, "hgerrit", "worktrees")
	entries, err := os.ReadDir(wtRoot)
	if err != nil {
		if os.IsNotExist(err) {
			_, _ = c.run(ctx, c.RepoRoot, nil, "worktree", "prune")
			return nil, nil
		}
		return nil, err
	}

	var removed []string
	for _, changeEntry := range entries {
		if !changeEntry.IsDir() {
			continue
		}
		changeID := changeEntry.Name()
		if _, active := activeChangeIDs[changeID]; active {
			continue
		}
		changeWtDir := filepath.Join(wtRoot, changeID)
		subEntries, err := os.ReadDir(changeWtDir)
		if err != nil {
			return removed, err
		}
		for _, sub := range subEntries {
			wtPath := filepath.Join(changeWtDir, sub.Name())
			if err := c.RemoveWorktree(ctx, wtPath); err != nil {
				return removed, err
			}
			removed = append(removed, wtPath)
		}
		_ = os.RemoveAll(changeWtDir)
	}
	_, _ = c.run(ctx, c.RepoRoot, nil, "worktree", "prune")
	return removed, nil
}

func setTreeReadOnly(root string) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Name() == ".git" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if !d.IsDir() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			return os.Chmod(path, info.Mode().Perm()&^0o222)
		}
		return nil
	})
}

func setTreeWritable(root string) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.HasPrefix(d.Name(), ".git") && d.IsDir() {
			return filepath.SkipDir
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		perm := info.Mode().Perm()
		if d.IsDir() {
			return os.Chmod(path, perm|0o700)
		}
		return os.Chmod(path, perm|0o200)
	})
}
