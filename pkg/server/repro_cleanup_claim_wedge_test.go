//go:build integration

package server

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gitlab.com/intmaker/abiline/pkg/db"
)

// TestIntegrationCleanupReleasesClaimWhenCompletionFails reproduces the
// cleanup-claim wedge: when the final completion transaction (CompleteCleanup +
// resumeAfterCleanup) fails transiently after the workspace has already been torn
// down, the cleanup_running claim must be released so the 'finish task cleanup'
// maintenance job can retry.
//
// Before the fix, cleanupAttempt returned the transaction error without calling
// RetryCleanup, leaving the task permanently stuck in lifecycle='finalizing' with
// cleanup_running = 1. No maintenance job or API path re-selects such a task
// (ListPendingCleanup filters cleanup_running = 0), so the task stopped making
// progress for the rest of the process lifetime and queued follow-up executions
// were never resumed.
//
// The completion transaction is forced to fail deterministically by holding the
// SQLite write lock from a sibling connection for longer than the 3-second
// recordContext deadline that bounds the final transaction. modernc.org/sqlite's
// busy handler gives up as soon as the call's context is done, so the transaction
// fails before the 5-second busy_timeout elapses. The lock is then released before
// RetryCleanup's deadline-less busy_timeout expires, so the claim can be released.
func TestIntegrationCleanupReleasesClaimWhenCompletionFails(t *testing.T) {
	s := workerFixture(t)
	home := t.TempDir()
	t.Setenv("HOME", home)

	// The workspace cleanup command signals it has started, then waits for the test
	// goroutine to confirm it holds the SQLite write lock before exiting 0. It is
	// configured before execution so loadWorkspaceTask marks WorkspaceCleanup.
	ready := filepath.Join(home, "cleanup-ready")
	held := filepath.Join(home, "lock-held")
	s.cfg.Workspace.CleanupCommand = []string{"/bin/sh", "-euc",
		`touch "$HOME/cleanup-ready"
while [ ! -f "$HOME/lock-held" ]; do sleep 0.1; done`, "cleanup"}

	setAgentScript(t, s, ":")
	first := executeIssueFixture(t, s)
	ctx := t.Context()

	// Expire the task and queue a follow-up. The submit path finalizes the expired
	// task (markFinalizing) and enqueues the follow-up after CancelQueuedExecutions,
	// so the follow-up survives to be resumed once cleanup completes.
	if err := s.store.RenewExpiry(ctx, db.RenewExpiryParams{
		ID:        first.TaskID,
		ExpiresAt: sql.NullInt64{Int64: time.Now().Unix() - 1, Valid: true},
	}); err != nil {
		t.Fatal(err)
	}
	queueFollowup(t, s, first.TaskID, "103")

	task, err := s.store.GetTaskByID(ctx, first.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if task.Lifecycle != lifecycleFinalizing {
		t.Fatalf("expected expired task to be finalizing, got %s", task.Lifecycle)
	}
	space := s.workspace(task)

	// Hold the SQLite write lock from a sibling connection so the completion
	// transaction fails with a deadline error, then release it so RetryCleanup
	// (which runs on a deadline-less context) can release the claim.
	done := make(chan struct{})
	t.Cleanup(func() { <-done })
	go holdCleanupWriteLock(t, s.cfg.DatabasePath, ready, held, done)

	now := time.Now().Unix()
	// First cleanup pass: the workspace is torn down and the cleanup command exits 0,
	// but the completion transaction fails because the write lock is held. The claim
	// must be released anyway so the maintenance job can retry.
	if err := s.cleanFinalizedTasks(ctx, now); err == nil {
		t.Fatal("expected completion transaction to fail under a held write lock")
	}
	task, err = s.store.GetTaskByID(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if task.Lifecycle != lifecycleFinalizing {
		t.Fatalf("expected lifecycle finalizing after failed completion, got %s", task.Lifecycle)
	}
	if task.CleanupRunning != 0 {
		t.Fatalf("cleanup claim not released after completion failure: cleanup_running=%d", task.CleanupRunning)
	}
	// The workspace cleanup command ran to completion before the transaction failed.
	for _, p := range []string{space.Path, space.Repository} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be removed: %v", p, err)
		}
	}

	// After the lock is released, the next cleanup pass re-selects the task
	// (cleanup_running = 0), completes the transaction, and resumes the queued
	// follow-up execution.
	s.cfg.Workspace.CleanupCommand = []string{"/bin/true"}
	if err := s.cleanFinalizedTasks(ctx, now+600); err != nil {
		t.Fatal(err)
	}
	resumed, err := s.store.GetTaskByID(ctx, task.ID)
	if err != nil || resumed.Lifecycle != lifecycleOpen {
		t.Fatalf("expected resumed lifecycle open, got %s (%v)", resumed.Lifecycle, err)
	}
	got := executeNext(t, s, "succeeded")
	if got.EventID != "103" {
		t.Fatalf("expected follow-up event 103, got %s", got.EventID)
	}
}

// holdCleanupWriteLock acquires the SQLite write lock from a sibling connection
// once the workspace cleanup command has started, holds it past the 3-second
// recordContext deadline so the completion transaction fails, then releases it so
// RetryCleanup can clear the claim. It closes done when finished.
func holdCleanupWriteLock(t *testing.T, dbPath, ready, held string, done chan<- struct{}) {
	defer close(done)
	waitCtx := t.Context()
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if err := waitCtx.Err(); err != nil {
			t.Errorf("cleanup command never started: %v", err)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	conn, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		t.Errorf("open sibling connection: %v", err)
		return
	}
	defer conn.Close()
	tx, err := conn.BeginTx(context.Background(), nil)
	if err != nil {
		t.Errorf("begin immediate: %v", err)
		return
	}
	if err := os.WriteFile(held, nil, 0600); err != nil {
		t.Errorf("signal lock held: %v", err)
		_ = tx.Rollback()
		return
	}
	// Hold the write lock past the 3s recordContext deadline (forcing the completion
	// transaction to fail) but well before RetryCleanup's 5s busy_timeout starts
	// running (so the claim can be released).
	time.Sleep(4 * time.Second)
	if err := tx.Rollback(); err != nil {
		t.Errorf("rollback sibling transaction: %v", err)
	}
}
