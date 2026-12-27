//go:build integration

package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gitlab.com/intmaker/abiline/pkg/db"
	"gitlab.com/intmaker/abiline/pkg/runner"
)

func publishWithWorkers(t *testing.T, s *Service, id string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	s.maintenance = []maintenanceJob{newMaintenanceJob("publish", s.publishPending, 0)}
	var workers sync.WaitGroup
	workers.Go(func() { s.controller.RunWorkers(ctx) })
	workers.Go(func() { s.Maintain(ctx) })
	defer func() {
		cancel()
		workers.Wait()
	}()
	return s.controller.PublishWorkspace(ctx, id)
}

func liveDraftHead(t *testing.T, current *atomic.Pointer[runner.Workspace]) func(http.ResponseWriter, *http.Request) bool {
	return func(w http.ResponseWriter, r *http.Request) bool {
		space := current.Load()
		if space == nil {
			return false
		}
		branch := "/repos/owner/backend/branches/" + space.Branch
		if r.URL.Path != "/repos/owner/backend/pulls/12" && r.URL.Path != branch {
			return false
		}
		sha, err := space.RemoteHead(t.Context(), "")
		if err != nil {
			t.Error(err)
		}
		if r.URL.Path == branch {
			fmt.Fprintf(w, `{"name":%q,"commit":{"sha":%q}}`, space.Branch, sha)
			return true
		}
		fmt.Fprintf(w, `{"number":12,"state":"open","draft":true,"base":{"ref":"main","repo":{"full_name":"owner/backend"}},
			"head":{"ref":%q,"sha":%q,"repo":{"full_name":"owner/backend"}}}`, space.Branch, sha)
		return true
	}
}

func TestIntegrationManualPublish(t *testing.T) {
	ctx := t.Context()
	var current atomic.Pointer[runner.Workspace]
	s, draft := publishedDraftFixture(t, liveDraftHead(t, &current))
	id := draft.Load().ID
	task, err := s.store.GetTaskByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	space := s.workspace(task)
	current.Store(&space)
	s.cfg.Agent.OpenCodeCommand = []string{"/bin/false"}
	s.cfg.Hooks.BeforeRun = "must not run"
	s.cfg.Hooks.AfterRun = "must not run"
	s.cfg.Hooks.BeforePublish = filepath.Join(t.TempDir(), "check")
	if err := os.WriteFile(s.cfg.Hooks.BeforePublish, []byte(`test -f new-file`), 0600); err != nil {
		t.Fatal(err)
	}
	// A clean request should not create an execution or touch the task.
	if result, err := s.controller.PublishWorkspace(ctx, id); err != nil || result != "" {
		t.Fatalf("clean checkout: %q, %v", result, err)
	}
	if after, err := s.store.GetTaskByID(ctx, id); err != nil || after.LabelRevision != task.LabelRevision || after.ExpiresAt != task.ExpiresAt {
		t.Fatalf("clean publish changed task state: %v", err)
	}
	if err := os.WriteFile(filepath.Join(space.Path, "README"), []byte("manual\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, space.Path, "add", "README")
	if _, err := publishWithWorkers(t, s, id); err == nil || !strings.Contains(err.Error(), runner.ErrHookFailed.Error()) {
		t.Fatalf("before_publish should reject a missing new-file: %v", err)
	}
	if remote, err := space.RemoteHead(ctx, ""); err != nil || remote != task.PublishedSha {
		t.Fatalf("failed hook changed remote head: %q, %v", remote, err)
	}
	if err := os.WriteFile(filepath.Join(space.Path, "new-file"), []byte("new\n"), 0600); err != nil {
		t.Fatal(err)
	}
	sha, err := publishWithWorkers(t, s, id)
	if err != nil || sha == "" || sha == task.ExpectedSha {
		t.Fatalf("publish: %q, %v", sha, err)
	}
	if remote, err := space.RemoteHead(ctx, ""); err != nil || remote != sha {
		t.Fatalf("remote head %q, expected %q: %v", remote, sha, err)
	}
	fixtureGit(t, space.Remote, "cat-file", "-e", sha+":new-file")
	after, err := s.store.GetTaskByID(ctx, id)
	if err != nil || after.SessionID != task.SessionID || after.ExpectedSha != sha || after.PublishedSha != sha || after.PullNumber != task.PullNumber {
		t.Fatalf("published task: %q %q %q (%v)", after.SessionID, after.ExpectedSha, after.PublishedSha, err)
	}
	if _, err := s.workspace(after).ReuseHead(ctx); err != nil {
		t.Fatalf("cannot continue in the same checkout: %v", err)
	}
	if result, err := s.controller.PublishWorkspace(ctx, id); err != nil || result != "" {
		t.Fatalf("repeat publish: %q, %v", result, err)
	}
	draft.Store(&after)
	fixtureGit(t, space.Path, "-c", "user.name=Author", "-c", "user.email=author@example.org", "commit", "--allow-empty", "-m", "Rerun CI")
	empty := gitCommit(t, space.Path, "HEAD")
	if result, err := publishWithWorkers(t, s, id); err != nil || result != empty {
		t.Fatalf("publish empty commit: %q, want %q (%v)", result, empty, err)
	}
	if remote, err := space.RemoteHead(ctx, ""); err != nil || remote != empty || gitCommit(t, space.Path, "HEAD") != empty {
		t.Fatalf("empty commit not preserved: %q, %v", remote, err)
	}
	updated, err := s.store.GetTaskByID(ctx, id)
	if err != nil || updated.ExpectedSha != empty || updated.PublishedSha != empty {
		t.Fatalf("empty commit not recorded: %q %q %v", updated.ExpectedSha, updated.PublishedSha, err)
	}
	if message, _, err := s.restartInput(ctx, s.store.Queries, id, nil); err != nil || message != "Update repository" {
		t.Fatalf("lost previous restart request: %q (%v)", message, err)
	}
	if pending, err := s.store.ListPendingComments(ctx, time.Now().Unix()); err != nil || len(pending) != 1 {
		t.Fatalf("expected only the original result comment, got %d: %v", len(pending), err)
	}
	draft.Store(&updated)
	s.cfg.Hooks.BeforeRun, s.cfg.Hooks.AfterRun = "", ""
	setAgentScript(t, s, `test "$4" = "`+task.SessionID+`"
test "$(cat README)" = manual
test "$(cat new-file)" = new`)
	queueFollowup(t, s, id, "103")
	executeNext(t, s, "succeeded")
}

func TestIntegrationManualPublishFirstDraft(t *testing.T) {
	ctx := t.Context()
	var draft atomic.Pointer[db.Task]
	s := workerFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/repos/owner/backend/pulls" {
			return false
		}
		if r.Method == http.MethodGet {
			fmt.Fprint(w, "[]")
		} else {
			task := draft.Load()
			fmt.Fprintf(w, `{"number":12,"state":"open","draft":true,"base":{"ref":"main","repo":{"full_name":"owner/backend"}},
				"head":{"ref":%q,"sha":%q,"repo":{"full_name":"owner/backend"}}}`, task.Branch, task.ExpectedSha)
		}
		return true
	})
	setAgentScript(t, s, ":")
	first := executeIssueFixture(t, s)
	task, err := s.store.GetTaskByID(ctx, first.TaskID)
	if err != nil || first.Status != "succeeded" || task.PullNumber.Valid || task.PublishedSha != "" {
		t.Fatalf("initial execution: %q, %v", first.Status, err)
	}
	space := s.workspace(task)
	if err := os.WriteFile(filepath.Join(space.Path, "README"), []byte("already committed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, space.Path, "-c", "user.name=Author", "-c", "user.email=author@example.org", "commit", "-am", "Manual edit")
	task.ExpectedSha = gitLabFixtureHead(t, space.Path)
	draft.Store(&task)
	advanceBase(t, space.Remote)
	sha, err := publishWithWorkers(t, s, task.ID)
	if err != nil || sha != task.ExpectedSha {
		t.Fatalf("publish existing commit: %q, want %q (%v)", sha, task.ExpectedSha, err)
	}
	after, err := s.store.GetTaskByID(ctx, task.ID)
	if err != nil || after.PullNumber.Int64 != 12 || after.PublishedSha != sha || after.SessionID != task.SessionID {
		t.Fatalf("draft not linked: %v, %v", after.PullNumber, err)
	}
}

func TestIntegrationManualPublishReplacedBase(t *testing.T) {
	ctx := t.Context()
	s := workerFixture(t, emptyPullList)
	setAgentScript(t, s, ":")
	first := executeIssueFixture(t, s)
	task, err := s.store.GetTaskByID(ctx, first.TaskID)
	if err != nil || first.Status != "succeeded" {
		t.Fatalf("initial execution: %q, %v", first.Status, err)
	}
	space := s.workspace(task)
	name := filepath.Join(space.Path, "README")
	if err := os.WriteFile(name, []byte("manual\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, space.Remote, "checkout", "--orphan", "replacement")
	fixtureGit(t, space.Remote, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "New history")
	fixtureGit(t, space.Remote, "branch", "-f", "main", "HEAD")
	if _, err := publishWithWorkers(t, s, task.ID); err == nil || !strings.Contains(err.Error(), runner.ErrBranchReplaced.Error()) {
		t.Fatalf("expected divergent history rejection, got %v", err)
	}
	fixtureGit(t, space.Remote, "branch", "-D", "main")
	if _, err := publishWithWorkers(t, s, task.ID); err == nil || !strings.Contains(err.Error(), errBranchCheck.Error()) {
		t.Fatalf("expected missing base rejection, got %v", err)
	}
	if head, err := space.RemoteHead(ctx, ""); err != nil || head != "" {
		t.Fatalf("pushed a branch from replaced history: %q, %v", head, err)
	}
	if content, err := os.ReadFile(name); err != nil || string(content) != "manual\n" || gitCommit(t, space.Path, "HEAD") != task.ExpectedSha {
		t.Fatalf("checkout was modified: %q, %v", content, err)
	}
}

func TestIntegrationManualPublishGuards(t *testing.T) {
	ctx := t.Context()
	s, draft := publishedDraftFixture(t)
	id := draft.Load().ID
	if got := post(s.Handler(), "/publish/"+id, "key", ""); got.Code != http.StatusNotFound {
		t.Fatalf("runner API exposed local publish: %d", got.Code)
	}
	if got := post(s.Handler(), "/tasks", "key", `{"task_id":"`+id+`","target":{"repository":"owner/tracker","type":"issue","number":42},
		"event":{"type":"manual_publish","id":"103"},"message":"Publish"}`); got.Code != http.StatusBadRequest {
		t.Fatalf("accepted manual trigger from CI: %d", got.Code)
	}
	space := s.workspace(*draft.Load())
	t.Setenv("MANUAL_SECRET", "private-setup-value")
	s.cfg.Agent.PassthroughEnvironment = []string{"MANUAL_SECRET"}
	if err := os.WriteFile(filepath.Join(space.Path, "README"), []byte(os.Getenv("MANUAL_SECRET")), 0600); err != nil {
		t.Fatal(err)
	}
	execution, err := s.queueManualPublish(ctx, id)
	if err != nil || execution == "" {
		t.Fatalf("queue manual publish: %q, %v", execution, err)
	}
	if _, err := s.queueManualPublish(ctx, id); !errors.Is(err, errSessionBusy) {
		t.Fatalf("second publish: %v", err)
	}
	wait, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if _, err := s.waitPublication(wait, execution); !errors.Is(err, ErrPublishPending) || !strings.Contains(err.Error(), execution) {
		t.Fatalf("timeout should identify the pending execution: %v", err)
	}
	executeNext(t, s, "failed")
	if _, err := s.waitPublication(ctx, execution); err == nil || !strings.Contains(err.Error(), "pending file matches a protected value") {
		t.Fatalf("expected secret scan failure, got %v", err)
	}
	if head, err := space.RemoteHead(ctx, ""); err != nil || head != draft.Load().PublishedSha {
		t.Fatalf("rejected changes reached remote: %q %v", head, err)
	}
	if err := s.store.RenewExpiry(ctx, db.RenewExpiryParams{
		ID: id,
		ExpiresAt: sql.NullInt64{
			Int64: time.Now().Unix() - 1,
			Valid: true,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.queueManualPublish(ctx, id); !errors.Is(err, errSessionClosed) {
		t.Fatalf("expired task: %v", err)
	}
	if _, err := s.store.RequestFinalization(ctx, db.RequestFinalizationParams{
		ID: id,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.queueManualPublish(ctx, id); !errors.Is(err, errSessionClosed) {
		t.Fatalf("finalizing task: %v", err)
	}
}
