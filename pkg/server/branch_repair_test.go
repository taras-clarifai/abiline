//go:build integration

package server

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gitlab.com/intmaker/abiline/pkg/db"
	"gitlab.com/intmaker/abiline/pkg/runner"
)

// Prepare a collaborator's commit without moving the PR branch until the test chooses to.
func concurrentPushFixture(t *testing.T) (*Service, db.Task, string) {
	t.Helper()
	var current atomic.Pointer[runner.Workspace]
	s, draft := publishedDraftFixture(t, liveDraftHead(t, &current), controlComment("104", "@abi task-stop"))
	task, err := s.store.GetTaskByID(t.Context(), draft.Load().ID)
	if err != nil {
		t.Fatal(err)
	}
	space := s.workspace(task)
	current.Store(&space)
	fixtureGit(t, space.Remote, "checkout", "-b", "collaborator", task.Branch)
	// The incoming .env must not be scanned as an outgoing change.
	for _, name := range []string{"README", ".env"} {
		if err := os.WriteFile(filepath.Join(space.Remote, name), []byte("external\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	fixtureGit(t, space.Remote, "add", "-f", ".env")
	fixtureGit(t, space.Remote, "-c", "user.name=Human", "-c", "user.email=h@example.invalid", "commit", "-am", "Human edit")
	queueFollowup(t, s, task.ID, "103")
	return s, task, gitCommit(t, space.Remote, "HEAD")
}

func TestIntegrationReconcileRemotePush(t *testing.T) {
	for _, mode := range []string{"dirty", "local commit", "during run", "ignored", "unresolved", "unsafe", "second push"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			s, task, tip := concurrentPushFixture(t)
			space := s.workspace(task)
			s.cfg.Hooks.Command = []string{"/usr/bin/env", "ROLE=hook", "/bin/sh", "-s"}
			s.cfg.Hooks.BeforeRun = recordHook(t, "before")
			s.cfg.Hooks.AfterRun = recordHook(t, "after")
			s.cfg.Hooks.BeforePublish = recordHook(t, "publish")
			first := fmt.Sprintf("echo local > README\ngit -C %q branch -f %q %s", space.Remote, task.Branch, tip)
			order := "before\nwork\nrepair\nafter\npublish\n"
			if mode == "dirty" || mode == "local commit" {
				fixtureGit(t, space.Remote, "branch", "-f", task.Branch, tip)
				if err := os.WriteFile(filepath.Join(space.Path, "README"), []byte("local\n"), 0600); err != nil {
					t.Fatal(err)
				}
				if mode == "local commit" {
					fixtureGit(t, space.Path, "-c", "user.name=Dev", "-c", "user.email=d@example.invalid", "commit", "-am", "Manual")
				}
				first = "exit 1"
				order = "before\nrepair\nafter\npublish\n"
			}
			conflict := `test "$(cat README)" = local
test "$(git rev-parse refs/abiline/incoming)" = ` + tip + `
git reset --soft ` + task.ExpectedSha + `
git -c user.name=Dev -c user.email=d@example.invalid stash push -q
git merge --ff-only --quiet refs/abiline/incoming
if git stash apply >/dev/null 2>&1; then exit 1; fi
test -n "$(git ls-files -u)"`
			repair := conflict + `
printf 'external\nlocal\n' > README
git add README`
			switch mode {
			case "local commit":
				repair += "\ngit -c user.name=Dev -c user.email=d@example.invalid commit -qm Reapplied"
			case "ignored":
				repair = "git update-ref refs/abiline/incoming HEAD"
			case "unresolved":
				s.cfg.Hooks.AfterRun = "" // Exercise the repair check without a hook snapshot rejecting the index first.
				repair = conflict
			case "unsafe":
				repair += "\necho fixture > new.key"
			case "second push":
				repair += fmt.Sprintf(`
git -C %q -c user.name=Human -c user.email=h@example.invalid commit -q --allow-empty -m Newer
git -C %q branch -f %q HEAD`, space.Remote, space.Remote, task.Branch)
			}
			s.cfg.Agent.OpenCodeCommand = []string{"/bin/sh", "-ec", `
test "$4" = ` + task.SessionID + `
if grep -q ` + tip + `; then
  echo repair >> .git/test-hooks
  ` + repair + `
else
  echo work >> .git/test-hooks
  ` + first + `
fi
printf '{"type":"step_finish","sessionID":"%s"}\n' "$4"`, "agent"}
			if mode == "ignored" || mode == "unresolved" || mode == "unsafe" {
				e := executeNext(t, s, "failed")
				detail := executionFailure(t, s, e.ID)
				if gitCommit(t, space.Remote, task.Branch) != tip || e.CandidateSha != "" {
					t.Fatal("accepted incomplete or unsafe repair")
				}
				if mode == "unsafe" {
					if !strings.Contains(detail, "pending change touches a restricted path") || strings.Contains(detail, "new.key") {
						t.Fatal(detail)
					}
					return
				}
				want := errRepairIncomplete
				if mode == "unresolved" {
					want = runner.ErrRepairConflict
				}
				stored, err := s.store.GetTaskByID(ctx, task.ID)
				if err != nil || stored.ExpectedSha != task.ExpectedSha || stored.PublishedSha != task.PublishedSha ||
					detail != want.Error() {
					t.Fatalf("incomplete repair: expected %q, published %q, detail %q (%v)", stored.ExpectedSha, stored.PublishedSha, detail, err)
				}
				if mode == "unresolved" {
					fixtureGit(t, space.Path, "cat-file", "-e", ":3:README")
					return
				}
				if data, err := os.ReadFile(filepath.Join(space.Path, "README")); err != nil || string(data) != "local\n" {
					t.Fatalf("lost local work: %q (%v)", data, err)
				}
				return
			}
			e := executeNext(t, s, "publishing")
			if got, err := os.ReadFile(filepath.Join(space.Path, ".git/test-hooks")); err != nil || string(got) != order {
				t.Fatalf("run order: %q (%v)", got, err)
			}
			if gitCommit(t, space.Repository, e.CandidateSha+"^") != tip {
				t.Fatal("candidate based on stale head")
			}
			if err := s.publishPending(ctx, time.Now().Unix()); err != nil {
				t.Fatal(err)
			}
			checkRepairReport(t, s, space, e.ID)
			if mode == "second push" {
				if gitCommit(t, space.Remote, task.Branch) != gitCommit(t, space.Remote, "HEAD") ||
					gitCommit(t, space.Path, "refs/abiline/unpublished/"+e.ID) != e.CandidateSha {
					t.Fatal("lost late push or candidate")
				}
				return
			}
			content, err := exec.Command("git", "-C", space.Remote, "show", task.Branch+":README").Output()
			if err != nil || string(content) != "external\nlocal\n" {
				t.Fatalf("published: %q (%v)", content, err)
			}
		})
	}
}

func TestIntegrationMergeRepairPaths(t *testing.T) {
	const incomingFirst = `local=$(git rev-parse HEAD)
git reset --hard -q refs/abiline/incoming
git merge --no-edit -q "$local"`
	for _, mode := range []string{"incoming first", "incoming second", "edit", "delete", "reverted key", "restored by merge"} {
		t.Run(mode, func(t *testing.T) {
			s, task, tip := concurrentPushFixture(t)
			space := s.workspace(task)
			fixtureGit(t, space.Remote, "branch", "-f", task.Branch, tip)
			if err := os.WriteFile(filepath.Join(space.Path, "local-file"), []byte("local\n"), 0600); err != nil {
				t.Fatal(err)
			}
			var repair string
			switch mode {
			case "incoming first":
				repair = incomingFirst
			case "incoming second":
				repair = "git merge --no-edit -q refs/abiline/incoming"
			case "edit":
				repair = `git merge --no-commit -q refs/abiline/incoming
echo changed > .env
git commit -qam Merge`
			case "delete":
				repair = "git merge -s ours --no-edit -q refs/abiline/incoming"
			case "reverted key":
				repair = `echo fixture > bad.key
git add -f bad.key
git commit -qm Add
git rm -q bad.key
git commit -qm Remove
` + incomingFirst
			case "restored by merge":
				// Neither a combined diff nor the final tree shows the intermediate removal of .env.
				repair = `git merge -s ours --no-edit -q refs/abiline/incoming
git checkout -qb other refs/abiline/incoming
git commit --allow-empty -qm Other
git checkout -q -
git merge --no-commit -q other
git checkout refs/abiline/incoming -- .env README
git commit -qm Restore`
			}
			setAgentScript(t, s, `git config user.name Dev
git config user.email dev@example.invalid
git add local-file
git commit -qm Local
`+repair)
			if mode != "incoming first" && mode != "incoming second" {
				e := executeNext(t, s, "failed")
				if detail := executionFailure(t, s, e.ID); !strings.Contains(detail, "unpublished commit changes a restricted path") || e.CandidateSha != "" {
					t.Fatalf("expected unsafe path rejection, got %q, candidate %q", detail, e.CandidateSha)
				}
				return
			}
			e := executeNext(t, s, "publishing")
			if err := s.publishPending(t.Context(), time.Now().Unix()); err != nil {
				t.Fatal(err)
			}
			head := gitCommit(t, space.Remote, task.Branch)
			paths, err := exec.Command("git", "-C", space.Remote, "diff", "--name-only", tip, head).Output()
			if err != nil || head != e.CandidateSha || string(paths) != "local-file\n" {
				t.Fatalf("published %s with changes %q (%v)", head, paths, err)
			}
		})
	}
}

func TestIntegrationStopDuringBranchRepair(t *testing.T) {
	s, task, tip := concurrentPushFixture(t)
	space := s.workspace(task)
	claim, done := startQueuedRun(t, s, fmt.Sprintf(`
if ! git rev-parse --verify refs/abiline/incoming >/dev/null 2>&1; then
  echo partial > README
  git -C %q branch -f %q %s
  printf '{"type":"step_finish","sessionID":"%%s"}\n' "$4"
  exit 0
fi`, space.Remote, space.Branch, tip))
	stop := strings.NewReplacer("status", "stop", "103", "104").Replace(issueStatus)
	if got := post(s.Handler(), "/tasks/control", "key", stop); got.Code != http.StatusNoContent {
		t.Fatalf("stop: %d %s", got.Code, got.Body)
	}
	checkStopped(t, s, claim, done)
	content, err := exec.Command("git", "-C", space.Path, "show", "stash:README").Output()
	if err != nil || string(content) != "partial\n" || gitCommit(t, space.Remote, task.Branch) != tip {
		t.Fatalf("stopped repair: %q (%v)", content, err)
	}
}

func TestIntegrationEmptyBranchRepair(t *testing.T) {
	for _, mode := range []string{"before run", "during run", "already included", "agent failed", "empty commit", "staged only"} {
		t.Run(mode, func(t *testing.T) {
			s, task, tip := concurrentPushFixture(t)
			space := s.workspace(task)
			if mode == "before run" || mode == "already included" || mode == "empty commit" || mode == "staged only" {
				fixtureGit(t, space.Remote, "branch", "-f", task.Branch, tip)
				content := "local\n"
				if mode == "already included" {
					content = "external\n"
				}
				if err := os.WriteFile(filepath.Join(space.Path, "README"), []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
				if mode == "empty commit" {
					fixtureGit(t, space.Path, "-c", "user.name=Dev", "-c", "user.email=d@example.invalid", "commit", "-am", "Work")
				}
				if mode == "staged only" {
					// Stage the edit, then restore the worktree to HEAD so the change survives only in
					// the index (MM with the worktree at the baseline) when the checkpoint is taken.
					fixtureGit(t, space.Path, "add", "README")
					fixtureGit(t, space.Path, "restore", "--source=HEAD", "--worktree", "--", "README")
				}
			}
			afterReset := ":"
			switch mode {
			case "agent failed":
				afterReset = "exit 1"
			case "empty commit":
				afterReset = "git -c user.name=Dev -c user.email=d@example.invalid commit --allow-empty -qm Empty"
			}
			script := fmt.Sprintf(`if git rev-parse --verify refs/abiline/incoming >/dev/null 2>&1; then
  git reset --hard -q refs/abiline/incoming
  %s
else
  echo local > README
  git -C %q branch -f %q %s
fi`, afterReset, space.Remote, task.Branch, tip)
			setAgentScript(t, s, script)
			want := "failed"
			if mode == "already included" {
				want = "succeeded"
			}
			e := executeNext(t, s, want)
			ref := "refs/abiline/pre-repair/" + e.ID
			if e.CandidateSha != "" || gitCommit(t, space.Remote, task.Branch) != tip {
				t.Fatal("empty repair changed the remote")
			}
			if want == "failed" && mode != "agent failed" && executionFailure(t, s, e.ID) != errRepairEmpty.Error() {
				t.Fatal("discarded work was not reported")
			}
			if mode != "already included" {
				// Staged-only work survives in the checkpoint's second parent (the index tree),
				// not in its main (worktree) tree which matches the baseline.
				showRef := ref
				if mode == "staged only" {
					showRef = ref + "^2"
				}
				data, err := exec.Command("git", "-C", space.Path, "show", showRef+":README").Output()
				if err != nil || string(data) != "local\n" {
					t.Fatalf("lost local edit: %q (%v)", data, err)
				}
			}
			checkRepairReport(t, s, space, e.ID)
		})
	}
}

func checkRepairReport(t *testing.T, s *Service, space runner.Workspace, id string) {
	t.Helper()
	comments, err := s.store.ListPendingComments(t.Context(), time.Now().Unix()+60)
	if err != nil || len(comments) != 2 {
		t.Fatalf("missing repair outcome: %d (%v)", len(comments), err)
	}
	ref := "refs/abiline/pre-repair/" + id
	text, err := s.resultText(comments[1])
	if err != nil || !strings.Contains(text, ref) || !strings.Contains(text, gitCommit(t, space.Path, ref)) {
		t.Fatalf("missing recovery ref or commit: %q (%v)", text, err)
	}
}

func TestIntegrationEmptyRepairAfterCleanSync(t *testing.T) {
	s, task, first := concurrentPushFixture(t)
	space := s.workspace(task)
	fixtureGit(t, space.Remote, "branch", "-f", task.Branch, first)
	// README changed on both advances. Only the new file belongs to this run.
	for _, file := range []string{"README", "new-file"} {
		if err := os.WriteFile(filepath.Join(space.Remote, file), []byte("second\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	fixtureGit(t, space.Remote, "add", "new-file")
	fixtureGit(t, space.Remote, "-c", "user.name=Human", "-c", "user.email=h@example.invalid", "commit", "-am", "Second update")
	setAgentScript(t, s, fmt.Sprintf(`if git rev-parse --verify refs/abiline/incoming >/dev/null 2>&1; then
  git reset --hard -q refs/abiline/incoming
else
  echo second > new-file
  git -C %q branch -f %q HEAD
fi`, space.Remote, task.Branch))
	executeNext(t, s, "succeeded")
}

func TestIntegrationBranchProbeDeadline(t *testing.T) {
	s, _, _ := concurrentPushFixture(t)
	s.cfg.Agent.TimeoutSeconds = 1
	// Only the first workspace check after OpenCode exceeds the remaining agent budget.
	s.cfg.Workspace.GitCommand = []string{"/bin/sh", "-ec", `
if test -f .git/slow; then
  rm .git/slow
  exec sleep 2
fi
exec /usr/bin/git "$@"`, "git"}
	setAgentScript(t, s, "echo done > README\ntouch .git/slow")
	executeNext(t, s, "publishing")
}

func TestIntegrationConcurrentRepairCheckpointSize(t *testing.T) {
	s, task, tip := concurrentPushFixture(t)
	space := s.workspace(task)
	setAgentScript(t, s, fmt.Sprintf(`truncate -s 1048577 output
git -C %q branch -f %q %s`, space.Remote, task.Branch, tip))
	failed := executeNext(t, s, "failed")
	if detail := executionFailure(t, s, failed.ID); detail != runner.ErrCheckpointSize.Error() || failed.CandidateSha != "" {
		t.Fatalf("unexpected repair result: %q, candidate %q", detail, failed.CandidateSha)
	}
}

func TestIntegrationConcurrentRepairPreservesIgnoredFiles(t *testing.T) {
	s, task, tip := concurrentPushFixture(t)
	space := s.workspace(task)
	setAgentScript(t, s, fmt.Sprintf(`echo local.txt > .gitignore
git add .gitignore
git -c user.name=Dev -c user.email=dev@example.invalid commit -qm "Ignore local output"
echo private > local.txt
git check-ignore -q local.txt
git -C %q branch -f %q %s`, space.Remote, task.Branch, tip))

	for attempt := range 2 {
		if attempt == 1 {
			queueFollowup(t, s, task.ID, "104")
			setAgentScript(t, s, "exit 1")
		}
		failed := executeNext(t, s, "failed")
		if detail := executionFailure(t, s, failed.ID); detail != runner.ErrIgnoredFiles.Error() || failed.CandidateSha != "" {
			t.Fatalf("unexpected repair result: %q, candidate %q", detail, failed.CandidateSha)
		}
		fixtureGit(t, space.Path, "check-ignore", "local.txt")
		if data, err := os.ReadFile(filepath.Join(space.Path, "local.txt")); err != nil || string(data) != "private\n" {
			t.Fatalf("local.txt = %q, %v", data, err)
		}
		if head := gitCommit(t, space.Remote, task.Branch); head != tip {
			t.Fatalf("remote changed to %s", head)
		}
	}
}

func TestIntegrationBlockedRollbackReportsSavedCommit(t *testing.T) {
	s, task, tip := concurrentPushFixture(t)
	space := s.workspace(task)
	setAgentScript(t, s, "echo local.txt > .gitignore\necho private > local.txt")
	first := executeNext(t, s, "publishing")
	fixtureGit(t, space.Remote, "branch", "-f", task.Branch, tip)
	if err := s.publishPending(t.Context(), time.Now().Unix()); err != nil {
		t.Fatal(err)
	}

	ref := "refs/abiline/unpublished/" + first.ID
	detail := executionFailure(t, s, first.ID)
	if !strings.Contains(detail, ref) || !strings.Contains(detail, "checked out") ||
		!strings.Contains(detail, runner.ErrIgnoredFiles.Error()) || strings.Contains(detail, "local.txt") {
		t.Fatalf("unexpected rollback guidance: %q", detail)
	}
	for _, name := range []string{"HEAD", ref} {
		if got := gitCommit(t, space.Path, name); got != first.CandidateSha {
			t.Fatalf("%s = %s, want %s", name, got, first.CandidateSha)
		}
	}
	fixtureGit(t, space.Path, "check-ignore", "local.txt")
}

func TestIntegrationRepairRequiresCheckpoint(t *testing.T) {
	s, task, tip := concurrentPushFixture(t)
	space := s.workspace(task)
	fixtureGit(t, space.Remote, "branch", "-f", task.Branch, tip)
	fixtureGit(t, space.Path, "update-ref", "refs/abiline/pre-repair", "HEAD")
	path := filepath.Join(space.Path, "README")
	if err := os.WriteFile(path, []byte("local\n"), 0600); err != nil {
		t.Fatal(err)
	}
	setAgentScript(t, s, "echo replaced > README")
	e := executeNext(t, s, "failed")
	if got, err := os.ReadFile(path); err != nil || string(got) != "local\n" || executionFailure(t, s, e.ID) != errRepairCheckpoint.Error() {
		t.Fatalf("ran repair without a checkpoint: %q (%v)", got, err)
	}
}

func savedConflictFixture(t *testing.T, s *Service, space runner.Workspace, tip string) (ref, candidate string) {
	t.Helper()
	setAgentScript(t, s, "echo candidate > README")
	e := executeNext(t, s, "publishing")
	fixtureGit(t, space.Remote, "branch", "-f", space.Branch, tip)
	if err := s.publishPending(t.Context(), time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	ref = "refs/abiline/unpublished/" + e.ID
	if gitCommit(t, space.Path, ref) != e.CandidateSha {
		t.Fatal("candidate not saved")
	}
	return ref, e.CandidateSha
}

func TestIntegrationDirtyRetryAfterPushConflict(t *testing.T) {
	for _, mode := range []string{"original", "changed"} {
		t.Run(mode, func(t *testing.T) {
			s, task, tip := concurrentPushFixture(t)
			space := s.workspace(task)
			ref, candidate := savedConflictFixture(t, s, space, tip)
			if mode == "changed" {
				fixtureGit(t, space.Path, "update-ref", ref, task.PublishedSha)
			}
			if err := os.WriteFile(filepath.Join(space.Path, "extra-local"), []byte("new edit"), 0600); err != nil {
				t.Fatal(err)
			}
			queueFollowup(t, s, task.ID, "104")
			s.cfg.Agent.OpenCodeCommand = []string{"/bin/sh", "-ec", `
cat > .git/prompt
git merge --ff-only -q refs/abiline/incoming
printf '{"type":"step_finish","sessionID":"%s"}\n' "$4"`, "agent"}
			executeNext(t, s, "publishing")
			data, err := os.ReadFile(filepath.Join(space.Path, ".git", "prompt"))
			prompt := string(data)
			want := mode == "original"
			if err != nil || !strings.Contains(prompt, tip) || !strings.Contains(prompt, "Untracked paths: 1") ||
				strings.Contains(prompt, ref) != want || strings.Contains(prompt, candidate) != want ||
				strings.Contains(prompt, "@abi continue") {
				t.Fatalf("unexpected recovery context: %q (%v)", prompt, err)
			}
		})
	}
}

func TestIntegrationSkipIneligibleSavedWork(t *testing.T) {
	for _, mode := range []string{"changed ref", "symbolic ref", "already included", "rewritten history"} {
		t.Run(mode, func(t *testing.T) {
			s, task, tip := concurrentPushFixture(t)
			space := s.workspace(task)
			ref, candidate := savedConflictFixture(t, s, space, tip)
			switch mode {
			case "changed ref":
				fixtureGit(t, space.Path, "update-ref", ref, task.PublishedSha)
			case "symbolic ref":
				fixtureGit(t, space.Path, "update-ref", "refs/heads/other", candidate)
				fixtureGit(t, space.Path, "symbolic-ref", ref, "refs/heads/other")
			case "already included":
				fixtureGit(t, space.Remote, "fetch", space.Path, ref)
				fixtureGit(t, space.Remote, "branch", "-f", task.Branch, candidate)
			case "rewritten history":
				fixtureGit(t, space.Remote, "branch", "-f", task.Branch, "main")
			}
			queueFollowup(t, s, task.ID, "104")
			s.cfg.Agent.OpenCodeCommand = []string{"/bin/sh", "-ec", `
if grep -Fq 'refs/abiline/unpublished/'; then exit 1; fi
printf '{"type":"step_finish","sessionID":"%s"}\n' "$4"`, "agent"}
			executeNext(t, s, "succeeded")
		})
	}
}
