//go:build integration

package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"gitlab.com/intmaker/abiline/pkg/runner"
)

// TestIntegrationHookAfterRunWithNestedInit is the end-to-end reproduction
// from the bug report section G: an agent runs a bare `git init` inside the
// workspace (no submodules, no .gitmodules - an untracked embedded repo with
// an unborn HEAD). Before the fix, the after_run before-snapshot failed with
// ErrHookSnapshot ("Check for unresolved Git conflicts and retry.") because
// hashWorktree ran `git -C nested rev-parse HEAD` which exits 128 for an
// unborn HEAD, and every subsequent execution failed permanently. After the
// fix, the hook snapshot succeeds and the hook script runs to completion.
//
// The overall execution may still fail at the candidate gate
// (ErrUnexpectedDirectory for the embedded repo), which is the anticipated
// safety behavior - the fix ensures the failure is NOT the misleading
// ErrHookSnapshot, and that the hook_in_progress latch is cleared.
func TestIntegrationHookAfterRunWithNestedInit(t *testing.T) {
	source := localRepository(t)
	service := workerFixture(t)
	service.remoteURL = func(string) string { return source }

	hookMarker := filepath.Join(t.TempDir(), "hook-ran")
	hookPath := filepath.Join(t.TempDir(), "after-run.sh")
	if err := os.WriteFile(hookPath, []byte("touch "+hookMarker+"\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	service.cfg.Hooks.AfterRun = hookPath
	// The agent scaffolds a new project inside the workspace via a bare
	// `git init`, leaving an untracked embedded repository with an unborn
	// HEAD - the exact trigger that previously failed the hookState
	// before-snapshot on every subsequent execution. git's output is
	// redirected to stderr so it does not corrupt the JSON event stream.
	setAgentScript(t, service, "git init --initial-branch=main nested >&2")

	id := queueIssueExecution(t, service)
	ctx := context.Background()
	claim, err := service.claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.execute(ctx, claim.ID); err != nil {
		t.Fatalf("execute: %v", err)
	}
	execution, err := service.store.GetExecutionByID(ctx, claim.ID)
	if err != nil {
		t.Fatal(err)
	}
	// The hook must have run to completion: the marker file confirms the
	// hook script executed, which only happens if the before-snapshot
	// succeeded (otherwise Hook returns ErrHookSnapshot before running the
	// script). Before the fix, the marker was absent because
	// hashWorktree could not hash the unborn HEAD.
	if _, err := os.Stat(hookMarker); err != nil {
		t.Fatalf("after_run hook did not run (marker %s missing): %v; execution status=%q (the hook snapshot likely failed on the unborn HEAD)",
			hookMarker, err, execution.Status)
	}
	task, err := service.store.GetTaskByID(ctx, execution.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if task.HookInProgress != 0 {
		t.Fatalf("hook_in_progress = %d; after_run should clear the latch even with a nested fresh-init repo",
			task.HookInProgress)
	}
	// Diagnostic: confirm the agent actually created the nested repo so the
	// hook snapshot path was exercised.
	space := service.workspace(task)
	if info, err := os.Stat(filepath.Join(space.Path, "nested", ".git")); err != nil {
		t.Fatalf("diagnostic: nested/.git not present after execution: %v (space path=%s)", err, space.Path)
	} else {
		t.Logf("diagnostic: nested/.git present: isDir=%v", info.IsDir())
	}
	// Follow-up prepare must not return errHookUnresolved: the snapshot no
	// longer fails on the unborn HEAD and the latch was cleared.
	if _, _, err := service.prepare(t.Context(), id); errors.Is(err, errHookUnresolved) {
		t.Fatalf("workspace wedged after after_run hook with nested fresh-init repo: %v", err)
	}
}

// compile-time guard: ensure runner is referenced so the import is not
// dropped if future edits remove the error checks above.
var _ = runner.ErrHookSnapshot
