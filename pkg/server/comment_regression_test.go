//go:build integration

package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gitlab.com/intmaker/abiline/pkg/db"
)

func TestIntegrationReactionFailureDoesNotBlockWork(t *testing.T) {
	var ready <-chan struct{}
	var reacted atomic.Bool
	service := workerFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/repos/owner/tracker/issues/comments/100/reactions" {
			return false
		}
		reacted.Store(true)
		select {
		case <-ready:
		default:
			t.Error("worker still waiting for the reaction")
		}
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", fmt.Sprint(time.Now().Add(time.Minute).Unix()))
		w.WriteHeader(http.StatusForbidden)
		return true
	})
	ready = service.controller.workReady
	setAgentScript(t, service, "echo changed > README")
	execution := executeIssueFixture(t, service)
	if !reacted.Load() || execution.Status != "publishing" {
		t.Fatalf("reaction attempted: %t, execution status: %s", reacted.Load(), execution.Status)
	}
}

func TestIntegrationBlockedCredentialNotInResultComment(t *testing.T) {
	service := workerFixture(t)
	setAgentScript(t, service, `printf '%s\n' '//example.invalid/:_authToken=synthetic-fixture' > .npmrc
git add .npmrc
printf '{"type":"text","sessionID":"%s","part":{"text":"Configuration:\\n%s"}}\n' "$4" "$(cat .npmrc)"`)
	execution := executeIssueFixture(t, service)
	if execution.Status != "failed" {
		t.Fatalf("expected publication to be blocked, got %q", execution.Status)
	}
	pending, err := service.store.ListPendingComments(t.Context(), time.Now().Unix())
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending comments: %d, %v", len(pending), err)
	}
	text, err := service.resultText(pending[0])
	if err != nil || strings.Contains(text, "synthetic-fixture") || !strings.Contains(text, "publication blocked") {
		t.Fatalf("failure comment leaked a credential or lost the error: %v", err)
	}
}

func TestIntegrationWithholdCredentialsInPendingReports(t *testing.T) {
	service, _, _ := newIssueFixture(t, nil)
	const id = "exec_fixture"
	for _, report := range []string{
		"Checks: -----BEGIN OPENSSH PRIVATE KEY-----\nsynthetic-fixture",
		"Checks: `//example.invalid/:_authToken=synthetic-fixture`",
		"Checks: npm rejected _authToken=synthetic-fixture",
	} {
		text, err := service.resultText(db.ListPendingCommentsRow{
			ID:     id,
			Status: "succeeded",
			Result: service.cipher.Seal("executions", id, "result", report),
		})
		if err != nil || strings.Contains(text, "synthetic-fixture") || !strings.Contains(text, "Checks: none reported.") {
			t.Errorf("unsafe pending report was not withheld: %v", err)
		}
	}
}

func TestIntegrationResultCommentRetryUsesOriginalAttemptTime(t *testing.T) {
	const commentsPath = "/repos/owner/tracker/issues/42/comments"
	const margin = time.Minute
	// Advance the delivery clock to distinguish the first create attempt from execution completion.
	firstAttempt := time.Now().UTC().Truncate(time.Second).Add(10 * time.Minute)
	var creates atomic.Int32
	var savedBody, retrySince atomic.Value
	service, _, _ := newIssueFixture(t, nil, func(w http.ResponseWriter, r *http.Request) bool {
		switch {
		case r.URL.Path == "/user" && r.Method == http.MethodGet:
			fmt.Fprint(w, `{"id":123,"login":"automation"}`)
		case r.URL.Path == commentsPath && r.Method == http.MethodPost:
			creates.Add(1)
			var request struct{ Body string }
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return true
			}
			savedBody.Store(request.Body)
			w.WriteHeader(http.StatusBadGateway)
		case r.URL.Path == commentsPath && r.Method == http.MethodGet:
			body, ok := savedBody.Load().(string)
			if !ok {
				fmt.Fprint(w, `[]`)
				return true
			}
			retrySince.Store(r.URL.Query().Get("since"))
			updatedAt := firstAttempt.Add(time.Second).Format(time.RFC3339)
			fmt.Fprintf(w, `[{"id":456,"body":%q,"user":{"id":123},"created_at":%q,"updated_at":%q}]`, body, updatedAt, updatedAt)
		default:
			return false
		}
		return true
	})
	service.cfg.MaxConcurrent = 1
	queueIssueExecution(t, service)
	ctx := t.Context()
	claim, err := service.claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.store.FinishExecution(ctx, db.FinishExecutionParams{
		ID:     claim.ID,
		Status: "succeeded",
	}); err != nil {
		t.Fatal(err)
	}
	if err := service.deliverComments(ctx, firstAttempt.Unix()); err != nil {
		t.Fatal(err)
	}
	if creates.Load() != 1 {
		t.Fatalf("expected one create with lost acknowledgement, got %d POSTs", creates.Load())
	}

	store := reopenFixture(t, service)
	restarted, err := newService(service.cfg, store, service.provider, service.logger)
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.deliverComments(ctx, firstAttempt.Add(10*time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}

	rawSince, _ := retrySince.Load().(string)
	since, err := time.Parse(time.RFC3339, rawSince)
	if err != nil || since.Before(firstAttempt.Add(-margin)) || since.After(firstAttempt) {
		t.Errorf("retry ListComments since = %q, want a timestamp within %s before the first create attempt %s",
			rawSince, margin, firstAttempt.Format(time.RFC3339))
	}
	execution, err := store.GetExecutionByEvent(ctx, db.GetExecutionByEventParams{
		TargetRepository: "owner/tracker",
		EventType:        eventIssueComment,
		EventID:          "100",
	})
	if err != nil || execution.CommentState != "delivered" || creates.Load() != 1 {
		t.Errorf("expected delivered result with one create, got state %q, %d POSTs: %v",
			execution.CommentState, creates.Load(), err)
	}
}
