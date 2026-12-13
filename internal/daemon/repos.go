package daemon

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// RepoEntry records a known repository visited via the daemon.
type RepoEntry struct {
	RepoID       string    `json:"repo_id"`
	RepoRoot     string    `json:"repo_root"`
	GitCommonDir string    `json:"git_common_dir"`
	LastAccessed time.Time `json:"last_accessed"`
}

// RepoRegistry persists visited repository paths under ~/.config/hgerrit/repos.json.
type RepoRegistry struct {
	path string
	mu   sync.Mutex
}

// NewRepoRegistry constructs a RepoRegistry backed by path.
func NewRepoRegistry(path string) *RepoRegistry {
	if path == "" {
		path = DefaultReposPath()
	}
	return &RepoRegistry{path: path}
}

// Path returns the underlying repos.json path.
func (r *RepoRegistry) Path() string {
	return r.path
}

// Touch records or refreshes a repository entry in repos.json.
func (r *RepoRegistry) Touch(repoRoot, gitCommonDir string) (RepoEntry, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	entries, err := r.loadLocked()
	if err != nil {
		return RepoEntry{}, err
	}

	id := CanonicalRepoID(gitCommonDir)
	now := time.Now().UTC()
	entry := RepoEntry{
		RepoID:       id,
		RepoRoot:     repoRoot,
		GitCommonDir: gitCommonDir,
		LastAccessed: now,
	}

	replaced := false
	for i := range entries {
		if entries[i].GitCommonDir == gitCommonDir {
			entries[i] = entry
			replaced = true
			break
		}
	}
	if !replaced {
		entries = append(entries, entry)
	}
	if err := r.saveLocked(entries); err != nil {
		return RepoEntry{}, err
	}
	return entry, nil
}

// ListAndPrune returns valid repositories and removes entries whose directories no longer exist.
func (r *RepoRegistry) ListAndPrune() ([]RepoEntry, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	entries, err := r.loadLocked()
	if err != nil {
		return nil, err
	}

	valid := make([]RepoEntry, 0, len(entries))
	pruned := false
	for _, e := range entries {
		if info, statErr := os.Stat(e.GitCommonDir); statErr == nil && info.IsDir() {
			valid = append(valid, e)
		} else {
			pruned = true
		}
	}
	if pruned {
		if err := r.saveLocked(valid); err != nil {
			return nil, err
		}
	}
	return valid, nil
}

// ComputeDisplayNames computes short repository names, disambiguating duplicate basenames.
func ComputeDisplayNames(entries []RepoEntry) map[string]string {
	byBase := make(map[string][]RepoEntry)
	for _, e := range entries {
		base := filepath.Base(e.RepoRoot)
		byBase[base] = append(byBase[base], e)
	}

	out := make(map[string]string, len(entries))
	byDisambig := make(map[string]int)
	for base, group := range byBase {
		if len(group) == 1 {
			out[group[0].RepoID] = base
			continue
		}
		for _, e := range group {
			parent := filepath.Base(filepath.Dir(e.RepoRoot))
			name := base
			if parent != "" && parent != "." && parent != string(filepath.Separator) {
				name = filepath.Join(parent, base)
			}
			out[e.RepoID] = name
			byDisambig[name]++
		}
	}

	for _, e := range entries {
		if byDisambig[out[e.RepoID]] > 1 {
			out[e.RepoID] = out[e.RepoID] + "#" + e.RepoID[:6]
		}
	}
	return out
}

func (r *RepoRegistry) loadLocked() ([]RepoEntry, error) {
	data, err := os.ReadFile(r.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if len(data) == 0 {
		return nil, nil
	}
	var entries []RepoEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, err
	}
	return entries, nil
}

func (r *RepoRegistry) saveLocked(entries []RepoEntry) error {
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].RepoID < entries[j].RepoID
	})
	dir := filepath.Dir(r.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "repos-*.json.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, r.path)
}
