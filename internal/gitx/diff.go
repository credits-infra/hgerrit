package gitx

import (
	"bytes"
	"context"
	"strconv"
	"strings"
)

// FileStat represents per-file line addition/deletion statistics.
type FileStat struct {
	Path    string `json:"path"`
	Added   int    `json:"added"`
	Deleted int    `json:"deleted"`
	Binary  bool   `json:"binary,omitempty"`
}

// DiffStat returns file change statistics between fromRef and toRef, applying excludes.
func (c *Client) DiffStat(ctx context.Context, fromRef, toRef string, excludes []string) ([]FileStat, error) {
	args := []string{"diff", "--numstat", "-z", "--no-ext-diff", fromRef, toRef}
	args = append(args, excludePathspecs(".", excludes)...)

	out, err := c.run(ctx, c.RepoRoot, nil, args...)
	if err != nil {
		return nil, err
	}
	return parseNumstatZ(out), nil
}

// FileDiff returns unified diff output for a single file between fromRef and toRef.
func (c *Client) FileDiff(ctx context.Context, fromRef, toRef, filePath string, excludes []string) (string, error) {
	args := []string{"diff", "--no-ext-diff", fromRef, toRef}
	args = append(args, excludePathspecs(filePath, excludes)...)

	out, err := c.run(ctx, c.RepoRoot, nil, args...)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// FullDiff returns the full unified diff between fromRef and toRef, applying excludes.
func (c *Client) FullDiff(ctx context.Context, fromRef, toRef string, excludes []string) (string, error) {
	args := []string{"diff", "--no-ext-diff", fromRef, toRef}
	args = append(args, excludePathspecs(".", excludes)...)

	out, err := c.run(ctx, c.RepoRoot, nil, args...)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func excludePathspecs(positive string, excludes []string) []string {
	var specs []string
	for _, pat := range excludes {
		pat = strings.TrimSpace(pat)
		if pat == "" {
			continue
		}
		specs = append(specs, ":(exclude)"+pat)
	}
	if len(specs) == 0 && (positive == "" || positive == ".") {
		return nil
	}
	args := []string{"--"}
	if positive != "" {
		args = append(args, positive)
	}
	args = append(args, specs...)
	return args
}

func parseNumstatZ(data []byte) []FileStat {
	if len(data) == 0 {
		return nil
	}
	tokens := bytes.Split(data, []byte{0})
	var stats []FileStat
	for i := 0; i < len(tokens); i++ {
		tok := string(tokens[i])
		if tok == "" {
			continue
		}
		fields := strings.SplitN(tok, "\t", 3)
		if len(fields) != 3 {
			continue
		}
		st := FileStat{Path: fields[2]}
		if fields[0] == "-" || fields[1] == "-" {
			st.Binary = true
		} else {
			st.Added, _ = strconv.Atoi(fields[0])
			st.Deleted, _ = strconv.Atoi(fields[1])
		}
		// In git diff --numstat -z, renames leave fields[2] empty followed by old\0new\0.
		if st.Path == "" && i+2 < len(tokens) {
			st.Path = string(tokens[i+2])
			i += 2
		}
		stats = append(stats, st)
	}
	return stats
}
