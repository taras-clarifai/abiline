//go:build integration

package server

import (
	"errors"
	"os/exec"
	"strings"
	"testing"

	"gitlab.com/intmaker/abiline/pkg/db"
)

// TestIntegrationShelveRecoversFromScratchIntentToAddAndCachedDeletion reproduces the
// workspace wedge from the bug report at the server level: an agent that left a
// .abiline/ intent-to-add scratch entry (fully staged by stageIntentToAdd) together
// with a staged cached deletion triggers the spurious stash exit-1-after-success.
//
// shelveStoppedRun calls ShelveChanges; before the fix, the pathspec-excluded staged
// scratch entry survived in the index, the spurious-exit tolerance check counted it as
// a real change, the error propagated as errUnpublishedWorkspace, clearCheckoutHold
// never ran, and the next prepare was refused with errCheckoutHold. After the fix,
// ShelveChanges tolerates the spurious exit (ignoring the staged scratch entry),
// reset --keep clears it, the hold is cleared, and prepare succeeds.
func TestIntegrationShelveRecoversFromScratchIntentToAddAndCachedDeletion(t *testing.T) {
	service := workerFixture(t)
	setAgentScript(t, service, `mkdir -p .abiline
printf 'scratch\n' > .abiline/cache
git rm --cached -q README
git add -N .abiline/cache
exit 1`)
	first := executeIssueFixture(t, service)
	if first.Status != "failed" {
		t.Fatalf("expected failed execution, got %q", first.Status)
	}
	ctx := t.Context()
	task, err := service.store.GetTaskByID(ctx, first.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	space := service.workspace(task)

	if status := wsGitStatusOut(t, space.Path); !strings.Contains(status, " A .abiline/cache") ||
		!strings.Contains(status, "D  README") {
		t.Fatalf("workspace not in combined scratch-ITA + cached-deletion state: %q", status)
	}

	if err := service.store.SetRequireCleanCheckout(ctx, db.SetRequireCleanCheckoutParams{
		ID:                   task.ID,
		RequireCleanCheckout: true,
	}); err != nil {
		t.Fatal(err)
	}
	task.RequireCleanCheckout = true

	run := &activeRun{executionID: first.ID, replacementID: "replacement-1"}
	blockedRestart, err := service.shelveStoppedRun(ctx, space, run)
	if errors.Is(err, errUnpublishedWorkspace) {
		t.Fatalf("shelveStoppedRun wedged with errUnpublishedWorkspace (bug): %v", err)
	}
	if !errors.Is(err, errConflict) {
		t.Fatalf("expected shelveStoppedRun to succeed (errConflict), got %v", err)
	}
	if blockedRestart != "" {
		t.Errorf("expected no blocked restart after successful shelve, got %q", blockedRestart)
	}

	stored, err := service.store.GetTaskByID(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.RequireCleanCheckout {
		t.Fatal("RequireCleanCheckout not cleared after successful shelve")
	}

	if _, _, err := service.prepare(ctx, task.ID); errors.Is(err, errCheckoutHold) {
		t.Fatalf("prepare refused with errCheckoutHold after shelve (wedge persists): %v", err)
	}
}

func wsGitStatusOut(t *testing.T, dir string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", dir, "status", "--porcelain").Output()
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}
