//go:build integration

package server

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/runner"
)

func TestIntegrationResumeWithMovedBase(t *testing.T) {
	s := workerFixture(t, controlComment("104", "@abi Follow up\nabi-merge: true"))
	setAgentScript(t, s, "echo partial > README\nexit 1")
	first := executeIssueFixture(t, s)
	base := gitCommit(t, s.remoteURL(""), "main")
	tip := advanceBase(t, s.remoteURL(""))
	// Replacing the writable ref must not satisfy the controller's ancestry check.
	setAgentScript(t, s, `test "$(cat README)" = partial
git update-ref refs/abiline/incoming HEAD`)
	queueFollowup(t, s, first.TaskID, "103")
	failed := executeNext(t, s, "failed")
	if detail := executionFailure(t, s, failed.ID); detail != errRepairIncomplete.Error() {
		t.Fatalf("unexpected failure: %s", detail)
	}
	space := checkUnpublishedBase(t, s, first.TaskID, base)
	checkRepairReport(t, s, space, failed.ID)
	if data, err := os.ReadFile(filepath.Join(space.Path, "README")); err != nil || string(data) != "partial\n" {
		t.Fatalf("lost local work: %q (%v)", data, err)
	}
	setAgentScript(t, s, `test "$(git rev-parse refs/abiline/incoming)" = `+tip+`
git -c user.name=Dev -c user.email=d@example.invalid stash push -q
git merge --ff-only -q refs/abiline/incoming
if git stash apply >/dev/null 2>&1; then exit 1; fi
test "$(git show :2:README)" = upstream
test "$(git show :3:README)" = partial
printf 'upstream\npartial\n' > README
git add README`)
	queueFollowup(t, s, first.TaskID, "104")
	retry := executeNext(t, s, "publishing")
	checkUnpublishedBase(t, s, first.TaskID, tip)
	if parent := gitCommit(t, space.Repository, retry.CandidateSha+"^"); !retry.MergeBase || parent != tip {
		t.Fatalf("retry with abi-merge=%v: parent %s, want %s", retry.MergeBase, parent, tip)
	}
}

func TestIntegrationResumeWithRewrittenBase(t *testing.T) {
	s := workerFixture(t)
	setAgentScript(t, s, "echo partial > README\nexit 1")
	first := executeIssueFixture(t, s)
	remote := s.remoteURL("")
	base := gitCommit(t, remote, "main")
	fixtureGit(t, remote, "-c", "user.name=Dev", "-c", "user.email=d@example.invalid", "commit", "--amend", "-m", "New history")
	setAgentScript(t, s, "echo overwritten > README")
	queueFollowup(t, s, first.TaskID, "103")
	failed := executeNext(t, s, "failed")
	if detail := executionFailure(t, s, failed.ID); detail != runner.ErrBranchReplaced.Error() {
		t.Fatalf("expected a history rewrite rejection, got %s", detail)
	}
	space := checkUnpublishedBase(t, s, first.TaskID, base)
	if data, err := os.ReadFile(filepath.Join(space.Path, "README")); err != nil || string(data) != "partial\n" {
		t.Fatalf("lost local work: %q (%v)", data, err)
	}
}

func TestIntegrationUnresolvedBaseRepair(t *testing.T) {
	s := workerFixture(t, controlComment("105", "@abi Follow up"))
	setAgentScript(t, s, `git config user.name Dev
git config user.email d@example.invalid
echo local > README
git commit -qam Local
exit 1`)
	first := executeIssueFixture(t, s)
	base := gitCommit(t, s.remoteURL(""), "main")
	tip := advanceBase(t, s.remoteURL(""))
	setAgentScript(t, s, `if git merge --no-edit refs/abiline/incoming >/dev/null; then exit 1; fi
test "$(git show :2:README)" = local
test "$(git show :3:README)" = upstream`)
	for _, event := range []string{"103", "104"} {
		queueFollowup(t, s, first.TaskID, event)
		failed := executeNext(t, s, "failed")
		detail := executionFailure(t, s, failed.ID)
		if !strings.Contains(detail, "server operator") || !strings.Contains(detail, "conflicts") {
			t.Fatalf("missing conflict recovery instructions: %s", detail)
		}
		setAgentScript(t, s, "echo replaced > README")
	}
	space := checkUnpublishedBase(t, s, first.TaskID, base)
	fixtureGit(t, space.Path, "cat-file", "-e", ":2:README")
	if err := os.WriteFile(filepath.Join(space.Path, "README"), []byte("upstream\nlocal\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, space.Path, "commit", "-am", "Resolve conflict")
	setAgentScript(t, s, `test "$(cat README)" = "upstream
local"`)
	queueFollowup(t, s, first.TaskID, "105")
	executeNext(t, s, "publishing")
	checkUnpublishedBase(t, s, first.TaskID, tip)
}

func TestIntegrationUnresolvedRebase(t *testing.T) {
	s := workerFixture(t, controlComment("104", "@abi Follow up"))
	setAgentScript(t, s, `echo local > README
git -c user.name=Dev -c user.email=d@example.invalid commit -qam Local
exit 1`)
	first := executeIssueFixture(t, s)
	advanceBase(t, s.remoteURL(""))
	setAgentScript(t, s, `if git rebase refs/abiline/incoming >/dev/null 2>&1; then exit 1; fi
test -n "$(git ls-files -u)"`)
	for _, event := range []string{"103", "104"} {
		queueFollowup(t, s, first.TaskID, event)
		failed := executeNext(t, s, "failed")
		if detail := executionFailure(t, s, failed.ID); detail != runner.ErrRepairConflict.Error() {
			t.Errorf("missing rebase recovery instructions: %s", detail)
		}
		setAgentScript(t, s, "exit 1")
	}
}

func TestIntegrationResumeAfterRejectedFirstPush(t *testing.T) {
	t.Run("immediate retry", func(t *testing.T) { checkRejectedFirstPush(t, false) })
	t.Run("after legacy worker refusal", func(t *testing.T) { checkRejectedFirstPush(t, true) })
}

func setupWorkflowRefusal(t *testing.T, remote string) string {
	t.Helper()
	workflow := filepath.Join(remote, ".github/workflows/ci.yml")
	if err := os.MkdirAll(filepath.Dir(workflow), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workflow, []byte("name: old\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, remote, "add", ".github")
	fixtureGit(t, remote, "-c", "user.name=Dev", "-c", "user.email=d@example.invalid", "commit", "-m", "Original workflow")
	// Simulate GitHub refusing a stale workflow on branch creation.
	hook := `#!/bin/sh
set -eu
read old new ref
if ! git diff --quiet main "$new" -- .github/workflows; then
  echo 'refusing to allow a GitHub App to create or update workflow' >&2
  exit 1
fi
`
	if err := os.WriteFile(filepath.Join(remote, ".git/hooks/pre-receive"), []byte(hook), 0700); err != nil {
		t.Fatal(err)
	}
	return workflow
}

func checkRejectedFirstPush(t *testing.T, legacyRefusal bool) {
	t.Helper()
	ctx := t.Context()
	var draft atomic.Pointer[runner.Workspace]
	s := workerFixture(t, emptyPullList, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/repos/owner/backend/pulls" || r.Method != http.MethodPost {
			return false
		}
		space := draft.Load()
		sha, err := space.RemoteHead(ctx, "")
		if err != nil {
			t.Error(err)
		}
		fmt.Fprintf(w, `{"number":12,"state":"open","draft":true,"base":{"ref":"main","repo":{"full_name":"owner/backend"}},
			"head":{"ref":%q,"sha":%q,"repo":{"full_name":"owner/backend"}}}`, space.Branch, sha)
		return true
	})
	remote := s.remoteURL("")
	workflow := setupWorkflowRefusal(t, remote)
	base := gitCommit(t, remote, "main")
	setAgentScript(t, s, fmt.Sprintf(`echo local > feature
echo 'name: updated' > %q
git -C %q -c user.name=Dev -c user.email=d@example.invalid commit -qam "Upstream workflow"`, workflow, remote))
	first := executeIssueFixture(t, s)
	if first.Status != "publishing" {
		t.Fatalf("initial candidate: %s", first.Status)
	}
	space := checkUnpublishedBase(t, s, first.TaskID, base)
	draft.Store(&space)
	fixtureGit(t, space.Path, "diff", "--quiet", base, first.CandidateSha, "--", ".github/workflows")
	if err := s.publishPending(ctx, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	if detail := executionFailure(t, s, first.ID); !strings.Contains(detail, "Workflows write permission") {
		t.Fatal(detail)
	}
	event := "103"
	if legacyRefusal {
		// Older workers refused the follow-up before starting OpenCode.
		queueFollowup(t, s, first.TaskID, event)
		blocked, err := s.claim(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.finish(ctx, blocked.ID, first.TaskID, "failed", "", errSyncUnpublished.Error(), false); err != nil {
			t.Fatal(err)
		}
		event = "104"
	}
	tip := gitCommit(t, remote, "main")
	s.cfg.Agent.OpenCodeCommand = []string{"/bin/sh", "-ec", `
cat > .git/prompt
grep -Fq 'base branch' .git/prompt
grep -Fq '` + tip + `' .git/prompt
if grep -Fq 'Ask the server operator' .git/prompt; then exit 1; fi
test "$(git rev-parse HEAD)" = ` + first.CandidateSha + `
git -c user.name=Dev -c user.email=d@example.invalid merge --no-edit -q refs/abiline/incoming
test "$(cat feature)" = local
printf '{"type":"step_finish","sessionID":"%s"}\n' "$4"`, "agent"}
	var logs bytes.Buffer
	s.logger = common.NewLoggerAtLevel(&logs, slog.LevelDebug)
	queueFollowup(t, s, first.TaskID, event)
	retry := executeNext(t, s, "publishing")
	if !strings.Contains(logs.String(), `"workflow_changes":false`) || strings.Contains(logs.String(), `"workflow_changes":true`) {
		t.Fatal("expected the retry to report no local workflow changes")
	}
	checkUnpublishedBase(t, s, first.TaskID, tip)
	if head, err := space.RemoteHead(ctx, ""); err != nil || head != "" {
		t.Fatalf("unexpected branch before publication: %s (%v)", head, err)
	}
	if err := s.publishPending(ctx, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	task, err := s.store.GetTaskByID(ctx, first.TaskID)
	if err != nil || task.PublishedSha != retry.CandidateSha || task.PullNumber.Int64 != 12 {
		t.Fatalf("retry: published=%s pull=%v (%v)", task.PublishedSha, task.PullNumber, err)
	}
	fixtureGit(t, remote, "merge-base", "--is-ancestor", tip, space.Branch)
	fixtureGit(t, remote, "merge-base", "--is-ancestor", first.CandidateSha, space.Branch)
	fixtureGit(t, remote, "diff", "--quiet", tip, space.Branch, "--", ".github/workflows")
}

func TestIntegrationWorkflowRetryWithInheritedGitignore(t *testing.T) {
	s := workerFixture(t, emptyPullList)
	remote := s.remoteURL("")
	workflow := setupWorkflowRefusal(t, remote)
	setAgentScript(t, s, `git config user.name Dev
git config user.email d@example.invalid
echo local > feature
git add feature
git commit -qm Feature
exit 1`)
	first := executeIssueFixture(t, s)

	if err := os.WriteFile(filepath.Join(remote, ".gitignore"), []byte("cache.txt\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, remote, "add", ".gitignore")
	fixtureGit(t, remote, "-c", "user.name=Dev", "-c", "user.email=d@example.invalid", "commit", "-m", "Ignore cache")
	setAgentScript(t, s, `git merge --no-edit -q refs/abiline/incoming
echo private > cache.txt
git check-ignore -q cache.txt`)
	queueFollowup(t, s, first.TaskID, "103")
	candidate := executeNext(t, s, "publishing")

	if err := os.WriteFile(workflow, []byte("name: updated\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, remote, "-c", "user.name=Dev", "-c", "user.email=d@example.invalid", "commit", "-am", "Upstream workflow")
	if err := s.publishPending(t.Context(), time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	if detail := executionFailure(t, s, candidate.ID); !strings.Contains(detail, "Workflows write permission") {
		t.Fatal(detail)
	}

	setAgentScript(t, s, "git merge --no-edit -q refs/abiline/incoming")
	queueFollowup(t, s, first.TaskID, "104")
	executeNext(t, s, "publishing")
	space := checkUnpublishedBase(t, s, first.TaskID, gitCommit(t, remote, "main"))
	fixtureGit(t, space.Path, "check-ignore", "cache.txt")
	if data, err := os.ReadFile(filepath.Join(space.Path, "cache.txt")); err != nil || string(data) != "private\n" {
		t.Fatalf("cache.txt = %q, %v", data, err)
	}
}

func TestIntegrationInterruptedBaseRepair(t *testing.T) {
	ctx := t.Context()
	s := workerFixture(t)
	setAgentScript(t, s, "echo partial > feature\nexit 1")
	first := executeIssueFixture(t, s)
	base := gitCommit(t, s.remoteURL(""), "main")
	space := checkUnpublishedBase(t, s, first.TaskID, base)
	tip := advanceBase(t, space.Remote)
	if err := space.OfferHead(ctx, "", tip); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, space.Path, "merge", "--ff-only", runner.IncomingRef)
	// Interrupt completion between the SQLite write and the outgoing scan baseline update.
	if err := s.recordWorkspaceHead(ctx, first.TaskID, tip); err != nil {
		t.Fatal(err)
	}
	reopenFixture(t, s)
	// The writable checkout still has the right tip, but only the controller ref can confirm it.
	space.Expected = tip
	fixtureGit(t, space.Repository, "update-ref", runner.IncomingRef, base)
	if _, err := space.PendingBaseUpdate(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if got := gitCommit(t, space.Repository, "refs/abiline/base"); got != base {
		t.Fatalf("scan baseline advanced to %s despite mismatched controller ref", got)
	}
	fixtureGit(t, space.Repository, "update-ref", runner.IncomingRef, tip)
	queueFollowup(t, s, first.TaskID, "103")
	setAgentScript(t, s, `test "$(cat feature)" = partial
test "$(cat README)" = upstream`)
	executeNext(t, s, "publishing")
	checkUnpublishedBase(t, s, first.TaskID, tip)
}
