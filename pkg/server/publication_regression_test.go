//go:build integration

package server

import (
	"database/sql"
	"encoding/json"
	"errors"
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
)

func TestIntegrationFollowupAfterExternalPush(t *testing.T) {
	for _, mode := range []string{"rebase", "fast forward", "dirty", "unpublished commit", "fetch race"} {
		t.Run(mode, func(t *testing.T) {
			var reviewed atomic.Value
			service, draft := publishedDraftFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != "/repos/owner/backend/pulls/12/reviews/300" {
					return false
				}
				fmt.Fprintf(w, `{"id":300,"user":{"login":"maintainer"},"state":"COMMENTED",
					"commit_id":%q,"submitted_at":"2026-01-01T00:00:00Z"}`, reviewed.Load())
				return true
			})
			ctx := t.Context()
			task := *draft.Load()
			space := service.workspace(task)
			remote := service.remoteURL("")
			if mode == "fast forward" {
				fixtureGit(t, remote, "checkout", "-b", "update", task.Branch)
			}
			if err := os.WriteFile(filepath.Join(remote, "README"), []byte("external\n"), 0600); err != nil {
				t.Fatal(err)
			}
			fixtureGit(t, remote, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-am", "External update")
			fixtureGit(t, remote, "branch", "-f", task.Branch, "HEAD")
			updated := task
			var err error
			updated.PublishedSha, err = space.RemoteHead(ctx, "")
			if err != nil || updated.PublishedSha == task.PublishedSha {
				t.Fatalf("external head: %q, %v", updated.PublishedSha, err)
			}
			draft.Store(&updated)
			reviewed.Store(updated.PublishedSha)
			handler := service.routes()
			reserve := `{"target":{"repository":"owner/backend","type":"pull_request","number":12},
				"event":{"type":"issue_comment","id":"200"}}`
			if got := post(handler, "/tasks/init", "key", reserve); got.Code != http.StatusOK {
				t.Fatalf("resolve updated PR: %d %s", got.Code, got.Body)
			}
			stale := fmt.Sprintf(`{"task_id":%q,"target":{"repository":"owner/backend","type":"pull_request","number":12},
				"event":{"type":"pull_request_review","id":"300","head_sha":%q},"message":"Stale review"}`, task.ID, task.PublishedSha)
			if got := post(handler, "/tasks", "key", stale); got.Code != http.StatusConflict || !strings.Contains(got.Body.String(), "review does not match") {
				t.Fatalf("stale review: %d %s", got.Code, got.Body)
			}
			body := fmt.Sprintf(`{"task_id":%q,"target":{"repository":"owner/tracker","type":"issue","number":42},
				"event":{"type":"issue_comment","id":"103"},"message":"Follow up"}`, task.ID)
			if mode == "fast forward" {
				body = strings.Replace(stale, task.PublishedSha, updated.PublishedSha, 1)
			}
			if got := post(handler, "/tasks", "key", body); got.Code != http.StatusAccepted {
				t.Fatalf("submit follow-up: %d %s", got.Code, got.Body)
			}
			path := filepath.Join(space.Path, "README")
			want := "changed\n"
			switch mode {
			case "dirty", "unpublished commit":
				want = "private\n"
				if err := os.WriteFile(path, []byte(want), 0600); err != nil {
					t.Fatal(err)
				}
				if mode == "unpublished commit" {
					fixtureGit(t, space.Path, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-am", "Unpublished")
				}
			case "fetch race":
				fixtureGit(t, remote, "branch", "-f", task.Branch, task.PublishedSha)
			}
			setAgentScript(t, service, `touch .git/ran
test "$(cat README)" = external
echo follow-up >> README`)
			claim, err := service.claim(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := service.execute(ctx, claim.ID); err != nil {
				t.Fatal(err)
			}
			stored, err := service.store.GetTaskByID(ctx, task.ID)
			if err != nil || stored.SessionID != task.SessionID {
				t.Fatalf("lost original session: %v", err)
			}
			execution, err := service.store.GetExecutionByID(ctx, claim.ID)
			if err != nil {
				t.Fatal(err)
			}
			if mode != "rebase" && mode != "fast forward" {
				data, err := os.ReadFile(path)
				if err != nil || string(data) != want || execution.Status != "failed" ||
					stored.ExpectedSha != task.PublishedSha || stored.PublishedSha != task.PublishedSha {
					t.Fatalf("failed sync did not preserve workspace: %q %s %v", data, execution.Status, err)
				}
				if _, err := os.Stat(filepath.Join(space.Path, ".git", "ran")); !os.IsNotExist(err) {
					t.Fatalf("OpenCode ran before synchronization: %v", err)
				}
				if mode != "fetch race" {
					detail := executionFailure(t, service, execution.ID)
					if !strings.Contains(detail, "remote branch") || !strings.Contains(detail, "unpublished") || !strings.Contains(detail, "retry") {
						t.Fatalf("missing recovery instructions: %q", detail)
					}
				}
				return
			}
			if stored.ExpectedSha != updated.PublishedSha || stored.PublishedSha != updated.PublishedSha || execution.Status != "publishing" {
				t.Fatalf("sync failed: expected=%q published=%q status=%s", stored.ExpectedSha, stored.PublishedSha, execution.Status)
			}
			if err := service.publishPending(ctx, time.Now().Unix()); err != nil {
				t.Fatal(err)
			}
			if head, err := space.RemoteHead(ctx, ""); err != nil || head != execution.CandidateSha {
				t.Fatalf("follow-up was not pushed: %q %v", head, err)
			}
			fixtureGit(t, remote, "merge-base", "--is-ancestor", updated.PublishedSha, execution.CandidateSha)
		})
	}
}

func TestIntegrationLinkedPullClosesBeforePush(t *testing.T) {
	testUnavailablePullBeforePush(t, http.StatusConflict, "cancelled", "Reopen")
}

func TestIntegrationLinkedPullMissingBeforePush(t *testing.T) {
	testUnavailablePullBeforePush(t, http.StatusNotFound, "failed", "access")
}

func TestIntegrationResumeIssueAfterMerge(t *testing.T) {
	var merged atomic.Pointer[db.Task]
	s, draft := publishedDraftFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		task := merged.Load()
		if task == nil || r.URL.Path != "/repos/owner/backend/pulls/12" {
			return false
		}
		fmt.Fprintf(w, `{"number":12,"state":"closed","merged":true,
			"base":{"ref":"main","repo":{"full_name":"owner/backend"}},
			"head":{"ref":%q,"sha":%q,"repo":{"full_name":"owner/backend"}}}`, task.Branch, task.PublishedSha)
		return true
	})
	original := draft.Load()
	merged.Store(original)
	fixtureGit(t, s.remoteURL(""), "merge", "--ff-only", original.Branch)
	fixtureGit(t, s.remoteURL(""), "branch", "-d", original.Branch)
	if err := s.requestFinalization(t.Context(), original.ID, issueClosed, sql.NullInt64{}); err != nil {
		t.Fatal(err)
	}
	cleanTasks(t, s)
	queueFollowup(t, s, original.ID, "103")
	setAgentScript(t, s, `test "$(cat README)" = changed
echo followup >> README`)
	next := executeNext(t, s, "publishing")
	task, err := s.store.GetTaskByID(t.Context(), next.TaskID)
	if err != nil || task.ID != original.ID || task.Branch == original.Branch || task.PullNumber.Valid ||
		task.PublishedSha != "" || task.ExpectedSha != original.PublishedSha {
		t.Fatalf("new issue branch: %q, PR %v, base %s (%v)", task.Branch, task.PullNumber, task.ExpectedSha, err)
	}
	pending, err := s.store.ListPendingComments(t.Context(), time.Now().Unix())
	if err != nil || len(pending) != 1 || pending[0].PullNumber.Int64 != 12 {
		t.Fatalf("original result lost its PR link: %d pending (%v)", len(pending), err)
	}
}

func testUnavailablePullBeforePush(t *testing.T, status int, outcome, hint string) {
	var unavailable atomic.Pointer[db.Task]
	service, draft := publishedDraftFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		task := unavailable.Load()
		if task == nil || r.URL.Path != "/repos/owner/backend/pulls/12" {
			return false
		}
		if status == http.StatusNotFound {
			http.NotFound(w, r)
			return true
		}
		fmt.Fprintf(w, `{"number":12,"state":"closed",
			"base":{"ref":%q,"repo":{"full_name":"owner/backend"}},
			"head":{"ref":%q,"sha":%q,"repo":{"full_name":"owner/backend"}}}`, task.BaseBranch, task.Branch, task.PublishedSha)
		return true
	})
	task := draft.Load()
	setAgentScript(t, service, "echo follow-up > README")
	queueFollowup(t, service, task.ID, "103")
	execution := executeNext(t, service, "publishing")
	unavailable.Store(task)
	ctx := t.Context()
	if err := service.publishPending(ctx, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	stored, err := service.store.GetTaskByID(ctx, task.ID)
	if err != nil || stored.Lifecycle != lifecycleOpen || stored.PublishedSha != task.PublishedSha {
		t.Fatalf("issue task after PR closure: %q, %q, %v", stored.Lifecycle, stored.PublishedSha, err)
	}
	comments, err := service.store.ListPendingComments(ctx, time.Now().Unix())
	if err != nil || len(comments) != 2 || comments[1].ID != execution.ID || comments[1].Status != outcome {
		t.Fatalf("missing %s outcome: %d comments, %v", outcome, len(comments), err)
	}
	ref := "refs/abiline/unpublished/" + execution.ID
	detail, err := service.resultText(comments[1])
	if err != nil || !strings.Contains(detail, ref) || !strings.Contains(detail, hint) {
		t.Errorf("missing saved commit or recovery instructions: %q, %v", detail, err)
	}
	space := service.workspace(stored)
	if head, err := space.RemoteHead(ctx, ""); err != nil || head != task.PublishedSha {
		t.Fatalf("remote changed after closure: %q, %v", head, err)
	}
	got := post(service.routes(), "/tasks", "key", `{"task_id":"`+task.ID+`",
		"target":{"repository":"owner/tracker","type":"issue","number":42},
		"event":{"type":"issue_comment","id":"104"},"message":"Follow up"}`)
	body := got.Body.String()
	if got.Code != status || !strings.Contains(body, hint) ||
		status == http.StatusConflict && (!strings.Contains(body, "@abi task-finish") || !strings.Contains(body, "new branch")) {
		t.Errorf("issue follow-up without an open PR: %d %s", got.Code, body)
	}

	unavailable.Store(nil)
	reopenFixture(t, service)
	setAgentScript(t, service, `test "$(cat README)" = changed
test "$(git rev-parse `+ref+`)" = `+execution.CandidateSha+`
git show `+ref+`:README > README`)
	queueFollowup(t, service, task.ID, "104")
	retry := executeNext(t, service, "publishing")
	now := time.Now().Unix()
	if err := service.publishPending(ctx, now); err != nil {
		t.Fatal(err)
	}
	if head, err := space.RemoteHead(ctx, ""); err != nil || head != retry.CandidateSha {
		t.Fatalf("retry after reopening: %q, %v", head, err)
	}
	checkDraftRetry(t, service, draft, retry.ID, now)
}

func TestIntegrationReconcileExistingPull(t *testing.T) {
	for _, mode := range []string{"stale head", "confirmed head", "changed base", "missing pull"} {
		t.Run(mode, func(t *testing.T) { testReconcileExistingPull(t, mode) })
	}
}

func testReconcileExistingPull(t *testing.T, mode string) {
	var missing atomic.Bool
	service, draft := publishedDraftFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		if missing.Load() && r.URL.Path == "/repos/owner/backend/pulls/12" {
			http.NotFound(w, r)
			return true
		}
		return false
	})
	id := draft.Load().ID
	setAgentScript(t, service, "echo follow-up > README")
	response := post(service.Handler(), "/tasks", "key", `{"task_id":"`+id+`",
		"target":{"repository":"owner/backend","type":"pull_request","number":12},
		"event":{"type":"issue_comment","id":"200"},"message":"Update draft"}`)
	if response.Code != http.StatusAccepted {
		t.Fatal(response.Body.String())
	}
	ctx := t.Context()
	claim, err := service.claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.execute(ctx, claim.ID); err != nil {
		t.Fatal(err)
	}
	// Git accepts the follow-up, but the PR API still reports the original draft head.
	now := time.Now().Unix()
	runAttempts := func() {
		t.Helper()
		for range maxPublicationAttempts {
			if err := service.publishPending(ctx, now); err != nil {
				t.Fatal(err)
			}
			now += 600
		}
	}
	runAttempts()
	execution, err := service.store.GetExecutionByID(ctx, claim.ID)
	if err != nil || execution.Status != "reconciling" {
		t.Fatalf("expected read-only reconciliation, got %q: %v", execution.Status, err)
	}
	task, err := service.store.GetTaskByID(ctx, id)
	if err != nil || execution.CandidateSha == "" || task.PublishedSha != execution.CandidateSha {
		t.Fatalf("follow-up push was not recorded: %q, %v", task.PublishedSha, err)
	}
	want := "failed"
	switch mode {
	case "confirmed head":
		draft.Store(&task)
		want = "succeeded"
	case "changed base":
		task.BaseBranch = "other"
		draft.Store(&task)
	case "missing pull":
		missing.Store(true)
	}
	runAttempts()
	execution, err = service.store.GetExecutionByID(ctx, claim.ID)
	if err != nil || execution.Status != want {
		t.Fatalf("reconciliation got %q, want %q: %v", execution.Status, want, err)
	}
}

func TestIntegrationDraftConflictDuringFinalization(t *testing.T) {
	var creates atomic.Int32
	var service *Service
	var taskID string
	service = workerFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/repos/owner/backend/pulls" || r.Method != http.MethodPost {
			return false
		}
		if creates.Add(1) == 1 {
			if err := service.requestFinalization(r.Context(), taskID, issueClosed, sql.NullInt64{}); err != nil {
				t.Error(err)
			}
			w.WriteHeader(http.StatusConflict)
		} else {
			w.WriteHeader(http.StatusBadGateway)
		}
		return true
	}, emptyPullList)
	setAgentScript(t, service, "echo complete > README")
	execution := executeIssueFixture(t, service)
	taskID = execution.TaskID
	for _, now := range []int64{time.Now().Unix(), time.Now().Add(time.Hour).Unix()} {
		if err := service.publishPending(t.Context(), now); err != nil {
			t.Fatal(err)
		}
	}
	if creates.Load() != 1 {
		t.Fatalf("expected one authorized draft POST, got %d", creates.Load())
	}
}

func TestIntegrationReconcilesDraftCreatedOnLastPublicationAttempt(t *testing.T) {
	const pullsPath = "/repos/owner/backend/pulls"
	const pullNumber = 12
	var pull, remote atomic.Value
	var creates, readsAfterCreate atomic.Int32
	service := workerFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		switch {
		case r.URL.Path == pullsPath && r.Method == http.MethodPost:
			attempt := creates.Add(1)
			if attempt > maxPublicationAttempts {
				t.Errorf("draft creation exceeded the write budget: attempt %d", attempt)
			}
			if attempt != maxPublicationAttempts {
				w.WriteHeader(http.StatusBadGateway)
				return true
			}
			var request struct {
				Body  string
				Head  string
				Base  string
				Draft bool
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || !request.Draft {
				t.Errorf("expected draft creation: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return true
			}
			sha, err := exec.CommandContext(r.Context(), "git", "-C", remote.Load().(string),
				"rev-parse", "refs/heads/"+request.Head).Output()
			if err != nil {
				t.Errorf("read pushed draft head: %v", err)
				w.WriteHeader(http.StatusInternalServerError)
				return true
			}
			pull.Store(fmt.Sprintf(`{"number":%d,"state":"open","draft":true,"body":%q,
				"base":{"ref":%q,"repo":{"full_name":"owner/backend"}},
				"head":{"ref":%q,"sha":%q,"repo":{"full_name":"owner/backend"}}}`,
				pullNumber, request.Body, request.Base, request.Head, strings.TrimSpace(string(sha))))
			w.WriteHeader(http.StatusBadGateway)
			return true
		case r.URL.Path == "/repos/owner/tracker/issues/comments/100/reactions" && creates.Load() == 0:
			return false
		case r.Method != http.MethodGet:
			t.Errorf("unexpected GitHub write: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return true
		case r.URL.Path == pullsPath:
			existing, _ := pull.Load().(string)
			if existing != "" && readsAfterCreate.Add(1) == 1 {
				githubOutage(w)
				return true
			}
			fmt.Fprint(w, "["+existing+"]")
			return true
		case r.URL.Path == pullsPath+"/12":
			if existing, ok := pull.Load().(string); ok {
				fmt.Fprint(w, existing)
				return true
			}
		}
		return false
	})
	service.cfg.MaxConcurrent = 1
	remotePath := service.remoteURL("")
	remote.Store(remotePath)
	gitDir := filepath.Join(remotePath, ".git")
	if err := os.WriteFile(filepath.Join(gitDir, "hooks", "pre-receive"),
		[]byte("#!/bin/sh\nprintf 'push\\n' >> publication-writes\n"), 0700); err != nil {
		t.Fatal(err)
	}
	setAgentScript(t, service, "echo changed > README")
	execution := executeIssueFixture(t, service)
	if execution.Status != "publishing" || execution.CandidateSha == "" {
		t.Fatalf("fixture did not stage a candidate: status %q, SHA %q", execution.Status, execution.CandidateSha)
	}

	ctx := t.Context()
	now := time.Now().Unix()
	for tick := range maxPublicationAttempts {
		if err := service.publishPending(ctx, now+int64(tick)*600); err != nil {
			t.Fatal(err)
		}
	}
	reopenFixture(t, service)
	if err := service.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	pending, err := service.store.GetExecutionByID(ctx, execution.ID)
	if err != nil || pending.Status != "reconciling" {
		t.Fatalf("ambiguous draft was not durably held: %q, %v", pending.Status, err)
	}
	otherID := enqueueUnrelatedExecution(t, service)
	claim, err := service.claim(ctx)
	if err != nil || claim.ID != otherID {
		t.Fatalf("read-only reconciliation occupied the worker slot: claim %q, %v", claim.ID, err)
	}
	if err := service.publishPending(ctx, now+int64(maxPublicationAttempts)*600); err != nil {
		t.Fatal(err)
	}

	if pull.Load() == nil || creates.Load() != maxPublicationAttempts {
		t.Fatalf("expected a draft created by the last write, got %d draft writes", creates.Load())
	}
	writes, err := os.ReadFile(filepath.Join(gitDir, "publication-writes"))
	if err != nil || string(writes) != "push\n" {
		t.Errorf("expected one Git push, recorded %q: %v", writes, err)
	}
	finished, err := service.store.GetExecutionByID(ctx, execution.ID)
	if err != nil || finished.Status != "succeeded" {
		t.Errorf("draft creation was not reconciled: status %q after %d reads following creation: %v",
			finished.Status, readsAfterCreate.Load(), err)
	}
	task, err := service.store.GetTaskByID(ctx, execution.TaskID)
	if err != nil || !task.PullNumber.Valid || task.PullNumber.Int64 != pullNumber || task.PublishedSha != execution.CandidateSha {
		t.Errorf("publication not associated: pull %v, SHA %q, want pull %d, SHA %q: %v",
			task.PullNumber, task.PublishedSha, pullNumber, execution.CandidateSha, err)
	}
}

func TestIntegrationFinalizesUnattemptedPublicationWithoutRemote(t *testing.T) {
	var closed atomic.Bool
	service := workerFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet || r.URL.Path != "/repos/owner/tracker/issues/42" || !closed.Load() {
			return false
		}
		fmt.Fprint(w, `{"number":42,"state":"closed"}`)
		return true
	})
	service.cfg.MaxConcurrent = 1
	setAgentScript(t, service, "echo changed > README")
	execution := executeIssueFixture(t, service)
	if execution.Status != "publishing" || execution.CandidateSha == "" {
		t.Fatalf("fixture did not stage a candidate: status %q, SHA %q", execution.Status, execution.CandidateSha)
	}
	if err := os.Rename(service.remoteURL(""), filepath.Join(t.TempDir(), "offline")); err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	otherID := enqueueUnrelatedExecution(t, service)
	if _, err := service.claim(ctx); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("fixture candidate did not occupy the only worker slot: %v", err)
	}

	closed.Store(true)
	response := post(service.Handler(), "/tasks/finalize", "key", `{
		"target":{"repository":"owner/tracker","type":"issue","number":42},"reason":"issue_closed"}`)
	if response.Code != http.StatusAccepted {
		t.Fatalf("finalization request: %d %s", response.Code, response.Body)
	}
	now := time.Now().Unix()
	if err := service.publishPending(ctx, now); err != nil {
		t.Fatal(err)
	}
	if err := service.cleanFinalizedTasks(ctx, now); err != nil {
		t.Fatal(err)
	}

	finished, err := service.store.GetExecutionByID(ctx, execution.ID)
	if err != nil || finished.Status != "cancelled" {
		t.Errorf("execution status = %q, want cancelled: %v", finished.Status, err)
	}
	task, err := service.store.GetTaskByID(ctx, execution.TaskID)
	if err != nil || task.Lifecycle != "finalized" || task.PublishedSha != "" || task.PullNumber.Valid {
		t.Errorf("expected finalized task with no publication, got lifecycle %q, SHA %q, pull %v: %v",
			task.Lifecycle, task.PublishedSha, task.PullNumber, err)
	}
	pending, err := service.store.ListPendingComments(ctx, now)
	if err != nil || len(pending) != 1 || pending[0].ID != execution.ID || pending[0].Status != "cancelled" {
		t.Errorf("expected a pending cancellation comment for %s, got %v: %v", execution.ID, pending, err)
	}
	claim, err := service.claim(ctx)
	if err != nil || claim.ID != otherID {
		t.Errorf("closure did not free the worker slot for unrelated work: claim %q, %v", claim.ID, err)
	}
}

func enqueueUnrelatedExecution(t *testing.T, service *Service) string {
	t.Helper()
	ctx := t.Context()
	const otherID = "unrelated"
	rows, err := service.store.ReserveTask(ctx, db.ReserveTaskParams{
		ID:               otherID,
		OriginType:       targetIssue,
		OriginRepository: "other/tracker",
		OriginNumber:     1,
		SourceRepository: "other/backend",
		BaseBranch:       "main",
	})
	if err != nil || rows != 1 {
		t.Fatalf("reserve unrelated task: %d, %v", rows, err)
	}
	if err := service.store.EnqueueExecution(ctx, db.EnqueueExecutionParams{
		ID:               otherID,
		TaskID:           otherID,
		TargetRepository: "other/tracker",
		TargetType:       targetIssue,
		TargetNumber:     1,
		EventType:        eventIssueComment,
		EventID:          "200",
		Receipt:          []byte{},
		Message:          []byte{},
		Context:          []byte{},
	}); err != nil {
		t.Fatal(err)
	}
	return otherID
}

// TestIntegrationPublicationFailsWhenRepositoryDisallowed verifies that an execution
// whose repository is no longer allowed by the server config fails terminally instead
// of being retried forever.
//
// loadOpenTask returns errNotAllowed once the config rejects the task's repositories.
// Before the fix, handlePublicationFailure matched the generic `case stateErr != nil:`
// branch and rescheduled another attempt, so the execution retried indefinitely,
// ignoring both the terminal "Publication rejected" case (which already names
// errNotAllowed) and the maxPublicationAttempts cap.
func TestIntegrationPublicationFailsWhenRepositoryDisallowed(t *testing.T) {
	service := workerFixture(t)
	setAgentScript(t, service, "echo changed > README")
	execution := executeIssueFixture(t, service)
	if execution.Status != "publishing" || execution.CandidateSha == "" {
		t.Fatalf("fixture did not stage a candidate: status %q, SHA %q", execution.Status, execution.CandidateSha)
	}
	if !service.cfg.validRepository(execution.SourceRepository) || !service.cfg.validRepository(execution.OriginRepository) {
		t.Fatalf("fixture repositories must be allowed before disallowing: %q, %q",
			execution.SourceRepository, execution.OriginRepository)
	}

	// Simulate a server restart under a config that no longer allows the task's repositories.
	service.cfg.GitLab = &GitLabConfig{AllowedGroups: []string{"unrelated-group"}}
	if service.cfg.validRepository(execution.SourceRepository) || service.cfg.validRepository(execution.OriginRepository) {
		t.Fatalf("disallowed repositories must be rejected by validRepository")
	}

	ctx := t.Context()
	now := time.Now().Unix()
	if err := service.publishPending(ctx, now); err != nil {
		t.Fatalf("publication sweep should settle the disallowed execution without surfacing an error: %v", err)
	}

	// The execution must settle as failed with the terminal "Publication rejected" detail.
	detail := executionFailure(t, service, execution.ID)
	if detail != "Publication rejected. Changes were preserved." {
		t.Fatalf("unexpected failure detail: %q", detail)
	}

	// No retry may be scheduled, even well past the capped (~5 minute) backoff window.
	pending, err := service.store.ListPendingPublications(ctx, now+3600)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range pending {
		if p.ID == execution.ID {
			t.Fatalf("disallowed publication was scheduled for retry: %+v", p)
		}
	}

	// Repeated scheduler sweeps must not resurrect the terminal execution or grow attempts.
	for tick := range maxPublicationAttempts + 2 {
		if err := service.publishPending(ctx, now+int64(tick)*600); err != nil {
			t.Fatal(err)
		}
	}
	again, err := service.store.GetExecutionByID(ctx, execution.ID)
	if err != nil || again.Status != "failed" {
		t.Fatalf("terminal execution was retried after disallow: status %q: %v", again.Status, err)
	}
}
