package store

import (
	"context"
	"fmt"
	"sync"
	"testing"
)

func TestOpenPragmasAndForeignKeys(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer s.Close()

	ctx := context.Background()
	jm, bt, fk, err := s.Pragmas(ctx)
	if err != nil {
		t.Fatalf("Pragmas failed: %v", err)
	}
	if jm != "wal" || bt != 5000 || fk != 1 {
		t.Fatalf("unexpected pragmas: journal_mode=%q busy_timeout=%d foreign_keys=%d", jm, bt, fk)
	}

	// Foreign key violation must be rejected.
	_, err = s.CreateThread(ctx, Thread{
		ChangeID: "non-existent",
		PSNum:    1,
		Author:   "kimi",
		FilePath: "main.go",
		Line:     10,
		Body:     "bug",
		Status:   "OPEN",
	})
	if err == nil {
		t.Fatal("expected foreign key error for non-existent change_id")
	}
}

func TestConcurrentImmediateTxWrites(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	ctx := context.Background()
	_, err = s.CreateChange(ctx, Change{
		ID:        "chg-conc",
		Title:     "Concurrent writes",
		State:     "IN_REVIEW",
		Round:     1,
		CurrentPS: 1,
		BaseRef:   "refs/hgerrit/chg-conc/base",
		BaseSHA:   "abc123",
		CreatedBy: "orch",
	})
	if err != nil {
		t.Fatal(err)
	}

	const workers = 12
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, err := s.AddAuditLog(ctx, AuditLog{
				ChangeID: "chg-conc",
				Actor:    fmt.Sprintf("actor-%d", idx),
				Role:     "reviewer",
				Action:   "vote",
				Detail:   "ok",
			})
			if err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Fatalf("concurrent write failed: %v", err)
	}

	logs, err := s.ListAuditLogs(ctx, "chg-conc")
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != workers {
		t.Fatalf("expected %d audit logs, got %d", workers, len(logs))
	}

	snap, err := s.SnapshotAllTables(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Changes) != 1 || len(snap.AuditLogs) != workers {
		t.Fatalf("unexpected snapshot counts: changes=%d audits=%d", len(snap.Changes), len(snap.AuditLogs))
	}
}

func TestUpsertReviewerRunRefreshesStartedAtOnlyWhenRunning(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	ctx := context.Background()
	if _, err := s.CreateChange(ctx, Change{
		ID:        "chg-run-ts",
		Title:     "Run start timestamp test",
		State:     "IN_REVIEW",
		Round:     1,
		CurrentPS: 1,
		BaseRef:   "refs/hgerrit/chg-run-ts/base",
		BaseSHA:   "abc123",
		CreatedBy: "orch",
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Initial RUNNING insert stores first started_at.
	firstStart := "2026-12-31T01:00:00Z"
	if _, err := s.UpsertReviewerRun(ctx, ReviewerRun{
		ChangeID:  "chg-run-ts",
		PSNum:     1,
		Actor:     "pi",
		Driver:    "exec",
		Status:    "RUNNING",
		StartedAt: firstStart,
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Terminal DONE update preserves first started_at even if StartedAt is supplied.
	if _, err := s.UpsertReviewerRun(ctx, ReviewerRun{
		ChangeID:   "chg-run-ts",
		PSNum:      1,
		Actor:      "pi",
		Driver:     "exec",
		Status:     "DONE",
		DurationMs: 5000,
		StartedAt:  "2026-12-31T01:00:05Z",
		FinishedAt: "2026-12-31T01:00:05Z",
	}); err != nil {
		t.Fatal(err)
	}
	runs, err := s.ListReviewerRuns(ctx, "chg-run-ts", 1)
	if err != nil || len(runs) != 1 {
		t.Fatalf("expected 1 run, got len=%d err=%v", len(runs), err)
	}
	if runs[0].StartedAt != firstStart || runs[0].DurationMs != 5000 || runs[0].Status != "DONE" {
		t.Fatalf("terminal upsert must preserve started_at: got %+v", runs[0])
	}

	// 3. Rerun upsert with status=RUNNING refreshes started_at to the new attempt timestamp.
	rerunStart := "2026-12-31T02:00:00Z"
	if _, err := s.UpsertReviewerRun(ctx, ReviewerRun{
		ChangeID:   "chg-run-ts",
		PSNum:      1,
		Actor:      "pi",
		Driver:     "exec",
		Status:     "RUNNING",
		DurationMs: 0,
		StartedAt:  rerunStart,
	}); err != nil {
		t.Fatal(err)
	}
	runs, err = s.ListReviewerRuns(ctx, "chg-run-ts", 1)
	if err != nil || len(runs) != 1 {
		t.Fatalf("expected 1 run after rerun, got len=%d err=%v", len(runs), err)
	}
	if runs[0].StartedAt != rerunStart || runs[0].DurationMs != 0 || runs[0].Status != "RUNNING" {
		t.Fatalf("RUNNING rerun upsert must refresh started_at: got %+v", runs[0])
	}
}
