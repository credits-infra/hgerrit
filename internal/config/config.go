package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/template"

	"gopkg.in/yaml.v3"
)

const (
	DefaultQuorum                = 2
	DefaultMaxRounds             = 3
	DefaultReviewerTimeoutSec    = 300
	DefaultReviewerMaxTimeoutSec = 1800

	DriverExec     = "exec"
	DriverSubagent = "subagent"
)

// Config defines repository-level hgerrit configuration.
type Config struct {
	Quorum                   int              `yaml:"quorum"`
	MaxRounds                int              `yaml:"max_rounds"`
	ReviewerMutualVisibility bool             `yaml:"reviewer_mutual_visibility"`
	DiffExclude              []string         `yaml:"diff_exclude"`
	Verified                 []string         `yaml:"verified"`
	Reviewers                []ReviewerConfig `yaml:"reviewers"`
	Hooks                    HooksConfig      `yaml:"hooks"`
}

// ReviewerConfig configures a single heterogeneous reviewer actor.
type ReviewerConfig struct {
	Actor         string   `yaml:"actor"`
	Driver        string   `yaml:"driver"`
	Cmd           []string `yaml:"cmd"`
	TimeoutSec    int      `yaml:"timeout_sec"`
	MaxTimeoutSec int      `yaml:"max_timeout_sec"`
}

// HooksConfig configures external hook commands executed on state transitions.
type HooksConfig struct {
	OnTriageReady []string `yaml:"on_triage_ready"`
	OnNeedsHuman  []string `yaml:"on_needs_human"`
}

// TemplateData provides substitution variables for reviewer commands and hooks.
type TemplateData struct {
	Worktree string
	ChangeID string
	Patchset int
	Actor    string
	MCPURL   string
}

// Default returns a Config populated with V1 defaults.
func Default() *Config {
	return &Config{
		Quorum:                   DefaultQuorum,
		MaxRounds:                DefaultMaxRounds,
		ReviewerMutualVisibility: false,
	}
}

// ReadEffective finds and reads the highest-precedence existing config file:
// 1. <gitCommonDir>/hgerrit/config.yaml
// 2. <repoRoot>/.hgerrit.yaml
func ReadEffective(repoRoot, gitCommonDir string) (path string, data []byte, exists bool, err error) {
	candidates := make([]string, 0, 2)
	if gitCommonDir != "" {
		candidates = append(candidates, filepath.Join(gitCommonDir, "hgerrit", "config.yaml"))
	}
	if repoRoot != "" {
		candidates = append(candidates, filepath.Join(repoRoot, ".hgerrit.yaml"))
	}

	for _, candidate := range candidates {
		raw, readErr := os.ReadFile(candidate)
		if readErr != nil {
			if errors.Is(readErr, os.ErrNotExist) {
				continue
			}
			return "", nil, false, fmt.Errorf("read config %s: %w", candidate, readErr)
		}
		return candidate, raw, true, nil
	}
	return "", nil, false, nil
}

// Fingerprint computes a content and precedence fingerprint for an effective config state.
func Fingerprint(path string, data []byte, exists bool) string {
	if !exists {
		return "default"
	}
	sum := sha256.Sum256(data)
	return path + "\x00" + hex.EncodeToString(sum[:])
}

// LoadWithFingerprint reads configuration by precedence and returns its fingerprint.
func LoadWithFingerprint(repoRoot, gitCommonDir string) (*Config, string, error) {
	path, data, exists, err := ReadEffective(repoRoot, gitCommonDir)
	if err != nil {
		return nil, "", err
	}
	fp := Fingerprint(path, data, exists)
	if !exists {
		return Default(), fp, nil
	}
	cfg, err := Parse(data)
	if err != nil {
		return nil, "", fmt.Errorf("parse config %s: %w", path, err)
	}
	return cfg, fp, nil
}

// Load reads configuration by precedence:
// 1. <gitCommonDir>/hgerrit/config.yaml
// 2. <repoRoot>/.hgerrit.yaml
// 3. Built-in defaults
func Load(repoRoot, gitCommonDir string) (*Config, error) {
	cfg, _, err := LoadWithFingerprint(repoRoot, gitCommonDir)
	return cfg, err
}

// Parse decodes YAML bytes into a validated Config with defaults applied.
func Parse(data []byte) (*Config, error) {
	cfg := Default()
	if len(bytes.TrimSpace(data)) == 0 {
		return cfg, nil
	}
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// ValidateActor checks that an actor name is non-empty and safe for URL paths and log filenames.
func ValidateActor(actor string) error {
	if actor == "" {
		return errors.New("actor must not be empty")
	}
	if actor == "." || actor == ".." || strings.Contains(actor, "..") {
		return fmt.Errorf("actor %q must not contain '.' or '..' segments", actor)
	}
	for i := 0; i < len(actor); i++ {
		c := actor[i]
		isValid := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '.' || c == '_' || c == '-'
		if !isValid {
			return fmt.Errorf("actor %q contains invalid character %q (allowed: A-Z, a-z, 0-9, '.', '_', '-')", actor, c)
		}
	}
	return nil
}

// HasReviewer reports whether actor matches a configured reviewer exactly.
func (c *Config) HasReviewer(actor string) bool {
	if c == nil || actor == "" {
		return false
	}
	for _, r := range c.Reviewers {
		if r.Actor == actor {
			return true
		}
	}
	return false
}

// ReviewerActors returns configured reviewer actor names in declaration order.
func (c *Config) ReviewerActors() []string {
	if c == nil || len(c.Reviewers) == 0 {
		return nil
	}
	out := make([]string, 0, len(c.Reviewers))
	for _, r := range c.Reviewers {
		if r.Actor != "" {
			out = append(out, r.Actor)
		}
	}
	return out
}

// Validate checks configuration invariants and applies per-reviewer defaults.
func (c *Config) Validate() error {
	if c.Quorum < 1 {
		return fmt.Errorf("quorum must be >= 1, got %d", c.Quorum)
	}
	if c.MaxRounds < 1 {
		return fmt.Errorf("max_rounds must be >= 1, got %d", c.MaxRounds)
	}

	seenActors := make(map[string]struct{}, len(c.Reviewers))
	for i := range c.Reviewers {
		r := &c.Reviewers[i]
		r.Actor = strings.TrimSpace(r.Actor)
		if err := ValidateActor(r.Actor); err != nil {
			return fmt.Errorf("reviewers[%d]: %w", i, err)
		}
		if _, exists := seenActors[r.Actor]; exists {
			return fmt.Errorf("reviewers[%d]: duplicate actor %q", i, r.Actor)
		}
		seenActors[r.Actor] = struct{}{}

		switch r.Driver {
		case DriverExec:
			if len(r.Cmd) == 0 {
				return fmt.Errorf("reviewers[%d] (%s): exec driver requires non-empty cmd", i, r.Actor)
			}
		case DriverSubagent:
		default:
			return fmt.Errorf("reviewers[%d] (%s): unsupported driver %q", i, r.Actor, r.Driver)
		}

		if r.TimeoutSec == 0 {
			r.TimeoutSec = DefaultReviewerTimeoutSec
		} else if r.TimeoutSec < 0 {
			return fmt.Errorf("reviewers[%d] (%s): timeout_sec must be >= 0, got %d", i, r.Actor, r.TimeoutSec)
		}

		if r.MaxTimeoutSec < 0 {
			return fmt.Errorf("reviewers[%d] (%s): max_timeout_sec must be >= 0, got %d", i, r.Actor, r.MaxTimeoutSec)
		}
		if r.MaxTimeoutSec == 0 {
			r.MaxTimeoutSec = DefaultReviewerMaxTimeoutSec
			if r.TimeoutSec > r.MaxTimeoutSec {
				r.MaxTimeoutSec = r.TimeoutSec
			}
		} else if r.MaxTimeoutSec < r.TimeoutSec {
			return fmt.Errorf("reviewers[%d] (%s): max_timeout_sec (%d) must be >= timeout_sec (%d)", i, r.Actor, r.MaxTimeoutSec, r.TimeoutSec)
		}
	}

	return nil
}

// RenderArgs renders Go text/template placeholders across a command argument slice.
func RenderArgs(args []string, data TemplateData) ([]string, error) {
	if len(args) == 0 {
		return nil, nil
	}
	out := make([]string, len(args))
	for i, arg := range args {
		tmpl, err := template.New("arg").Option("missingkey=error").Parse(arg)
		if err != nil {
			return nil, fmt.Errorf("parse arg template %q: %w", arg, err)
		}
		var buf bytes.Buffer
		if err := tmpl.Execute(&buf, data); err != nil {
			return nil, fmt.Errorf("render arg template %q: %w", arg, err)
		}
		out[i] = buf.String()
	}
	return out, nil
}
