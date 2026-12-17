package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/endcredits/hgerrit/internal/actions"
	"github.com/endcredits/hgerrit/internal/config"
	"github.com/endcredits/hgerrit/internal/core"
	"github.com/endcredits/hgerrit/internal/runner"
	"github.com/endcredits/hgerrit/internal/store"
)

const DefaultIdleTimeout = 10 * time.Minute

// GlobalEvent pairs a repository identifier with a change event for global SSE subscribers.
type GlobalEvent struct {
	RepoID   string       `json:"repo_id"`
	RepoName string       `json:"repo_name"`
	Event    runner.Event `json:"event"`
}

// Hub fans out events from all mounted RepoEngines to global SSE clients.
type Hub struct {
	mu   sync.RWMutex
	subs map[chan GlobalEvent]struct{}
}

// NewHub constructs a global event Hub.
func NewHub() *Hub {
	return &Hub{
		subs: make(map[chan GlobalEvent]struct{}),
	}
}

// Subscribe registers a global event listener.
func (h *Hub) Subscribe() (<-chan GlobalEvent, func()) {
	ch := make(chan GlobalEvent, 256)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()

	var once sync.Once
	return ch, func() {
		once.Do(func() {
			h.mu.Lock()
			delete(h.subs, ch)
			close(ch)
			h.mu.Unlock()
		})
	}
}

// Publish broadcasts a GlobalEvent without blocking slow subscribers.
func (h *Hub) Publish(ev GlobalEvent) {
	if h == nil {
		return
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	for ch := range h.subs {
		select {
		case ch <- ev:
		default:
		}
	}
}

// SubscriberCount returns the count of active global SSE listeners.
func (h *Hub) SubscriberCount() int {
	if h == nil {
		return 0
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.subs)
}

// RepoEngine wraps a single repository's core.Engine and actions.Registry
// with single-writer serialization and idle tracking.
type RepoEngine struct {
	RepoID       string
	RepoName     string
	RepoRoot     string
	GitCommonDir string
	Engine       *core.Engine
	Registry     *actions.Registry

	writeMu   sync.Mutex
	activeOps atomic.Int64
	lastUsed  atomic.Int64
}

func (re *RepoEngine) touch() {
	re.lastUsed.Store(time.Now().UnixNano())
}

// Acquire pins the RepoEngine against idle eviction and refreshes its idle timestamp.
func (re *RepoEngine) Acquire() {
	re.activeOps.Add(1)
	re.touch()
}

// Release unpins the RepoEngine and refreshes its idle timestamp.
func (re *RepoEngine) Release() {
	re.touch()
	re.activeOps.Add(-1)
}

func (re *RepoEngine) reloadConfig(ctx context.Context) error {
	if !re.Engine.NeedsConfigReload() {
		return nil
	}

	re.writeMu.Lock()
	defer re.writeMu.Unlock()

	changed, err := re.Engine.ReloadConfig()
	if err != nil {
		return err
	}
	if !changed && !re.Engine.PendingConfigReeval() {
		return nil
	}

	reevalCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := re.Engine.ReevaluateInReviewChanges(reevalCtx); err != nil {
		return nil
	}
	re.Engine.ClearConfigReevalPending()
	return nil
}

// InvokeJSON executes an action against this repository, serializing mutating actions.
func (re *RepoEngine) InvokeJSON(ctx context.Context, inv actions.Invocation, actionName string, raw json.RawMessage) (any, error) {
	re.Acquire()
	defer re.Release()

	if isWriteAction(actionName) {
		re.writeMu.Lock()
		defer re.writeMu.Unlock()
	}
	return re.Registry.InvokeJSON(ctx, inv, actionName, raw)
}

// HumanOverride serializes a Web/CLI HumanOverride under the single-writer lock.
func (re *RepoEngine) HumanOverride(ctx context.Context, actor, changeID string, score int, description string) (store.Change, error) {
	re.Acquire()
	defer re.Release()
	re.writeMu.Lock()
	defer re.writeMu.Unlock()
	return re.Engine.HumanOverride(ctx, actor, changeID, score, description)
}

// SkipReviewer serializes SkipReviewer under the single-writer lock.
func (re *RepoEngine) SkipReviewer(ctx context.Context, actor, changeID, targetActor string) (store.Change, error) {
	re.Acquire()
	defer re.Release()
	re.writeMu.Lock()
	defer re.writeMu.Unlock()
	return re.Engine.SkipReviewer(ctx, actor, changeID, targetActor)
}

func isWriteAction(name string) bool {
	switch name {
	case "list_changes", "get_change", "get_todo_fix", "get_inbox",
		"get_file_diff", "get_triage_inbox", "wait_for_triage", "export_md":
		return false
	default:
		return true
	}
}

// AggregatedChange is the flattened multi-repo row displayed in the Gerrit Changes UI.
type AggregatedChange struct {
	RepoID        string   `json:"repo_id"`
	RepoName      string   `json:"repo_name"`
	ChangeID      string   `json:"change_id"`
	Title         string   `json:"title"`
	State         string   `json:"state"`
	Round         int      `json:"round"`
	CurrentPS     int      `json:"current_ps"`
	VerifiedScore int      `json:"verified_score"`
	CRSummary     string   `json:"cr_summary"`
	CRMinScore    int      `json:"cr_min_score"`
	VotesReceived int      `json:"votes_received"`
	Quorum        int      `json:"quorum"`
	Actors        []string `json:"actors,omitempty"`
	UpdatedAt     string   `json:"updated_at"`
}

// Pool lazily mounts and caches RepoEngines keyed by canonical gitCommonDir.
type Pool struct {
	mu          sync.RWMutex
	engines     map[string]*RepoEngine
	byID        map[string]*RepoEngine
	repos       *RepoRegistry
	hub         *Hub
	idleTimeout time.Duration
	mcpBaseURL  string
	closed      bool
}

// NewPool constructs a lazy RepoEngine pool.
func NewPool(reposPath string, idleTimeout time.Duration) *Pool {
	if idleTimeout <= 0 {
		idleTimeout = DefaultIdleTimeout
	}
	return &Pool{
		engines:     make(map[string]*RepoEngine),
		byID:        make(map[string]*RepoEngine),
		repos:       NewRepoRegistry(reposPath),
		hub:         NewHub(),
		idleTimeout: idleTimeout,
	}
}

// Hub returns the global cross-repo event hub.
func (p *Pool) Hub() *Hub {
	return p.hub
}

// RepoRegistry returns the persistent repos.json manager.
func (p *Pool) RepoRegistry() *RepoRegistry {
	return p.repos
}

// SetMCPBaseURL stores the daemon HTTP base URL and propagates it to all mounted engines.
func (p *Pool) SetMCPBaseURL(baseURL string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.mcpBaseURL = baseURL
	for _, re := range p.engines {
		re.Engine.SetMCPBaseURL(baseURL)
	}
}

// MountedCount returns the number of currently open RepoEngines.
func (p *Pool) MountedCount() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.engines)
}

// MountedRepoNames returns display names (or IDs) of currently mounted repositories.
func (p *Pool) MountedRepoNames() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]string, 0, len(p.engines))
	for _, re := range p.engines {
		if re.RepoName != "" {
			out = append(out, re.RepoName+" ("+re.RepoID+")")
		} else {
			out = append(out, re.RepoID)
		}
	}
	sort.Strings(out)
	return out
}

// GetOrLoad resolves dir to its canonical gitCommonDir and returns a mounted RepoEngine.
func (p *Pool) GetOrLoad(ctx context.Context, dir string) (*RepoEngine, error) {
	re, release, err := p.GetOrLoadAcquired(ctx, dir)
	if err != nil {
		return nil, err
	}
	release()
	return re, nil
}

// GetOrLoadAcquired resolves dir, mounts if needed, and returns an active-pinned RepoEngine with release func.
func (p *Pool) GetOrLoadAcquired(ctx context.Context, dir string) (*RepoEngine, func(), error) {
	repoRoot, gitCommonDir, err := ResolveRepo(dir)
	if err != nil {
		return nil, nil, err
	}

	p.mu.RLock()
	if p.closed {
		p.mu.RUnlock()
		return nil, nil, fmt.Errorf("daemon pool is closed")
	}
	if re, ok := p.engines[gitCommonDir]; ok {
		re.Acquire()
		p.mu.RUnlock()
		if err := re.reloadConfig(ctx); err != nil {
			re.Release()
			return nil, nil, err
		}
		return re, re.Release, nil
	}
	p.mu.RUnlock()

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, nil, fmt.Errorf("daemon pool is closed")
	}
	if re, ok := p.engines[gitCommonDir]; ok {
		re.Acquire()
		p.mu.Unlock()
		if err := re.reloadConfig(ctx); err != nil {
			re.Release()
			return nil, nil, err
		}
		return re, re.Release, nil
	}

	entry, err := p.repos.Touch(repoRoot, gitCommonDir)
	if err != nil {
		p.mu.Unlock()
		return nil, nil, fmt.Errorf("record repo %s: %w", repoRoot, err)
	}
	entries, err := p.repos.ListAndPrune()
	displayName := ""
	if err == nil {
		names := ComputeDisplayNames(entries)
		displayName = names[entry.RepoID]
	}

	eng, err := core.OpenEngine(repoRoot)
	if err != nil {
		p.mu.Unlock()
		return nil, nil, err
	}
	if p.mcpBaseURL != "" {
		eng.SetMCPBaseURL(p.mcpBaseURL)
	}

	re := &RepoEngine{
		RepoID:       entry.RepoID,
		RepoName:     displayName,
		RepoRoot:     repoRoot,
		GitCommonDir: gitCommonDir,
		Engine:       eng,
		Registry:     actions.NewRegistry(eng),
	}
	re.Acquire()

	eng.Broker.SetOnPublish(func(ev runner.Event) {
		p.hub.Publish(GlobalEvent{
			RepoID:   re.RepoID,
			RepoName: re.RepoName,
			Event:    ev,
		})
	})

	p.engines[gitCommonDir] = re
	p.byID[re.RepoID] = re
	p.mu.Unlock()
	return re, re.Release, nil
}

// GetByID resolves a mounted or persisted repository by RepoID.
func (p *Pool) GetByID(ctx context.Context, repoID string) (*RepoEngine, error) {
	re, release, err := p.GetByIDAcquired(ctx, repoID)
	if err != nil {
		return nil, err
	}
	release()
	return re, nil
}

// GetByIDAcquired resolves repoID and returns an active-pinned RepoEngine with release func.
func (p *Pool) GetByIDAcquired(ctx context.Context, repoID string) (*RepoEngine, func(), error) {
	p.mu.RLock()
	if re, ok := p.byID[repoID]; ok {
		re.Acquire()
		p.mu.RUnlock()
		if err := re.reloadConfig(ctx); err != nil {
			re.Release()
			return nil, nil, err
		}
		return re, re.Release, nil
	}
	p.mu.RUnlock()

	entries, err := p.repos.ListAndPrune()
	if err != nil {
		return nil, nil, err
	}
	for _, e := range entries {
		if e.RepoID == repoID {
			return p.GetOrLoadAcquired(ctx, e.RepoRoot)
		}
	}
	return nil, nil, fmt.Errorf("repository %q not found", repoID)
}

// AggregateChanges gathers changes across all known repositories, pinning NEEDS_HUMAN first
// and sorting remaining entries by updated_at descending.
func (p *Pool) AggregateChanges(ctx context.Context) ([]AggregatedChange, error) {
	entries, err := p.repos.ListAndPrune()
	if err != nil {
		return nil, err
	}
	names := ComputeDisplayNames(entries)

	var all []AggregatedChange
	for _, entry := range entries {
		repoName := names[entry.RepoID]
		rows, err := p.readRepoChanges(ctx, entry, repoName)
		if err != nil {
			continue
		}
		all = append(all, rows...)
	}

	sort.SliceStable(all, func(i, j int) bool {
		iPin := all[i].State == core.StateNeedsHuman
		jPin := all[j].State == core.StateNeedsHuman
		if iPin != jPin {
			return iPin
		}
		if all[i].UpdatedAt != all[j].UpdatedAt {
			return all[i].UpdatedAt > all[j].UpdatedAt
		}
		return all[i].ChangeID < all[j].ChangeID
	})
	return all, nil
}

func (p *Pool) readRepoChanges(ctx context.Context, entry RepoEntry, repoName string) ([]AggregatedChange, error) {
	p.mu.RLock()
	mounted := p.engines[entry.GitCommonDir]
	if mounted != nil {
		// Pin activeOps while holding p.mu.RLock (without bumping lastUsed) to prevent EvictIdle TOCTOU.
		mounted.activeOps.Add(1)
	}
	p.mu.RUnlock()

	if mounted != nil {
		defer mounted.activeOps.Add(-1)
		_ = mounted.reloadConfig(ctx)
		return summarizeRepoChanges(ctx, mounted.Engine.Store, mounted.Engine.CurrentConfig(), entry.RepoID, repoName)
	}

	// Unmounted repo: open briefly without disturbing mounted pool or idle timers.
	st, err := store.Open(entry.GitCommonDir)
	if err != nil {
		return nil, err
	}
	defer st.Close()
	cfg, err := config.Load(entry.RepoRoot, entry.GitCommonDir)
	if err != nil {
		cfg = config.Default()
	}
	return summarizeRepoChanges(ctx, st, cfg, entry.RepoID, repoName)
}

func summarizeRepoChanges(ctx context.Context, st *store.Store, cfg *config.Config, repoID, repoName string) ([]AggregatedChange, error) {
	changes, err := st.ListChanges(ctx)
	if err != nil {
		return nil, err
	}
	rows := make([]AggregatedChange, 0, len(changes))
	for _, ch := range changes {
		votes, _ := st.ListVotes(ctx, ch.ID)
		threads, _ := st.ListThreads(ctx, ch.ID)
		runs, _ := st.ListReviewerRuns(ctx, ch.ID, ch.CurrentPS)

		verifiedScore := 0
		crVotes := 0
		hasCR := false
		crMin := 0
		crMax := 0
		actorSet := make(map[string]struct{})

		for _, v := range votes {
			actorSet[v.Actor] = struct{}{}
			if v.PSNum != ch.CurrentPS {
				continue
			}
			switch v.Axis {
			case core.AxisVerified:
				verifiedScore = v.Score
			case core.AxisCodeReview:
				crVotes++
				if !hasCR || v.Score < crMin {
					crMin = v.Score
				}
				if !hasCR || v.Score > crMax {
					crMax = v.Score
				}
				hasCR = true
			}
		}
		for _, th := range threads {
			actorSet[th.Author] = struct{}{}
		}
		for _, r := range runs {
			if r.Driver != "verified" {
				actorSet[r.Actor] = struct{}{}
			}
		}

		crSummary := ""
		if hasCR {
			score := crMin
			if crMin >= 0 {
				score = crMax
			}
			if score > 0 {
				crSummary = fmt.Sprintf("+%d", score)
			} else {
				crSummary = fmt.Sprintf("%d", score)
			}
		}

		actors := make([]string, 0, len(actorSet))
		for a := range actorSet {
			actors = append(actors, a)
		}
		sort.Strings(actors)

		rows = append(rows, AggregatedChange{
			RepoID:        repoID,
			RepoName:      repoName,
			ChangeID:      ch.ID,
			Title:         ch.Title,
			State:         ch.State,
			Round:         ch.Round,
			CurrentPS:     ch.CurrentPS,
			VerifiedScore: verifiedScore,
			CRSummary:     crSummary,
			CRMinScore:    crMin,
			VotesReceived: crVotes,
			Quorum:        cfg.Quorum,
			Actors:        actors,
			UpdatedAt:     ch.UpdatedAt,
		})
	}
	return rows, nil
}

// EvictIdle unmounts and closes any RepoEngine that has been idle >= idleTimeout
// with no active operations, no active subscribers, and no RUNNING reviewer runs.
func (p *Pool) EvictIdle(ctx context.Context) []string {
	cutoff := time.Now().Add(-p.idleTimeout).UnixNano()

	type candidate struct {
		key string
		re  *RepoEngine
	}

	p.mu.RLock()
	var candidates []candidate
	for key, re := range p.engines {
		if re.activeOps.Load() > 0 || re.lastUsed.Load() > cutoff || re.Engine.Broker.SubscriberCount() > 0 {
			continue
		}
		candidates = append(candidates, candidate{key: key, re: re})
	}
	p.mu.RUnlock()

	if len(candidates) == 0 {
		return nil
	}

	var idleCandidates []candidate
	for _, c := range candidates {
		if hasRunningRuns(ctx, c.re.Engine.Store) {
			continue
		}
		idleCandidates = append(idleCandidates, c)
	}
	if len(idleCandidates) == 0 {
		return nil
	}

	p.mu.Lock()
	var victims []*RepoEngine
	var evictedIDs []string
	for _, c := range idleCandidates {
		cur, ok := p.engines[c.key]
		if !ok || cur != c.re {
			continue
		}
		if cur.activeOps.Load() > 0 || cur.lastUsed.Load() > cutoff || cur.Engine.Broker.SubscriberCount() > 0 {
			continue
		}
		delete(p.engines, c.key)
		delete(p.byID, cur.RepoID)
		victims = append(victims, cur)
		evictedIDs = append(evictedIDs, cur.RepoID)
	}
	p.mu.Unlock()

	for _, re := range victims {
		_ = re.Engine.Close()
	}
	return evictedIDs
}

func hasRunningRuns(ctx context.Context, st *store.Store) bool {
	changes, err := st.ListChanges(ctx)
	if err != nil {
		return false
	}
	for _, ch := range changes {
		runs, err := st.ListReviewerRuns(ctx, ch.ID, 0)
		if err != nil {
			continue
		}
		for _, r := range runs {
			if r.Status == "RUNNING" {
				return true
			}
		}
	}
	return false
}

// StartReaper periodically calls EvictIdle until ctx is cancelled.
func (p *Pool) StartReaper(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = time.Minute
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				p.EvictIdle(ctx)
			}
		}
	}()
}

// Close stops and closes all mounted RepoEngines.
func (p *Pool) Close() error {
	p.mu.Lock()
	p.closed = true
	all := make([]*RepoEngine, 0, len(p.engines))
	for _, re := range p.engines {
		all = append(all, re)
	}
	p.engines = make(map[string]*RepoEngine)
	p.byID = make(map[string]*RepoEngine)
	p.mu.Unlock()

	var firstErr error
	for _, re := range all {
		if err := re.Engine.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
