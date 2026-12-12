package gitx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// SnapshotResult describes a captured patchset commit and tree.
type SnapshotResult struct {
	RefName   string
	CommitSHA string
	TreeSHA   string
}

// CaptureSnapshot captures the working tree (honoring .gitignore) into
// refs/hgerrit/<changeID>/ps<psNum> without mutating the repository's real index or status.
func (c *Client) CaptureSnapshot(ctx context.Context, changeID string, psNum int, baseRef string) (SnapshotResult, error) {
	if strings.TrimSpace(changeID) == "" {
		return SnapshotResult{}, errors.New("changeID must not be empty")
	}
	if psNum < 1 {
		return SnapshotResult{}, fmt.Errorf("patchset number must be >= 1, got %d", psNum)
	}
	if baseRef == "" {
		baseRef = BaseRef(changeID)
	}

	baseSHA, err := c.ResolveRef(ctx, baseRef)
	if err != nil {
		return SnapshotResult{}, fmt.Errorf("resolve base ref %q: %w", baseRef, err)
	}

	tmpIdxFile, err := os.CreateTemp("", "hgerrit-index-*")
	if err != nil {
		return SnapshotResult{}, fmt.Errorf("create temp index: %w", err)
	}
	tmpIdxPath := tmpIdxFile.Name()
	tmpIdxFile.Close()
	defer os.Remove(tmpIdxPath)

	realIdxPath, err := c.gitPath(ctx, "index")
	if err != nil {
		return SnapshotResult{}, err
	}
	if _, statErr := os.Stat(realIdxPath); statErr == nil {
		if err := copyFile(realIdxPath, tmpIdxPath); err != nil {
			return SnapshotResult{}, fmt.Errorf("copy real index: %w", err)
		}
	} else {
		// Remove empty temp file so git creates a fresh binary index on add.
		_ = os.Remove(tmpIdxPath)
	}

	idxEnv := []string{"GIT_INDEX_FILE=" + tmpIdxPath}
	if _, err := c.run(ctx, c.RepoRoot, idxEnv, "add", "-A"); err != nil {
		return SnapshotResult{}, fmt.Errorf("stage snapshot into temp index: %w", err)
	}

	treeOut, err := c.run(ctx, c.RepoRoot, idxEnv, "write-tree")
	if err != nil {
		return SnapshotResult{}, fmt.Errorf("write snapshot tree: %w", err)
	}
	treeSHA := strings.TrimSpace(string(treeOut))

	commitEnv := c.identityFallbackEnv(ctx)
	msg := fmt.Sprintf("hgerrit: %s ps%d", changeID, psNum)
	commitOut, err := c.run(ctx, c.RepoRoot, commitEnv, "commit-tree", treeSHA, "-p", baseSHA, "-m", msg)
	if err != nil {
		return SnapshotResult{}, fmt.Errorf("commit snapshot tree: %w", err)
	}
	commitSHA := strings.TrimSpace(string(commitOut))

	refName := PatchsetRef(changeID, psNum)
	if err := c.UpdateRef(ctx, refName, commitSHA); err != nil {
		return SnapshotResult{}, fmt.Errorf("update snapshot ref %s: %w", refName, err)
	}

	return SnapshotResult{
		RefName:   refName,
		CommitSHA: commitSHA,
		TreeSHA:   treeSHA,
	}, nil
}

// ComputeWorkingTreeSHA computes the tree SHA of the current working tree
// without creating a commit or ref, and without mutating the real index.
func (c *Client) ComputeWorkingTreeSHA(ctx context.Context) (string, error) {
	tmpIdxFile, err := os.CreateTemp("", "hgerrit-tree-*")
	if err != nil {
		return "", err
	}
	tmpIdxPath := tmpIdxFile.Name()
	tmpIdxFile.Close()
	defer os.Remove(tmpIdxPath)

	realIdxPath, err := c.gitPath(ctx, "index")
	if err != nil {
		return "", err
	}
	if _, statErr := os.Stat(realIdxPath); statErr == nil {
		if err := copyFile(realIdxPath, tmpIdxPath); err != nil {
			return "", err
		}
	} else {
		_ = os.Remove(tmpIdxPath)
	}

	idxEnv := []string{"GIT_INDEX_FILE=" + tmpIdxPath}
	if _, err := c.run(ctx, c.RepoRoot, idxEnv, "add", "-A"); err != nil {
		return "", err
	}
	treeOut, err := c.run(ctx, c.RepoRoot, idxEnv, "write-tree")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(treeOut)), nil
}

func (c *Client) gitPath(ctx context.Context, rel string) (string, error) {
	out, err := c.run(ctx, c.RepoRoot, nil, "rev-parse", "--git-path", rel)
	if err != nil {
		return "", fmt.Errorf("resolve git path %q: %w", rel, err)
	}
	p := strings.TrimSpace(string(out))
	if !filepath.IsAbs(p) {
		p = filepath.Join(c.RepoRoot, p)
	}
	return filepath.Clean(p), nil
}

func (c *Client) identityFallbackEnv(ctx context.Context) []string {
	var env []string
	if out, err := c.run(ctx, c.RepoRoot, nil, "config", "--get", "user.name"); err != nil || strings.TrimSpace(string(out)) == "" {
		env = append(env, "GIT_AUTHOR_NAME=hgerrit", "GIT_COMMITTER_NAME=hgerrit")
	}
	if out, err := c.run(ctx, c.RepoRoot, nil, "config", "--get", "user.email"); err != nil || strings.TrimSpace(string(out)) == "" {
		env = append(env, "GIT_AUTHOR_EMAIL=hgerrit@local", "GIT_COMMITTER_EMAIL=hgerrit@local")
	}
	return env
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()

	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	return out.Close()
}
