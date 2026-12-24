//go:build integration

package server

import (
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
