package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestLoadPrecedenceAndDefaults(t *testing.T) {
	repoRoot := t.TempDir()
	gitCommon := filepath.Join(repoRoot, ".git")
	if err := os.MkdirAll(filepath.Join(gitCommon, "hgerrit"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Neither file exists -> defaults
	cfg, err := Load(repoRoot, gitCommon)
	if err != nil {
		t.Fatalf("Load defaults failed: %v", err)
	}
	if cfg.Quorum != DefaultQuorum || cfg.MaxRounds != DefaultMaxRounds || cfg.ReviewerMutualVisibility {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}

	// 2. Repo root .hgerrit.yaml
	rootYAML := `
quorum: 3
max_rounds: 5
reviewer_mutual_visibility: true
diff_exclude:
  - "go.sum"
verified:
  - "go test ./..."
reviewers:
  - actor: "kimi-k3.1"
    driver: "exec"
    cmd: ["pi", "--cwd", "{{.Worktree}}", "--change", "{{.ChangeID}}", "--ps", "{{.Patchset}}"]
  - actor: "qwen4-max"
    driver: "subagent"
hooks:
  on_needs_human: ["hgerrit", "ui", "--change", "{{.ChangeID}}"]
`
	if err := os.WriteFile(filepath.Join(repoRoot, ".hgerrit.yaml"), []byte(rootYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(repoRoot, gitCommon)
	if err != nil {
		t.Fatalf("Load root config failed: %v", err)
	}
	if cfg.Quorum != 3 || cfg.MaxRounds != 5 || !cfg.ReviewerMutualVisibility {
		t.Fatalf("unexpected root config: %+v", cfg)
	}
	if len(cfg.Reviewers) != 2 || cfg.Reviewers[0].TimeoutSec != DefaultReviewerTimeoutSec {
		t.Fatalf("unexpected reviewers: %+v", cfg.Reviewers)
	}

	// 3. .git/hgerrit/config.yaml overrides .hgerrit.yaml
	gitYAML := `
quorum: 1
reviewers:
  - actor: "glm-5.4"
    driver: "subagent"
`
	if err := os.WriteFile(filepath.Join(gitCommon, "hgerrit", "config.yaml"), []byte(gitYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(repoRoot, gitCommon)
	if err != nil {
		t.Fatalf("Load git common config failed: %v", err)
	}
	if cfg.Quorum != 1 || cfg.MaxRounds != DefaultMaxRounds || len(cfg.Reviewers) != 1 || cfg.Reviewers[0].Actor != "glm-5.4" {
		t.Fatalf("expected git config override, got: %+v", cfg)
	}
}

func TestParseValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		want string
	}{
		{
			name: "zero quorum",
			yaml: "quorum: 0\n",
			want: "quorum must be >= 1",
		},
		{
			name: "negative max_rounds",
			yaml: "max_rounds: -1\n",
			want: "max_rounds must be >= 1",
		},
		{
			name: "empty actor",
			yaml: "reviewers:\n  - actor: \" \"\n    driver: subagent\n",
			want: "actor must not be empty",
		},
		{
			name: "duplicate actor",
			yaml: "reviewers:\n  - actor: a\n    driver: subagent\n  - actor: a\n    driver: subagent\n",
			want: "duplicate actor",
		},
		{
			name: "invalid driver",
			yaml: "reviewers:\n  - actor: a\n    driver: unknown\n",
			want: "unsupported driver",
		},
		{
			name: "exec missing cmd",
			yaml: "reviewers:\n  - actor: a\n    driver: exec\n",
			want: "requires non-empty cmd",
		},
		{
			name: "negative timeout",
			yaml: "reviewers:\n  - actor: a\n    driver: subagent\n    timeout_sec: -5\n",
			want: "timeout_sec must be >= 0",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestRenderArgs(t *testing.T) {
	args := []string{
		"pi",
		"--cwd", "{{.Worktree}}",
		"--prompt", "Review {{.ChangeID}} ps{{.Patchset}}",
	}
	got, err := RenderArgs(args, TemplateData{
		Worktree: "/tmp/wt/ps2",
		ChangeID: "chg-123",
		Patchset: 2,
	})
	if err != nil {
		t.Fatalf("RenderArgs failed: %v", err)
	}
	want := []string{"pi", "--cwd", "/tmp/wt/ps2", "--prompt", "Review chg-123 ps2"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	if _, err := RenderArgs([]string{"{{.Unknown}}"}, TemplateData{}); err == nil {
		t.Fatal("expected error for unknown template field")
	}
}
