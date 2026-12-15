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

func TestIntegrationReconcileExistingPull(t *testing.T) {
	for _, mode := range []string{"stale head", "confirmed head", "changed base"} {
		t.Run(mode, func(t *testing.T) { testReconcileExistingPull(t, mode) })
	}
}

func testReconcileExistingPull(t *testing.T, mode string) {
	service, draft := publishedDraftFixture(t)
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
	}
	runAttempts()
	execution, err = service.store.GetExecutionByID(ctx, claim.ID)
	if err != nil || execution.Status != want {
		t.Fatalf("reconciliation got %q, want %q: %v", execution.Status, want, err)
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
				w.WriteHeader(http.StatusBadGateway)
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
