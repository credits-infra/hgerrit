package actions

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/endcredits/hgerrit/internal/core"
	"github.com/endcredits/hgerrit/internal/runner"
)

// Channel identifies whether an invocation arrived via CLI or MCP.
type Channel string

const (
	ChannelCLI Channel = "cli"
	ChannelMCP Channel = "mcp"
)

// Invocation carries caller identity and optional progress reporting callback.
type Invocation struct {
	Channel    Channel
	Role       string
	Actor      string
	ProgressFn func(progress, total float64, message string)
}

// ActionDef is the single source of truth describing an action for both CLI and MCP.
type ActionDef struct {
	Name         string
	CLIName      string
	Description  string
	InputType    reflect.Type
	InputSchema  map[string]any
	FlagSpecs    []FlagSpec
	AllowedRoles map[string]bool
	HumanOnly    bool
	Handler      func(ctx context.Context, inv Invocation, input any) (any, error)
}

// Registry holds all registered actions and enforces role/channel boundaries.
type Registry struct {
	engine  *core.Engine
	byName  map[string]*ActionDef
	byCLI   map[string]*ActionDef
	ordered []*ActionDef
}

// NewRegistry constructs and registers the complete V1 action catalog.
func NewRegistry(eng *core.Engine) *Registry {
	r := &Registry{
		engine: eng,
		byName: make(map[string]*ActionDef),
		byCLI:  make(map[string]*ActionDef),
	}
	r.registerAll()
	return r
}

// List returns all actions sorted by Name.
func (r *Registry) List() []*ActionDef {
	out := make([]*ActionDef, len(r.ordered))
	copy(out, r.ordered)
	return out
}

// ListForChannelRole returns only actions permitted for the given channel and role.
func (r *Registry) ListForChannelRole(ch Channel, role string) []*ActionDef {
	var out []*ActionDef
	for _, a := range r.ordered {
		if a.HumanOnly && ch == ChannelMCP {
			continue
		}
		if !a.AllowedRoles[role] {
			continue
		}
		out = append(out, a)
	}
	return out
}

// GetByName looks up an action by snake_case MCP/registry name.
func (r *Registry) GetByName(name string) (*ActionDef, bool) {
	a, ok := r.byName[name]
	return a, ok
}

// GetByCLI looks up an action by kebab-case CLI subcommand name.
func (r *Registry) GetByCLI(cliName string) (*ActionDef, bool) {
	a, ok := r.byCLI[cliName]
	return a, ok
}

func (r *Registry) authorize(inv Invocation, name string) (*ActionDef, error) {
	a, ok := r.byName[name]
	if !ok {
		return nil, fmt.Errorf("unknown action %q", name)
	}
	if a.HumanOnly && inv.Channel == ChannelMCP {
		return nil, fmt.Errorf("action %q is HumanOnly and forbidden on MCP channel", name)
	}
	if !a.AllowedRoles[inv.Role] {
		return nil, fmt.Errorf("role %q is not allowed to invoke %q", inv.Role, name)
	}
	if inv.Role == core.RoleReviewer && r.engine != nil {
		if err := r.engine.ValidateReviewerActor(inv.Actor); err != nil {
			return nil, err
		}
	}
	return a, nil
}

// Invoke enforces RBAC + HumanOnly rules and executes the named action.
func (r *Registry) Invoke(ctx context.Context, inv Invocation, name string, input any) (any, error) {
	a, err := r.authorize(inv, name)
	if err != nil {
		return nil, err
	}
	return a.Handler(ctx, inv, input)
}

// InvokeJSON decodes raw JSON parameters and invokes the named action.
func (r *Registry) InvokeJSON(ctx context.Context, inv Invocation, name string, raw json.RawMessage) (any, error) {
	a, err := r.authorize(inv, name)
	if err != nil {
		return nil, err
	}
	input, err := DecodeJSON(a.InputType, raw)
	if err != nil {
		return nil, err
	}
	return a.Handler(ctx, inv, input)
}

func register[T any](r *Registry, name, desc string, roles []string, humanOnly bool, fn func(context.Context, Invocation, *T) (any, error)) {
	var zero T
	t := reflect.TypeOf(zero)
	roleSet := make(map[string]bool, len(roles))
	for _, role := range roles {
		roleSet[role] = true
	}
	def := &ActionDef{
		Name:         name,
		CLIName:      strings.ReplaceAll(name, "_", "-"),
		Description:  desc,
		InputType:    t,
		InputSchema:  BuildInputSchema(t),
		FlagSpecs:    BuildFlagSpecs(t),
		AllowedRoles: roleSet,
		HumanOnly:    humanOnly,
		Handler: func(ctx context.Context, inv Invocation, input any) (any, error) {
			return fn(ctx, inv, input.(*T))
		},
	}
	r.byName[def.Name] = def
	r.byCLI[def.CLIName] = def
	r.ordered = append(r.ordered, def)
}

type emptyInput struct{}

type createChangeInput struct {
	Title string `json:"title" flag:"title" required:"true" desc:"Title of the change"`
}

type changeIDInput struct {
	ChangeID string `json:"change_id" flag:"change-id" required:"true" desc:"Target change ID"`
}

type getFileDiffInput struct {
	ChangeID string `json:"change_id" flag:"change-id" required:"true" desc:"Target change ID"`
	FilePath string `json:"file_path" flag:"file-path" required:"true" desc:"Relative repository file path"`
	FromPS   int    `json:"from_ps" flag:"from-ps" desc:"Baseline patchset number (0 for base ref)"`
	ToPS     int    `json:"to_ps" flag:"to-ps" desc:"Target patchset number (0 for current patchset)"`
}

type addThreadInput struct {
	ChangeID string `json:"change_id" flag:"change-id" required:"true" desc:"Target change ID"`
	FilePath string `json:"file_path" flag:"file-path" required:"true" desc:"Relative file path"`
	Line     int    `json:"line" flag:"line" desc:"1-based line number"`
	Body     string `json:"body" flag:"body" required:"true" desc:"Review comment content"`
}

type replyThreadInput struct {
	ThreadID       int64  `json:"thread_id" flag:"thread-id" required:"true" desc:"Target thread ID"`
	Body           string `json:"body" flag:"body" required:"true" desc:"Reply body"`
	Counterexample string `json:"counterexample" flag:"counterexample" desc:"Reproducible counterexample when reviewer insists on a DISPUTED thread"`
}

type voteInput struct {
	ChangeID    string `json:"change_id" flag:"change-id" required:"true" desc:"Target change ID"`
	Score       int    `json:"score" flag:"score" required:"true" desc:"Code-Review score: -2, -1, +1, or +2"`
	Description string `json:"description" flag:"description" desc:"Summary rationale for the vote"`
}

type triageThreadInput struct {
	ThreadID       int64  `json:"thread_id" flag:"thread-id" required:"true" desc:"Target thread ID"`
	Decision       string `json:"decision" flag:"decision" required:"true" desc:"Triage decision: ACCEPT, DISPUTE, or WONTFIX"`
	Rationale      string `json:"rationale" flag:"rationale" desc:"Orchestrator rationale"`
	Evidence       string `json:"evidence" flag:"evidence" desc:"Concrete code line or logical refutation required for DISPUTE"`
	FixInstruction string `json:"fix_instruction" flag:"fix-instruction" desc:"Refined instruction written to TODO_FIX when ACCEPT"`
}

type waitForTriageInput struct {
	ChangeID   string `json:"change_id" flag:"change-id" required:"true" desc:"Target change ID"`
	TimeoutSec int    `json:"timeout_sec" flag:"timeout-sec" default:"90" desc:"Max wait duration in seconds; returns immediately on quorum or escalation. Set to your harness's max tool timeout if immediate wakeup is supported, otherwise omit or keep >= 90."`
}

type humanOverrideInput struct {
	ChangeID    string `json:"change_id" flag:"change-id" required:"true" desc:"Target change ID"`
	Score       int    `json:"score" flag:"score" required:"true" desc:"Human-Override score: +1 (approve) or -1 (reject)"`
	Description string `json:"description" flag:"description" required:"true" desc:"Mandatory explanation recorded in audit log and TODO_FIX"`
}

type reviewerSkipInput struct {
	ChangeID string `json:"change_id" flag:"change-id" required:"true" desc:"Target change ID"`
	Actor    string `json:"actor" flag:"actor" required:"true" desc:"Reviewer actor name to skip"`
}

// WaitForTriageResult is returned by wait_for_triage on wakeup or bounded timeout.
type WaitForTriageResult struct {
	Ready         bool              `json:"ready"`
	ChangeID      string            `json:"change_id"`
	State         string            `json:"state"`
	VotesReceived int               `json:"votes_received"`
	Quorum        int               `json:"quorum"`
	NextPollHint  string            `json:"next_poll_hint,omitempty"`
	TriageInbox   *core.TriageInbox `json:"triage_inbox,omitempty"`
}

func (r *Registry) registerAll() {
	allRoles := []string{core.RoleOrchestrator, core.RoleExecutor, core.RoleReviewer, core.RoleHuman}

	register(r, "create_change", "Initialize a new change anchored at current HEAD",
		[]string{core.RoleOrchestrator, core.RoleHuman}, false,
		func(ctx context.Context, inv Invocation, in *createChangeInput) (any, error) {
			return r.engine.CreateChange(ctx, inv.Actor, in.Title)
		})

	register(r, "list_changes", "List all changes in the repository",
		allRoles, false,
		func(ctx context.Context, inv Invocation, _ *emptyInput) (any, error) {
			return r.engine.ListChanges(ctx)
		})

	register(r, "get_change", "Get full change state, votes, threads, and runs",
		[]string{core.RoleOrchestrator, core.RoleHuman}, false,
		func(ctx context.Context, inv Invocation, in *changeIDInput) (any, error) {
			return r.engine.GetChangeDetail(ctx, in.ChangeID)
		})

	register(r, "upload_patchset", "Capture lossless snapshot, run Verified gate, and dispatch reviewers",
		[]string{core.RoleOrchestrator, core.RoleExecutor, core.RoleHuman}, false,
		func(ctx context.Context, inv Invocation, in *changeIDInput) (any, error) {
			return r.engine.UploadPatchset(ctx, inv.Actor, in.ChangeID)
		})

	register(r, "get_todo_fix", "Get isolated TODO_FIX items for Code Executor",
		[]string{core.RoleOrchestrator, core.RoleExecutor, core.RoleHuman}, false,
		func(ctx context.Context, inv Invocation, in *changeIDInput) (any, error) {
			return r.engine.GetTodoFix(ctx, in.ChangeID)
		})

	register(r, "get_inbox", "Get diff stats, interdiff, worktree path, and allowed threads for Reviewer",
		[]string{core.RoleReviewer, core.RoleHuman}, false,
		func(ctx context.Context, inv Invocation, in *changeIDInput) (any, error) {
			return r.engine.GetInbox(ctx, inv.Actor, in.ChangeID)
		})

	register(r, "get_file_diff", "Get unified diff for a specific file between patchsets",
		[]string{core.RoleOrchestrator, core.RoleReviewer, core.RoleHuman}, false,
		func(ctx context.Context, inv Invocation, in *getFileDiffInput) (any, error) {
			diff, err := r.engine.GetFileDiff(ctx, in.ChangeID, in.FilePath, in.FromPS, in.ToPS)
			if err != nil {
				return nil, err
			}
			return map[string]any{"file_path": in.FilePath, "diff": diff}, nil
		})

	register(r, "get_triage_inbox", "Get complete triage synthesis for Code Orchestrator",
		[]string{core.RoleOrchestrator, core.RoleHuman}, false,
		func(ctx context.Context, inv Invocation, in *changeIDInput) (any, error) {
			return r.engine.GetTriageInbox(ctx, in.ChangeID)
		})

	register(r, "add_thread", "Create a line-level review thread on the active patchset",
		[]string{core.RoleReviewer, core.RoleHuman}, false,
		func(ctx context.Context, inv Invocation, in *addThreadInput) (any, error) {
			return r.engine.AddThread(ctx, inv.Actor, in.ChangeID, in.FilePath, in.Line, in.Body)
		})

	register(r, "reply_thread", "Reply to an existing review thread",
		[]string{core.RoleOrchestrator, core.RoleReviewer, core.RoleHuman}, false,
		func(ctx context.Context, inv Invocation, in *replyThreadInput) (any, error) {
			return r.engine.ReplyThread(ctx, inv.Actor, inv.Role, in.ThreadID, in.Body, in.Counterexample)
		})

	register(r, "vote", "Cast a Code-Review vote (-2, -1, +1, +2) on the current patchset",
		[]string{core.RoleReviewer}, false,
		func(ctx context.Context, inv Invocation, in *voteInput) (any, error) {
			return r.engine.Vote(ctx, inv.Actor, in.ChangeID, in.Score, in.Description)
		})

	register(r, "triage_thread", "Record Orchestrator triage decision (ACCEPT, DISPUTE, WONTFIX)",
		[]string{core.RoleOrchestrator, core.RoleHuman}, false,
		func(ctx context.Context, inv Invocation, in *triageThreadInput) (any, error) {
			return r.engine.TriageThread(ctx, inv.Actor, in.ThreadID, in.Decision, in.Rationale, in.Evidence, in.FixInstruction)
		})

	register(r, "finalize_triage", "Finalize triaged threads and advance change state",
		[]string{core.RoleOrchestrator, core.RoleHuman}, false,
		func(ctx context.Context, inv Invocation, in *changeIDInput) (any, error) {
			return r.engine.FinalizeTriage(ctx, inv.Actor, in.ChangeID)
		})

	register(r, "wait_for_triage", "Wait for review quorum or human escalation (returns immediately when ready; set timeout_sec to harness max if early wakeup is supported, otherwise >= 90s)",
		[]string{core.RoleOrchestrator, core.RoleHuman}, false,
		func(ctx context.Context, inv Invocation, in *waitForTriageInput) (any, error) {
			return r.waitForTriage(ctx, inv, in)
		})

	register(r, "human_override", "Execute Human-Override (+1 approve / -1 reject) with mandatory description",
		[]string{core.RoleHuman}, true,
		func(ctx context.Context, inv Invocation, in *humanOverrideInput) (any, error) {
			return r.engine.HumanOverride(ctx, inv.Actor, in.ChangeID, in.Score, in.Description)
		})

	register(r, "reviewer_skip", "Skip a stalled reviewer actor and re-evaluate quorum",
		[]string{core.RoleHuman}, true,
		func(ctx context.Context, inv Invocation, in *reviewerSkipInput) (any, error) {
			return r.engine.SkipReviewer(ctx, inv.Actor, in.ChangeID, in.Actor)
		})

	register(r, "export_md", "Export Markdown review summary for PR descriptions",
		[]string{core.RoleOrchestrator, core.RoleHuman}, false,
		func(ctx context.Context, inv Invocation, in *changeIDInput) (any, error) {
			md, err := r.engine.ExportMarkdown(ctx, in.ChangeID)
			if err != nil {
				return nil, err
			}
			return map[string]any{"change_id": in.ChangeID, "markdown": md}, nil
		})

	register(r, "close_change", "Clean up change refs/worktrees and mark CLOSED",
		[]string{core.RoleHuman}, true,
		func(ctx context.Context, inv Invocation, in *changeIDInput) (any, error) {
			return r.engine.CloseChange(ctx, inv.Actor, in.ChangeID)
		})

	register(r, "gc", "Garbage-collect orphan worktree directories",
		[]string{core.RoleHuman}, true,
		func(ctx context.Context, inv Invocation, _ *emptyInput) (any, error) {
			removed, err := r.engine.GC(ctx)
			if err != nil {
				return nil, err
			}
			return map[string]any{"removed": removed}, nil
		})

	sort.Slice(r.ordered, func(i, j int) bool {
		return r.ordered[i].Name < r.ordered[j].Name
	})
}

func (r *Registry) waitForTriage(ctx context.Context, inv Invocation, in *waitForTriageInput) (WaitForTriageResult, error) {
	timeoutSec := in.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = 90
	}

	events, unsub := r.engine.Broker.Subscribe(in.ChangeID)
	defer unsub()

	check := func() (WaitForTriageResult, bool, error) {
		ch, err := r.engine.Store.GetChange(ctx, in.ChangeID)
		if err != nil {
			return WaitForTriageResult{}, false, err
		}
		votes, err := r.engine.Store.ListVotes(ctx, in.ChangeID)
		if err != nil {
			return WaitForTriageResult{}, false, err
		}
		voteCount := 0
		for _, v := range votes {
			if v.PSNum == ch.CurrentPS && v.Axis == core.AxisCodeReview {
				voteCount++
			}
		}

		res := WaitForTriageResult{
			ChangeID:      ch.ID,
			State:         ch.State,
			VotesReceived: voteCount,
			Quorum:        r.engine.Config.Quorum,
		}
		switch ch.State {
		case core.StateTriage, core.StateNeedsHuman, core.StateLGTM, core.StateExecutorFixing:
			res.Ready = true
			if ch.CurrentPS > 0 {
				inbox, err := r.engine.GetTriageInbox(ctx, ch.ID)
				if err == nil {
					res.TriageInbox = &inbox
				}
			}
			return res, true, nil
		default:
			return res, false, nil
		}
	}

	lastVotes := -1
	reportProgress := func(res WaitForTriageResult) {
		if inv.ProgressFn == nil || res.VotesReceived == lastVotes {
			return
		}
		lastVotes = res.VotesReceived
		inv.ProgressFn(float64(res.VotesReceived), float64(res.Quorum), fmt.Sprintf("state=%s votes=%d/%d", res.State, res.VotesReceived, res.Quorum))
	}

	res, ready, err := check()
	if err != nil {
		return WaitForTriageResult{}, err
	}
	if ready {
		return res, nil
	}
	reportProgress(res)

	deadline := time.NewTimer(time.Duration(timeoutSec) * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return WaitForTriageResult{}, ctx.Err()
		case <-deadline.C:
			res, ready, err := check()
			if err != nil {
				return WaitForTriageResult{}, err
			}
			if !ready {
				res.NextPollHint = fmt.Sprintf("call wait_for_triage again for change_id=%s", in.ChangeID)
			}
			return res, nil
		case ev := <-events:
			if ev.Type == runner.EventState || ev.Type == runner.EventVote || ev.Type == runner.EventRunStatus {
				res, ready, err := check()
				if err != nil {
					return WaitForTriageResult{}, err
				}
				if ready {
					return res, nil
				}
				reportProgress(res)
			}
		case <-ticker.C:
			res, ready, err := check()
			if err != nil {
				return WaitForTriageResult{}, err
			}
			if ready {
				return res, nil
			}
			reportProgress(res)
		}
	}
}
