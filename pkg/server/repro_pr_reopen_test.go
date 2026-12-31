//go:build integration

package server

import (
	"database/sql"
	"strings"
	"testing"
	"time"
)

const prClosure = `{"target":{"repository":"owner/backend","type":"pull_request","number":12},"reason":"pr_closed"}`

// TestIntegrationRunPullReopenBounce reproduces the close-reopen bounce bug: a keep-open
// task whose linked PR closes (latching the pr_closed marker) and reopens while a queued
// execution is still pending must not be finalized when that execution drains.
//
// Before the fix, recordOutcome called FinalizeClosedPullIfIdle purely on the stale
// pr_closed marker, tearing down the workspace and session while the PR was open and
// leaving the task finalized so it was never revived.
func TestIntegrationRunPullReopenBounce(t *testing.T) {
	s, draft, closed := recurringDraftFixture(t)
	queueFollowup(t, s, draft.ID, "103")
	closed.Store(true)
	if r := post(s.routes(), "/tasks/finalize", "key", prClosure); r.Code != 202 {
		t.Fatalf("closure webhook: %d %s", r.Code, r.Body)
	}
	closed.Store(false)
	setAgentScript(t, s, "true")
	executeNext(t, s, "succeeded")
	ctx := t.Context()
	task, err := s.store.GetTaskByID(ctx, draft.ID)
	if err != nil || task.Lifecycle != lifecycleOpen || task.SessionID != draft.SessionID {
		t.Fatalf("expected open task with preserved session after reopen bounce: lifecycle=%s reason=%v session=%q err=%v",
			task.Lifecycle, task.FinalizationReason, task.SessionID, err)
	}
	if task.FinalizationReason.Valid {
		t.Fatalf("stale pr_closed marker survived reopen: %v", task.FinalizationReason)
	}
	if err := s.cleanFinalizedTasks(ctx, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	task, err = s.store.GetTaskByID(ctx, draft.ID)
	if err != nil || task.Lifecycle != lifecycleOpen || task.SessionID != draft.SessionID {
		t.Fatalf("task torn down by cleanup after reopen bounce: lifecycle=%s session=%q err=%v",
			task.Lifecycle, task.SessionID, err)
	}
	if r := post(s.routes(), "/tasks/run", "key", githubRun); r.Code != 204 {
		t.Fatalf("open PR run should skip with 204, got %d %s", r.Code, r.Body)
	}
}

// TestIntegrationRunPullReopenBouncePublication covers the publication variant: a run
// started before the close publishes successfully to the reopened PR. The stale marker
// must be cleared when publication observes the PR open, preventing finalization.
func TestIntegrationRunPullReopenBouncePublication(t *testing.T) {
	s, draft, closed := recurringDraftFixture(t)
	queueFollowup(t, s, draft.ID, "103")
	closed.Store(true)
	if r := post(s.routes(), "/tasks/finalize", "key", prClosure); r.Code != 202 {
		t.Fatalf("closure webhook: %d %s", r.Code, r.Body)
	}
	closed.Store(false)
	setAgentScript(t, s, "echo followup >> README")
	executeNext(t, s, "publishing")
	ctx := t.Context()
	if err := s.publishPending(ctx, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	task, err := s.store.GetTaskByID(ctx, draft.ID)
	if err != nil || task.Lifecycle != lifecycleOpen || task.SessionID != draft.SessionID {
		t.Fatalf("expected open task with preserved session after publication to open PR: lifecycle=%s reason=%v session=%q err=%v",
			task.Lifecycle, task.FinalizationReason, task.SessionID, err)
	}
	if task.FinalizationReason.Valid {
		t.Fatalf("stale pr_closed marker survived reopen publication: %v", task.FinalizationReason)
	}
}

// TestIntegrationRunPullReopenBounceScheduled covers the scheduled-run variant: a
// queued issue_run execution claimed after the reopen is cancelled by checkRunPull
// (errRunReviewOpen). The stale marker must be cleared in that path too, so the
// cancellation's recordOutcome does not finalize the task.
//
// To prevent prepareIssueRun from latching (and then clearing via cleanup-revival) the
// marker itself, the task workspace is left dirty so cleanup=false and the marker is
// latched solely by the close webhook while the issue_run is queued.
func TestIntegrationRunPullReopenBounceScheduled(t *testing.T) {
	s, draft, closed := recurringDraftFixture(t)
	queueFollowup(t, s, draft.ID, "103")
	setAgentScript(t, s, "echo dirty > README\nexit 1")
	executeNext(t, s, "failed")
	closed.Store(true)
	if r := post(s.routes(), "/tasks/run", "key", strings.Replace(githubRun, "91", "92", 1)); r.Code != 202 {
		t.Fatalf("scheduled run while closed with dirty workspace: %d %s", r.Code, r.Body)
	}
	if r := post(s.routes(), "/tasks/finalize", "key", prClosure); r.Code != 202 {
		t.Fatalf("closure webhook: %d %s", r.Code, r.Body)
	}
	closed.Store(false)
	setAgentScript(t, s, "true")
	executeNext(t, s, "cancelled")
	ctx := t.Context()
	task, err := s.store.GetTaskByID(ctx, draft.ID)
	if err != nil || task.Lifecycle != lifecycleOpen || task.SessionID != draft.SessionID {
		t.Fatalf("expected open task with preserved session after scheduled reopen bounce: lifecycle=%s reason=%v session=%q err=%v",
			task.Lifecycle, task.FinalizationReason, task.SessionID, err)
	}
	if task.FinalizationReason.Valid {
		t.Fatalf("stale pr_closed marker survived scheduled reopen bounce: %v", task.FinalizationReason)
	}
}

// TestIntegrationRunPullReopenBounceScheduledClearFailure verifies that a transient
// DB failure in the best-effort clearLinkedPullClosed call cannot leave a stale
// pr_closed marker that FinalizeClosedPullIfIdle consumes to finalize a keep-open
// task whose linked PR is open.
//
// A SQLite trigger blocks any UPDATE that clears finalization_reason from 'pr_closed'
// to NULL, simulating a transient write failure (SQLITE_BUSY after the busy timeout,
// context deadline, I/O error). The errRunReviewOpen cancellation finishes with
// clearClosureMarker=true, so ClearLinkedPullClosedByID runs atomically inside the
// recordOutcome transaction. When that clear also fails under the trigger, the whole
// transaction rolls back — the execution stays active and the task is never finalized.
// Without the fix (clearClosureMarker=false), the clear is skipped and
// FinalizeClosedPullIfIdle consumes the stale marker, transitioning the task to
// finalizing/finalized and wiping its session while the PR is open.
func TestIntegrationRunPullReopenBounceScheduledClearFailure(t *testing.T) {
	s, draft, closed := recurringDraftFixture(t)
	queueFollowup(t, s, draft.ID, "103")
	setAgentScript(t, s, "echo dirty > README\nexit 1")
	executeNext(t, s, "failed")
	closed.Store(true)
	if r := post(s.routes(), "/tasks/run", "key", strings.Replace(githubRun, "91", "92", 1)); r.Code != 202 {
		t.Fatalf("scheduled run while closed with dirty workspace: %d %s", r.Code, r.Body)
	}
	if r := post(s.routes(), "/tasks/finalize", "key", prClosure); r.Code != 202 {
		t.Fatalf("closure webhook: %d %s", r.Code, r.Body)
	}
	closed.Store(false)
	setAgentScript(t, s, "true")

	dropTrigger := blockClearLinkedPullClosedMarker(t, s.cfg.DatabasePath)
	defer dropTrigger()

	ctx := t.Context()
	claim, err := s.claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// With the fix, the atomic ClearLinkedPullClosedByID inside recordOutcome also
	// fails under the trigger, so the finish transaction rolls back and execute
	// returns an error. The task must stay open with its session — never finalized.
	if err := s.execute(ctx, claim.ID); err == nil {
		t.Fatal("expected execute to fail when the closure marker clear is blocked")
	}
	task, err := s.store.GetTaskByID(ctx, draft.ID)
	if err != nil || task.Lifecycle != lifecycleOpen || task.SessionID != draft.SessionID {
		t.Fatalf("expected open task with preserved session when marker clear fails: lifecycle=%s reason=%v session=%q err=%v",
			task.Lifecycle, task.FinalizationReason, task.SessionID, err)
	}
	if err := s.cleanFinalizedTasks(ctx, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	task, err = s.store.GetTaskByID(ctx, draft.ID)
	if err != nil || task.Lifecycle != lifecycleOpen || task.SessionID != draft.SessionID {
		t.Fatalf("task torn down by cleanup when marker clear failed: lifecycle=%s session=%q err=%v",
			task.Lifecycle, task.SessionID, err)
	}

	// After the transient failure clears, the execution drains normally: the marker
	// is cleared and the task stays open — never finalized. The execution is still
	// in the preparing state (the failed finish transaction rolled back), so execute
	// can process it directly without re-claiming.
	dropTrigger()
	if err := s.execute(ctx, claim.ID); err != nil {
		t.Fatalf("execute after transient failure: %v", err)
	}
	task, err = s.store.GetTaskByID(ctx, draft.ID)
	if err != nil || task.Lifecycle != lifecycleOpen || task.SessionID != draft.SessionID {
		t.Fatalf("expected open task with preserved session after recovery: lifecycle=%s reason=%v session=%q err=%v",
			task.Lifecycle, task.FinalizationReason, task.SessionID, err)
	}
	if task.FinalizationReason.Valid {
		t.Fatalf("stale pr_closed marker survived recovery: %v", task.FinalizationReason)
	}
}

// blockClearLinkedPullClosedMarker installs a SQLite trigger that aborts any UPDATE
// clearing finalization_reason from 'pr_closed' to NULL, simulating a transient DB
// write failure. The returned function drops the trigger and closes the connection.
func blockClearLinkedPullClosedMarker(t *testing.T, dbPath string) (drop func()) {
	t.Helper()
	conn, err := sql.Open("sqlite", "file:"+dbPath+"?mode=rwc&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("open trigger connection: %v", err)
	}
	_, err = conn.Exec(`CREATE TRIGGER block_clear_pr_closed BEFORE UPDATE ON tasks
WHEN NEW.finalization_reason IS NULL AND OLD.finalization_reason = 'pr_closed'
BEGIN SELECT RAISE(ABORT, 'simulated clear failure'); END`)
	if err != nil {
		conn.Close()
		t.Fatalf("create trigger: %v", err)
	}
	return func() {
		_, _ = conn.Exec("DROP TRIGGER IF EXISTS block_clear_pr_closed")
		_ = conn.Close()
	}
}
