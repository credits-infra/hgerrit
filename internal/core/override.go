package core

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/endcredits/hgerrit/internal/runner"
	"github.com/endcredits/hgerrit/internal/store"
)

// HumanOverride executes an authoritative +1 (force LGTM) or -1 (force EXECUTOR_FIXING) override.
func (e *Engine) HumanOverride(ctx context.Context, actor, changeID string, score int, description string) (store.Change, error) {
	if score != 1 && score != -1 {
		return store.Change{}, fmt.Errorf("invalid Human-Override score %d: must be +1 or -1", score)
	}
	description = strings.TrimSpace(description)
	if description == "" {
		return store.Change{}, errors.New("description is required for Human-Override")
	}
	if strings.TrimSpace(actor) == "" {
		actor = "human"
	}

	ch, err := e.Store.GetChange(ctx, changeID)
	if err != nil {
		return store.Change{}, err
	}
	if ch.State == StateClosed {
		return store.Change{}, errors.New("cannot override a CLOSED change")
	}

	_, err = e.Store.UpsertVote(ctx, store.Vote{
		ChangeID:    changeID,
		PSNum:       ch.CurrentPS,
		Actor:       actor,
		Axis:        AxisHumanOverride,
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
		Data:     map[string]any{"axis": AxisHumanOverride, "score": score, "description": description},
	})

	_, _ = e.Store.AddAuditLog(ctx, store.AuditLog{
		ChangeID: changeID,
		Actor:    actor,
		Role:     RoleHuman,
		Action:   "human_override",
		Detail:   fmt.Sprintf("score=%+d: %s", score, description),
	})

	var nextState string
	if score == 1 {
		threads, err := e.Store.ListThreads(ctx, changeID)
		if err != nil {
			return store.Change{}, err
		}
		for _, th := range threads {
			if th.Status == ThreadOpen || th.Status == ThreadDisputed {
				_ = e.Store.UpdateThreadTriage(ctx, th.ID, ThreadResolved, th.TriageDecision, th.TriageRationale, "human override +1: "+description)
			}
		}
		_ = e.Store.ResolveOpenTodoFixes(ctx, changeID)
		nextState = StateLGTM
	} else {
		_, err := e.Store.AddTodoFix(ctx, store.TodoFix{
			ChangeID:    changeID,
			PSNum:       ch.CurrentPS,
			Priority:    "P0",
			Source:      "human_override",
			Instruction: description,
			Status:      "OPEN",
		})
		if err != nil {
			return store.Change{}, err
		}
		nextState = StateExecutorFixing
	}

	if err := e.Store.UpdateChangeState(ctx, changeID, nextState, ch.Round, ch.CurrentPS); err != nil {
		return store.Change{}, err
	}
	e.publishState(changeID, nextState, ch.CurrentPS)
	return e.Store.GetChange(ctx, changeID)
}

// ExportMarkdown generates a concise Markdown summary of verdicts and votes for PR descriptions.
func (e *Engine) ExportMarkdown(ctx context.Context, changeID string) (string, error) {
	detail, err := e.GetChangeDetail(ctx, changeID)
	if err != nil {
		return "", err
	}

	var b strings.Builder
	fmt.Fprintf(&b, "# hgerrit Summary: %s (%s)\n\n", detail.Change.Title, detail.Change.ID)
	fmt.Fprintf(&b, "- **State:** `%s`\n", detail.Change.State)
	fmt.Fprintf(&b, "- **Round:** %d / %d\n", detail.Change.Round, detail.MaxRounds)
	fmt.Fprintf(&b, "- **Latest Patchset:** PS%d\n\n", detail.Change.CurrentPS)

	b.WriteString("## Votes\n\n")
	if len(detail.Votes) == 0 {
		b.WriteString("_No votes recorded._\n\n")
	} else {
		b.WriteString("| Patchset | Actor | Axis | Score | Note |\n| --- | --- | --- | --- | --- |\n")
		for _, v := range detail.Votes {
			fmt.Fprintf(&b, "| PS%d | %s | %s | %+d | %s |\n", v.PSNum, v.Actor, v.Axis, v.Score, strings.ReplaceAll(v.Description, "\n", " "))
		}
		b.WriteString("\n")
	}

	b.WriteString("## Review Threads\n\n")
	if len(detail.Threads) == 0 {
		b.WriteString("_No threads recorded._\n\n")
	} else {
		for _, th := range detail.Threads {
			fmt.Fprintf(&b, "- **[PS%d] `%s:%d` (%s / %s)** by `%s`: %s\n", th.PSNum, th.FilePath, th.Line, th.Status, th.TriageDecision, th.Author, th.Body)
		}
		b.WriteString("\n")
	}

	if len(detail.AuditLogs) > 0 {
		b.WriteString("## Audit Log\n\n")
		for _, a := range detail.AuditLogs {
			fmt.Fprintf(&b, "- `%s` [%s/%s] %s: %s\n", a.CreatedAt, a.Actor, a.Role, a.Action, a.Detail)
		}
	}
	return b.String(), nil
}

// CloseChange cleans up git refs/worktrees for changeID and marks the change CLOSED.
func (e *Engine) CloseChange(ctx context.Context, actor, changeID string) (store.Change, error) {
	ch, err := e.Store.GetChange(ctx, changeID)
	if err != nil {
		return store.Change{}, err
	}
	if err := e.Git.CloseChange(ctx, changeID); err != nil {
		return store.Change{}, err
	}
	if err := e.Store.UpdateChangeState(ctx, changeID, StateClosed, ch.Round, ch.CurrentPS); err != nil {
		return store.Change{}, err
	}
	_, _ = e.Store.AddAuditLog(ctx, store.AuditLog{
		ChangeID: changeID,
		Actor:    actor,
		Role:     RoleHuman,
		Action:   "close_change",
		Detail:   "closed change and removed refs/worktrees",
	})
	e.publishState(changeID, StateClosed, ch.CurrentPS)
	return e.Store.GetChange(ctx, changeID)
}

// GC removes orphan worktree directories not belonging to active non-closed changes.
func (e *Engine) GC(ctx context.Context) ([]string, error) {
	changes, err := e.Store.ListChanges(ctx)
	if err != nil {
		return nil, err
	}
	active := make(map[string]struct{})
	for _, ch := range changes {
		if ch.State != StateClosed {
			active[ch.ID] = struct{}{}
		}
	}
	return e.Git.GC(ctx, active)
}
