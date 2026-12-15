//go:build integration

package server

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
)

func TestIntegrationTaskRouteLogs(t *testing.T) {
	service, store, _ := newIssueFixture(t, []string{"maintainer"}, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/repos/owner/backend/pulls/12" {
			return false
		}
		fmt.Fprint(w, `{"number":12,"state":"closed","base":{"repo":{"full_name":"owner/backend"}}}`)
		return true
	})
	var logs bytes.Buffer
	service.logger = common.NewLogger(&logs)
	handler := service.Handler()
	decoder := json.NewDecoder(&logs)

	init := post(handler, "/tasks/init", "key", initIssue)
	var reservation common.InitResponse
	if err := json.Unmarshal(init.Body.Bytes(), &reservation); err != nil || init.Code != http.StatusOK || reservation.TaskID == "" {
		t.Fatalf("reserve: %d %s", init.Code, init.Body)
	}
	taskID := reservation.TaskID
	checkLog := func(requestID, route, taskID, pull string) map[string]any {
		t.Helper()
		var event map[string]any
		if err := decoder.Decode(&event); err != nil {
			t.Fatalf("read log for %s: %v", route, err)
		}
		if event["request_id"] != requestID || event["route"] != "POST "+route ||
			event["github_issue"] != "owner/tracker#42" || event["task_id"] != taskID {
			t.Fatalf("unexpected request log: %v", event)
		}
		if pull == "" && event["github_pr"] != nil || pull != "" && event["github_pr"] != pull {
			t.Fatalf("unexpected PR in log: %v", event)
		}
		return event
	}
	checkLog(init.Header().Get("X-Request-ID"), "/tasks/init", taskID, "")

	// A repeated init learns the task ID even when admission is rejected.
	duplicate := post(handler, "/tasks/init", "key", initIssue)
	if duplicate.Code != http.StatusConflict {
		t.Fatalf("duplicate reservation: %d %s", duplicate.Code, duplicate.Body)
	}
	checkLog(duplicate.Header().Get("X-Request-ID"), "/tasks/init", taskID, "")

	submission := fmt.Sprintf(`{"task_id":%q,"target":{"repository":"Owner/Tracker","type":"issue","number":42},
		"event":{"type":"issue_comment","id":"100"},"message":"private prompt"}`, taskID)
	submit := post(handler, "/tasks", "key", submission)
	var receipt common.ExecutionReceipt
	if err := json.Unmarshal(submit.Body.Bytes(), &receipt); err != nil || submit.Code != http.StatusAccepted || receipt.ExecutionID == "" {
		t.Fatalf("submit: %d %s", submit.Code, submit.Body)
	}
	if bytes.Contains(logs.Bytes(), []byte("private prompt")) {
		t.Fatal("submission logged the prompt")
	}
	event := checkLog(submit.Header().Get("X-Request-ID"), "/tasks", taskID, "")
	if event["execution_id"] != receipt.ExecutionID {
		t.Fatalf("unexpected submission log: %v", event)
	}

	if err := store.RecordAssociatedPull(t.Context(), db.RecordAssociatedPullParams{
		ID:         taskID,
		PullNumber: sql.NullInt64{Int64: 12, Valid: true},
	}); err != nil {
		t.Fatal(err)
	}
	retry := post(handler, "/tasks", "key", submission)
	if retry.Code != http.StatusAccepted {
		t.Fatalf("retry submission: %d %s", retry.Code, retry.Body)
	}
	event = checkLog(retry.Header().Get("X-Request-ID"), "/tasks", taskID, "owner/backend#12")
	if event["execution_id"] != receipt.ExecutionID {
		t.Fatalf("unexpected submission retry log: %v", event)
	}
	finalize := post(handler, "/tasks/finalize", "key",
		`{"target":{"repository":"Owner/Backend","type":"pull_request","number":12},"reason":"pr_closed"}`)
	if finalize.Code != http.StatusAccepted {
		t.Fatalf("finalize: %d %s", finalize.Code, finalize.Body)
	}
	checkLog(finalize.Header().Get("X-Request-ID"), "/tasks/finalize", taskID, "owner/backend#12")
}

func TestIntegrationMaintenanceLogsFollowLinkedTask(t *testing.T) {
	service, store, _ := newIssueFixture(t, nil, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost && r.URL.Path == "/repos/owner/tracker/issues/42/comments" {
			w.WriteHeader(http.StatusBadGateway)
			return true
		}
		return false
	})
	queueIssueExecution(t, service)
	service.cfg.MaxConcurrent = 1
	ctx := t.Context()
	claim, err := service.claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RecordAssociatedPull(ctx, db.RecordAssociatedPullParams{
		ID:         claim.TaskID,
		PullNumber: sql.NullInt64{Int64: 12, Valid: true},
	}); err != nil {
		t.Fatal(err)
	}

	var logs bytes.Buffer
	service.logger = common.NewLogger(&logs)
	if err := service.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishExecution(ctx, db.FinishExecutionParams{
		ID:     claim.ID,
		Status: "failed",
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	if err := service.deliverComments(ctx, now); err != nil {
		t.Fatal(err)
	}
	if err := service.reconcileLabels(ctx, now); err != nil {
		t.Fatal(err)
	}

	decoder := json.NewDecoder(&logs)
	for _, want := range []struct {
		message     string
		executionID any
	}{
		{"interrupted execution is on hold", claim.ID},
		{"will retry result comment", claim.ID},
		{"will retry progress labels", nil},
	} {
		var event map[string]any
		if err := decoder.Decode(&event); err != nil {
			t.Fatalf("read %q log: %v", want.message, err)
		}
		if event["msg"] != want.message || event["task_id"] != claim.TaskID || event["execution_id"] != want.executionID ||
			event["github_issue"] != "owner/tracker#42" || event["github_pr"] != "owner/backend#12" || event["request_id"] != nil {
			t.Fatalf("unexpected maintenance log: %v", event)
		}
	}
}
