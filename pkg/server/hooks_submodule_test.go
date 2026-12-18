//go:build integration

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitlab.com/intmaker/abiline/pkg/common"
)

// buildSubmoduleSourceFixture builds a source repository containing a nested
// submodule at "dep", matching the local-fixture style used by
// TestIntegrationWorkspaceSubmodules. Each pair (parent, child) registers
// child as a submodule under path "dep" inside parent.
func buildSubmoduleSourceFixture(t *testing.T) string {
	t.Helper()
	source, module, nested := localRepository(t), localRepository(t), localRepository(t)
	for _, pair := range [][2]string{{module, nested}, {source, module}} {
		fixtureGit(t, pair[0], "-c", "protocol.file.allow=always", "submodule", "add", pair[1], "dep")
		fixtureGit(t, pair[0], "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "Pin dependency")
	}
	return source
}

// reserveSubmoduleIssueTask reserves an issue task with Submodules enabled and
// queues an execution for it. It mirrors the reservation flow of
// TestIntegrationWorkspaceSubmodules (init JSON with submodules:true), then
// POSTs /tasks with the reserved task ID.
func reserveSubmoduleIssueTask(t *testing.T, service *Service) string {
	t.Helper()
	handler := service.Handler()
	init := strings.Replace(initIssue, "{", `{"submodules":true,`, 1)
	response := post(handler, "/tasks/init", "key", init)
	if response.Code != 200 {
		t.Fatalf("init: %d %s", response.Code, response.Body)
	}
	var reservation common.InitResponse
	if err := json.Unmarshal(response.Body.Bytes(), &reservation); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"task_id":%q,"target":{"repository":"owner/tracker","type":"issue","number":42},
		"event":{"type":"issue_comment","id":"100"},"message":"Build dependencies"}`, reservation.TaskID)
	if response := post(handler, "/tasks", "key", body); response.Code != 202 {
		t.Fatal(response.Body.String())
	}
	return reservation.TaskID
}

// TestIntegrationHookAfterRunWithSubmoduleDirt reproduces the wedge from the
// bug report end-to-end: a task with submodules enabled runs an `after_run`
// hook immediately after the agent legitimately modified content inside a
// checked-out submodule. Before the fix, Workspace.hookState failed the
// before-snapshot with ErrHookChanges (the submodule directory hit
// hashHookFile's non-regular branch), the worker left hook_in_progress = 1
// set in Service.hook, and every subsequent prepare returned errHookUnresolved
// ("A previous hook left workspace changes that require reconciliation."),
// permanently wedging the task until an operator manually cleared the flag.
// After the fix, the no-op hook succeeds and the latch is cleared.
func TestIntegrationHookAfterRunWithSubmoduleDirt(t *testing.T) {
	source := buildSubmoduleSourceFixture(t)
	allowFixtureSubmodules(t)
	service := workerFixture(t)
	service.remoteURL = func(string) string { return source }

	hookPath := filepath.Join(t.TempDir(), "after-run.sh")
	if err := os.WriteFile(hookPath, []byte("exit 0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	service.cfg.Hooks.AfterRun = hookPath
	// The agent writes legitimate work inside the checked-out submodule; the
	// after_run hook then runs with this submodule dirt present - the exact
	// trigger that previously failed the hookState before-snapshot.
	setAgentScript(t, service, "printf agent-work > dep/README")

	id := reserveSubmoduleIssueTask(t, service)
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
	task, err := service.store.GetTaskByID(ctx, execution.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if task.HookInProgress != 0 {
		t.Fatalf("hook_in_progress = %d; after_run should clear the latch even with submodule dirt",
			task.HookInProgress)
	}
	// Follow-up prepare must not return errHookUnresolved: the false-positive
	// ErrHookChanges no longer wedges the workspace.
	if _, _, err := service.prepare(t.Context(), id); errors.Is(err, errHookUnresolved) {
		t.Fatalf("workspace wedged after after_run hook with submodule dirt: %v", err)
	}
}

// TestIntegrationHookBeforePublishWithSubmoduleDirt exercises the other wedge
// trigger from the bug report: before_publish runs only when HasChanges is
// true, and hasFileChanges counts submodule changes via
// --ignore-submodules=none, so before_publish runs precisely when submodule
// dirt is guaranteed to exist. Before the fix this latched
// hook_in_progress = 1 and wedged the task; after the fix the hook runs and
// the latch is cleared.
func TestIntegrationHookBeforePublishWithSubmoduleDirt(t *testing.T) {
	source := buildSubmoduleSourceFixture(t)
	allowFixtureSubmodules(t)
	service := workerFixture(t)
	service.remoteURL = func(string) string { return source }

	hookPath := filepath.Join(t.TempDir(), "before-publish.sh")
	if err := os.WriteFile(hookPath, []byte("exit 0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	service.cfg.Hooks.BeforePublish = hookPath
	setAgentScript(t, service, "printf agent-work > dep/README")

	_ = reserveSubmoduleIssueTask(t, service)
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
	// before_publish runs while the submodule is working-tree dirty. The
	// publication attempt itself can surface unrelated failures for the
	// uncommitted submodule modification, but the wedge assertion is that
	// hook_in_progress is cleared and a subsequent prepare does not return
	// errHookUnresolved.
	task, err := service.store.GetTaskByID(ctx, execution.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if task.HookInProgress != 0 {
		t.Fatalf("hook_in_progress = %d after before_publish; the latch should clear",
			task.HookInProgress)
	}
	if _, _, err := service.prepare(t.Context(), execution.TaskID); errors.Is(err, errHookUnresolved) {
		t.Fatalf("workspace wedged after before_publish hook with submodule dirt: %v", err)
	}
}
