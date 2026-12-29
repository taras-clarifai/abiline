//go:build integration

package server

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
)

func TestIntegrationIgnoredDirectiveLogs(t *testing.T) {
	const message = "repo: private/project\n> tag: quoted\n\n```\neffort: example\n```\n\nNotes: private text"
	s := workerFixture(t, controlComment("100", "@abi Update repository\nabi-repo: owner/backend\nabi-tag: db\nabi-effort: hard\ntag: private"),
		controlComment("103", "@abi task-restart\n"+message+"\nabi-repo: owner/backend"),
		controlComment("104", "@abi Follow up\nabi-repository-with-a-very-long-name: private/project"))
	var logs bytes.Buffer
	s.logger = common.NewLoggerAtLevel(&logs, slog.LevelDebug)
	id := queueIssueExecution(t, s)
	request := strings.Replace(restartRequest, `"Use pagination"`, fmt.Sprintf("%q", message), 1)
	if got := post(s.routes(), "/tasks/control", "key", request); got.Code != 204 {
		t.Fatalf("restart: %d %s", got.Code, got.Body)
	}
	queueFollowup(t, s, id, "104")
	if strings.Contains(logs.String(), "private") || strings.Contains(logs.String(), "long-name") {
		t.Fatal("logged directive value, prompt or unbounded prefix")
	}
	var prefixes []string
	decoder := json.NewDecoder(&logs)
	for decoder.More() {
		var event map[string]any
		if err := decoder.Decode(&event); err != nil {
			t.Fatal(err)
		}
		if event["msg"] == "ignored task directive" {
			if event["task_id"] != id || event["event_id"] == nil || event["level"] != "WARN" {
				t.Fatalf("missing directive context: %v", event)
			}
			prefixes = append(prefixes, fmt.Sprint(event["prefix"]))
		}
	}
	if got := strings.Join(prefixes, ","); got != "tag:,repo:,abi-repository-with-a-ve" {
		t.Fatalf("unexpected ignored prefixes: %q", got)
	}
}

func TestIntegrationWorkerLogsAgentFailure(t *testing.T) {
	service := workerFixture(t)
	var logs bytes.Buffer
	service.logger = common.NewLoggerAtLevel(&logs, slog.LevelDebug)
	setAgentScript(t, service, `printf '{"type":"text","sessionID":"wrong","part":{"text":"private output"}}\n'`)
	execution := executeIssueWithEnvironment(t, service, "private variable")
	if execution.Status != "failed" || strings.Contains(logs.String(), "private") || strings.Contains(logs.String(), "Update pagination") {
		t.Fatal("expected agent failure without logging task content")
	}
	var started, failed bool
	decoder := json.NewDecoder(&logs)
	for decoder.More() {
		var event map[string]any
		if err := decoder.Decode(&event); err != nil {
			t.Fatal(err)
		}
		if event["task_id"] != execution.TaskID || event["execution_id"] != execution.ID {
			continue
		}
		started = started || event["level"] == "DEBUG" && event["msg"] == "starting OpenCode" && event["session_id"] != nil
		failed = failed || event["level"] == "ERROR" && event["error"] == "OpenCode returned an invalid session stream"
	}
	if !started || !failed {
		t.Fatalf("missing OpenCode diagnostics: started=%v failed=%v", started, failed)
	}
}

func TestIntegrationOpenCodeAuthenticationFailure(t *testing.T) {
	service := workerFixture(t)
	var logs bytes.Buffer
	service.logger = common.NewLoggerAtLevel(&logs, slog.LevelDebug)
	setAgentScript(t, service, `printf '{"type":"error","sessionID":"%s","error":{"type":"provider.auth","message":"Request failed: 401","response":{"body":"private response"}}}\n' "$4"`)
	execution := executeIssueFixture(t, service)
	if execution.Status != "failed" || execution.CandidateSha != "" {
		t.Fatalf("expected failure before publication, got %s", execution.Status)
	}
	pending, err := service.store.ListPendingComments(t.Context(), time.Now().Unix())
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending comments: %d, %v", len(pending), err)
	}
	text, err := service.resultText(pending[0])
	if err != nil || !strings.Contains(text, "provider authentication failed") || !strings.Contains(text, "server operator") {
		t.Fatalf("missing authentication guidance: %q, %v", text, err)
	}
	if !strings.Contains(logs.String(), `"opencode_status":401`) || strings.Contains(logs.String()+text, "private response") {
		t.Fatal("missing OpenCode status or exposed provider response")
	}
}

func TestIntegrationWorkerLogsOpenCodeWaits(t *testing.T) {
	service := workerFixture(t)
	var logs bytes.Buffer
	service.logger = common.NewLoggerAtLevel(&logs, slog.LevelDebug)
	setAgentScript(t, service, `cat <<EOF
{"type":"retry","sessionID":"$4","attempt":2,"nextRetryAt":1893456000000,"error":{"message":"private response"}}
{"type":"background_wait","sessionID":"$4","jobs":[{"title":"private command"},{"title":"private subagent"}]}
EOF`)
	execution := executeIssueFixture(t, service)
	task, err := service.store.GetTaskByID(t.Context(), execution.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if execution.Status != "succeeded" || strings.Contains(logs.String(), "private") {
		t.Fatal("expected a successful run without logging OpenCode content")
	}
	var retry, waiting bool
	decoder := json.NewDecoder(&logs)
	for decoder.More() {
		var event map[string]any
		if err := decoder.Decode(&event); err != nil {
			t.Fatal(err)
		}
		if event["level"] != "DEBUG" || event["task_id"] != task.ID || event["execution_id"] != execution.ID ||
			event["github_issue"] != "owner/tracker#42" || event["session_id"] != task.SessionID {
			continue
		}
		switch event["msg"] {
		case "OpenCode retry scheduled":
			retry = event["attempt"] == float64(2) && event["next_retry_at"] == "2030-01-01T00:00:00Z"
		case "OpenCode waiting for background jobs":
			waiting = event["background_jobs"] == float64(2)
		}
	}
	if !retry || !waiting {
		t.Fatalf("missing OpenCode diagnostics: retry=%v waiting=%v", retry, waiting)
	}
}

func TestIntegrationFailedPRPublication(t *testing.T) {
	for _, test := range []struct {
		name      string
		reason    string
		rejection string
	}{
		{"protected after run", "branch is protected", ""},
		{"remote rejection", "GH013", "error: GH013: Repository rule violations found for private-data"},
		{"workflow update", "Workflows write permission", "refusing to allow a Personal Access Token to create or update workflow `.github/workflows/private.yml` without `workflows` permission"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var protected atomic.Pointer[db.Task]
			service, draft := publishedDraftFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
				task := protected.Load()
				if task == nil || r.URL.Path != "/repos/owner/backend/branches/"+task.Branch {
					return false
				}
				fmt.Fprintf(w, `{"name":%q,"commit":{"sha":%q},"protected":true}`, task.Branch, task.PublishedSha)
				return true
			})
			task := draft.Load()
			script := "echo follow-up > README"
			if test.name == "workflow update" {
				script = "mkdir -p .github/workflows\necho 'name: test' > .github/workflows/private.yml\ngit add .github/workflows/private.yml"
			}
			setAgentScript(t, service, script)
			var logs bytes.Buffer
			service.logger = common.NewLoggerAtLevel(&logs, slog.LevelDebug)
			ctx := t.Context()
			response := post(service.Handler(), "/tasks", "key", `{"task_id":"`+task.ID+`",
				"target":{"repository":"owner/backend","type":"pull_request","number":12},
				"event":{"type":"issue_comment","id":"200"},"message":"private prompt"}`)
			if response.Code != http.StatusAccepted {
				t.Fatal(response.Body.String())
			}
			claim, err := service.claim(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := service.execute(ctx, claim.ID); err != nil {
				t.Fatal(err)
			}
			write := ""
			if test.rejection == "" {
				protected.Store(task)
			} else {
				write = "push"
				hook := filepath.Join(service.remoteURL(""), ".git", "hooks", "pre-receive")
				if err := os.WriteFile(hook, []byte("#!/bin/sh\necho '"+test.rejection+"' >&2\nexit 1\n"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			now := time.Now().Unix()
			if err := service.publishPending(ctx, now); err != nil {
				t.Fatal(err)
			}
			execution, err := service.store.GetExecutionByID(ctx, claim.ID)
			if err != nil || execution.Status != "failed" || execution.CandidateSha == "" {
				t.Fatalf("expected preserved candidate, got %q: %v", execution.Status, err)
			}
			if head, err := service.workspace(*task).RemoteHead(ctx, ""); err != nil || head != task.PublishedSha {
				t.Fatalf("remote changed: %q, %v", head, err)
			}
			if strings.Contains(logs.String(), "private") {
				t.Fatal("logged prompt or Git output")
			}
			var cause, finished, workflowChanges bool
			decoder := json.NewDecoder(&logs)
			for decoder.More() {
				var event map[string]any
				if err := decoder.Decode(&event); err != nil {
					t.Fatal(err)
				}
				if event["task_id"] != task.ID || event["execution_id"] != claim.ID || event["github_pr"] != "owner/backend#12" {
					continue
				}
				workflowChanges = workflowChanges || event["workflow_changes"] == true
				if event["level"] != "ERROR" || !strings.Contains(fmt.Sprint(event["error"]), test.reason) {
					continue
				}
				cause = cause || event["publication_write"] == write && event["candidate_sha"] == execution.CandidateSha && event["attempt"] == float64(1)
				finished = finished || event["execution_status"] == "failed"
			}
			if !cause || !finished || workflowChanges != (test.name == "workflow update") {
				t.Errorf("unexpected diagnostics: cause=%v finished=%v workflow_changes=%v", cause, finished, workflowChanges)
			}
			comments, err := service.store.ListPendingComments(ctx, now)
			if err != nil || len(comments) != 2 || comments[1].ID != claim.ID {
				t.Fatalf("pending comments: %d, %v", len(comments), err)
			}
			text, err := service.resultText(comments[1])
			if err != nil || !strings.Contains(text, test.reason) || !strings.Contains(text, "Changes were preserved.") || strings.Contains(text, "private") {
				t.Fatalf("missing or unsafe rejection detail: %q, %v", text, err)
			}
		})
	}
}

func TestIntegrationIssueFollowupOnReadyPull(t *testing.T) {
	var ready atomic.Pointer[db.Task]
	service, draft := publishedDraftFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		pull := ready.Load()
		if pull == nil || r.URL.Path != "/repos/owner/backend/pulls/12" {
			return false
		}
		fmt.Fprintf(w, `{"number":12,"state":"open","draft":false,
			"base":{"ref":%q,"repo":{"full_name":"owner/backend"}},
			"head":{"ref":%q,"sha":%q,"repo":{"full_name":"owner/backend"}}}`, pull.BaseBranch, pull.Branch, pull.PublishedSha)
		return true
	})
	task := draft.Load()
	ready.Store(task)
	var logs bytes.Buffer
	service.logger = common.NewLoggerAtLevel(&logs, slog.LevelDebug)
	handler := service.Handler()
	submit := func(id string) *httptest.ResponseRecorder {
		return post(handler, "/tasks", "key", fmt.Sprintf(`{"task_id":%q,
			"target":{"repository":"owner/tracker","type":"issue","number":42},
			"event":{"type":"issue_comment","id":%q},"message":"Follow up"}`, task.ID, id))
	}
	if response := submit("103"); response.Code != http.StatusAccepted {
		t.Fatalf("ready PR: %d %s", response.Code, response.Body)
	}

	moved := *task
	moved.BaseBranch = "release"
	ready.Store(&moved)
	response := submit("104")
	if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "branch changed") ||
		strings.Contains(response.Body.String(), moved.PublishedSha) {
		t.Fatalf("changed PR base: %d %s", response.Code, response.Body)
	}
	var issueChecked, pullConflict, rejected bool
	decoder := json.NewDecoder(&logs)
	for decoder.More() {
		var event map[string]any
		if err := decoder.Decode(&event); err != nil {
			t.Fatal(err)
		}
		if event["request_id"] != response.Header().Get("X-Request-ID") || event["task_id"] != task.ID {
			continue
		}
		open := event["expected_state"] == "open" && event["actual_state"] == "open"
		switch event["msg"] {
		case "checking issue state":
			issueChecked = open && event["github_issue"] == "owner/tracker#42"
		case "linked pull request conflicts with task":
			pullConflict = open && event["github_pr"] == "owner/backend#12" && event["expected_base_branch"] == task.BaseBranch &&
				event["actual_base_branch"] == moved.BaseBranch && event["draft"] == false
		case "request rejected":
			rejected = event["error"] == errPullIdentity.Error()
		}
	}
	if !issueChecked || !pullConflict || !rejected {
		t.Fatalf("missing diagnostics: issue checked=%v, pull conflict=%v, rejection=%v", issueChecked, pullConflict, rejected)
	}
}

func TestIntegrationGitLabTargetLogs(t *testing.T) {
	fixture := workerFixture(t)
	fixture.cfg.GitLab = gitLabTestConfig(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v4/projects/7" {
			fmt.Fprint(w, `{"id":7,"path_with_namespace":"team/sub/code","namespace":{"kind":"group"}}`)
			return
		}
		t.Errorf("unexpected GitLab request: %s", r.URL)
	})
	var logs bytes.Buffer
	service, err := NewService(fixture.cfg, fixture.store, common.NewLogger(&logs))
	if err != nil {
		t.Fatal(err)
	}
	handler := service.Handler()
	for _, kind := range []string{"issue", "pull_request"} {
		body := fmt.Sprintf(`{"project_id":7,"target":%q,"number":5,"event":"closed"}`, kind)
		if got := post(handler, "/events", "key", body); got.Code != 204 {
			t.Fatalf("close: %d %s", got.Code, got.Body)
		}
		var event map[string]any
		if err := json.NewDecoder(&logs).Decode(&event); err != nil {
			t.Fatal(err)
		}
		if event["provider"] != "gitlab" || event[kind] != "team/sub/code#5" ||
			event["github_issue"] != nil || event["github_pr"] != nil {
			t.Errorf("unexpected GitLab target: %v", event)
		}
	}
}

func TestIntegrationTaskRouteLogs(t *testing.T) {
	service, store, closed := newIssueFixture(t, []string{"maintainer"})
	var logs bytes.Buffer
	service.logger = common.NewLogger(&logs)
	handler := service.routes()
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
		if event["provider"] != "github" || event["issue"] != "owner/tracker#42" || event["pull_request"] != event["github_pr"] ||
			event["request_id"] != requestID || event["route"] != "POST "+route ||
			event["github_issue"] != "owner/tracker#42" || event["task_id"] != taskID {
			t.Fatalf("unexpected request log: %v", event)
		}
		if pull == "" && event["github_pr"] != nil || pull != "" && event["github_pr"] != pull {
			t.Fatalf("unexpected PR in log: %v", event)
		}
		return event
	}
	checkLog(init.Header().Get("X-Request-ID"), "/tasks/init", taskID, "")

	// A different event still logs the pending task ID when admission is rejected.
	duplicate := post(handler, "/tasks/init", "key", strings.Replace(initIssue, `"100"`, `"103"`, 1))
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
	if finalize.Code != http.StatusNoContent {
		t.Fatalf("linked PR closure: %d %s", finalize.Code, finalize.Body)
	}
	checkLog(finalize.Header().Get("X-Request-ID"), "/tasks/finalize", taskID, "owner/backend#12")
	queued, err := store.GetExecutionByID(t.Context(), receipt.ExecutionID)
	if err != nil || queued.Status != "queued" {
		t.Fatalf("queued work after linked PR closure: %q, %v", queued.Status, err)
	}
	closed.Store(true)
	finalize = post(handler, "/tasks/finalize", "key",
		`{"target":{"repository":"Owner/Tracker","type":"issue","number":42},"reason":"issue_closed"}`)
	if finalize.Code != http.StatusAccepted {
		t.Fatalf("issue closure: %d %s", finalize.Code, finalize.Body)
	}
	checkLog(finalize.Header().Get("X-Request-ID"), "/tasks/finalize", taskID, "owner/backend#12")
}

func TestIntegrationMaintenanceLogsFollowLinkedTask(t *testing.T) {
	service, store, _ := newIssueFixture(t, nil, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost && r.URL.Path == "/repos/owner/tracker/issues/42/comments" {
			w.Header().Set("X-GitHub-Request-Id", "abc:123")
			w.WriteHeader(http.StatusBadGateway)
			fmt.Fprint(w, `{"message":"private response body"}`)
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
	if strings.Contains(logs.String(), "private") {
		t.Fatal("logged GitHub response body")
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
		if want.message == "will retry result comment" && (event["level"] != "ERROR" || event["error"] == nil ||
			event["github_status"] != float64(http.StatusBadGateway) || event["github_request_id"] != "abc:123") {
			t.Fatalf("missing GitHub failure detail: %v", event)
		}
	}
}
