//go:build integration

package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
)

func checkGeneratedComment(t *testing.T, s *Service, target common.Target, id int64, body string, created time.Time) {
	t.Helper()
	got, err := s.store.GetGeneratedComment(t.Context(), db.GetGeneratedCommentParams{
		Host:             s.cfg.gitBase(),
		TargetRepository: target.Repository,
		TargetType:       target.Type,
		TargetNumber:     int64(target.Number),
		CommentID:        id,
	})
	want := sha256.Sum256([]byte(body))
	if err != nil || !bytes.Equal(got.BodySha256, want[:]) || got.CreatedAt <= 0 ||
		!created.IsZero() && got.CreatedAt != created.Unix() {
		t.Fatalf("generated comment %d: %+v, %v", id, got, err)
	}
}

func TestIntegrationStatusCommentMetadata(t *testing.T) {
	var body string
	var posts atomic.Int32
	service := workerFixture(t, controlComment("103", "@abi task-status"),
		controlComment("4523371866", "@abi task-status"),
		controlComment("104", "@abi task-status\n\n"+common.StatusMarker),
		func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != "/repos/owner/tracker/issues/42/comments" || r.Method != http.MethodPost {
				return false
			}
			posts.Add(1)
			var comment struct{ Body string }
			if err := json.NewDecoder(r.Body).Decode(&comment); err != nil {
				t.Error(err)
			}
			body = comment.Body
			fmt.Fprint(w, `{"id":4523371866,"created_at":"2026-01-03T00:00:00Z"}`)
			return true
		})
	if got := post(service.routes(), "/tasks/control", "key", issueStatus); got.Code != 204 || !strings.HasSuffix(body, common.StatusMarker) {
		t.Fatalf("status: %d %q", got.Code, body)
	}
	checkGeneratedComment(t, service, common.Target{
		Repository: "owner/tracker",
		Type:       targetIssue,
		Number:     42,
	}, 4523371866, body, time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC))
	reopenFixture(t, service)
	for _, id := range []string{"4523371866", "104"} {
		if got := post(service.routes(), "/tasks/init", "key", strings.Replace(initIssue, "100", id, 1)); got.Code != 204 {
			t.Fatalf("generated comment %s: init returned %d %s", id, got.Code, got.Body)
		}
		for _, command := range []string{"status", "skipped"} {
			request := strings.Replace(strings.Replace(issueStatus, "103", id, 1), "status", command, 1)
			if got := post(service.routes(), "/tasks/control", "key", request); got.Code != 204 || posts.Load() != 1 {
				t.Fatalf("generated comment %s: %d, posts=%d", id, got.Code, posts.Load())
			}
		}
	}
}

func TestIntegrationGitHubAutomatedTriggers(t *testing.T) {
	head := strings.Repeat("a", 40)
	service, store, _ := newIssueFixture(t, nil, func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/repos/owner/tracker/issues/42":
			fmt.Fprint(w, `{"id":100,"number":42,"state":"open","user":{"login":"robot","type":"Bot"},"body":"@abi task-start"}`)
		case "/repos/owner/tracker/issues/comments/100":
			fmt.Fprint(w, `{"id":100,"issue_url":"https://api.github.com/repos/owner/tracker/issues/42","user":{"login":"robot","type":"Bot"},"body":"@abi fix it"}`)
		case "/repos/owner/backend/pulls/12":
			fmt.Fprintf(w, `{"number":12,"state":"open","head":{"ref":"topic","sha":%q,"repo":{"full_name":"owner/backend"}},
				"base":{"ref":"main","repo":{"full_name":"owner/backend"}}}`, head)
		case "/repos/owner/backend/pulls/12/reviews/300":
			fmt.Fprintf(w, `{"id":300,"user":{"login":"robot","type":"Bot"},"body":"@abi fix it",
				"state":"COMMENTED","commit_id":%q,"submitted_at":"2026-01-01T00:00:00Z"}`, head)
		default:
			if r.Method != http.MethodGet {
				t.Errorf("automated trigger received feedback: %s %s", r.Method, r.URL)
			}
			return false
		}
		return true
	}, controlComment("101", "@abi fix it\n\n<!-- abiline:feedback:issue_comment:123 -->"))
	review := fmt.Sprintf(`{"target":{"repository":"owner/backend","type":"pull_request","number":12},
		"event":{"type":"pull_request_review","id":"300","head_sha":%q}}`, head)
	for _, request := range []string{
		initIssue,
		strings.Replace(initIssue, "issue_comment", "issue_opened", 1),
		strings.Replace(initIssue, "100", "101", 1),
		review,
	} {
		if got := post(service.routes(), "/tasks/init", "key", request); got.Code != 204 {
			t.Errorf("%s: got %d %s", request, got.Code, got.Body)
		}
	}
	if pending, err := store.ListUnresolvedReservations(t.Context()); err != nil || len(pending) != 0 {
		t.Fatalf("unexpected reservations: %v, %v", pending, err)
	}
}

func TestIntegrationLateCommentMarker(t *testing.T) {
	for _, step := range []string{"submit", "retry init", "already queued"} {
		t.Run(step, func(t *testing.T) {
			var edited atomic.Bool
			service, store, _ := newIssueFixture(t, nil, func(w http.ResponseWriter, r *http.Request) bool {
				body := "@abi fix it"
				if edited.Load() {
					body += "\n\n" + common.StatusMarker
				}
				return controlComment("100", body)(w, r)
			}, controlComment("103", "@abi next request"))
			handler := service.routes()
			id := reserveFixture(t, handler)
			submit := fmt.Sprintf(`{"task_id":%q,"target":{"repository":"Owner/Tracker","type":"issue","number":42},
				"event":{"type":"issue_comment","id":"100"},"message":"fix it"}`, id)
			if step == "already queued" {
				if got := post(handler, "/tasks", "key", submit); got.Code != 202 {
					t.Fatal(got.Code, got.Body)
				}
			}
			edited.Store(true)
			path, body := "/tasks/init", initIssue
			if step == "submit" {
				path, body = "/tasks", submit
			}
			if got := post(handler, path, "key", body); got.Code != 204 {
				t.Fatal(got.Code, got.Body)
			}
			if pending, err := store.ListUnresolvedReservations(t.Context()); err != nil || len(pending) != 0 {
				t.Fatalf("ignored event left a reservation: %v, %v", pending, err)
			}
			next := post(handler, "/tasks/init", "key", strings.Replace(initIssue, `"100"`, `"103"`, 1))
			var receipt common.InitResponse
			if next.Code != 200 || json.Unmarshal(next.Body.Bytes(), &receipt) != nil ||
				(receipt.TaskID == id) != (step == "already queued") {
				t.Fatalf("next request: %d %s", next.Code, next.Body)
			}
			if got := post(handler, "/tasks/init", "key", initIssue); got.Code != 204 {
				t.Fatal(got.Code, got.Body)
			}
			if _, err := store.GetTaskByID(t.Context(), receipt.TaskID); err != nil {
				t.Fatalf("ignored event removed the next task: %v", err)
			}
		})
	}
}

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
	if err != nil || strings.Contains(text, "synthetic-fixture") || !strings.Contains(text, "pending file contains a literal npm credential") {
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
			marker := body[strings.LastIndexByte(body, '\n')+1:]
			fmt.Fprintf(w, `[{"id":455,"body":%q,"user":{"id":123}},
				{"id":456,"body":%q,"user":{"id":123},"created_at":%q,"updated_at":%q}]`, "> "+marker, body, updatedAt, updatedAt)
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
	checkGeneratedComment(t, restarted, common.Target{
		Repository: "owner/tracker",
		Type:       targetIssue,
		Number:     42,
	}, 456, savedBody.Load().(string), firstAttempt.Add(time.Second))
}
