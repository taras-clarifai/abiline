//go:build integration

package server

import (
	"context"
	"os/exec"
	"strings"
	"testing"
)

// An agent that deletes a checked-out submodule must not publish the removal: the candidate
// gate refuses the gitlink deletion before commit, so execution fails and the remote is untouched.
func TestIntegrationCandidateBlocksSubmoduleRemovalPublication(t *testing.T) {
	source, module := localRepository(t), localRepository(t)
	fixtureGit(t, module, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-m", "Module base")
	fixtureGit(t, source, "-c", "protocol.file.allow=always", "submodule", "add", module, "dep")
	fixtureGit(t, source, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "Pin dependency")

	service := workerFixture(t)
	service.remoteURL = func(string) string { return source }
	handler := service.Handler()
	init := strings.Replace(initIssue, "{", `{"submodules":true,`, 1)
	if got := post(handler, "/tasks/init", "key", init); got.Code != 200 {
		t.Fatalf("init: %d %s", got.Code, got.Body)
	}
	allowFixtureSubmodules(t)
	setAgentScript(t, service, "rm -rf dep")
	ctx := context.Background()
	id := queueIssueExecution(t, service)
	claim, err := service.claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if claim.TaskID != id {
		t.Fatalf("claimed wrong task: %q want %q", claim.TaskID, id)
	}
	if err := service.execute(ctx, claim.ID); err != nil {
		t.Fatalf("execute: %v", err)
	}
	execution, err := service.store.GetExecutionByID(ctx, claim.ID)
	if err != nil {
		t.Fatal(err)
	}
	if execution.Status != "failed" || execution.CandidateSha != "" {
		t.Fatalf("execution should fail before publishing: status=%q candidate=%q", execution.Status, execution.CandidateSha)
	}
	task, err := service.store.GetTaskByID(ctx, execution.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	space := service.workspace(task)
	before, err := space.RemoteHead(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	after, err := space.RemoteHead(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("remote changed after blocked candidate: %q -> %q", before, after)
	}
	if entry, err := exec.Command("git", "-C", source, "ls-tree", "HEAD", "--", "dep").Output(); err != nil ||
		!strings.HasPrefix(string(entry), "160000 ") {
		t.Fatalf("submodule gitlink removed from remote HEAD: %q (%v)", entry, err)
	}
}
