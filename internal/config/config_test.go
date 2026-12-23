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
	if len(cfg.Reviewers) != 2 || cfg.Reviewers[0].TimeoutSec != DefaultReviewerTimeoutSec || cfg.Reviewers[0].MaxTimeoutSec != DefaultReviewerMaxTimeoutSec {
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
			name: "actor with slash",
			yaml: "reviewers:\n  - actor: foo/bar\n    driver: subagent\n",
			want: "invalid character",
		},
		{
			name: "actor with spaces",
			yaml: "reviewers:\n  - actor: \"pi deepseek\"\n    driver: subagent\n",
			want: "invalid character",
		},
		{
			name: "actor dotdot",
			yaml: "reviewers:\n  - actor: a..b\n    driver: subagent\n",
			want: "must not contain",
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
		{
			name: "negative max_timeout",
			yaml: "reviewers:\n  - actor: a\n    driver: subagent\n    max_timeout_sec: -1\n",
			want: "max_timeout_sec must be >= 0",
		},
		{
			name: "max_timeout below timeout",
			yaml: "reviewers:\n  - actor: a\n    driver: subagent\n    timeout_sec: 400\n    max_timeout_sec: 200\n",
			want: "max_timeout_sec (200) must be >= timeout_sec (400)",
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
		"--prompt", "Review {{.ChangeID}} ps{{.Patchset}} actor={{.Actor}} url={{.MCPURL}}",
	}
	got, err := RenderArgs(args, TemplateData{
		Worktree: "/tmp/wt/ps2",
		ChangeID: "chg-123",
		Patchset: 2,
		Actor:    "pi-deepseek",
		MCPURL:   "http://127.0.0.1:18080/mcp/reviewer/pi-deepseek",
	})
	if err != nil {
		t.Fatalf("RenderArgs failed: %v", err)
	}
	want := []string{"pi", "--cwd", "/tmp/wt/ps2", "--prompt", "Review chg-123 ps2 actor=pi-deepseek url=http://127.0.0.1:18080/mcp/reviewer/pi-deepseek"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	if _, err := RenderArgs([]string{"{{.Unknown}}"}, TemplateData{}); err == nil {
		t.Fatal("expected error for unknown template field")
	}

	if err := ValidateActor("pi-deepseek_v4.1"); err != nil {
		t.Fatalf("expected valid actor, got %v", err)
	}
	for _, bad := range []string{"", ".", "..", "a..b", "a/b", "a b", " pi", "pi ", "pi\n", "a?b=1"} {
		if err := ValidateActor(bad); err == nil {
			t.Fatalf("expected ValidateActor(%q) to fail", bad)
		}
	}
}

func TestConfigHasReviewerAndActors(t *testing.T) {
	var nilCfg *Config
	if nilCfg.HasReviewer("r1") {
		t.Fatal("expected nil config HasReviewer to be false")
	}
	if actors := nilCfg.ReviewerActors(); actors != nil {
		t.Fatalf("expected nil config ReviewerActors to be nil, got %v", actors)
	}

	emptyCfg := Default()
	if emptyCfg.HasReviewer("") || emptyCfg.HasReviewer("r1") {
		t.Fatal("expected empty config HasReviewer to be false")
	}
	if actors := emptyCfg.ReviewerActors(); actors != nil {
		t.Fatalf("expected empty config ReviewerActors to be nil, got %v", actors)
	}

	cfg := &Config{
		Quorum:    2,
		MaxRounds: 3,
		Reviewers: []ReviewerConfig{
			{Actor: "pi-deepseek4-1", Driver: DriverExec, Cmd: []string{"pi"}},
			{Actor: "pi-glm5-3", Driver: DriverSubagent},
		},
	}
	if !cfg.HasReviewer("pi-deepseek4-1") || !cfg.HasReviewer("pi-glm5-3") {
		t.Fatal("expected configured actors to match")
	}
	for _, missing := range []string{"", "unknown", " pi-deepseek4-1", "pi-deepseek4-1 "} {
		if cfg.HasReviewer(missing) {
			t.Fatalf("expected HasReviewer(%q) to be false", missing)
		}
	}
	wantActors := []string{"pi-deepseek4-1", "pi-glm5-3"}
	if got := cfg.ReviewerActors(); !reflect.DeepEqual(got, wantActors) {
		t.Fatalf("ReviewerActors() = %v, want %v", got, wantActors)
	}
}

func TestLoadWithFingerprintAndPrecedence(t *testing.T) {
	repoRoot := t.TempDir()
	gitCommon := filepath.Join(repoRoot, ".git")
	if err := os.MkdirAll(filepath.Join(gitCommon, "hgerrit"), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg0, fp0, err := LoadWithFingerprint(repoRoot, gitCommon)
	if err != nil {
		t.Fatalf("default LoadWithFingerprint failed: %v", err)
	}
	if fp0 != "default" || cfg0.Quorum != DefaultQuorum {
		t.Fatalf("unexpected default load: fp=%q cfg=%+v", fp0, cfg0)
	}

	rootPath := filepath.Join(repoRoot, ".hgerrit.yaml")
	if err := os.WriteFile(rootPath, []byte("quorum: 2\nreviewers:\n  - actor: r1\n    driver: subagent\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg1, fp1, err := LoadWithFingerprint(repoRoot, gitCommon)
	if err != nil {
		t.Fatalf("root LoadWithFingerprint failed: %v", err)
	}
	if fp1 == fp0 || !cfg1.HasReviewer("r1") {
		t.Fatalf("unexpected root load: fp=%q cfg=%+v", fp1, cfg1)
	}

	// Same byte length edit (r1 -> r2) must yield a distinct fingerprint.
	if err := os.WriteFile(rootPath, []byte("quorum: 2\nreviewers:\n  - actor: r2\n    driver: subagent\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg2, fp2, err := LoadWithFingerprint(repoRoot, gitCommon)
	if err != nil {
		t.Fatalf("modified root LoadWithFingerprint failed: %v", err)
	}
	if fp2 == fp1 || !cfg2.HasReviewer("r2") || cfg2.HasReviewer("r1") {
		t.Fatalf("expected fingerprint change on same-length edit: fp1=%q fp2=%q cfg=%+v", fp1, fp2, cfg2)
	}

	// Higher precedence file with identical contents must still change fingerprint due to path component.
	gitPath := filepath.Join(gitCommon, "hgerrit", "config.yaml")
	if err := os.WriteFile(gitPath, []byte("quorum: 2\nreviewers:\n  - actor: r2\n    driver: subagent\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, fp3, err := LoadWithFingerprint(repoRoot, gitCommon)
	if err != nil {
		t.Fatalf("git override LoadWithFingerprint failed: %v", err)
	}
	if fp3 == fp2 {
		t.Fatalf("expected different fingerprint when precedence path switches: fp2=%q fp3=%q", fp2, fp3)
	}

	// Removing both returns to "default".
	_ = os.Remove(gitPath)
	_ = os.Remove(rootPath)
	cfg4, fp4, err := LoadWithFingerprint(repoRoot, gitCommon)
	if err != nil {
		t.Fatalf("removed LoadWithFingerprint failed: %v", err)
	}
	if cfg4.Quorum != DefaultQuorum || fp4 != "default" {
		t.Fatalf("expected default after removing config files: fp=%q cfg=%+v", fp4, cfg4)
	}
}

func TestMaxTimeoutSecScalingWhenTimeoutExceedsDefault(t *testing.T) {
	cfg, err := Parse([]byte("reviewers:\n  - actor: slow\n    driver: subagent\n    timeout_sec: 2400\n"))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if cfg.Reviewers[0].MaxTimeoutSec != 2400 {
		t.Fatalf("expected MaxTimeoutSec raised to 2400, got %d", cfg.Reviewers[0].MaxTimeoutSec)
	}
}
