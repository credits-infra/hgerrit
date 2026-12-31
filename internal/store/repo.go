package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

var ErrNotFound = errors.New("not found")

func nowRFC3339() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}

type Change struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	State     string `json:"state"`
	Round     int    `json:"round"`
	CurrentPS int    `json:"current_ps"`
	BaseRef   string `json:"base_ref"`
	BaseSHA   string `json:"base_sha"`
	CreatedBy string `json:"created_by"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

type Patchset struct {
	ID            int64  `json:"id"`
	ChangeID      string `json:"change_id"`
	PSNum         int    `json:"ps_num"`
	RefName       string `json:"ref_name"`
	CommitSHA     string `json:"commit_sha"`
	TreeSHA       string `json:"tree_sha"`
	WorktreePath  string `json:"worktree_path"`
	VerifiedScore int    `json:"verified_score"`
	CreatedAt     string `json:"created_at"`
}

type Thread struct {
	ID              int64  `json:"id"`
	ChangeID        string `json:"change_id"`
	PSNum           int    `json:"ps_num"`
	Author          string `json:"author"`
	FilePath        string `json:"file_path"`
	Line            int    `json:"line"`
	Body            string `json:"body"`
	Status          string `json:"status"`
	TriageDecision  string `json:"triage_decision,omitempty"`
	TriageRationale string `json:"triage_rationale,omitempty"`
	TriageEvidence  string `json:"triage_evidence,omitempty"`
	CreatedAt       string `json:"created_at"`
	UpdatedAt       string `json:"updated_at"`
}

type ThreadReply struct {
	ID             int64  `json:"id"`
	ThreadID       int64  `json:"thread_id"`
	Author         string `json:"author"`
	Role           string `json:"role"`
	Body           string `json:"body"`
	Counterexample string `json:"counterexample,omitempty"`
	CreatedAt      string `json:"created_at"`
}

type Vote struct {
	ID          int64  `json:"id"`
	ChangeID    string `json:"change_id"`
	PSNum       int    `json:"ps_num"`
	Actor       string `json:"actor"`
	Axis        string `json:"axis"`
	Score       int    `json:"score"`
	Description string `json:"description,omitempty"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
}

type TodoFix struct {
	ID          int64  `json:"id"`
	ChangeID    string `json:"change_id"`
	PSNum       int    `json:"ps_num"`
	Priority    string `json:"priority"`
	Source      string `json:"source"`
	FilePath    string `json:"file_path,omitempty"`
	Line        int    `json:"line,omitempty"`
	Instruction string `json:"instruction"`
	Status      string `json:"status"`
	CreatedAt   string `json:"created_at"`
}

type ReviewerRun struct {
	ID         int64  `json:"id"`
	ChangeID   string `json:"change_id"`
	PSNum      int    `json:"ps_num"`
	Actor      string `json:"actor"`
	Driver     string `json:"driver"`
	Status     string `json:"status"`
	ExitCode   int    `json:"exit_code"`
	DurationMs int64  `json:"duration_ms"`
	LogPath    string `json:"log_path,omitempty"`
	Skipped    bool   `json:"skipped"`
	StartedAt  string `json:"started_at"`
	FinishedAt string `json:"finished_at,omitempty"`
}

type AuditLog struct {
	ID        int64  `json:"id"`
	ChangeID  string `json:"change_id"`
	Actor     string `json:"actor"`
	Role      string `json:"role"`
	Action    string `json:"action"`
	Detail    string `json:"detail"`
	CreatedAt string `json:"created_at"`
}

// TableSnapshot captures full table state for parity verification.
type TableSnapshot struct {
	Changes       []Change      `json:"changes"`
	Patchsets     []Patchset    `json:"patchsets"`
	Threads       []Thread      `json:"threads"`
	ThreadReplies []ThreadReply `json:"thread_replies"`
	Votes         []Vote        `json:"votes"`
	TodoFixes     []TodoFix     `json:"todo_fixes"`
	ReviewerRuns  []ReviewerRun `json:"reviewer_runs"`
	AuditLogs     []AuditLog    `json:"audit_logs"`
}

func (s *Store) CreateChange(ctx context.Context, c Change) (Change, error) {
	now := nowRFC3339()
	if c.CreatedAt == "" {
		c.CreatedAt = now
	}
	if c.UpdatedAt == "" {
		c.UpdatedAt = now
	}
	err := s.WithImmediateTx(ctx, func(tx *Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO changes (id, title, state, round, current_ps, base_ref, base_sha, created_by, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			c.ID, c.Title, c.State, c.Round, c.CurrentPS, c.BaseRef, c.BaseSHA, c.CreatedBy, c.CreatedAt, c.UpdatedAt,
		)
		return err
	})
	return c, err
}

func (s *Store) GetChange(ctx context.Context, id string) (Change, error) {
	var c Change
	err := s.db.QueryRowContext(ctx,
		`SELECT id, title, state, round, current_ps, base_ref, base_sha, created_by, created_at, updated_at
		 FROM changes WHERE id = ?`, id,
	).Scan(&c.ID, &c.Title, &c.State, &c.Round, &c.CurrentPS, &c.BaseRef, &c.BaseSHA, &c.CreatedBy, &c.CreatedAt, &c.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Change{}, fmt.Errorf("change %q: %w", id, ErrNotFound)
	}
	return c, err
}

func (s *Store) ListChanges(ctx context.Context) ([]Change, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, title, state, round, current_ps, base_ref, base_sha, created_by, created_at, updated_at
		 FROM changes ORDER BY created_at ASC, id ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Change
	for rows.Next() {
		var c Change
		if err := rows.Scan(&c.ID, &c.Title, &c.State, &c.Round, &c.CurrentPS, &c.BaseRef, &c.BaseSHA, &c.CreatedBy, &c.CreatedAt, &c.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) UpdateChangeStateTx(ctx context.Context, tx *Tx, id, state string, round, currentPS int) error {
	res, err := tx.ExecContext(ctx,
		`UPDATE changes SET state = ?, round = ?, current_ps = ?, updated_at = ? WHERE id = ?`,
		state, round, currentPS, nowRFC3339(), id,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("change %q: %w", id, ErrNotFound)
	}
	return nil
}

func (s *Store) UpdateChangeState(ctx context.Context, id, state string, round, currentPS int) error {
	return s.WithImmediateTx(ctx, func(tx *Tx) error {
		return s.UpdateChangeStateTx(ctx, tx, id, state, round, currentPS)
	})
}

func (s *Store) InsertPatchsetTx(ctx context.Context, tx *Tx, p Patchset) (Patchset, error) {
	if p.CreatedAt == "" {
		p.CreatedAt = nowRFC3339()
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO patchsets (change_id, ps_num, ref_name, commit_sha, tree_sha, worktree_path, verified_score, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		p.ChangeID, p.PSNum, p.RefName, p.CommitSHA, p.TreeSHA, p.WorktreePath, p.VerifiedScore, p.CreatedAt,
	)
	if err != nil {
		return Patchset{}, err
	}
	p.ID, _ = res.LastInsertId()
	return p, nil
}

func (s *Store) SetPatchsetVerified(ctx context.Context, changeID string, psNum, score int) error {
	return s.WithImmediateTx(ctx, func(tx *Tx) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE patchsets SET verified_score = ? WHERE change_id = ? AND ps_num = ?`,
			score, changeID, psNum,
		)
		return err
	})
}

func (s *Store) GetPatchset(ctx context.Context, changeID string, psNum int) (Patchset, error) {
	var p Patchset
	err := s.db.QueryRowContext(ctx,
		`SELECT id, change_id, ps_num, ref_name, commit_sha, tree_sha, worktree_path, verified_score, created_at
		 FROM patchsets WHERE change_id = ? AND ps_num = ?`, changeID, psNum,
	).Scan(&p.ID, &p.ChangeID, &p.PSNum, &p.RefName, &p.CommitSHA, &p.TreeSHA, &p.WorktreePath, &p.VerifiedScore, &p.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Patchset{}, fmt.Errorf("patchset %s ps%d: %w", changeID, psNum, ErrNotFound)
	}
	return p, err
}

func (s *Store) ListPatchsets(ctx context.Context, changeID string) ([]Patchset, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, change_id, ps_num, ref_name, commit_sha, tree_sha, worktree_path, verified_score, created_at
		 FROM patchsets WHERE change_id = ? ORDER BY ps_num ASC`, changeID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Patchset
	for rows.Next() {
		var p Patchset
		if err := rows.Scan(&p.ID, &p.ChangeID, &p.PSNum, &p.RefName, &p.CommitSHA, &p.TreeSHA, &p.WorktreePath, &p.VerifiedScore, &p.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) CreateThread(ctx context.Context, th Thread) (Thread, error) {
	now := nowRFC3339()
	th.CreatedAt = now
	th.UpdatedAt = now
	err := s.WithImmediateTx(ctx, func(tx *Tx) error {
		res, err := tx.ExecContext(ctx,
			`INSERT INTO threads (change_id, ps_num, author, file_path, line, body, status, triage_decision, triage_rationale, triage_evidence, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			th.ChangeID, th.PSNum, th.Author, th.FilePath, th.Line, th.Body, th.Status, th.TriageDecision, th.TriageRationale, th.TriageEvidence, th.CreatedAt, th.UpdatedAt,
		)
		if err != nil {
			return err
		}
		th.ID, _ = res.LastInsertId()
		return nil
	})
	return th, err
}

func (s *Store) GetThread(ctx context.Context, id int64) (Thread, error) {
	var th Thread
	err := s.db.QueryRowContext(ctx,
		`SELECT id, change_id, ps_num, author, file_path, line, body, status, triage_decision, triage_rationale, triage_evidence, created_at, updated_at
		 FROM threads WHERE id = ?`, id,
	).Scan(&th.ID, &th.ChangeID, &th.PSNum, &th.Author, &th.FilePath, &th.Line, &th.Body, &th.Status, &th.TriageDecision, &th.TriageRationale, &th.TriageEvidence, &th.CreatedAt, &th.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Thread{}, fmt.Errorf("thread %d: %w", id, ErrNotFound)
	}
	return th, err
}

func (s *Store) ListThreads(ctx context.Context, changeID string) ([]Thread, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, change_id, ps_num, author, file_path, line, body, status, triage_decision, triage_rationale, triage_evidence, created_at, updated_at
		 FROM threads WHERE change_id = ? ORDER BY id ASC`, changeID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Thread
	for rows.Next() {
		var th Thread
		if err := rows.Scan(&th.ID, &th.ChangeID, &th.PSNum, &th.Author, &th.FilePath, &th.Line, &th.Body, &th.Status, &th.TriageDecision, &th.TriageRationale, &th.TriageEvidence, &th.CreatedAt, &th.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, th)
	}
	return out, rows.Err()
}

func (s *Store) UpdateThreadTriage(ctx context.Context, id int64, status, decision, rationale, evidence string) error {
	return s.WithImmediateTx(ctx, func(tx *Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE threads SET status = ?, triage_decision = ?, triage_rationale = ?, triage_evidence = ?, updated_at = ? WHERE id = ?`,
			status, decision, rationale, evidence, nowRFC3339(), id,
		)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return fmt.Errorf("thread %d: %w", id, ErrNotFound)
		}
		return nil
	})
}

func (s *Store) AddThreadReply(ctx context.Context, r ThreadReply) (ThreadReply, error) {
	r.CreatedAt = nowRFC3339()
	err := s.WithImmediateTx(ctx, func(tx *Tx) error {
		res, err := tx.ExecContext(ctx,
			`INSERT INTO thread_replies (thread_id, author, role, body, counterexample, created_at)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			r.ThreadID, r.Author, r.Role, r.Body, r.Counterexample, r.CreatedAt,
		)
		if err != nil {
			return err
		}
		r.ID, _ = res.LastInsertId()
		return nil
	})
	return r, err
}

func (s *Store) ListThreadReplies(ctx context.Context, changeID string) ([]ThreadReply, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT tr.id, tr.thread_id, tr.author, tr.role, tr.body, tr.counterexample, tr.created_at
		 FROM thread_replies tr
		 JOIN threads t ON t.id = tr.thread_id
		 WHERE t.change_id = ?
		 ORDER BY tr.id ASC`, changeID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ThreadReply
	for rows.Next() {
		var r ThreadReply
		if err := rows.Scan(&r.ID, &r.ThreadID, &r.Author, &r.Role, &r.Body, &r.Counterexample, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) UpsertVote(ctx context.Context, v Vote) (Vote, error) {
	now := nowRFC3339()
	v.CreatedAt = now
	v.UpdatedAt = now
	err := s.WithImmediateTx(ctx, func(tx *Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO votes (change_id, ps_num, actor, axis, score, description, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(change_id, ps_num, actor, axis) DO UPDATE SET
			   score = excluded.score,
			   description = excluded.description,
			   updated_at = excluded.updated_at`,
			v.ChangeID, v.PSNum, v.Actor, v.Axis, v.Score, v.Description, v.CreatedAt, v.UpdatedAt,
		)
		if err != nil {
			return err
		}
		return tx.QueryRowContext(ctx,
			`SELECT id, created_at, updated_at FROM votes WHERE change_id = ? AND ps_num = ? AND actor = ? AND axis = ?`,
			v.ChangeID, v.PSNum, v.Actor, v.Axis,
		).Scan(&v.ID, &v.CreatedAt, &v.UpdatedAt)
	})
	return v, err
}

func (s *Store) ListVotes(ctx context.Context, changeID string) ([]Vote, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, change_id, ps_num, actor, axis, score, description, created_at, updated_at
		 FROM votes WHERE change_id = ? ORDER BY ps_num ASC, id ASC`, changeID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Vote
	for rows.Next() {
		var v Vote
		if err := rows.Scan(&v.ID, &v.ChangeID, &v.PSNum, &v.Actor, &v.Axis, &v.Score, &v.Description, &v.CreatedAt, &v.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Store) AddTodoFix(ctx context.Context, f TodoFix) (TodoFix, error) {
	f.CreatedAt = nowRFC3339()
	err := s.WithImmediateTx(ctx, func(tx *Tx) error {
		res, err := tx.ExecContext(ctx,
			`INSERT INTO todo_fixes (change_id, ps_num, priority, source, file_path, line, instruction, status, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			f.ChangeID, f.PSNum, f.Priority, f.Source, f.FilePath, f.Line, f.Instruction, f.Status, f.CreatedAt,
		)
		if err != nil {
			return err
		}
		f.ID, _ = res.LastInsertId()
		return nil
	})
	return f, err
}

func (s *Store) ListTodoFixes(ctx context.Context, changeID string) ([]TodoFix, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, change_id, ps_num, priority, source, file_path, line, instruction, status, created_at
		 FROM todo_fixes WHERE change_id = ? ORDER BY id ASC`, changeID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TodoFix
	for rows.Next() {
		var f TodoFix
		if err := rows.Scan(&f.ID, &f.ChangeID, &f.PSNum, &f.Priority, &f.Source, &f.FilePath, &f.Line, &f.Instruction, &f.Status, &f.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *Store) ResolveOpenTodoFixes(ctx context.Context, changeID string) error {
	return s.WithImmediateTx(ctx, func(tx *Tx) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE todo_fixes SET status = 'DONE' WHERE change_id = ? AND status = 'OPEN'`,
			changeID,
		)
		return err
	})
}

func (s *Store) UpsertReviewerRun(ctx context.Context, r ReviewerRun) (ReviewerRun, error) {
	if r.StartedAt == "" {
		r.StartedAt = nowRFC3339()
	}
	skippedInt := 0
	if r.Skipped {
		skippedInt = 1
	}
	err := s.WithImmediateTx(ctx, func(tx *Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO reviewer_runs (change_id, ps_num, actor, driver, status, exit_code, duration_ms, log_path, skipped, started_at, finished_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(change_id, ps_num, actor) DO UPDATE SET
			   driver = excluded.driver,
			   status = excluded.status,
			   exit_code = excluded.exit_code,
			   duration_ms = excluded.duration_ms,
			   log_path = excluded.log_path,
			   skipped = excluded.skipped,
			   started_at = CASE WHEN excluded.status = 'RUNNING' THEN excluded.started_at ELSE reviewer_runs.started_at END,
			   finished_at = excluded.finished_at`,
			r.ChangeID, r.PSNum, r.Actor, r.Driver, r.Status, r.ExitCode, r.DurationMs, r.LogPath, skippedInt, r.StartedAt, r.FinishedAt,
		)
		if err != nil {
			return err
		}
		return tx.QueryRowContext(ctx,
			`SELECT id FROM reviewer_runs WHERE change_id = ? AND ps_num = ? AND actor = ?`,
			r.ChangeID, r.PSNum, r.Actor,
		).Scan(&r.ID)
	})
	return r, err
}

func (s *Store) ListReviewerRuns(ctx context.Context, changeID string, psNum int) ([]ReviewerRun, error) {
	query := `SELECT id, change_id, ps_num, actor, driver, status, exit_code, duration_ms, log_path, skipped, started_at, finished_at
		 FROM reviewer_runs WHERE change_id = ?`
	args := []any{changeID}
	if psNum > 0 {
		query += ` AND ps_num = ?`
		args = append(args, psNum)
	}
	query += ` ORDER BY ps_num ASC, id ASC`

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReviewerRun
	for rows.Next() {
		var r ReviewerRun
		var skippedInt int
		if err := rows.Scan(&r.ID, &r.ChangeID, &r.PSNum, &r.Actor, &r.Driver, &r.Status, &r.ExitCode, &r.DurationMs, &r.LogPath, &skippedInt, &r.StartedAt, &r.FinishedAt); err != nil {
			return nil, err
		}
		r.Skipped = skippedInt != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// MarkSubagentRunDone atomically transitions a pending subagent reviewer run to DONE
// without overwriting rows concurrently marked SKIPPED or already DONE.
func (s *Store) MarkSubagentRunDone(ctx context.Context, changeID string, psNum int, actor string, finishedAt time.Time) (updated bool, durationMs int64, err error) {
	finishedStr := finishedAt.UTC().Format(time.RFC3339Nano)
	err = s.WithImmediateTx(ctx, func(tx *Tx) error {
		var startedStr string
		scanErr := tx.QueryRowContext(ctx,
			`SELECT started_at FROM reviewer_runs
			 WHERE change_id = ? AND ps_num = ? AND actor = ? AND driver = 'subagent' AND skipped = 0 AND status = 'PENDING'`,
			changeID, psNum, actor,
		).Scan(&startedStr)
		if errors.Is(scanErr, sql.ErrNoRows) {
			return nil
		}
		if scanErr != nil {
			return scanErr
		}
		if startedAt, parseErr := time.Parse(time.RFC3339Nano, startedStr); parseErr == nil {
			if dur := finishedAt.UTC().Sub(startedAt).Milliseconds(); dur >= 0 {
				durationMs = dur
			}
		}
		res, execErr := tx.ExecContext(ctx,
			`UPDATE reviewer_runs
			 SET status = 'DONE', finished_at = ?, duration_ms = ?
			 WHERE change_id = ? AND ps_num = ? AND actor = ? AND driver = 'subagent' AND skipped = 0 AND status = 'PENDING'`,
			finishedStr, durationMs, changeID, psNum, actor,
		)
		if execErr != nil {
			return execErr
		}
		affected, _ := res.RowsAffected()
		updated = affected > 0
		return nil
	})
	return updated, durationMs, err
}

func (s *Store) MarkReviewerSkipped(ctx context.Context, changeID string, psNum int, actor string) error {
	return s.WithImmediateTx(ctx, func(tx *Tx) error {
		now := nowRFC3339()
		_, err := tx.ExecContext(ctx,
			`INSERT INTO reviewer_runs (change_id, ps_num, actor, driver, status, skipped, started_at, finished_at)
			 VALUES (?, ?, ?, 'subagent', 'SKIPPED', 1, ?, ?)
			 ON CONFLICT(change_id, ps_num, actor) DO UPDATE SET
			   skipped = 1,
			   status = 'SKIPPED',
			   finished_at = excluded.finished_at`,
			changeID, psNum, actor, now, now,
		)
		return err
	})
}

func (s *Store) AddAuditLog(ctx context.Context, a AuditLog) (AuditLog, error) {
	a.CreatedAt = nowRFC3339()
	err := s.WithImmediateTx(ctx, func(tx *Tx) error {
		res, err := tx.ExecContext(ctx,
			`INSERT INTO audit_logs (change_id, actor, role, action, detail, created_at)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			a.ChangeID, a.Actor, a.Role, a.Action, a.Detail, a.CreatedAt,
		)
		if err != nil {
			return err
		}
		a.ID, _ = res.LastInsertId()
		return nil
	})
	return a, err
}

func (s *Store) ListAuditLogs(ctx context.Context, changeID string) ([]AuditLog, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, change_id, actor, role, action, detail, created_at
		 FROM audit_logs WHERE change_id = ? ORDER BY id ASC`, changeID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditLog
	for rows.Next() {
		var a AuditLog
		if err := rows.Scan(&a.ID, &a.ChangeID, &a.Actor, &a.Role, &a.Action, &a.Detail, &a.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// SnapshotAllTables returns deterministic full snapshots of all tables for parity tests.
func (s *Store) SnapshotAllTables(ctx context.Context) (TableSnapshot, error) {
	var snap TableSnapshot
	var err error
	if snap.Changes, err = s.ListChanges(ctx); err != nil {
		return snap, err
	}

	rows, err := s.db.QueryContext(ctx, `SELECT id, change_id, ps_num, ref_name, commit_sha, tree_sha, worktree_path, verified_score, created_at FROM patchsets ORDER BY id ASC`)
	if err != nil {
		return snap, err
	}
	for rows.Next() {
		var p Patchset
		if err := rows.Scan(&p.ID, &p.ChangeID, &p.PSNum, &p.RefName, &p.CommitSHA, &p.TreeSHA, &p.WorktreePath, &p.VerifiedScore, &p.CreatedAt); err != nil {
			rows.Close()
			return snap, err
		}
		snap.Patchsets = append(snap.Patchsets, p)
	}
	rows.Close()

	rows, err = s.db.QueryContext(ctx, `SELECT id, change_id, ps_num, author, file_path, line, body, status, triage_decision, triage_rationale, triage_evidence, created_at, updated_at FROM threads ORDER BY id ASC`)
	if err != nil {
		return snap, err
	}
	for rows.Next() {
		var th Thread
		if err := rows.Scan(&th.ID, &th.ChangeID, &th.PSNum, &th.Author, &th.FilePath, &th.Line, &th.Body, &th.Status, &th.TriageDecision, &th.TriageRationale, &th.TriageEvidence, &th.CreatedAt, &th.UpdatedAt); err != nil {
			rows.Close()
			return snap, err
		}
		snap.Threads = append(snap.Threads, th)
	}
	rows.Close()

	rows, err = s.db.QueryContext(ctx, `SELECT id, thread_id, author, role, body, counterexample, created_at FROM thread_replies ORDER BY id ASC`)
	if err != nil {
		return snap, err
	}
	for rows.Next() {
		var r ThreadReply
		if err := rows.Scan(&r.ID, &r.ThreadID, &r.Author, &r.Role, &r.Body, &r.Counterexample, &r.CreatedAt); err != nil {
			rows.Close()
			return snap, err
		}
		snap.ThreadReplies = append(snap.ThreadReplies, r)
	}
	rows.Close()

	rows, err = s.db.QueryContext(ctx, `SELECT id, change_id, ps_num, actor, axis, score, description, created_at, updated_at FROM votes ORDER BY id ASC`)
	if err != nil {
		return snap, err
	}
	for rows.Next() {
		var v Vote
		if err := rows.Scan(&v.ID, &v.ChangeID, &v.PSNum, &v.Actor, &v.Axis, &v.Score, &v.Description, &v.CreatedAt, &v.UpdatedAt); err != nil {
			rows.Close()
			return snap, err
		}
		snap.Votes = append(snap.Votes, v)
	}
	rows.Close()

	rows, err = s.db.QueryContext(ctx, `SELECT id, change_id, ps_num, priority, source, file_path, line, instruction, status, created_at FROM todo_fixes ORDER BY id ASC`)
	if err != nil {
		return snap, err
	}
	for rows.Next() {
		var f TodoFix
		if err := rows.Scan(&f.ID, &f.ChangeID, &f.PSNum, &f.Priority, &f.Source, &f.FilePath, &f.Line, &f.Instruction, &f.Status, &f.CreatedAt); err != nil {
			rows.Close()
			return snap, err
		}
		snap.TodoFixes = append(snap.TodoFixes, f)
	}
	rows.Close()

	rows, err = s.db.QueryContext(ctx, `SELECT id, change_id, ps_num, actor, driver, status, exit_code, duration_ms, log_path, skipped, started_at, finished_at FROM reviewer_runs ORDER BY id ASC`)
	if err != nil {
		return snap, err
	}
	for rows.Next() {
		var r ReviewerRun
		var skippedInt int
		if err := rows.Scan(&r.ID, &r.ChangeID, &r.PSNum, &r.Actor, &r.Driver, &r.Status, &r.ExitCode, &r.DurationMs, &r.LogPath, &skippedInt, &r.StartedAt, &r.FinishedAt); err != nil {
			rows.Close()
			return snap, err
		}
		r.Skipped = skippedInt != 0
		snap.ReviewerRuns = append(snap.ReviewerRuns, r)
	}
	rows.Close()

	rows, err = s.db.QueryContext(ctx, `SELECT id, change_id, actor, role, action, detail, created_at FROM audit_logs ORDER BY id ASC`)
	if err != nil {
		return snap, err
	}
	for rows.Next() {
		var a AuditLog
		if err := rows.Scan(&a.ID, &a.ChangeID, &a.Actor, &a.Role, &a.Action, &a.Detail, &a.CreatedAt); err != nil {
			rows.Close()
			return snap, err
		}
		snap.AuditLogs = append(snap.AuditLogs, a)
	}
	rows.Close()

	return snap, nil
}
