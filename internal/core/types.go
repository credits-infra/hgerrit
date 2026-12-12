package core

import (
	"github.com/endcredits/hgerrit/internal/gitx"
	"github.com/endcredits/hgerrit/internal/store"
)

const (
	StateInit           = "INIT"
	StateVerifying      = "VERIFYING"
	StateExecutorFixing = "EXECUTOR_FIXING"
	StateInReview       = "IN_REVIEW"
	StateTriage         = "CODE_ORCHESTRATOR_TRIAGE"
	StateLGTM           = "LGTM"
	StateNeedsHuman     = "NEEDS_HUMAN"
	StateClosed         = "CLOSED"

	AxisVerified      = "Verified"
	AxisCodeReview    = "Code-Review"
	AxisHumanOverride = "Human-Override"

	ThreadOpen     = "OPEN"
	ThreadDisputed = "DISPUTED"
	ThreadResolved = "RESOLVED"
	ThreadWontFix  = "WONTFIX"

	DecisionAccept  = "ACCEPT"
	DecisionDispute = "DISPUTE"
	DecisionWontFix = "WONTFIX"

	RoleOrchestrator = "orchestrator"
	RoleExecutor     = "executor"
	RoleReviewer     = "reviewer"
	RoleHuman        = "human"
)

// PendingSubagent identifies a same-Harness reviewer awaiting subagent dispatch.
type PendingSubagent struct {
	Actor    string `json:"actor"`
	Worktree string `json:"worktree"`
	ChangeID string `json:"change_id"`
	Patchset int    `json:"patchset"`
}

// UploadPatchsetResult summarizes upload_patchset outcome and any pending subagents.
type UploadPatchsetResult struct {
	Change           store.Change      `json:"change"`
	Patchset         store.Patchset    `json:"patchset"`
	VerifiedScore    int               `json:"verified_score"`
	Idempotent       bool              `json:"idempotent,omitempty"`
	PendingSubagents []PendingSubagent `json:"pending_subagents,omitempty"`
}

// TodoFixView is the isolated Executor workspace view excluding raw reviewer comments.
type TodoFixView struct {
	ChangeID  string          `json:"change_id"`
	State     string          `json:"state"`
	Round     int             `json:"round"`
	CurrentPS int             `json:"current_ps"`
	Items     []store.TodoFix `json:"items"`
}

// ThreadWithReplies pairs a review thread with its chronological replies.
type ThreadWithReplies struct {
	store.Thread
	Replies []store.ThreadReply `json:"replies,omitempty"`
}

// ReviewerInbox is the isolated view provided to a Reviewer.
type ReviewerInbox struct {
	ChangeID     string              `json:"change_id"`
	Title        string              `json:"title"`
	State        string              `json:"state"`
	Round        int                 `json:"round"`
	Patchset     int                 `json:"patchset"`
	WorktreePath string              `json:"worktree_path"`
	BaseStats    []gitx.FileStat     `json:"base_stats"`
	Interdiff    []gitx.FileStat     `json:"interdiff,omitempty"`
	Threads      []ThreadWithReplies `json:"threads,omitempty"`
}

// TriageInbox is the complete review synthesis view for Code Orchestrator and Human.
type TriageInbox struct {
	Change       store.Change        `json:"change"`
	Patchset     store.Patchset      `json:"patchset"`
	BaseStats    []gitx.FileStat     `json:"base_stats"`
	Interdiff    []gitx.FileStat     `json:"interdiff,omitempty"`
	Threads      []ThreadWithReplies `json:"threads"`
	Votes        []store.Vote        `json:"votes"`
	ReviewerRuns []store.ReviewerRun `json:"reviewer_runs"`
	VetoLocked   bool                `json:"veto_locked"`
	VetoActors   []string            `json:"veto_actors,omitempty"`
	MaxRounds    int                 `json:"max_rounds"`
}

// ChangeDetail aggregates full change state for human inspection and Web UI.
type ChangeDetail struct {
	Change       store.Change        `json:"change"`
	Patchsets    []store.Patchset    `json:"patchsets"`
	Threads      []ThreadWithReplies `json:"threads"`
	Votes        []store.Vote        `json:"votes"`
	TodoFixes    []store.TodoFix     `json:"todo_fixes"`
	ReviewerRuns []store.ReviewerRun `json:"reviewer_runs"`
	AuditLogs    []store.AuditLog    `json:"audit_logs"`
	VetoLocked   bool                `json:"veto_locked"`
	MaxRounds    int                 `json:"max_rounds"`
}
