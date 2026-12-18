//go:build integration

package server

import (
	"os/exec"
	"strings"
	"testing"
	"time"

	"gitlab.com/intmaker/abiline/pkg/db"
)

// TestIntegrationPublishedTaskSurvivesEmptyCommit verifies that a tree-unchanged
// (e.g. agent-made empty) commit on an already-published task does not permanently
// wedge future branch/PR synchronization.
//
// Previously stagePublication advanced only expected_sha via RecordWorkspaceHead,
// desynchronizing it from published_sha; the next time the remote branch or pull
// request head moved, SyncHead rejected every sync with ErrUnpublishedWorkspace and
// no writer of published_sha could re-anchor the state. The fix discards the empty
// commit by resetting the worktree back to the expected head and leaves both columns
// unchanged.
func TestIntegrationPublishedTaskSurvivesEmptyCommit(t *testing.T) {
	ctx := t.Context()
	service, draft := publishedDraftFixture(t)
	task := *draft.Load()
	space := service.workspace(task)

	// Step 1: the agent makes a tree-unchanged (empty) commit on the published task.
	setAgentScript(t, service, "git -c user.name=Fixture -c user.email=fixture@example.invalid commit --allow-empty -qm 'empty'")
	queueFollowup(t, service, task.ID, "103")
	empty := executeNext(t, service, "succeeded")
	if empty.CandidateSha != "" {
		t.Fatalf("empty commit should not reach publication: candidate=%q", empty.CandidateSha)
	}

	// The empty commit must not desynchronize expected_sha and published_sha, and both
	// must remain at the previously published head.
	stored, err := service.store.GetTaskByID(ctx, task.ID)
	if err != nil || stored.ExpectedSha != stored.PublishedSha || stored.PublishedSha != task.PublishedSha {
		t.Fatalf("empty commit desynchronized columns: expected=%q published=%q want=%q",
			stored.ExpectedSha, stored.PublishedSha, task.PublishedSha)
	}

	// Step 2: move the remote branch/PR head to a descendant of the published head.
	head := advanceIssueBranch(t, service, task)
	updated := task
	updated.PublishedSha = head
	draft.Store(&updated)

	// Step 3: a follow-up execution must synchronize the moved head and publish real
	// changes instead of wedging with "unpublished changes that require reconciliation".
	setAgentScript(t, service, `test "$(cat README)" = external
echo followup >> README`)
	queueFollowup(t, service, task.ID, "104")
	next := executeNext(t, service, "publishing")
	if err := service.publishPending(ctx, time.Now().Unix()); err != nil {
		t.Fatalf("publish follow-up: %v", err)
	}
	if got, err := space.RemoteHead(ctx, ""); err != nil || got != next.CandidateSha {
		t.Fatalf("follow-up was not pushed after empty commit: got=%q want=%q (%v)", got, next.CandidateSha, err)
	}
	// Both columns must be re-anchored at the newly published head.
	reconciled, err := service.store.GetTaskByID(ctx, task.ID)
	if err != nil || reconciled.ExpectedSha != reconciled.PublishedSha || reconciled.PublishedSha != next.CandidateSha {
		t.Fatalf("columns not re-anchored after follow-up: expected=%q published=%q candidate=%q",
			reconciled.ExpectedSha, reconciled.PublishedSha, next.CandidateSha)
	}
}

// TestIntegrationPublishedTaskRecoversFromDivergedHead verifies that an already-diverged
// published task (expected_sha advanced past published_sha by a tree-unchanged commit,
// as produced by the original bug) recovers the next time the remote branch/PR head moves.
//
// SyncHead permits synchronization past a benign divergence when the workspace head's
// tree is identical to the published tree, after which completeSync re-anchors both
// columns via RecordPushedHead.
func TestIntegrationPublishedTaskRecoversFromDivergedHead(t *testing.T) {
	ctx := t.Context()
	service, draft := publishedDraftFixture(t)
	task := *draft.Load()
	space := service.workspace(task)

	// Simulate the pre-fix diverged state: an empty commit C (parent published_sha,
	// identical tree) is created in the worktree and imported into the bare repository
	// shared with SyncHead, then expected_sha is advanced to C while published_sha stays.
	fixtureGit(t, space.Path, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
		"commit", "--allow-empty", "-m", "simulated empty commit")
	divergedHead, err := exec.Command("git", "-C", space.Path, "rev-parse", "HEAD^{commit}").Output()
	if err != nil {
		t.Fatalf("rev-parse empty commit: %v", err)
	}
	diverged := strings.TrimSpace(string(divergedHead))
	if diverged == task.PublishedSha {
		t.Fatal("simulated empty commit did not advance the head")
	}
	fixtureGit(t, space.Repository, "fetch", "--no-tags", space.Path,
		"refs/heads/"+task.Branch+":refs/abiline/diverged-test")
	fixtureGit(t, space.Repository, "update-ref", "-d", "refs/abiline/diverged-test")
	if err := service.store.RecordWorkspaceHead(ctx, db.RecordWorkspaceHeadParams{
		ID:          task.ID,
		ExpectedSha: diverged,
	}); err != nil {
		t.Fatalf("record diverged head: %v", err)
	}
	stored, err := service.store.GetTaskByID(ctx, task.ID)
	if err != nil || stored.ExpectedSha != diverged || stored.PublishedSha != task.PublishedSha {
		t.Fatalf("diverged state not set up: expected=%q published=%q want-diverged=%q want-published=%q",
			stored.ExpectedSha, stored.PublishedSha, diverged, task.PublishedSha)
	}

	// Move the remote branch/PR head to a descendant of the published head.
	head := advanceIssueBranch(t, service, task)
	updated := task
	updated.PublishedSha = head
	draft.Store(&updated)

	// The follow-up must recover (sync past the benign divergence) and publish.
	setAgentScript(t, service, `test "$(cat README)" = external
echo followup >> README`)
	queueFollowup(t, service, task.ID, "103")
	next := executeNext(t, service, "publishing")
	if err := service.publishPending(ctx, time.Now().Unix()); err != nil {
		t.Fatalf("publish follow-up: %v", err)
	}
	if got, err := space.RemoteHead(ctx, ""); err != nil || got != next.CandidateSha {
		t.Fatalf("follow-up was not pushed after recovery: got=%q want=%q (%v)", got, next.CandidateSha, err)
	}
	reconciled, err := service.store.GetTaskByID(ctx, task.ID)
	if err != nil || reconciled.ExpectedSha != reconciled.PublishedSha || reconciled.PublishedSha != next.CandidateSha {
		t.Fatalf("diverged columns not re-anchored after recovery: expected=%q published=%q candidate=%q",
			reconciled.ExpectedSha, reconciled.PublishedSha, next.CandidateSha)
	}
}
