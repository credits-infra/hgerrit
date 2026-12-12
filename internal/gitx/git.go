package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const (
	minGitMajor = 2
	minGitMinor = 20
)

var gitVersionRe = regexp.MustCompile(`(\d+)\.(\d+)(?:\.(\d+))?`)

// Client wraps host git plumbing invocations for a repository.
type Client struct {
	RepoRoot     string
	GitCommonDir string
	GitVersion   string
}

// Open validates host git >= 2.20 and resolves repository root and common git dir.
func Open(dir string) (*Client, error) {
	if dir == "" {
		dir = "."
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve directory %q: %w", dir, err)
	}

	verOut, err := execGitRaw(context.Background(), absDir, nil, "--version")
	if err != nil {
		return nil, fmt.Errorf("check git version: %w", err)
	}
	if err := checkMinGitVersion(string(verOut), minGitMajor, minGitMinor); err != nil {
		return nil, err
	}

	rootOut, err := execGitRaw(context.Background(), absDir, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, fmt.Errorf("resolve repo root: %w", err)
	}
	repoRoot := strings.TrimSpace(string(rootOut))

	// Use filepath.Abs rather than --path-format=absolute (Git 2.31+) to preserve >= 2.20 compatibility.
	commonOut, err := execGitRaw(context.Background(), absDir, nil, "rev-parse", "--git-common-dir")
	if err != nil {
		return nil, fmt.Errorf("resolve git common dir: %w", err)
	}
	commonRaw := strings.TrimSpace(string(commonOut))
	gitCommonDir := commonRaw
	if !filepath.IsAbs(gitCommonDir) {
		gitCommonDir = filepath.Join(absDir, commonRaw)
	}
	gitCommonDir = filepath.Clean(gitCommonDir)

	return &Client{
		RepoRoot:     repoRoot,
		GitCommonDir: gitCommonDir,
		GitVersion:   strings.TrimSpace(string(verOut)),
	}, nil
}

func checkMinGitVersion(versionOutput string, minMajor, minMinor int) error {
	m := gitVersionRe.FindStringSubmatch(versionOutput)
	if len(m) < 3 {
		return fmt.Errorf("unrecognized git version output %q", strings.TrimSpace(versionOutput))
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	if major < minMajor || (major == minMajor && minor < minMinor) {
		return fmt.Errorf("git >= %d.%d required, found %s", minMajor, minMinor, strings.TrimSpace(versionOutput))
	}
	return nil
}

func (c *Client) run(ctx context.Context, dir string, extraEnv []string, args ...string) ([]byte, error) {
	if dir == "" {
		dir = c.RepoRoot
	}
	return execGitRaw(ctx, dir, extraEnv, args...)
}

func execGitRaw(ctx context.Context, dir string, extraEnv []string, args ...string) ([]byte, error) {
	fullArgs := make([]string, 0, len(args)+4)
	fullArgs = append(fullArgs, "-c", "core.quotepath=false", "-c", "diff.external=")
	fullArgs = append(fullArgs, args...)

	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Dir = dir

	env := os.Environ()
	env = append(env,
		"LC_ALL=C",
		"GIT_PAGER=cat",
		"GIT_TERMINAL_PROMPT=0",
	)
	if len(extraEnv) > 0 {
		env = append(env, extraEnv...)
	}
	cmd.Env = env

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("git %s: %s: %w", strings.Join(args, " "), msg, err)
	}
	return stdout.Bytes(), nil
}

// HeadSHA returns the commit SHA that HEAD currently resolves to.
func (c *Client) HeadSHA(ctx context.Context) (string, error) {
	return c.ResolveRef(ctx, "HEAD")
}

// ResolveRef resolves a ref or revision expression to its object SHA.
func (c *Client) ResolveRef(ctx context.Context, ref string) (string, error) {
	out, err := c.run(ctx, c.RepoRoot, nil, "rev-parse", "--verify", ref)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// UpdateRef updates or creates a ref pointing to sha.
func (c *Client) UpdateRef(ctx context.Context, ref, sha string) error {
	_, err := c.run(ctx, c.RepoRoot, nil, "update-ref", ref, sha)
	return err
}

// DeleteRef removes a ref if present.
func (c *Client) DeleteRef(ctx context.Context, ref string) error {
	_, err := c.run(ctx, c.RepoRoot, nil, "update-ref", "-d", ref)
	return err
}

// ListRefs returns all refs matching prefix mapped to their target SHA.
func (c *Client) ListRefs(ctx context.Context, prefix string) (map[string]string, error) {
	out, err := c.run(ctx, c.RepoRoot, nil, "for-each-ref", "--format=%(refname)%00%(objectname)", prefix)
	if err != nil {
		return nil, err
	}
	refs := make(map[string]string)
	for _, line := range strings.Split(strings.TrimSuffix(string(out), "\n"), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\x00", 2)
		if len(parts) == 2 {
			refs[parts[0]] = parts[1]
		}
	}
	return refs, nil
}

// InitBaseRef records the current HEAD as refs/hgerrit/<changeID>/base.
func (c *Client) InitBaseRef(ctx context.Context, changeID string) (refName string, sha string, err error) {
	if strings.TrimSpace(changeID) == "" {
		return "", "", errors.New("changeID must not be empty")
	}
	sha, err = c.HeadSHA(ctx)
	if err != nil {
		return "", "", fmt.Errorf("resolve HEAD for base ref: %w", err)
	}
	refName = BaseRef(changeID)
	if err := c.UpdateRef(ctx, refName, sha); err != nil {
		return "", "", err
	}
	return refName, sha, nil
}

// BaseRef returns the git ref name for a change's baseline commit.
func BaseRef(changeID string) string {
	return fmt.Sprintf("refs/hgerrit/%s/base", changeID)
}

// PatchsetRef returns the git ref name for a specific patchset of a change.
func PatchsetRef(changeID string, psNum int) string {
	return fmt.Sprintf("refs/hgerrit/%s/ps%d", changeID, psNum)
}

// TreeSHA returns the tree object SHA of a commit-ish ref.
func (c *Client) TreeSHA(ctx context.Context, ref string) (string, error) {
	out, err := c.run(ctx, c.RepoRoot, nil, "rev-parse", "--verify", ref+"^{tree}")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}
