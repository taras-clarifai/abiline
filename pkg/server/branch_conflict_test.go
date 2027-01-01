//go:build integration

package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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

func advanceIssueBranch(t *testing.T, s *Service, task db.Task) string {
	t.Helper()
	space := s.workspace(task)
	fixtureGit(t, space.Remote, "checkout", "-b", "external", task.Branch)
	if err := os.WriteFile(filepath.Join(space.Remote, "README"), []byte("external\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, space.Remote, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-am", "External change")
	fixtureGit(t, space.Remote, "branch", "-f", task.Branch, "HEAD")
	head, err := space.RemoteHead(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	return head
}

func queueFollowup(t *testing.T, s *Service, taskID, event string) {
	t.Helper()
	body := fmt.Sprintf(`{"task_id":%q,"target":{"repository":"owner/tracker","type":"issue","number":42},
		"event":{"type":"issue_comment","id":%q},"message":"Follow up"}`, taskID, event)
	if got := post(s.routes(), "/tasks", "key", body); got.Code != http.StatusAccepted {
		t.Fatalf("submit follow-up: %d %s", got.Code, got.Body)
	}
}

func executeNext(t *testing.T, s *Service, want string) db.GetExecutionByIDRow {
	t.Helper()
	ctx := t.Context()
	claim, err := s.claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.execute(ctx, claim.ID); err != nil {
		t.Fatal(err)
	}
	execution, err := s.store.GetExecutionByID(ctx, claim.ID)
	if err != nil || execution.Status != want {
		t.Fatalf("execution: %q, want %q (%v)", execution.Status, want, err)
	}
	return execution
}

func TestIntegrationExistingIssueBranch(t *testing.T) {
	for _, mode := range []string{"unknown branch", "pushed before draft", "resumed before draft", "replaced before draft", "replaced after cleanup", "deleted before draft",
		"unrelated PR", "collision during run", "collision with PR", "deleted during run", "branch API unavailable"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			var branchHead atomic.Value
			var branchChecks atomic.Int32
			s := workerFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
				switch {
				case r.URL.Path == "/repos/owner/backend/pulls" && r.Method == http.MethodGet:
					if mode == "collision with PR" || mode == "unrelated PR" && branchHead.Load() != nil {
						fmt.Fprint(w, `[{"number":123,"state":"open","body":"Unrelated PR"}]`)
						return true
					}
					return emptyPullList(w, r)
				case r.URL.Path == "/repos/owner/backend/pulls" && r.Method == http.MethodPost:
					w.WriteHeader(http.StatusUnprocessableEntity)
					fmt.Fprint(w, `{"message":"Draft unavailable"}`)
				case strings.HasPrefix(r.URL.Path, "/repos/owner/backend/branches/"):
					branchChecks.Add(1)
					if branchHead.Load() == "" {
						http.NotFound(w, r)
						return true
					}
					name := strings.TrimPrefix(r.URL.Path, "/repos/owner/backend/branches/")
					fmt.Fprintf(w, `{"name":%q,"commit":{"sha":%q}}`, name, branchHead.Load())
				default:
					return false
				}
				return true
			})
			id := queueIssueExecution(t, s)
			remote := s.remoteURL("")
			branch := "agent/" + id
			setAgentScript(t, s, "echo candidate > README")
			if mode == "unknown branch" {
				fixtureGit(t, remote, "branch", branch, "main")
				executeNext(t, s, "failed")
				checkBranchCollision(t, s, id)
				return
			}
			first := executeNext(t, s, "publishing")
			collision := mode == "collision during run" || mode == "collision with PR"
			if collision {
				fixtureGit(t, remote, "branch", branch, "main")
			}
			if err := s.publishPending(ctx, time.Now().Unix()); err != nil {
				t.Fatal(err)
			}
			if collision {
				checkBranchCollision(t, s, id)
				return
			}
			task, err := s.store.GetTaskByID(ctx, id)
			if err != nil || task.PullNumber.Valid || task.PublishedSha != first.CandidateSha {
				t.Fatalf("expected a pushed branch without a PR, got %q %v", task.PublishedSha, err)
			}
			if mode == "resumed before draft" || mode == "replaced after cleanup" {
				expireForCleanup(t, s)
				cleanTasks(t, s)
			}
			if mode == "replaced before draft" || mode == "replaced after cleanup" {
				fixtureGit(t, remote, "branch", "-f", branch, "main")
			}
			head := advanceIssueBranch(t, s, task)
			if mode == "deleted before draft" {
				fixtureGit(t, remote, "branch", "-D", branch)
			}
			branchHead.Store(head)
			queueFollowup(t, s, id, "103")
			branchChecks.Store(0)
			setAgentScript(t, s, `test "$(cat README)" = external
echo followup >> README`)
			if mode == "deleted during run" || mode == "branch API unavailable" {
				next := executeNext(t, s, "publishing")
				if mode == "deleted during run" {
					fixtureGit(t, remote, "branch", "-D", branch)
				}
				branchHead.Store("")
				if err := s.publishPending(ctx, time.Now().Unix()); err != nil {
					t.Fatal(err)
				}
				pending, err := s.store.ListPendingComments(ctx, time.Now().Unix()+60)
				if err != nil || len(pending) != 2 || pending[1].Status != "failed" {
					t.Fatalf("missing failure: %d %v", len(pending), err)
				}
				text, err := s.resultText(pending[1])
				if err != nil {
					t.Fatal(err)
				}
				if mode == "branch API unavailable" {
					if strings.Contains(text, "missing") || strings.Contains(text, "unpublished/") {
						t.Fatalf("misclassified inaccessible branch: %q", text)
					}
					return
				}
				if !strings.Contains(text, "restore") || !strings.Contains(text, "refs/abiline/unpublished/"+next.ID) {
					t.Fatalf("missing recovery instructions: %q", text)
				}
				fixtureGit(t, remote, "branch", branch, head)
				branchHead.Store(head)
				queueFollowup(t, s, id, "104")
				setAgentScript(t, s, `test "$(cat README)" = external`)
				executeNext(t, s, "succeeded")
				return
			}
			if mode != "pushed before draft" && mode != "resumed before draft" {
				executeNext(t, s, "failed")
				if mode == "replaced after cleanup" {
					if _, err := os.Lstat(s.workspace(task).Path); !os.IsNotExist(err) {
						t.Fatalf("installed a replacement branch: %v", err)
					}
					if got, err := s.workspace(task).RemoteHead(ctx, ""); err != nil || got != head {
						t.Fatalf("changed remote branch: %q, %v", got, err)
					}
				} else if changed, err := s.workspace(task).HasChanges(ctx); err != nil || changed {
					t.Fatalf("adopted a replacement branch: %v %v", changed, err)
				}
				stored, err := s.store.GetTaskByID(ctx, id)
				if err != nil || stored.ExpectedSha != task.ExpectedSha || stored.PublishedSha != task.PublishedSha {
					t.Fatalf("changed stored heads: %q, %q, %v", stored.ExpectedSha, stored.PublishedSha, err)
				}
				pending, err := s.store.ListPendingComments(ctx, time.Now().Unix()+60)
				if err != nil || len(pending) != 2 {
					t.Fatalf("missing blocked branch result: %d %v", len(pending), err)
				}
				if text, err := s.resultText(pending[1]); err != nil || !strings.Contains(text, "maintainer") {
					t.Fatalf("missing recovery instructions: %q %v", text, err)
				}
				return
			}
			next := executeNext(t, s, "publishing")
			if got := branchChecks.Load(); got != 1 {
				t.Fatalf("checked branch protection %d times, want once", got)
			}
			if err := s.publishPending(ctx, time.Now().Unix()); err != nil {
				t.Fatal(err)
			}
			if got, err := s.workspace(task).RemoteHead(ctx, ""); err != nil || got != next.CandidateSha {
				t.Fatalf("follow-up push: %q, %v", got, err)
			}
			fixtureGit(t, remote, "merge-base", "--is-ancestor", head, next.CandidateSha)
		})
	}
}

type shutdownOnError context.CancelFunc

func (stop shutdownOnError) Write(p []byte) (int, error) {
	stop()
	return len(p), nil
}

func TestIntegrationShutdownOnBranchConflict(t *testing.T) {
	ctx := t.Context()
	s, draft := publishedDraftFixture(t)
	task := *draft.Load()
	queueFollowup(t, s, task.ID, "103")
	setAgentScript(t, s, "echo candidate > README")
	first := executeNext(t, s, "publishing")
	moved := task
	moved.PublishedSha = advanceIssueBranch(t, s, task)
	draft.Store(&moved)

	// Stop the worker as soon as it reports the conflict, before it records the outcome.
	attempt, stop := context.WithCancel(ctx)
	defer stop()
	s.logger = slog.New(slog.NewTextHandler(shutdownOnError(stop), &slog.HandlerOptions{Level: slog.LevelError}))
	now := time.Now().Unix()
	if err := s.publishPending(attempt, now); err != nil {
		t.Fatal(err)
	}
	pending, err := s.store.ListPendingPublications(ctx, now+600)
	if attempt.Err() == nil || err != nil || len(pending) != 1 || pending[0].ID != first.ID ||
		pending[0].Status != "reconciling" || pending[0].Error == nil {
		t.Fatalf("shutdown did not preserve conflict for recovery: %v", err)
	}
}

func TestIntegrationConflictRecoveryAfterRemoteRestoration(t *testing.T) {
	ctx := t.Context()
	s, draft := publishedDraftFixture(t)
	task, err := s.store.GetTaskByID(ctx, draft.Load().ID)
	if err != nil {
		t.Fatal(err)
	}
	space := s.workspace(task)
	queueFollowup(t, s, task.ID, "103")
	setAgentScript(t, s, "echo candidate > README")
	first := executeNext(t, s, "publishing")
	moved := task
	moved.PublishedSha = advanceIssueBranch(t, s, task)
	draft.Store(&moved)

	// Interrupt the outcome write after checkout, leaving the real publication attempt on disk.
	git := s.cfg.Workspace.GitCommand
	s.cfg.Workspace.GitCommand = []string{"/bin/sh", "-ec", `
		/usr/bin/git "$@"
		case " $* " in
			*" checkout "*) touch .git/restored; while [ ! -e .git/resume ]; do sleep 0.01; done;;
		esac`, "git"}
	done := make(chan error, 1)
	go func() { done <- s.publishPending(ctx, time.Now().Unix()) }()
	deadline := time.After(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(space.Path, ".git/restored")); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("publication finished before checkout: %v", err)
		case <-deadline:
			t.Fatal("checkout did not complete")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := s.store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(space.Path, ".git/resume"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil {
		t.Fatal("expected interrupted outcome write")
	}
	s.cfg.Workspace.GitCommand = git
	s.store, err = db.Open(ctx, s.cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, space.Remote, "branch", "-f", task.Branch, task.PublishedSha)
	draft.Store(&task)
	s.bootID = "after-reboot"
	if err := s.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.publishPending(ctx, time.Now().Unix()+600); err != nil {
		t.Fatal(err)
	}
	if head, err := space.RemoteHead(ctx, ""); err != nil || head != task.PublishedSha {
		t.Fatalf("recovery pushed without a new request: %q %v", head, err)
	}
	result, err := s.store.GetExecutionByID(ctx, first.ID)
	if err != nil || result.Status != "failed" {
		t.Fatalf("recovery result: %s %v", result.Status, err)
	}
	queueFollowup(t, s, task.ID, "104")
	setAgentScript(t, s, `test "$(git show refs/abiline/unpublished/`+first.ID+`:README)" = candidate`)
	executeNext(t, s, "succeeded")
}

func gitCommit(t *testing.T, repo, ref string) string {
	t.Helper()
	value, err := exec.Command("git", "-C", repo, "rev-parse", "--verify", ref+"^{commit}").Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(value))
}

func advanceBase(t *testing.T, remote string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(remote, "README"), []byte("upstream\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// This path would fail the outgoing scan if upstream commits were included.
	if err := os.WriteFile(filepath.Join(remote, ".env"), []byte("fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, remote, "add", "-f", ".env")
	fixtureGit(t, remote, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-am", "Base advanced")
	return gitCommit(t, remote, "main")
}

func checkUnpublishedBase(t *testing.T, s *Service, id, head string) runner.Workspace {
	t.Helper()
	task, err := s.store.GetTaskByID(t.Context(), id)
	if err != nil || task.PublishedSha != "" || task.ExpectedSha != head {
		t.Fatalf("expected checkout %s without publication, got %q published %q: %v", head, task.ExpectedSha, task.PublishedSha, err)
	}
	space := s.workspace(task)
	if base := gitCommit(t, space.Repository, "refs/abiline/base"); base != head {
		t.Fatalf("outgoing scan baseline %s, want %s", base, head)
	}
	return space
}

func TestIntegrationRestartBeforeFirstPush(t *testing.T) {
	s := workerFixture(t, controlComment("103", "@abi task-restart Use pagination"), emptyPullList)
	claim, done := startActiveRun(t, s, "echo partial > README")
	base := advanceBase(t, s.remoteURL(""))
	if got := post(s.routes(), "/tasks/control", "key", restartRequest); got.Code != http.StatusNoContent {
		t.Fatalf("restart: %d %s", got.Code, got.Body)
	}
	checkStopped(t, s, claim, done)
	setAgentScript(t, s, `test "$(cat README)" = upstream
test "$(git show stash:README)" = partial
echo replacement >> README`)
	next := executeNext(t, s, "publishing")
	ctx := t.Context()
	space := checkUnpublishedBase(t, s, claim.TaskID, base)
	if parent := gitCommit(t, space.Repository, next.CandidateSha+"^"); parent != base {
		t.Fatalf("replacement parent %s, want %s", parent, base)
	}
	if err := s.publishPending(ctx, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	if head, err := space.RemoteHead(ctx, ""); err != nil || head != next.CandidateSha {
		t.Fatalf("first push after restart: %q %v", head, err)
	}
}

func TestIntegrationInterruptedBaseRefresh(t *testing.T) {
	for _, stage := range []string{"before checkout", "after checkout", "after SQLite update"} {
		t.Run(stage, func(t *testing.T) {
			ctx := t.Context()
			s := workerFixture(t)
			setAgentScript(t, s, ":")
			first := executeIssueFixture(t, s)
			task, err := s.store.GetTaskByID(ctx, first.TaskID)
			if err != nil || first.Status != "succeeded" {
				t.Fatalf("initial run: %s %v", first.Status, err)
			}
			space := s.workspace(task)
			head := advanceBase(t, space.Remote)
			if err := space.SyncHead(ctx, "", syncTarget(task, head)); err != nil {
				t.Fatal(err)
			}
			checkUnpublishedBase(t, s, task.ID, task.ExpectedSha)
			switch stage {
			case "before checkout":
				fixtureGit(t, space.Path, "reset", "--keep", task.ExpectedSha)
			case "after SQLite update":
				if err := s.recordWorkspaceHead(ctx, task.ID, head); err != nil {
					t.Fatal(err)
				}
			}
			reopenFixture(t, s)
			if _, _, err := s.prepare(ctx, task.ID); err != nil {
				t.Fatal(err)
			}
			if stage == "before checkout" {
				checkUnpublishedBase(t, s, task.ID, task.ExpectedSha)
			}
			queueFollowup(t, s, task.ID, "103")
			setAgentScript(t, s, `test "$(cat README)" = upstream
echo agent >> .env
git -c user.name=Fixture -c user.email=fixture@example.invalid commit -am "Unsafe agent change" >/dev/null`)
			failed := executeNext(t, s, "failed")
			checkUnpublishedBase(t, s, task.ID, head)
			comments, err := s.store.ListPendingComments(ctx, time.Now().Unix()+60)
			if err != nil || len(comments) != 2 || comments[1].ID != failed.ID {
				t.Fatalf("missing rejection: %d %v", len(comments), err)
			}
			if text, err := s.resultText(comments[1]); err != nil || !strings.Contains(text, "unpublished commit changes a restricted path") {
				t.Fatalf("unsafe agent commit: %q %v", text, err)
			}
		})
	}
}

func checkBranchCollision(t *testing.T, s *Service, id string) {
	t.Helper()
	task, err := s.store.GetTaskByID(t.Context(), id)
	if err != nil || task.PublishedSha != "" {
		t.Fatalf("unexpected published SHA %q: %v", task.PublishedSha, err)
	}
	space := s.workspace(task)
	if head, err := space.RemoteHead(t.Context(), ""); err != nil || head != task.ExpectedSha {
		t.Fatalf("changed unowned branch: %q %v", head, err)
	}
	if changed, err := space.HasChanges(t.Context()); err != nil || changed {
		t.Fatalf("workspace not ready for retry: %v %v", changed, err)
	}
	comments, err := s.store.ListPendingComments(t.Context(), time.Now().Unix()+60)
	if err != nil || len(comments) != 1 {
		t.Fatalf("missing collision comment: %d %v", len(comments), err)
	}
	if text, err := s.resultText(comments[0]); err != nil || !strings.Contains(text, "already exists") {
		t.Fatalf("unexpected collision message: %q %v", text, err)
	}
}

func TestIntegrationConflictRequiresOriginalCheckout(t *testing.T) {
	s, draft := publishedDraftFixture(t)
	task, err := s.store.GetTaskByID(t.Context(), draft.Load().ID)
	if err != nil {
		t.Fatal(err)
	}
	space := s.workspace(task)
	queueFollowup(t, s, task.ID, "103")
	setAgentScript(t, s, "echo candidate > README")
	first := executeNext(t, s, "publishing")
	checkRejected := func() {
		t.Helper()
		if _, err := space.SaveConflict(t.Context(), first.ID, first.CandidateSha); !errors.Is(err, runner.ErrWorkspaceIdentity) {
			t.Fatalf("accepted changed workspace identity: %v", err)
		}
		if head := gitCommit(t, space.Path, "HEAD"); head != first.CandidateSha {
			t.Fatalf("changed checkout: %s", head)
		}
	}
	fixtureGit(t, space.Path, "checkout", "--detach")
	checkRejected()
	fixtureGit(t, space.Path, "checkout", "-b", "other")
	checkRejected()
	fixtureGit(t, space.Path, "checkout", task.Branch)
	fixtureGit(t, space.Path, "remote", "set-url", "--push", "origin", "other")
	checkRejected()
}

func TestIntegrationManualRetryAfterPushConflict(t *testing.T) {
	for _, mode := range []string{"PR moved", "Git race", "local edits", "interrupted after save", "interrupted after restore"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			s, draft := publishedDraftFixture(t)
			task := *draft.Load()
			space := s.workspace(task)
			queueFollowup(t, s, task.ID, "103")
			setAgentScript(t, s, "echo candidate > README")
			first := executeNext(t, s, "publishing")
			updated := task
			updated.PublishedSha = advanceIssueBranch(t, s, task)
			if mode != "Git race" {
				draft.Store(&updated)
			}
			ref := "refs/abiline/unpublished/" + first.ID
			switch mode {
			case "local edits":
				if err := os.WriteFile(filepath.Join(space.Path, "README"), []byte("private\n"), 0600); err != nil {
					t.Fatal(err)
				}
			case "interrupted after save", "interrupted after restore":
				fixtureGit(t, space.Path, "update-ref", ref, first.CandidateSha)
				if mode == "interrupted after restore" {
					fixtureGit(t, space.Path, "reset", "--keep", task.PublishedSha)
				}
				reopenFixture(t, s)
			}
			now := time.Now().Unix()
			if err := s.publishPending(ctx, now); err != nil {
				t.Fatal(err)
			}
			if head, err := space.RemoteHead(ctx, ""); err != nil || head != updated.PublishedSha {
				t.Fatalf("overwrote concurrent push: %q, %v", head, err)
			}
			comments, err := s.store.ListPendingComments(ctx, now+60)
			if err != nil || len(comments) != 2 || comments[1].Status != "failed" {
				t.Fatalf("missing conflict outcome: %d %v", len(comments), err)
			}
			text, err := s.resultText(comments[1])
			if err != nil || !strings.Contains(text, "branch changed") {
				t.Fatalf("missing conflict explanation: %q %v", text, err)
			}
			fixtureGit(t, space.Repository, "cat-file", "-e", "refs/abiline/candidates/"+first.ID+"^{commit}")
			if mode == "local edits" {
				if data, err := os.ReadFile(filepath.Join(space.Path, "README")); err != nil || string(data) != "private\n" ||
					!strings.Contains(text, "reconciliation") {
					t.Fatalf("unpublished changes: %q %v, %q", data, err, text)
				}
				return
			}
			if !strings.Contains(text, ref) || !strings.Contains(text, "new work comment") || !strings.Contains(text, "@abi continue") {
				t.Fatalf("missing retry instructions: %q", text)
			}
			draft.Store(&updated)
			reopenFixture(t, s)
			queueFollowup(t, s, task.ID, "104")
			s.cfg.Agent.OpenCodeCommand = []string{"/bin/sh", "-ec", `
cat > .git/prompt
grep -Fq 'Follow up' .git/prompt
grep -Fq '` + ref + `' .git/prompt
grep -Fq '` + first.CandidateSha + `' .git/prompt
test "$(cat README)" = external
git show ` + ref + `:README >> README
printf '{"type":"step_finish","sessionID":"%s"}\n' "$4"`, "agent"}
			retry := executeNext(t, s, "publishing")
			if err := s.publishPending(ctx, time.Now().Unix()); err != nil {
				t.Fatal(err)
			}
			if head, err := space.RemoteHead(ctx, ""); err != nil || head != retry.CandidateSha {
				t.Fatalf("retry failed: %q %v", head, err)
			}
			if parent := gitCommit(t, space.Remote, retry.CandidateSha+"^"); parent != updated.PublishedSha {
				t.Fatalf("retry parent: %q", parent)
			}
			checkDraftRetry(t, s, draft, retry.ID, now)
		})
	}
}

func checkDraftRetry(t *testing.T, s *Service, draft *atomic.Pointer[db.Task], executionID string, now int64) {
	t.Helper()
	ctx := t.Context()
	original := draft.Load()
	stored, err := s.store.GetTaskByID(ctx, original.ID)
	if err != nil || stored.SessionID != original.SessionID || stored.PullNumber.Int64 != 12 {
		t.Fatalf("retry lost the session or linked PR: %v", err)
	}
	// GitHub catches up after the push. Reconciliation must confirm the same PR.
	draft.Store(&stored)
	if err := s.publishPending(ctx, now+600); err != nil {
		t.Fatal(err)
	}
	result, err := s.store.GetExecutionByID(ctx, executionID)
	if err != nil || result.Status != "succeeded" {
		t.Fatalf("retry outcome: %q %v", result.Status, err)
	}
}

func TestIntegrationControlAfterExternalPush(t *testing.T) {
	for _, command := range []string{"finish", "restart"} {
		t.Run(command, func(t *testing.T) {
			ctx := t.Context()
			s, draft := publishedDraftFixture(t, controlComment("105", "@abi Follow up"), controlComment("103", "@abi task-finish"),
				controlComment("104", "@abi task-restart Use pagination"))
			task := *draft.Load()
			queueFollowup(t, s, task.ID, "105")
			claim, done := startQueuedRun(t, s, "echo partial > README")
			updated := task
			updated.PublishedSha = advanceIssueBranch(t, s, task)
			draft.Store(&updated)
			restart := strings.Replace(restartRequest, "103", "104", 1)
			control := func(body string) {
				t.Helper()
				if got := post(s.routes(), "/tasks/control", "key", body); got.Code != http.StatusNoContent {
					t.Fatalf("control: %d %s", got.Code, got.Body)
				}
			}
			if command == "finish" {
				control(finishRequest)
				checkStopped(t, s, claim, done)
				control(restart)
				reopenFixture(t, s)
				if _, err := s.claim(ctx); !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("restart ran before cleanup: %v", err)
				}
				cleanTasks(t, s)
				setAgentScript(t, s, `test "$(cat README)" = external
test -z "$(git stash list)"`)
				next := executeNext(t, s, "succeeded")
				resumed, err := s.store.GetTaskByID(ctx, next.TaskID)
				if err != nil || resumed.ID != task.ID || resumed.SessionID == task.SessionID ||
					resumed.PublishedSha != updated.PublishedSha || resumed.PullNumber.Int64 != 12 {
					t.Fatalf("restart after finish: task %s session %s head %s PR %v (%v)",
						resumed.ID, resumed.SessionID, resumed.PublishedSha, resumed.PullNumber, err)
				}
			} else {
				control(restart)
				checkStopped(t, s, claim, done)
				next, err := s.claim(ctx)
				if err != nil || next.EventID != "104" {
					t.Fatalf("restart: %v %v", next, err)
				}
				setAgentScript(t, s, `test "$(cat README)" = external
test "$(git show stash:README)" = partial`)
				if err := s.execute(ctx, next.ID); err != nil {
					t.Fatal(err)
				}
				execution, err := s.store.GetExecutionByID(ctx, next.ID)
				if err != nil || execution.Status != "succeeded" {
					t.Fatalf("replacement: %s %v", execution.Status, err)
				}
			}
			if head, err := s.workspace(task).RemoteHead(ctx, ""); err != nil || head != updated.PublishedSha {
				t.Fatalf("control changed the remote: %q, %v", head, err)
			}
		})
	}
}

func TestIntegrationSubmoduleBranchConflict(t *testing.T) {
	ctx := t.Context()
	var draft atomic.Pointer[db.Task]
	s := workerFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		task := draft.Load()
		if task == nil {
			return false
		}
		switch r.URL.Path {
		case "/repos/owner/backend/pulls":
			if r.Method == http.MethodGet {
				fmt.Fprint(w, "[]")
				return true
			}
			fallthrough
		case "/repos/owner/backend/pulls/12":
			fmt.Fprintf(w, `{"number":12,"state":"open","draft":true,
				"base":{"ref":%q,"repo":{"full_name":"owner/backend"}},
				"head":{"ref":%q,"sha":%q,"repo":{"full_name":"owner/backend"}}}`,
				task.BaseBranch, task.Branch, task.PublishedSha)
		case "/repos/owner/backend/branches/" + task.Branch:
			fmt.Fprintf(w, `{"name":%q,"commit":{"sha":%q}}`, task.Branch, task.PublishedSha)
		default:
			return false
		}
		return true
	})
	allowFixtureSubmodules(t)
	remote := s.remoteURL("")
	module, nested := localRepository(t), localRepository(t)
	for _, pair := range [][2]string{{module, nested}, {remote, module}} {
		fixtureGit(t, pair[0], "-c", "protocol.file.allow=always", "submodule", "add", pair[1], "dep")
		fixtureGit(t, pair[0], "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "Pin dependency")
	}
	initialized := strings.Replace(initIssue, "{", `{"submodules":true,`, 1)
	initResponse := post(s.Handler(), "/tasks/init", "key", initialized)
	if initResponse.Code != http.StatusOK {
		t.Fatalf("init: %d %s", initResponse.Code, initResponse.Body)
	}
	var reservation struct {
		TaskID string `json:"task_id"`
	}
	if err := json.Unmarshal(initResponse.Body.Bytes(), &reservation); err != nil {
		t.Fatal(err)
	}
	queueBody := fmt.Sprintf(`{"task_id":%q,"target":{"repository":"owner/tracker","type":"issue","number":42},
		"event":{"type":"issue_comment","id":"100"},"message":"Update repository"}`, reservation.TaskID)
	if got := post(s.Handler(), "/tasks", "key", queueBody); got.Code != http.StatusAccepted {
		t.Fatalf("queue: %d %s", got.Code, got.Body)
	}
	setAgentScript(t, s, "echo changed > README")
	first := executeNext(t, s, "publishing")
	task, err := s.store.GetTaskByID(ctx, first.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	task.PublishedSha = first.CandidateSha
	draft.Store(&task)
	if err := s.publishPending(ctx, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	// publishPending calls recordPublishedHead which sets both expected_sha and published_sha
	task, err = s.store.GetTaskByID(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(module, "README"), []byte("new\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, module, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-am", "Update dependency")
	queueFollowup(t, s, task.ID, "103")
	setAgentScript(t, s, `git -C dep fetch origin HEAD
git -C dep checkout --detach FETCH_HEAD
git -c user.name=Agent -c user.email=agent@example.invalid add dep
git -c user.name=Agent -c user.email=agent@example.invalid commit -q -m "Update submodule pin"`)
	second := executeNext(t, s, "publishing")
	updated := task
	updated.PublishedSha = advanceIssueBranch(t, s, task)
	draft.Store(&updated)
	original := task.PublishedSha
	ref := "refs/abiline/unpublished/" + second.ID
	if err := s.publishPending(ctx, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	comments, err := s.store.ListPendingComments(ctx, time.Now().Unix()+60)
	if err != nil || len(comments) != 2 || comments[1].Status != "failed" {
		t.Fatalf("missing conflict outcome: %d %v", len(comments), err)
	}
	text, err := s.resultText(comments[1])
	if err != nil || !strings.Contains(text, "branch changed") {
		t.Fatalf("missing conflict explanation: %q %v", text, err)
	}
	if strings.Contains(text, "reconciliation") {
		t.Fatalf("workspace required manual reconciliation instead of recovering: %q", text)
	}
	if !strings.Contains(text, ref) || !strings.Contains(text, "new work comment") {
		t.Fatalf("missing retry instructions: %q", text)
	}
	space := s.workspace(updated)
	if changed, err := space.HasChanges(ctx); err != nil || changed {
		t.Fatalf("workspace not clean after conflict recovery: %v %v", changed, err)
	}
	if head := gitCommit(t, space.Path, "HEAD"); head != original {
		t.Fatalf("workspace HEAD: %q, want %q", head, original)
	}
	status, err := exec.Command("git", "-C", space.Path, "submodule", "status", "--recursive").Output()
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(string(status), "\n") {
		if line != "" && line[0] != ' ' {
			t.Fatalf("submodule status not clean after recovery: %s", line)
		}
	}
	// The unpublished ref is stored in the workspace's git directory via localGit.
	saved, err := exec.Command("git", "-C", space.Path, "for-each-ref", "--format=%(objectname)", ref).Output()
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(saved)) != second.CandidateSha {
		t.Fatalf("saved ref: %q want %q", strings.TrimSpace(string(saved)), second.CandidateSha)
	}
	draft.Store(&updated)
	reopenFixture(t, s)
	queueFollowup(t, s, task.ID, "104")
	setAgentScript(t, s, `test "$(cat README)" = external
test "$(cat dep/README)" = base
git -C dep fetch origin HEAD
git -C dep checkout --detach FETCH_HEAD`)
	retry := executeNext(t, s, "publishing")
	if err := s.publishPending(ctx, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	if head, err := space.RemoteHead(ctx, ""); err != nil || head != retry.CandidateSha {
		t.Fatalf("retry push failed: %q %v", head, err)
	}
	stored, err := s.store.GetTaskByID(ctx, task.ID)
	if err != nil {
		t.Fatalf("reload task: %v", err)
	}
	draft.Store(&stored)
	if err := s.publishPending(ctx, time.Now().Unix()+600); err != nil {
		t.Fatal(err)
	}
	result, err := s.store.GetExecutionByID(ctx, retry.ID)
	if err != nil || result.Status != "succeeded" {
		t.Fatalf("retry outcome: %q %v", result.Status, err)
	}
}

func TestIntegrationClosedOwnPublicationPRRecovery(t *testing.T) {
	for _, tc := range []struct {
		keepOpen      bool
		branchDeleted bool
	}{
		{false, false},
		{true, false},
		{false, true},
		{true, true},
	} {
		name := "default"
		if tc.keepOpen {
			name = "keep_open"
		}
		if tc.branchDeleted {
			name += "_branch_deleted"
		}
		keepOpen := tc.keepOpen
		t.Run(name, func(t *testing.T) {
			var draft atomic.Pointer[db.Task]
			var prClosed atomic.Bool

			service := workerFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
				if keepOpen && githubRecurringIssue(w, r, "Check links\nabi-keep-open: true") {
					return true
				}
				task := draft.Load()
				if task == nil || !prClosed.Load() {
					return false
				}
				body := "Closes owner/tracker#42\n\n" + publicationMarker(task.ID)
				switch r.URL.Path {
				case "/repos/owner/backend/pulls":
					if r.Method == http.MethodGet {
						fmt.Fprintf(w, `[{"number":12,"state":"closed","draft":true,"body":%q,
							"base":{"ref":%q,"repo":{"full_name":"owner/backend"}},
							"head":{"ref":%q,"sha":%q,"repo":{"full_name":"owner/backend"}}}]`,
							body, task.BaseBranch, task.Branch, task.PublishedSha)
						return true
					}
				case "/repos/owner/backend/pulls/12":
					fmt.Fprintf(w, `{"number":12,"state":"closed","draft":true,"body":%q,
						"base":{"ref":%q,"repo":{"full_name":"owner/backend"}},
						"head":{"ref":%q,"sha":%q,"repo":{"full_name":"owner/backend"}}}`,
						body, task.BaseBranch, task.Branch, task.PublishedSha)
					return true
				}
				return false
			}, func(w http.ResponseWriter, r *http.Request) bool {
				task := draft.Load()
				if task == nil {
					return false
				}
				switch r.URL.Path {
				case "/repos/owner/backend/pulls":
					if r.Method == http.MethodGet {
						fmt.Fprint(w, "[]")
						return true
					}
					fallthrough
				case "/repos/owner/backend/pulls/12":
					fmt.Fprintf(w, `{"number":12,"state":"open","draft":true,
						"base":{"ref":%q,"repo":{"full_name":"owner/backend"}},
						"head":{"ref":%q,"sha":%q,"repo":{"full_name":"owner/backend"}}}`,
						task.BaseBranch, task.Branch, task.PublishedSha)
				case "/repos/owner/backend/branches/" + task.Branch:
					fmt.Fprintf(w, `{"name":%q,"commit":{"sha":%q}}`, task.Branch, task.PublishedSha)
				default:
					return false
				}
				return true
			})

			setAgentScript(t, service, "echo changed > README")
			execution := executeIssueFixture(t, service)

			ctx := t.Context()
			task, err := service.store.GetTaskByID(ctx, execution.TaskID)
			if err != nil {
				t.Fatal(err)
			}
			task.PublishedSha = execution.CandidateSha
			draft.Store(&task)

			if err := service.publishPending(ctx, time.Now().Unix()); err != nil {
				t.Fatal(err)
			}

			task, err = service.store.GetTaskByID(ctx, execution.TaskID)
			if err != nil || !task.PullNumber.Valid || task.PullNumber.Int64 != 12 {
				t.Fatalf("expected linked PR after publication: %v, %v", task.PullNumber, err)
			}

			if err := service.store.RecordAssociatedPull(ctx, db.RecordAssociatedPullParams{
				ID:         task.ID,
				PullNumber: sql.NullInt64{},
			}); err != nil {
				t.Fatal(err)
			}

			prClosed.Store(true)

			// Simulate GitHub's "delete head branches on merge": the marker PR is
			// merged and closed, and the remote branch is gone. Recovery must still
			// adopt the closed PR instead of wedging behind errBranchGone.
			if tc.branchDeleted {
				fixtureGit(t, service.remoteURL(""), "branch", "-D", task.Branch)
				if head, hErr := service.workspace(task).RemoteHead(ctx, ""); hErr != nil || head != "" {
					t.Fatalf("expected deleted branch to have no remote head: %q %v", head, hErr)
				}
			}

			_, _, err = service.prepareExecution(ctx, db.GetExecutionByIDRow{
				TaskID:     task.ID,
				TargetType: targetIssue,
				EventType:  eventIssueComment,
			})
			if !errors.Is(err, errLinkedPullClosed) {
				t.Fatalf("expected errLinkedPullClosed from closed own PR, got: %v", err)
			}

			task, err = service.store.GetTaskByID(ctx, task.ID)
			if err != nil || !task.PullNumber.Valid || task.PullNumber.Int64 != 12 {
				t.Fatalf("expected PR to be linked after closed-PR recovery: %v, %v", task.PullNumber, err)
			}

			if keepOpen {
				if task.FinalizationReason.String != "pr_closed" {
					t.Fatalf("expected keep_open task to have pr_closed finalization_reason: %v", task.FinalizationReason)
				}
			} else {
				if task.Lifecycle != lifecycleOpen {
					t.Fatalf("expected non-keep_open task to remain open: %q", task.Lifecycle)
				}
			}
		})
	}
}

func TestIntegrationClosedOwnPublicationPRRecoveryEmptySession(t *testing.T) {
	var draft atomic.Pointer[db.Task]
	var prClosed atomic.Bool

	service := workerFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		task := draft.Load()
		if task == nil || !prClosed.Load() {
			return false
		}
		body := "Closes owner/tracker#42\n\n" + publicationMarker(task.ID)
		switch r.URL.Path {
		case "/repos/owner/backend/pulls":
			if r.Method == http.MethodGet {
				fmt.Fprintf(w, `[{"number":12,"state":"closed","draft":true,"body":%q,
					"base":{"ref":%q,"repo":{"full_name":"owner/backend"}},
					"head":{"ref":%q,"sha":%q,"repo":{"full_name":"owner/backend"}}}]`,
					body, task.BaseBranch, task.Branch, task.PublishedSha)
				return true
			}
		case "/repos/owner/backend/pulls/12":
			fmt.Fprintf(w, `{"number":12,"state":"closed","draft":true,"body":%q,
				"base":{"ref":%q,"repo":{"full_name":"owner/backend"}},
				"head":{"ref":%q,"sha":%q,"repo":{"full_name":"owner/backend"}}}`,
				body, task.BaseBranch, task.Branch, task.PublishedSha)
			return true
		}
		return false
	}, func(w http.ResponseWriter, r *http.Request) bool {
		task := draft.Load()
		if task == nil {
			return false
		}
		switch r.URL.Path {
		case "/repos/owner/backend/pulls":
			if r.Method == http.MethodGet {
				fmt.Fprint(w, "[]")
				return true
			}
			fallthrough
		case "/repos/owner/backend/pulls/12":
			fmt.Fprintf(w, `{"number":12,"state":"open","draft":true,
				"base":{"ref":%q,"repo":{"full_name":"owner/backend"}},
				"head":{"ref":%q,"sha":%q,"repo":{"full_name":"owner/backend"}}}`,
				task.BaseBranch, task.Branch, task.PublishedSha)
		case "/repos/owner/backend/branches/" + task.Branch:
			fmt.Fprintf(w, `{"name":%q,"commit":{"sha":%q}}`, task.Branch, task.PublishedSha)
		default:
			return false
		}
		return true
	})

	setAgentScript(t, service, "echo changed > README")
	execution := executeIssueFixture(t, service)

	ctx := t.Context()
	task, err := service.store.GetTaskByID(ctx, execution.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	task.PublishedSha = execution.CandidateSha
	draft.Store(&task)

	if err := service.publishPending(ctx, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}

	task, err = service.store.GetTaskByID(ctx, execution.TaskID)
	if err != nil || !task.PullNumber.Valid || task.PullNumber.Int64 != 12 {
		t.Fatalf("expected linked PR after publication: %v, %v", task.PullNumber, err)
	}

	originalBranch := task.Branch

	if err := service.store.RecordAssociatedPull(ctx, db.RecordAssociatedPullParams{
		ID:         task.ID,
		PullNumber: sql.NullInt64{},
	}); err != nil {
		t.Fatal(err)
	}

	prClosed.Store(true)

	if err := service.store.RecordWorkspace(ctx, db.RecordWorkspaceParams{
		ID:          task.ID,
		Branch:      task.Branch,
		SessionID:   "",
		ExpectedSha: task.ExpectedSha,
	}); err != nil {
		t.Fatal(err)
	}

	space := service.workspace(task)
	for _, p := range []string{space.Path, space.Repository} {
		if err := os.RemoveAll(p); err != nil {
			t.Fatal(err)
		}
	}

	state, prepared, err := service.prepareExecution(ctx, db.GetExecutionByIDRow{
		TaskID:     task.ID,
		TargetType: targetIssue,
		EventType:  eventIssueComment,
	})
	if err != nil {
		t.Fatalf("expected prepareExecution to succeed for empty-session recovery, got: %v", err)
	}
	if !state.Created {
		t.Fatalf("expected workspace to be created")
	}
	if prepared.Branch == originalBranch {
		t.Fatalf("expected new branch after recovery, got same branch: %q", prepared.Branch)
	}
	if prepared.SessionID == "" {
		t.Fatal("expected non-empty session ID after recovery")
	}
}
