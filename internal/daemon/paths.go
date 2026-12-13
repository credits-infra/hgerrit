package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/endcredits/hgerrit/internal/gitx"
)

// DefaultSocketPath returns the user-level UDS socket path.
func DefaultSocketPath() string {
	if s := os.Getenv("HGERRIT_SOCKET"); s != "" {
		return s
	}
	if runtime.GOOS == "darwin" {
		home, err := os.UserHomeDir()
		if err == nil && home != "" {
			return filepath.Join(home, "Library", "Caches", "hgerrit", "daemon.sock")
		}
	}
	if xdg := os.Getenv("XDG_RUNTIME_DIR"); xdg != "" {
		return filepath.Join(xdg, "hgerrit.sock")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("hgerrit-%d", os.Getuid()), "daemon.sock")
}

// DefaultConfigDir returns the user-level configuration directory (~/.config/hgerrit).
func DefaultConfigDir() string {
	if d := os.Getenv("HGERRIT_CONFIG_DIR"); d != "" {
		return d
	}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "hgerrit")
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(os.TempDir(), fmt.Sprintf("hgerrit-cfg-%d", os.Getuid()))
	}
	return filepath.Join(home, ".config", "hgerrit")
}

// DefaultTokenPath returns the default ui.token path.
func DefaultTokenPath() string {
	return filepath.Join(DefaultConfigDir(), "ui.token")
}

// DefaultReposPath returns the default repos.json path.
func DefaultReposPath() string {
	return filepath.Join(DefaultConfigDir(), "repos.json")
}

// CanonicalRepoID derives a deterministic short identifier from gitCommonDir.
func CanonicalRepoID(gitCommonDir string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(gitCommonDir)))
	return hex.EncodeToString(sum[:6])
}

// ResolveRepo normalizes cwd (including subdirectories and readonly worktrees)
// into the main repository root and canonical gitCommonDir.
func ResolveRepo(cwd string) (repoRoot, gitCommonDir string, err error) {
	if cwd == "" {
		cwd = "."
	}
	client, err := gitx.Open(cwd)
	if err != nil {
		return "", "", err
	}

	gitCommonDir = canonicalPath(client.GitCommonDir)
	repoRoot = canonicalPath(client.RepoRoot)
	if filepath.Base(gitCommonDir) == ".git" {
		repoRoot = filepath.Dir(gitCommonDir)
	}
	return repoRoot, gitCommonDir, nil
}

func canonicalPath(p string) string {
	abs, err := filepath.Abs(p)
	if err == nil {
		p = abs
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(p)
}
