package core

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/endcredits/hgerrit/internal/gitx"
	"github.com/endcredits/hgerrit/internal/runner"
	"github.com/endcredits/hgerrit/internal/store"
)

// GetTriageInbox returns full diff stats, threads, votes, runs, and veto status for Orchestrator triage.
func (e *Engine) GetTriageInbox(ctx context.Context, changeID string) (TriageInbox, error) {
	ch, err := e.Store.GetChange(ctx, changeID)
	if err != nil {
		return TriageInbox{}, err
	}
	if ch.CurrentPS < 1 {
		return TriageInbox{}, fmt.Errorf("change %s has no patchsets", changeID)
	}
	ps, err := e.Store.GetPatchset(ctx, changeID, ch.CurrentPS)
	if err != nil {
		return TriageInbox{}, err
	}
	cfg := e.CurrentConfig()
	baseStats, err := e.Git.DiffStat(ctx, ch.BaseRef, ps.RefName, cfg.DiffExclude)
	if err != nil {
		return TriageInbox{}, err
	}

	var interdiff []gitx.FileStat
	if ch.CurrentPS > 1 {
		if prevPS, prevErr := e.Store.GetPatchset(ctx, changeID, ch.CurrentPS-1); prevErr == nil {
			interdiff, err = e.Git.DiffStat(ctx, prevPS.RefName, ps.RefName, cfg.DiffExclude)
			if err != nil {
				return TriageInbox{}, err
			}
		}
	}

	threads, err := e.listThreadsWithReplies(ctx, changeID)
	if err != nil {
		return TriageInbox{}, err
	}
	votes, err := e.Store.ListVotes(ctx, changeID)
	if err != nil {
		return TriageInbox{}, err
	}
	runs, err := e.Store.ListReviewerRuns(ctx, changeID, ch.CurrentPS)
	if err != nil {
		return TriageInbox{}, err
	}
	vetoLocked, vetoActors := e.computeVetoLock(ctx, changeID, ch.CurrentPS)

	return TriageInbox{
		Change:       ch,
		Patchset:     ps,
		BaseStats:    baseStats,
		Interdiff:    interdiff,
		Threads:      threads,
		Votes:        votes,
		ReviewerRuns: runs,
		VetoLocked:   vetoLocked,
		VetoActors:   vetoActors,
		MaxRounds:    cfg.MaxRounds,
	}, nil
}

// TriageThread records an Orchestrator decision (ACCEPT, DISPUTE, WONTFIX) on a thread.
func (e *Engine) TriageThread(ctx context.Context, actor string, threadID int64, decision, rationale, evidence, fixInstruction string) (store.Thread, error) {
	th, err := e.Store.GetThread(ctx, threadID)
	if err != nil {
		return store.Thread{}, err
	}
	ch, err := e.Store.GetChange(ctx, th.ChangeID)
	if err != nil {
		return store.Thread{}, err
	}
	if ch.State != StateTriage {
		return store.Thread{}, fmt.Errorf("triage_thread not allowed in state %s", ch.State)
	}

	var newStatus string
	switch decision {
	case DecisionAccept:
		newStatus = ThreadResolved
		if strings.TrimSpace(fixInstruction) != "" {
			if strings.TrimSpace(rationale) == "" {
				rationale = fixInstruction
			} else {
				rationale = rationale + "\nFix: " + fixInstruction
			}
		}
	case DecisionDispute:
		if strings.TrimSpace(evidence) == "" {
			return store.Thread{}, errors.New("DISPUTE requires concrete evidence (code line reference or logical refutation)")
		}
		newStatus = ThreadDisputed
	case DecisionWontFix:
		vetoLocked, vetoActors := e.computeVetoLock(ctx, ch.ID, ch.CurrentPS)
		if vetoLocked {
			return store.Thread{}, fmt.Errorf("WONTFIX blocked by -2 veto lock from %v: must resolve, write falsifying test, or escalate to NEEDS_HUMAN", vetoActors)
		}
		newStatus = ThreadWontFix
	default:
		return store.Thread{}, fmt.Errorf("invalid triage decision %q: must be ACCEPT, DISPUTE, or WONTFIX", decision)
	}

	if err := e.Store.UpdateThreadTriage(ctx, threadID, newStatus, decision, rationale, evidence); err != nil {
		return store.Thread{}, err
	}
	updated, err := e.Store.GetThread(ctx, threadID)
	if err != nil {
		return store.Thread{}, err
	}
	e.Broker.Publish(runner.Event{
		ChangeID: ch.ID,
		Type:     runner.EventThread,
		Actor:    actor,
		Patchset: ch.CurrentPS,
		Data:     updated,
	})
	return updated, nil
}

// FinalizeTriage evaluates triaged threads, veto locks, and round limits to advance state.
func (e *Engine) FinalizeTriage(ctx context.Context, actor, changeID string) (store.Change, error) {
	ch, err := e.Store.GetChange(ctx, changeID)
	if err != nil {
		return store.Change{}, err
	}
	if ch.State != StateTriage {
		return store.Change{}, fmt.Errorf("finalize_triage not allowed in state %s", ch.State)
	}

	threads, err := e.Store.ListThreads(ctx, changeID)
	if err != nil {
		return store.Change{}, err
	}

	var acceptThreads []store.Thread
	disputeCount := 0
	for _, th := range threads {
		if th.PSNum != ch.CurrentPS {
			continue
		}
		if th.Status == ThreadOpen {
			return store.Change{}, fmt.Errorf("thread %d is still OPEN and must be triaged before finalizing", th.ID)
		}
		if th.TriageDecision == DecisionAccept {
			acceptThreads = append(acceptThreads, th)
		} else if th.Status == ThreadDisputed {
			disputeCount++
		}
	}

	vetoLocked, _ := e.computeVetoLock(ctx, changeID, ch.CurrentPS)
	cfg := e.CurrentConfig()

	var nextState string
	switch {
	case len(acceptThreads) > 0:
		for _, th := range acceptThreads {
			instr := strings.TrimSpace(th.TriageRationale)
			if instr == "" {
				instr = th.Body
			}
			_, _ = e.Store.AddTodoFix(ctx, store.TodoFix{
				ChangeID:    changeID,
				PSNum:       ch.CurrentPS,
				Priority:    "P1",
				Source:      "triage",
				FilePath:    th.FilePath,
				Line:        th.Line,
				Instruction: instr,
				Status:      "OPEN",
			})
		}
		if ch.Round >= cfg.MaxRounds {
			nextState = StateNeedsHuman
		} else {
			nextState = StateExecutorFixing
		}
	case vetoLocked || disputeCount > 0:
		nextState = StateNeedsHuman
	default:
		nextState = StateLGTM
	}

	if err := e.Store.UpdateChangeState(ctx, changeID, nextState, ch.Round, ch.CurrentPS); err != nil {
		return store.Change{}, err
	}
	e.publishState(changeID, nextState, ch.CurrentPS)

	_, _ = e.Store.AddAuditLog(ctx, store.AuditLog{
		ChangeID: changeID,
		Actor:    actor,
		Role:     RoleOrchestrator,
		Action:   "finalize_triage",
		Detail:   fmt.Sprintf("transitioned to %s (accept=%d dispute=%d veto=%v round=%d/%d)", nextState, len(acceptThreads), disputeCount, vetoLocked, ch.Round, cfg.MaxRounds),
	})

	if nextState == StateNeedsHuman {
		ps, psErr := e.Store.GetPatchset(ctx, changeID, ch.CurrentPS)
		wtPath := ""
		if psErr == nil {
			wtPath = ps.WorktreePath
		}
		e.runHook(ctx, cfg.Hooks.OnNeedsHuman, changeID, ch.CurrentPS, wtPath)
	}

	return e.Store.GetChange(ctx, changeID)
}
