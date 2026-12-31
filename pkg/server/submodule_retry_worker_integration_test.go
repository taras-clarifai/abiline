//go:build integration

package server

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gitlab.com/intmaker/abiline/pkg/db"
)

// TestIntegrationWorkerHealsHalfInstalledSubmodules verifies the e2e worker path
// (worker.go -> prepare -> InitializeSubmodules) succeeds on a workspace left
// half-installed by an interrupted first submodule initialization: the
// submodule's .git was created and the pin checked out, but the final top-level
// `git submodule init` never ran. The worker's InitializeSubmodules must heal
// the half-installed state and persist task.Submodules = true.
func TestIntegrationWorkerHealsHalfInstalledSubmodules(t *testing.T) {
	ctx := t.Context()
	s := workerFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		return githubRecurringIssue(w, r, "Check dependencies\nabi-keep-open: true\nabi-repo: owner/backend")
	})
	source := buildSubmoduleSourceFixture(t)
	s.remoteURL = func(string) string { return source }
	allowFixtureSubmodules(t)

	run := func(id int, enable bool, want string) db.Task {
		t.Helper()
		body := fmt.Sprintf(`{"repository":"owner/tracker","issue":42,"run_id":%d,"submodules":%t}`, id, enable)
		if r := post(s.routes(), "/tasks/run", "key", body); r.Code != 202 {
			t.Fatalf("run: %d %s", r.Code, r.Body)
		}
		execution := executeNext(t, s, want)
		task, err := s.store.GetTaskByID(ctx, execution.TaskID)
		if err != nil {
			t.Fatal(err)
		}
		return task
	}

	// First run with submodules disabled: creates a clean, non-recursive checkout.
	setAgentScript(t, s, `test ! -e dep/.git
		touch .git/reused`)
	first := run(91, false, "succeeded")
	if first.Submodules {
		t.Fatal("expected a task with submodules disabled")
	}

	// Simulate an interrupted InitializeSubmodules: the submodule was prepared
	// (.git created, pin checked out) but the top-level `submodule init` never
	// ran. We reproduce the exact half-installed state using the same git
	// operations as runner.Workspace.prepareSubmodule + importHead + checkout.
	w := s.workspace(first)
	depPath := filepath.Join(w.Path, "dep")
	pinBytes, err := exec.Command("git", "-C", source, "rev-parse", "HEAD:dep").Output()
	if err != nil {
		t.Fatalf("rev-parse HEAD:dep: %v", err)
	}
	pin := strings.TrimSpace(string(pinBytes))
	moduleBytes, err := exec.Command("git", "-C", w.Path, "config", "-f", ".gitmodules", "submodule.dep.url").Output()
	if err != nil {
		t.Fatalf("get submodule url: %v", err)
	}
	module := strings.TrimSpace(string(moduleBytes))
	if resolved, err := filepath.EvalSymlinks(depPath); err != nil || resolved != depPath {
		t.Fatalf("dep path is a symlink or missing: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(depPath, ".git")); err == nil {
		t.Fatalf("dep/.git already exists before half-install")
	}
	fixtureGit(t, w.Path, "-C", "dep", "init", "--template=")
	fixtureGit(t, w.Path, "-C", "dep", "remote", "add", "origin", module)
	fixtureGit(t, w.Path, "-C", "dep", "fetch", "--no-tags", "--no-recurse-submodules", "origin", pin)
	fixtureGit(t, w.Path, "-C", "dep", "checkout", "--detach", "--no-overwrite-ignore", "--no-recurse-submodules", pin)
	fixtureGit(t, w.Path, "-C", "dep", "submodule", "init")
	// Verify the half-installed state: .git exists, but the superproject config
	// has no submodule.dep.url entry.
	if _, err := os.Lstat(filepath.Join(depPath, ".git")); err != nil {
		t.Fatalf("half-installed submodule missing .git: %v", err)
	}
	if out, err := exec.Command("git", "-C", w.Path, "config", "submodule.dep.url").Output(); err == nil && strings.TrimSpace(string(out)) != "" {
		t.Fatalf("submodule registered in superproject config before the retry: %s", out)
	}

	// The retry through the worker must heal the half-installed registration.
	// Before the fix this failed with ErrSubmodules on every attempt.
	setAgentScript(t, s, `test -f .git/reused
		test -f dep/dep/README
		git -c protocol.allow=never submodule update --remote --no-fetch --checkout >&2`)
	task := run(92, true, "succeeded")
	if !task.Submodules || task.ID != first.ID || task.ExpectedSha != first.ExpectedSha {
		t.Fatalf("expected enabled submodules on the same task and commit: %s %t %s", task.ID, task.Submodules, task.ExpectedSha)
	}
	// Verify the submodule is now registered and checked out at the pin.
	space := s.workspace(task)
	if out, err := exec.Command("git", "-C", space.Path, "config", "submodule.dep.url").Output(); err != nil || strings.TrimSpace(string(out)) == "" {
		t.Fatalf("submodule not registered after retry: url=%q err=%v", out, err)
	}
	if got := gitCommit(t, filepath.Join(space.Path, "dep"), "HEAD"); got != pin {
		t.Fatalf("submodule checked out at %s, want pin %s", got, pin)
	}
}
