package core

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/endcredits/hgerrit/internal/config"
	"github.com/endcredits/hgerrit/internal/gitx"
	"github.com/endcredits/hgerrit/internal/runner"
	"github.com/endcredits/hgerrit/internal/store"
)

// Engine coordinates git snapshots, SQLite state transitions, and subprocess runs.
type Engine struct {
	Config *config.Config
	Git    *gitx.Client
	Store  *store.Store
	Broker *runner.Broker
	// Logf receives diagnostic/security log entries; defaults to log.Printf when nil.
	Logf func(format string, args ...any)

	mcpMu      sync.RWMutex
	mcpBaseURL string
	wg         sync.WaitGroup
}

func (e *Engine) logf(format string, args ...any) {
	if e != nil && e.Logf != nil {
		e.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

// SetMCPBaseURL records the daemon HTTP base URL used to render {{.MCPURL}} for exec reviewers.
func (e *Engine) SetMCPBaseURL(baseURL string) {
	e.mcpMu.Lock()
	e.mcpBaseURL = strings.TrimRight(baseURL, "/")
	e.mcpMu.Unlock()
}

// MCPBaseURL returns the configured daemon HTTP base URL, or empty when standalone.
func (e *Engine) MCPBaseURL() string {
	e.mcpMu.RLock()
	defer e.mcpMu.RUnlock()
	return e.mcpBaseURL
}

// OpenEngine opens the repository at dir and initializes config, git, store, and broker.
func OpenEngine(dir string) (*Engine, error) {
	gitClient, err := gitx.Open(dir)
	if err != nil {
		return nil, err
	}
	cfg, err := config.Load(gitClient.RepoRoot, gitClient.GitCommonDir)
	if err != nil {
		return nil, err
	}
	st, err := store.Open(gitClient.GitCommonDir)
	if err != nil {
		return nil, err
	}
	return NewEngine(cfg, gitClient, st, runner.NewBroker()), nil
}

// NewEngine constructs an Engine from explicit dependencies.
func NewEngine(cfg *config.Config, gitClient *gitx.Client, st *store.Store, broker *runner.Broker) *Engine {
	if cfg == nil {
		cfg = config.Default()
	}
	if broker == nil {
		broker = runner.NewBroker()
	}
	return &Engine{
		Config: cfg,
		Git:    gitClient,
		Store:  st,
		Broker: broker,
	}
}

// Wait blocks until all background exec reviewer goroutines complete.
func (e *Engine) Wait() {
	e.wg.Wait()
}

// Close waits for background runners and closes the SQLite store.
func (e *Engine) Close() error {
	e.wg.Wait()
	if e.Store != nil {
		return e.Store.Close()
	}
	return nil
}

func generateChangeID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return "chg-" + hex.EncodeToString(b[:])
}

// CreateChange initializes a new change anchored at current HEAD.
func (e *Engine) CreateChange(ctx context.Context, actor, title string) (store.Change, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return store.Change{}, errors.New("title must not be empty")
	}
	if strings.TrimSpace(actor) == "" {
		actor = "orchestrator"
	}

	id := generateChangeID()
	baseRef, baseSHA, err := e.Git.InitBaseRef(ctx, id)
	if err != nil {
		return store.Change{}, err
	}

	ch, err := e.Store.CreateChange(ctx, store.Change{
		ID:        id,
		Title:     title,
		State:     StateInit,
		Round:     0,
		CurrentPS: 0,
		BaseRef:   baseRef,
		BaseSHA:   baseSHA,
		CreatedBy: actor,
	})
	if err != nil {
		return store.Change{}, err
	}

	_, _ = e.Store.AddAuditLog(ctx, store.AuditLog{
		ChangeID: id,
		Actor:    actor,
		Role:     RoleOrchestrator,
		Action:   "create_change",
		Detail:   title,
	})
	return ch, nil
}

// ListChanges returns all changes in the repository.
func (e *Engine) ListChanges(ctx context.Context) ([]store.Change, error) {
	return e.Store.ListChanges(ctx)
}

// GetChangeDetail aggregates full change information for human/UI inspection.
func (e *Engine) GetChangeDetail(ctx context.Context, changeID string) (ChangeDetail, error) {
	ch, err := e.Store.GetChange(ctx, changeID)
	if err != nil {
		return ChangeDetail{}, err
	}
	patchsets, err := e.Store.ListPatchsets(ctx, changeID)
	if err != nil {
		return ChangeDetail{}, err
	}
	threads, err := e.listThreadsWithReplies(ctx, changeID)
	if err != nil {
		return ChangeDetail{}, err
	}
	votes, err := e.Store.ListVotes(ctx, changeID)
	if err != nil {
		return ChangeDetail{}, err
	}
	todos, err := e.Store.ListTodoFixes(ctx, changeID)
	if err != nil {
		return ChangeDetail{}, err
	}
	runs, err := e.Store.ListReviewerRuns(ctx, changeID, 0)
	if err != nil {
		return ChangeDetail{}, err
	}
	audits, err := e.Store.ListAuditLogs(ctx, changeID)
	if err != nil {
		return ChangeDetail{}, err
	}
	vetoLocked, _ := e.computeVetoLock(ctx, changeID, ch.CurrentPS)
	return ChangeDetail{
		Change:       ch,
		Patchsets:    patchsets,
		Threads:      threads,
		Votes:        votes,
		TodoFixes:    todos,
		ReviewerRuns: runs,
		AuditLogs:    audits,
		VetoLocked:   vetoLocked,
		MaxRounds:    e.Config.MaxRounds,
	}, nil
}

// UploadPatchset captures a lossless snapshot, runs Verified checks, and dispatches reviewers.
func (e *Engine) UploadPatchset(ctx context.Context, actor, changeID string) (UploadPatchsetResult, error) {
	ch, err := e.Store.GetChange(ctx, changeID)
	if err != nil {
		return UploadPatchsetResult{}, err
	}

	// Idempotent retry check if already verifying or in review with identical working tree.
	if (ch.State == StateVerifying || ch.State == StateInReview) && ch.CurrentPS > 0 {
		latest, psErr := e.Store.GetPatchset(ctx, changeID, ch.CurrentPS)
		if psErr == nil {
			treeSHA, treeErr := e.Git.ComputeWorkingTreeSHA(ctx)
			if treeErr == nil && treeSHA == latest.TreeSHA {
				pending := e.pendingSubagents(ch.ID, latest.PSNum, latest.WorktreePath)
				return UploadPatchsetResult{
					Change:           ch,
					Patchset:         latest,
					VerifiedScore:    latest.VerifiedScore,
					Idempotent:       true,
					PendingSubagents: pending,
				}, nil
			}
		}
	}

	if ch.State != StateInit && ch.State != StateExecutorFixing {
		return UploadPatchsetResult{}, fmt.Errorf("upload_patchset not allowed in state %s", ch.State)
	}

	psNum := ch.CurrentPS + 1
	snap, err := e.Git.CaptureSnapshot(ctx, changeID, psNum, ch.BaseRef)
	if err != nil {
		return UploadPatchsetResult{}, err
	}
	wtPath, err := e.Git.EnsureWorktree(ctx, changeID, psNum, snap.RefName)
	if err != nil {
		return UploadPatchsetResult{}, err
	}

	var ps store.Patchset
	err = e.Store.WithImmediateTx(ctx, func(tx *store.Tx) error {
		var insErr error
		ps, insErr = e.Store.InsertPatchsetTx(ctx, tx, store.Patchset{
			ChangeID:     changeID,
			PSNum:        psNum,
			RefName:      snap.RefName,
			CommitSHA:    snap.CommitSHA,
			TreeSHA:      snap.TreeSHA,
			WorktreePath: wtPath,
		})
		if insErr != nil {
			return insErr
		}
		return e.Store.UpdateChangeStateTx(ctx, tx, changeID, StateVerifying, ch.Round, psNum)
	})
	if err != nil {
		return UploadPatchsetResult{}, err
	}
	_ = e.Store.ResolveOpenTodoFixes(ctx, changeID)

	e.Broker.Publish(runner.Event{
		ChangeID: changeID,
		Type:     runner.EventPatchset,
		Actor:    actor,
		Patchset: psNum,
		Data:     ps,
	})
	e.publishState(changeID, StateVerifying, psNum)

	verifiedScore, verifiedDesc, err := e.runVerifiedGate(ctx, changeID, psNum, wtPath)
	if err != nil {
		return UploadPatchsetResult{}, err
	}

	_ = e.Store.SetPatchsetVerified(ctx, changeID, psNum, verifiedScore)
	ps.VerifiedScore = verifiedScore
	_, _ = e.Store.UpsertVote(ctx, store.Vote{
		ChangeID:    changeID,
		PSNum:       psNum,
		Actor:       "verified",
		Axis:        AxisVerified,
		Score:       verifiedScore,
		Description: verifiedDesc,
	})
	e.Broker.Publish(runner.Event{
		ChangeID: changeID,
		Type:     runner.EventVote,
		Actor:    "verified",
		Patchset: psNum,
		Data:     map[string]any{"axis": AxisVerified, "score": verifiedScore, "description": verifiedDesc},
	})

	if verifiedScore < 0 {
		if err := e.Store.UpdateChangeState(ctx, changeID, StateExecutorFixing, ch.Round, psNum); err != nil {
			return UploadPatchsetResult{}, err
		}
		e.publishState(changeID, StateExecutorFixing, psNum)

		logPath := runner.LogPath(e.Git.GitCommonDir, changeID, psNum, "verified")
		tail, _ := runner.ReadLogTail(logPath, 30)
		instruction := verifiedDesc
		if tail != "" {
			instruction += "\n\nLog tail:\n" + tail
		}
		_, _ = e.Store.AddTodoFix(ctx, store.TodoFix{
			ChangeID:    changeID,
			PSNum:       psNum,
			Priority:    "P0",
			Source:      "verified",
			Instruction: instruction,
			Status:      "OPEN",
		})
		updated, _ := e.Store.GetChange(ctx, changeID)
		return UploadPatchsetResult{
			Change:        updated,
			Patchset:      ps,
			VerifiedScore: -1,
		}, nil
	}

	newRound := ch.Round + 1
	if err := e.Store.UpdateChangeState(ctx, changeID, StateInReview, newRound, psNum); err != nil {
		return UploadPatchsetResult{}, err
	}
	e.publishState(changeID, StateInReview, psNum)

	pending := e.dispatchReviewers(ctx, changeID, psNum, wtPath)
	updated, _ := e.Store.GetChange(ctx, changeID)
	return UploadPatchsetResult{
		Change:           updated,
		Patchset:         ps,
		VerifiedScore:    1,
		PendingSubagents: pending,
	}, nil
}

func (e *Engine) runVerifiedGate(ctx context.Context, changeID string, psNum int, wtPath string) (int, string, error) {
	if len(e.Config.Verified) == 0 {
		return 1, "Verified +1 (no checks configured)", nil
	}

	var scriptLines []string
	scriptLines = append(scriptLines, "set -e")
	for _, cmdStr := range e.Config.Verified {
		scriptLines = append(scriptLines, fmt.Sprintf("printf '+ %%s\\n' %q", cmdStr))
		scriptLines = append(scriptLines, cmdStr)
	}
	script := strings.Join(scriptLines, "\n")

	logPath := runner.LogPath(e.Git.GitCommonDir, changeID, psNum, "verified")
	_, _ = e.Store.UpsertReviewerRun(ctx, store.ReviewerRun{
		ChangeID: changeID,
		PSNum:    psNum,
		Actor:    "verified",
		Driver:   "verified",
		Status:   "RUNNING",
		LogPath:  logPath,
	})
	e.Broker.Publish(runner.Event{
		ChangeID: changeID,
		Type:     runner.EventRunStatus,
		Actor:    "verified",
		Patchset: psNum,
		Data:     map[string]any{"status": "RUNNING"},
	})

	res, runErr := runner.RunCommand(ctx, e.Broker, runner.RunSpec{
		ChangeID:    changeID,
		PatchsetNum: psNum,
		Actor:       "verified",
		Workdir:     wtPath,
		Cmd:         []string{"sh", "-c", script},
		LogPath:     logPath,
	})

	durStr := fmt.Sprintf("%.1fs", res.Duration.Seconds())
	status := "DONE"
	if runErr != nil {
		status = "FAILED"
	}
	_, _ = e.Store.UpsertReviewerRun(ctx, store.ReviewerRun{
		ChangeID:   changeID,
		PSNum:      psNum,
		Actor:      "verified",
		Driver:     "verified",
		Status:     status,
		ExitCode:   res.ExitCode,
		DurationMs: res.Duration.Milliseconds(),
		LogPath:    logPath,
		FinishedAt: time.Now().UTC().Format(time.RFC3339Nano),
	})
	e.Broker.Publish(runner.Event{
		ChangeID: changeID,
		Type:     runner.EventRunStatus,
		Actor:    "verified",
		Patchset: psNum,
		Data:     map[string]any{"status": status, "exit_code": res.ExitCode, "duration_ms": res.Duration.Milliseconds()},
	})

	if runErr != nil {
		return -1, fmt.Sprintf("Verified -1 (%s, exit %d)", durStr, res.ExitCode), nil
	}
	return 1, fmt.Sprintf("Verified +1 (%s)", durStr), nil
}

func (e *Engine) dispatchReviewers(ctx context.Context, changeID string, psNum int, wtPath string) []PendingSubagent {
	var pending []PendingSubagent
	for _, rc := range e.Config.Reviewers {
		logPath := runner.LogPath(e.Git.GitCommonDir, changeID, psNum, rc.Actor)
		if rc.Driver == config.DriverSubagent {
			_, _ = e.Store.UpsertReviewerRun(ctx, store.ReviewerRun{
				ChangeID: changeID,
				PSNum:    psNum,
				Actor:    rc.Actor,
				Driver:   rc.Driver,
				Status:   "PENDING",
				LogPath:  logPath,
			})
			pending = append(pending, PendingSubagent{
				Actor:    rc.Actor,
				Worktree: wtPath,
				ChangeID: changeID,
				Patchset: psNum,
			})
			continue
		}

		mcpURL := ""
		if base := e.MCPBaseURL(); base != "" {
			mcpURL = base + "/mcp/reviewer/" + rc.Actor
		}
		renderedCmd, err := config.RenderArgs(rc.Cmd, config.TemplateData{
			Worktree: wtPath,
			ChangeID: changeID,
			Patchset: psNum,
			Actor:    rc.Actor,
			MCPURL:   mcpURL,
		})
		if err != nil {
			_, _ = e.Store.UpsertReviewerRun(ctx, store.ReviewerRun{
				ChangeID:   changeID,
				PSNum:      psNum,
				Actor:      rc.Actor,
				Driver:     rc.Driver,
				Status:     "FAILED",
				ExitCode:   -1,
				LogPath:    logPath,
				FinishedAt: time.Now().UTC().Format(time.RFC3339Nano),
			})
			continue
		}

		_, _ = e.Store.UpsertReviewerRun(ctx, store.ReviewerRun{
			ChangeID: changeID,
			PSNum:    psNum,
			Actor:    rc.Actor,
			Driver:   rc.Driver,
			Status:   "RUNNING",
			LogPath:  logPath,
		})
		e.Broker.Publish(runner.Event{
			ChangeID: changeID,
			Type:     runner.EventRunStatus,
			Actor:    rc.Actor,
			Patchset: psNum,
			Data:     map[string]any{"status": "RUNNING"},
		})

		reviewerCfg := rc
		e.wg.Add(1)
		go func() {
			defer e.wg.Done()
			runCtx := context.Background()
			res, runErr := runner.RunCommand(runCtx, e.Broker, runner.RunSpec{
				ChangeID:    changeID,
				PatchsetNum: psNum,
				Actor:       reviewerCfg.Actor,
				Workdir:     wtPath,
				Cmd:         renderedCmd,
				LogPath:     logPath,
				Timeout:     time.Duration(reviewerCfg.TimeoutSec) * time.Second,
			})

			// A reviewer run is DONE only if exit code == 0 AND a Code-Review vote was persisted.
			hasVote := e.hasReviewerVote(runCtx, changeID, psNum, reviewerCfg.Actor)
			status := "DONE"
			if runErr != nil || !hasVote {
				status = "FAILED"
			}
			_, _ = e.Store.UpsertReviewerRun(runCtx, store.ReviewerRun{
				ChangeID:   changeID,
				PSNum:      psNum,
				Actor:      reviewerCfg.Actor,
				Driver:     reviewerCfg.Driver,
				Status:     status,
				ExitCode:   res.ExitCode,
				DurationMs: res.Duration.Milliseconds(),
				LogPath:    logPath,
				FinishedAt: time.Now().UTC().Format(time.RFC3339Nano),
			})
			e.Broker.Publish(runner.Event{
				ChangeID: changeID,
				Type:     runner.EventRunStatus,
				Actor:    reviewerCfg.Actor,
				Patchset: psNum,
				Data:     map[string]any{"status": status, "exit_code": res.ExitCode, "duration_ms": res.Duration.Milliseconds()},
			})
		}()
	}
	return pending
}

func (e *Engine) pendingSubagents(changeID string, psNum int, wtPath string) []PendingSubagent {
	var pending []PendingSubagent
	for _, rc := range e.Config.Reviewers {
		if rc.Driver == config.DriverSubagent {
			pending = append(pending, PendingSubagent{
				Actor:    rc.Actor,
				Worktree: wtPath,
				ChangeID: changeID,
				Patchset: psNum,
			})
		}
	}
	return pending
}

func (e *Engine) hasReviewerVote(ctx context.Context, changeID string, psNum int, actor string) bool {
	votes, err := e.Store.ListVotes(ctx, changeID)
	if err != nil {
		return false
	}
	for _, v := range votes {
		if v.PSNum == psNum && v.Actor == actor && v.Axis == AxisCodeReview {
			return true
		}
	}
	return false
}

// GetTodoFix returns only active fix instructions for Code Executor, isolating raw reviewer threads.
func (e *Engine) GetTodoFix(ctx context.Context, changeID string) (TodoFixView, error) {
	ch, err := e.Store.GetChange(ctx, changeID)
	if err != nil {
		return TodoFixView{}, err
	}
	all, err := e.Store.ListTodoFixes(ctx, changeID)
	if err != nil {
		return TodoFixView{}, err
	}
	var open []store.TodoFix
	for _, item := range all {
		if item.Status == "OPEN" {
			open = append(open, item)
		}
	}
	return TodoFixView{
		ChangeID:  ch.ID,
		State:     ch.State,
		Round:     ch.Round,
		CurrentPS: ch.CurrentPS,
		Items:     open,
	}, nil
}

func (e *Engine) publishState(changeID, state string, psNum int) {
	e.Broker.Publish(runner.Event{
		ChangeID: changeID,
		Type:     runner.EventState,
		Patchset: psNum,
		Data:     map[string]any{"state": state},
	})
}

func (e *Engine) runHook(ctx context.Context, args []string, changeID string, psNum int, wtPath string) {
	if len(args) == 0 {
		return
	}
	rendered, err := config.RenderArgs(args, config.TemplateData{
		Worktree: wtPath,
		ChangeID: changeID,
		Patchset: psNum,
	})
	if err != nil || len(rendered) == 0 {
		return
	}
	cmd := exec.CommandContext(ctx, rendered[0], rendered[1:]...)
	cmd.Dir = e.Git.RepoRoot
	_ = cmd.Start()
	// Best-effort non-blocking hook launch; reap asynchronously.
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		_ = cmd.Wait()
	}()
}

func (e *Engine) listThreadsWithReplies(ctx context.Context, changeID string) ([]ThreadWithReplies, error) {
	threads, err := e.Store.ListThreads(ctx, changeID)
	if err != nil {
		return nil, err
	}
	replies, err := e.Store.ListThreadReplies(ctx, changeID)
	if err != nil {
		return nil, err
	}
	byThread := make(map[int64][]store.ThreadReply)
	for _, r := range replies {
		byThread[r.ThreadID] = append(byThread[r.ThreadID], r)
	}
	out := make([]ThreadWithReplies, len(threads))
	for i, th := range threads {
		out[i] = ThreadWithReplies{
			Thread:  th,
			Replies: byThread[th.ID],
		}
	}
	return out, nil
}

func (e *Engine) computeVetoLock(ctx context.Context, changeID string, psNum int) (bool, []string) {
	votes, err := e.Store.ListVotes(ctx, changeID)
	if err != nil {
		return false, nil
	}
	var actors []string
	for _, v := range votes {
		if v.PSNum == psNum && v.Axis == AxisCodeReview && v.Score == -2 {
			actors = append(actors, v.Actor)
		}
	}
	return len(actors) >= 2, actors
}
