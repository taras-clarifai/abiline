//go:build integration

package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestReproClosureDestroysRetainedEdits reproduces the bug where a latched pr_closed
// marker (from a close webhook delivered while a run is queued) causes the skip path
// to finalize and delete a workspace that admission deliberately retained because it
// held unpublished work.
//
// The test composes the setups of TestIntegrationRunPreservesEditsAfterMerge (dirty
// checkout retained at admission) and TestIntegrationRunBusyClosure (closure webhook
// posted while a run is queued). Before the fix, the latched marker survives the skip
// drain, FinalizeClosedPullIfIdle fires in recordOutcome, and cleanFinalizedTasks
// deletes the worktree — destroying the "previous-edits" that the skip comment tells
// the user to finish or set aside.
func TestReproClosureDestroysRetainedEdits(t *testing.T) {
	s, draft, closed := recurringDraftFixture(t)
	queueFollowup(t, s, draft.ID, "103")
	setAgentScript(t, s, "echo previous-edits > README\nexit 1")
	executeNext(t, s, "failed")

	// Close the linked PR and admit a scheduled run. Admission retains the dirty
	// checkout (cleanup=false) so the marker is NOT latched here.
	closed.Store(true)
	if r := post(s.routes(), "/tasks/run", "key", githubRun); r.Code != 202 {
		t.Fatalf("run admitted over dirty closed review: %d %s", r.Code, r.Body)
	}

	// The close webhook arrives while the run is queued. The marker is latched;
	// FinalizeClosedPullIfIdle is blocked only because the execution is queued.
	if r := post(s.routes(), "/tasks/finalize", "key", prClosure); r.Code != 202 {
		t.Fatalf("closure webhook while queued: %d %s", r.Code, r.Body)
	}

	// The run drains as cancelled with the "finish or set aside" skip message.
	setAgentScript(t, s, "true")
	run := executeNext(t, s, "cancelled")

	ctx := t.Context()

	// The skip comment must still tell the user to finish or set aside the work.
	pending, err := s.store.ListPendingComments(ctx, time.Now().Unix())
	if err != nil {
		t.Fatal(err)
	}
	var skipComment string
	for _, p := range pending {
		if p.ID == run.ID {
			skipComment, err = s.resultText(p)
			if err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	if !strings.Contains(skipComment, "unpublished changes") {
		t.Fatalf("skip comment missing unpublished message: %q", skipComment)
	}

	// The maintenance job runs on the next 5-second tick.
	if err := s.cleanFinalizedTasks(ctx, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}

	task, err := s.store.GetTaskByID(ctx, draft.ID)
	if err != nil {
		t.Fatalf("task lookup: %v", err)
	}
	if task.Lifecycle != lifecycleOpen {
		t.Fatalf("task lifecycle: %s (want %s)", task.Lifecycle, lifecycleOpen)
	}
	if task.FinalizationReason.Valid {
		t.Fatalf("finalization_reason: %v (want invalid)", task.FinalizationReason)
	}
	if task.SessionID == "" {
		t.Fatalf("session_id: %q (want non-empty)", task.SessionID)
	}

	data, err := os.ReadFile(filepath.Join(s.workspace(*draft).Path, "README"))
	if err != nil {
		t.Fatalf("README read error: %v", err)
	}
	if string(data) != "previous-edits\n" {
		t.Fatalf("previous edits lost: %q", data)
	}
}
