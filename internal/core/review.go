package core

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/endcredits/hgerrit/internal/config"
	"github.com/endcredits/hgerrit/internal/gitx"
	"github.com/endcredits/hgerrit/internal/runner"
	"github.com/endcredits/hgerrit/internal/store"
)

// ValidateReviewerActor ensures actor is non-empty and configured in Config.Reviewers.
func (e *Engine) ValidateReviewerActor(actor string) error {
	if strings.TrimSpace(actor) == "" {
		return errors.New("reviewer actor must not be empty")
	}
	cfg := e.CurrentConfig()
	if cfg.HasReviewer(actor) {
		return nil
	}
	repo := "<unknown>"
	if e.Git != nil && e.Git.RepoRoot != "" {
		repo = e.Git.RepoRoot
	}
	configured := cfg.ReviewerActors()
	roster := "none"
	if len(configured) > 0 {
		roster = strings.Join(configured, ", ")
	}
	e.logf("hgerrit: rejected unconfigured reviewer actor %q for repo %s (configured reviewers: %s)", actor, repo, roster)
	return fmt.Errorf("reviewer actor %q is not configured for this repository", actor)
}

// GetInbox returns the diff summary, interdiff, worktree path, and visibility-filtered threads.
func (e *Engine) GetInbox(ctx context.Context, actor, changeID string) (ReviewerInbox, error) {
	ch, err := e.Store.GetChange(ctx, changeID)
	if err != nil {
		return ReviewerInbox{}, err
	}
	if ch.CurrentPS < 1 {
		return ReviewerInbox{}, fmt.Errorf("change %s has no patchsets", changeID)
	}
	ps, err := e.Store.GetPatchset(ctx, changeID, ch.CurrentPS)
	if err != nil {
		return ReviewerInbox{}, err
	}

	cfg := e.CurrentConfig()
	baseStats, err := e.Git.DiffStat(ctx, ch.BaseRef, ps.RefName, cfg.DiffExclude)
	if err != nil {
		return ReviewerInbox{}, err
	}

	var interdiff []gitx.FileStat
	if ch.CurrentPS > 1 {
		prevPS, prevErr := e.Store.GetPatchset(ctx, changeID, ch.CurrentPS-1)
		if prevErr == nil {
			interdiff, err = e.Git.DiffStat(ctx, prevPS.RefName, ps.RefName, cfg.DiffExclude)
			if err != nil {
				return ReviewerInbox{}, err
			}
		}
	}

	allThreads, err := e.listThreadsWithReplies(ctx, changeID)
	if err != nil {
		return ReviewerInbox{}, err
	}

	var visible []ThreadWithReplies
	if cfg.ReviewerMutualVisibility {
		visible = allThreads
	} else {
		for _, th := range allThreads {
			if th.Author == actor {
				visible = append(visible, th)
			}
		}
	}

	return ReviewerInbox{
		ChangeID:     ch.ID,
		Title:        ch.Title,
		State:        ch.State,
		Round:        ch.Round,
		Patchset:     ch.CurrentPS,
		WorktreePath: ps.WorktreePath,
		BaseStats:    baseStats,
		Interdiff:    interdiff,
		Threads:      visible,
	}, nil
}

// GetFileDiff returns unified diff for a specific file across patchsets (or base..current).
func (e *Engine) GetFileDiff(ctx context.Context, changeID, filePath string, fromPS, toPS int) (string, error) {
	if strings.TrimSpace(filePath) == "" {
		return "", errors.New("file_path must not be empty")
	}
	ch, err := e.Store.GetChange(ctx, changeID)
	if err != nil {
		return "", err
	}
	if ch.CurrentPS < 1 {
		return "", fmt.Errorf("change %s has no patchsets", changeID)
	}

	if toPS <= 0 {
		toPS = ch.CurrentPS
	}
	toPatchset, err := e.Store.GetPatchset(ctx, changeID, toPS)
	if err != nil {
		return "", err
	}

	fromRef := ch.BaseRef
	if fromPS > 0 {
		fromPatchset, err := e.Store.GetPatchset(ctx, changeID, fromPS)
		if err != nil {
			return "", err
		}
		fromRef = fromPatchset.RefName
	}

	cfg := e.CurrentConfig()
	return e.Git.FileDiff(ctx, fromRef, toPatchset.RefName, filePath, cfg.DiffExclude)
}

// AddThread creates a line-level review thread on the active patchset.
func (e *Engine) AddThread(ctx context.Context, actor, changeID, filePath string, line int, body string) (store.Thread, error) {
	if strings.TrimSpace(filePath) == "" {
		return store.Thread{}, errors.New("file_path must not be empty")
	}
	if strings.TrimSpace(body) == "" {
		return store.Thread{}, errors.New("body must not be empty")
	}
	ch, err := e.Store.GetChange(ctx, changeID)
	if err != nil {
		return store.Thread{}, err
	}
	if ch.State != StateInReview || ch.CurrentPS < 1 {
		return store.Thread{}, fmt.Errorf("add_thread not allowed in state %s", ch.State)
	}

	th, err := e.Store.CreateThread(ctx, store.Thread{
		ChangeID: changeID,
		PSNum:    ch.CurrentPS,
		Author:   actor,
		FilePath: filePath,
		Line:     line,
		Body:     body,
		Status:   ThreadOpen,
	})
	if err != nil {
		return store.Thread{}, err
	}
	e.Broker.Publish(runner.Event{
		ChangeID: changeID,
		Type:     runner.EventThread,
		Actor:    actor,
		Patchset: ch.CurrentPS,
		Data:     th,
	})
	return th, nil
}

// ReplyThread appends a reply to an existing thread, enforcing counterexamples on DISPUTED threads.
func (e *Engine) ReplyThread(ctx context.Context, actor, role string, threadID int64, body, counterexample string) (store.ThreadReply, error) {
	if role == RoleReviewer {
		if err := e.ValidateReviewerActor(actor); err != nil {
			return store.ThreadReply{}, err
		}
	}
	if strings.TrimSpace(body) == "" {
		return store.ThreadReply{}, errors.New("body must not be empty")
	}
	th, err := e.Store.GetThread(ctx, threadID)
	if err != nil {
		return store.ThreadReply{}, err
	}
	if role == RoleReviewer && th.Status == ThreadDisputed && strings.TrimSpace(counterexample) == "" {
		return store.ThreadReply{}, errors.New("reviewer persisting a DISPUTED thread must provide a reproducible counterexample")
	}

	reply, err := e.Store.AddThreadReply(ctx, store.ThreadReply{
		ThreadID:       threadID,
		Author:         actor,
		Role:           role,
		Body:           body,
		Counterexample: counterexample,
	})
	if err != nil {
		return store.ThreadReply{}, err
	}
	e.Broker.Publish(runner.Event{
		ChangeID: th.ChangeID,
		Type:     runner.EventThread,
		Actor:    actor,
		Patchset: th.PSNum,
		Data:     reply,
	})
	return reply, nil
}

// Vote records a Reviewer Code-Review score (-2, -1, +1, +2) and advances on quorum.
func (e *Engine) Vote(ctx context.Context, actor, changeID string, score int, description string) (store.Change, error) {
	if err := e.ValidateReviewerActor(actor); err != nil {
		return store.Change{}, err
	}
	switch score {
	case -2, -1, 1, 2:
	default:
		return store.Change{}, fmt.Errorf("invalid Code-Review score %d: must be -2, -1, +1, or +2", score)
	}
	ch, err := e.Store.GetChange(ctx, changeID)
	if err != nil {
		return store.Change{}, err
	}
	if ch.State != StateInReview || ch.CurrentPS < 1 {
		return store.Change{}, fmt.Errorf("vote not allowed in state %s", ch.State)
	}

	_, err = e.Store.UpsertVote(ctx, store.Vote{
		ChangeID:    changeID,
		PSNum:       ch.CurrentPS,
		Actor:       actor,
		Axis:        AxisCodeReview,
		Score:       score,
		Description: description,
	})
	if err != nil {
		return store.Change{}, err
	}
	e.Broker.Publish(runner.Event{
		ChangeID: changeID,
		Type:     runner.EventVote,
		Actor:    actor,
		Patchset: ch.CurrentPS,
		Data:     map[string]any{"axis": AxisCodeReview, "score": score, "description": description},
	})
	e.markSubagentRunDone(ctx, changeID, ch.CurrentPS, actor)

	return e.checkAndAdvanceQuorum(ctx, ch)
}

func (e *Engine) markSubagentRunDone(ctx context.Context, changeID string, psNum int, actor string) {
	bgCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()

	updated, durationMs, err := e.Store.MarkSubagentRunDone(bgCtx, changeID, psNum, actor, time.Now().UTC())
	if err != nil {
		_, _ = e.Store.AddAuditLog(bgCtx, store.AuditLog{
			ChangeID: changeID,
			Actor:    actor,
			Role:     RoleReviewer,
			Action:   "mark_subagent_done_error",
			Detail:   err.Error(),
		})
		return
	}
	if !updated {
		return
	}
	e.Broker.Publish(runner.Event{
		ChangeID: changeID,
		Type:     runner.EventRunStatus,
		Actor:    actor,
		Patchset: psNum,
		Data:     map[string]any{"status": "DONE", "duration_ms": durationMs},
	})
}

// SkipReviewer marks targetActor as skipped on the current patchset and re-evaluates quorum.
func (e *Engine) SkipReviewer(ctx context.Context, actor, changeID, targetActor string) (store.Change, error) {
	targetActor = strings.TrimSpace(targetActor)
	if targetActor == "" {
		return store.Change{}, errors.New("target actor must not be empty")
	}
	ch, err := e.Store.GetChange(ctx, changeID)
	if err != nil {
		return store.Change{}, err
	}
	if ch.CurrentPS < 1 {
		return store.Change{}, fmt.Errorf("change %s has no active patchset", changeID)
	}

	if err := e.Store.MarkReviewerSkipped(ctx, changeID, ch.CurrentPS, targetActor); err != nil {
		return store.Change{}, err
	}
	_, _ = e.Store.AddAuditLog(ctx, store.AuditLog{
		ChangeID: changeID,
		Actor:    actor,
		Role:     RoleHuman,
		Action:   "reviewer_skip",
		Detail:   fmt.Sprintf("skipped reviewer %s on ps%d", targetActor, ch.CurrentPS),
	})
	e.Broker.Publish(runner.Event{
		ChangeID: changeID,
		Type:     runner.EventRunStatus,
		Actor:    targetActor,
		Patchset: ch.CurrentPS,
		Data:     map[string]any{"status": "SKIPPED"},
	})

	if ch.State == StateInReview {
		return e.checkAndAdvanceQuorum(ctx, ch)
	}
	return ch, nil
}

// QuorumProgress computes valid Code-Review votes from currently configured, non-skipped reviewers,
// the number of active configured reviewers with runs on psNum, and the repository quorum threshold.
func (e *Engine) QuorumProgress(ctx context.Context, changeID string, psNum int) (validVotes, activeConfigured, quorum int, err error) {
	return e.quorumProgressWithConfig(ctx, e.CurrentConfig(), changeID, psNum)
}

func (e *Engine) activeValidCodeReviewVotes(ctx context.Context, cfg *config.Config, changeID string, psNum int) (validVotes []store.Vote, activeConfigured int, err error) {
	if cfg == nil {
		cfg = config.Default()
	}
	runs, err := e.Store.ListReviewerRuns(ctx, changeID, psNum)
	if err != nil {
		return nil, 0, err
	}
	skippedSet := make(map[string]bool)
	for _, r := range runs {
		if r.Driver == "verified" {
			continue
		}
		if r.Skipped {
			skippedSet[r.Actor] = true
		} else if cfg.HasReviewer(r.Actor) {
			activeConfigured++
		}
	}

	votes, err := e.Store.ListVotes(ctx, changeID)
	if err != nil {
		return nil, activeConfigured, err
	}
	for _, v := range votes {
		if v.PSNum == psNum && v.Axis == AxisCodeReview && !skippedSet[v.Actor] && cfg.HasReviewer(v.Actor) {
			validVotes = append(validVotes, v)
		}
	}
	return validVotes, activeConfigured, nil
}

func (e *Engine) quorumProgressWithConfig(ctx context.Context, cfg *config.Config, changeID string, psNum int) (validVotes, activeConfigured, quorum int, err error) {
	if cfg == nil {
		cfg = config.Default()
	}
	votes, activeConfigured, err := e.activeValidCodeReviewVotes(ctx, cfg, changeID, psNum)
	if err != nil {
		return 0, activeConfigured, cfg.Quorum, err
	}
	return len(votes), activeConfigured, cfg.Quorum, nil
}

func (e *Engine) checkAndAdvanceQuorum(ctx context.Context, ch store.Change) (store.Change, error) {
	cur, err := e.Store.GetChange(ctx, ch.ID)
	if err != nil {
		return ch, err
	}
	if cur.State != StateInReview || cur.CurrentPS < 1 {
		return cur, nil
	}

	cfg := e.CurrentConfig()
	validVotes, activeConfigured, quorum, err := e.quorumProgressWithConfig(ctx, cfg, cur.ID, cur.CurrentPS)
	if err != nil {
		return cur, err
	}

	quorumReached := validVotes >= quorum || (activeConfigured > 0 && validVotes > 0 && validVotes >= activeConfigured)
	if !quorumReached {
		return cur, nil
	}

	if err := e.Store.UpdateChangeState(ctx, cur.ID, StateTriage, cur.Round, cur.CurrentPS); err != nil {
		return cur, err
	}
	e.publishState(cur.ID, StateTriage, cur.CurrentPS)

	ps, psErr := e.Store.GetPatchset(ctx, cur.ID, cur.CurrentPS)
	wtPath := ""
	if psErr == nil {
		wtPath = ps.WorktreePath
	}
	e.runHook(ctx, cfg.Hooks.OnTriageReady, cur.ID, cur.CurrentPS, wtPath)

	return e.Store.GetChange(ctx, cur.ID)
}

// ReevaluateInReviewChanges re-evaluates quorum for all active IN_REVIEW changes under the current config,
// logging per-change errors and continuing so one failing row does not block remaining changes.
func (e *Engine) ReevaluateInReviewChanges(ctx context.Context) error {
	if e == nil || e.Store == nil {
		return nil
	}
	changes, err := e.Store.ListChanges(ctx)
	if err != nil {
		e.logf("hgerrit: re-evaluate IN_REVIEW changes failed: %v", err)
		return err
	}
	var errs []error
	for _, ch := range changes {
		if ch.State != StateInReview || ch.CurrentPS < 1 {
			continue
		}
		if _, err := e.checkAndAdvanceQuorum(ctx, ch); err != nil {
			e.logf("hgerrit: re-evaluate change %s failed: %v", ch.ID, err)
			errs = append(errs, fmt.Errorf("change %s: %w", ch.ID, err))
		}
	}
	return errors.Join(errs...)
}
