//go:build integration

package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"text/template"
	"time"

	"github.com/google/go-github/v93/github"
	"gitlab.com/intmaker/abiline/pkg/abicli"
	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
	"gitlab.com/intmaker/abiline/pkg/runner"
	"golang.org/x/time/rate"
)

func (s *Service) routes() http.Handler {
	return s.controller.handler(rate.Inf)
}

// Keep the outage longer than the in-request retries to exercise fallback and durable recovery.
func githubOutage(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "60")
	w.WriteHeader(http.StatusServiceUnavailable)
}

const initIssue = `{"target":{"repository":"Owner/Tracker","type":"issue","number":42},
	"source":{"repository":"owner/backend","base_branch":"main"},"event":{"type":"issue_comment","id":"100"}}`

func TestIntegrationReserveIssue(t *testing.T) {
	handler, store := issueFixture(t, []string{"maintainer"})
	for _, invalid := range []string{`""`, `"provider/model"`, `null`, `["hard"]`, `"easy","effort":"hard"`} {
		body := strings.Replace(initIssue, "{", `{"effort":`+invalid+`,`, 1)
		if reply := post(handler, "/tasks/init", "key", body); reply.Code != http.StatusBadRequest {
			t.Fatalf("init with effort %s: %d", invalid, reply.Code)
		}
	}
	for _, check := range []struct {
		body string
		key  string
		want int
	}{
		{initIssue, "invalid", 401},
		{strings.Replace(initIssue, `"100"`, `"101"`, 1), "key", 403},
		{strings.Replace(initIssue, `"100"`, `"102"`, 1), "key", 400},
		{strings.Replace(initIssue, `"100"`, `"999"`, 1), "key", 404},
	} {
		response := post(handler, "/tasks/init", check.key, check.body)
		if response.Code != check.want || response.Header().Get("X-Request-ID") == "" {
			t.Fatalf("want %d with request ID, got %d: %s", check.want, response.Code, response.Body)
		}
	}
	pending, err := store.ListUnresolvedReservations(context.Background())
	if err != nil || len(pending) != 0 {
		t.Fatalf("denied requests created reservations: %v, %v", pending, err)
	}

	var group sync.WaitGroup
	responses := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		group.Go(func() { responses <- post(handler, "/tasks/init", "key", initIssue) })
	}
	group.Wait()
	close(responses)
	var created int
	var taskID string
	for response := range responses {
		var body common.InitResponse
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || response.Code != http.StatusOK ||
			body.TaskID == "" || body.Created == nil {
			t.Fatalf("invalid reservation %d %s: %v", response.Code, response.Body, err)
		}
		if taskID != "" && taskID != body.TaskID {
			t.Fatalf("concurrent initializations returned different tasks: %s and %s", taskID, body.TaskID)
		}
		taskID = body.TaskID
		if *body.Created {
			created++
		}
	}
	if created != 1 {
		t.Fatalf("wanted one new reservation, got %d", created)
	}
	readOnly, _, _ := newIssueFixture(t, nil, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/repos/owner/backend" {
			return false
		}
		fmt.Fprint(w, `{"full_name":"owner/backend","permissions":{"push":false}}`)
		return true
	})
	if response := post(readOnly.Handler(), "/tasks/init", "key", initIssue); response.Code != 409 {
		t.Fatalf("read-only source was accepted: %d %s", response.Code, response.Body)
	}
	openHandler, _ := issueFixture(t, nil)
	response := post(openHandler, "/tasks/init", "key", strings.Replace(initIssue, `"100"`, `"101"`, 1))
	if response.Code != 200 {
		t.Fatalf("empty allowlist rejected a verified author: %s", response.Body)
	}
}

func TestIntegrationIssueOpened(t *testing.T) {
	const issue = `{"id":9007199254740993,"number":42,"state":"open","user":{"login":"Maintainer"},
		"title":"Fix API","body":"abi-repo: owner/backend\nFix pagination\n@abi task-start\nAdd tests\nabi-tag: db\nabi-effort: hard"}`
	var reactions atomic.Int32
	var rejected, corrected atomic.Bool
	service, store, _ := newIssueFixture(t, []string{"maintainer"}, func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/repos/owner/tracker/issues/42":
			fmt.Fprint(w, issue)
		case "/repos/owner/tracker/issues/42/reactions":
			reactions.Add(1)
			fmt.Fprint(w, `{}`)
		case "/repos/owner/tracker/issues/42/comments", "/repos/owner/tracker/issues/comments/123":
			var note struct{ Body string }
			if err := json.NewDecoder(r.Body).Decode(&note); err != nil || strings.Contains(note.Body, "#issuecomment-") {
				t.Errorf("invalid issue feedback: %+v %v", note, err)
			}
			if r.Method == "POST" {
				rejected.Store(strings.Contains(note.Body, "does not match the current issue request"))
			} else if r.Method == "PATCH" {
				corrected.Store(strings.Contains(note.Body, "Accepted on retry"))
			}
			fmt.Fprint(w, `{"id":123}`)
		default:
			return false
		}
		return true
	})
	service.cfg.MaxConcurrent = 1
	service.cfg.IssueTemplate = template.Must(template.New("issue").Parse(defaultPrompt))
	service.cfg.TaskTags = map[string]TaskTagConfig{
		"db": {Setup: []string{"/bin/true"}},
	}
	server := httptest.NewServer(service.Handler())
	defer server.Close()
	dir := t.TempDir()
	path := filepath.Join(dir, "event.json")
	payload := `{"action":"opened","repository":{"full_name":"owner/tracker"},"issue":` + issue + `}`
	if err := os.WriteFile(path, []byte(payload), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GITHUB_EVENT_NAME", "issues")
	t.Setenv("GITHUB_EVENT_PATH", path)
	t.Setenv("GITHUB_OUTPUT", filepath.Join(dir, "output"))
	t.Setenv("ABI_SERVER_URL", server.URL)
	t.Setenv("ABI_AGENT_API_KEY", "key")
	t.Setenv("ABI_GH_TOKEN", "")
	state := filepath.Join(dir, "state.json")
	if err := abicli.Run(t.Context(), []string{"init", "--state", state, "--base", "main"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	pending, err := store.ListUnresolvedReservations(t.Context())
	if err != nil || len(pending) != 1 {
		t.Fatalf("got %d pending reservations (%v)", len(pending), err)
	}
	const target = `"target":{"repository":"owner/tracker","type":"issue","number":42},"event":{"type":"issue_opened","id":"9007199254740993"}`
	changed := fmt.Sprintf(`{"task_id":%q,%s,"message":"different request"}`, pending[0].ID, target)
	if got := post(service.Handler(), "/tasks", "key", changed); got.Code != http.StatusBadRequest {
		t.Fatalf("changed issue request: %d %s", got.Code, got.Body)
	}
	if got := post(service.Handler(), "/tasks/control", "key", `{`+target+`,"command":"stop"}`); got.Code != http.StatusBadRequest {
		t.Fatalf("issue origin as control: %d %s", got.Code, got.Body)
	}
	if err := abicli.Run(t.Context(), []string{"submit", "--state", state}, io.Discard); err != nil {
		t.Fatal(err)
	}
	first, err := store.GetExecutionByEvent(t.Context(), db.GetExecutionByEventParams{
		TargetRepository: "owner/tracker",
		EventType:        "issue_opened",
		EventID:          "9007199254740993",
	})
	if err != nil {
		t.Fatal(err)
	}
	fresh := filepath.Join(t.TempDir(), "state.json")
	if err := abicli.Run(t.Context(), []string{"init", "--state", fresh, "--base", "main"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	if err := abicli.Run(t.Context(), []string{"submit", "--state", fresh}, &log); err != nil ||
		!strings.Contains(log.String(), "Task "+first.TaskID+": execution "+first.ID+" is queued") {
		t.Fatalf("workflow replay: %s (%v)", &log, err)
	}
	if count, err := store.CountQueuedExecutions(t.Context()); err != nil || count != 1 {
		t.Fatalf("queued executions after replay: %d (%v)", count, err)
	}
	if reactions.Load() != 1 {
		t.Fatalf("got %d reactions for one issue", reactions.Load())
	}
	if !rejected.Load() || !corrected.Load() {
		t.Fatalf("issue feedback: rejected=%t corrected=%t", rejected.Load(), corrected.Load())
	}
	claim, err := service.claim(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	task, err := store.GetTaskByID(t.Context(), claim.TaskID)
	if err != nil || task.SourceRepository != "owner/backend" || task.Tag != "db" || task.Effort != "hard" ||
		task.InitialEventType != "issue_opened" || task.InitialEventID != "9007199254740993" {
		t.Fatalf("unexpected issue reservation: %s %s %s %s %s (%v)", task.SourceRepository, task.Tag, task.Effort, task.InitialEventType, task.InitialEventID, err)
	}
	execution, err := store.GetExecutionByID(t.Context(), claim.ID)
	if err != nil {
		t.Fatal(err)
	}
	prompt, err := service.renderPrompt(execution)
	if err != nil || !strings.HasPrefix(prompt, "Fix pagination\nAdd tests\n\nIssue: owner/tracker#42\nTitle: Fix API") ||
		strings.Count(prompt, "Fix pagination") != 1 || strings.Contains(prompt, "task-start") || strings.Contains(prompt, "abi-") {
		t.Fatalf("prompt = %q (%v)", prompt, err)
	}
}

func TestIntegrationRunnerSkipReason(t *testing.T) {
	var reply atomic.Value
	issue := fmt.Sprintf(`{"id":500,"number":42,"state":"open","user":{"login":"maintainer"},"body":%q}`,
		"@abi task-start\n"+strings.Repeat("x", common.MaxMessageBytes+1))
	service, _, _ := newIssueFixture(t, []string{"maintainer"}, captureControlReply(t, &reply),
		func(w http.ResponseWriter, r *http.Request) bool {
			switch r.URL.Path {
			case "/repos/owner/tracker/issues/42":
				fmt.Fprint(w, issue)
			case "/repos/owner/tracker/issues/42/reactions":
				w.WriteHeader(http.StatusForbidden)
			default:
				return false
			}
			return true
		})
	server := httptest.NewServer(service.Handler())
	defer server.Close()
	dir := t.TempDir()
	path := filepath.Join(dir, "event.json")
	payload := `{"action":"opened","repository":{"full_name":"owner/tracker"},"issue":` + issue + `}`
	if err := os.WriteFile(path, []byte(payload), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GITHUB_EVENT_NAME", "issues")
	t.Setenv("GITHUB_EVENT_PATH", path)
	t.Setenv("ABI_SERVER_URL", server.URL)
	t.Setenv("ABI_AGENT_API_KEY", "key")
	err := abicli.Run(t.Context(), []string{"init", "--state", filepath.Join(dir, "state")}, io.Discard)
	text, _ := reply.Load().(string)
	if err == nil || !strings.Contains(text, "8 KiB") || strings.Contains(text, "xxxxxxxx") {
		t.Fatalf("oversized issue: err=%v reply=%q", err, text)
	}
}

func TestIntegrationIssueOpenedVerification(t *testing.T) {
	const init = `{"target":{"repository":"owner/tracker","type":"issue","number":42},
		"source":{"repository":"owner/backend","base_branch":"main"},"event":{"type":"issue_opened","id":"500"}}`
	for _, tt := range []struct {
		author string
		body   string
		id     int
		status int
	}{
		{"other", "@abi task-start", 500, 403},
		{"maintainer", "Example: @abi task-start", 500, 400},
		{"maintainer", "@abi task-start", 501, 400},
	} {
		service, _, _ := newIssueFixture(t, []string{"maintainer"}, func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method != "GET" {
				t.Errorf("unverified issue received feedback: %s %s", r.Method, r.URL)
			}
			if r.URL.Path != "/repos/owner/tracker/issues/42" {
				return false
			}
			fmt.Fprintf(w, `{"id":%d,"number":42,"state":"open","user":{"login":%q},"title":"Fix API","body":%q}`, tt.id, tt.author, tt.body)
			return true
		})
		if got := post(service.Handler(), "/tasks/init", "key", init); got.Code != tt.status {
			t.Errorf("%+v: got %d %s", tt, got.Code, got.Body)
		}
	}
}

func TestIntegrationNewIssueSourceOnlyAppliesDuringReservation(t *testing.T) {
	service, store, _ := newIssueFixture(t, []string{"maintainer"}, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/repos/owner/backend" {
			return false
		}
		fmt.Fprint(w, `{"full_name":"Owner/Backend","default_branch":"main","permissions":{"push":true}}`)
		return true
	})
	const target = `"target":{"repository":"owner/tracker","type":"issue","number":42}`
	const firstEvent = `"event":{"type":"issue_comment","id":"100"}`
	const followupEvent = `"event":{"type":"issue_comment","id":"103"}`
	handler := service.routes()
	invalid := `{` + target + `,` + firstEvent + `,"new_issue_source":{"repository":"owner/.."}}`
	if response := post(handler, "/tasks/init", "key", invalid); response.Code != http.StatusBadRequest {
		t.Fatalf("invalid repository: %d %s", response.Code, response.Body)
	}
	init := `{` + target + `,` + firstEvent + `,"new_issue_source":{"repository":"Owner/Backend"}}`
	response := post(handler, "/tasks/init", "key", init)
	var reservation common.InitResponse
	if err := json.Unmarshal(response.Body.Bytes(), &reservation); err != nil || response.Code != http.StatusOK ||
		reservation.TaskID == "" || reservation.Created == nil || !*reservation.Created {
		t.Fatalf("initial reservation: %d %s (%v)", response.Code, response.Body, err)
	}
	followup := `{` + target + `,` + followupEvent + `,"new_issue_source":{"repository":"owner/other","base_branch":"next"}}`
	if response := post(handler, "/tasks/init", "key", followup); response.Code != http.StatusConflict {
		t.Fatalf("follow-up during initialization: %d %s", response.Code, response.Body)
	}
	submit := fmt.Sprintf(`{"task_id":%q,%s,%s,"message":"first prompt"}`, reservation.TaskID, target, firstEvent)
	if response := post(handler, "/tasks", "key", submit); response.Code != http.StatusAccepted {
		t.Fatalf("initial submission: %d %s", response.Code, response.Body)
	}
	for _, body := range []string{followup, strings.Replace(followup, "owner/other", "invalid", 1)} {
		response := post(handler, "/tasks/init", "key", body)
		var reply common.InitResponse
		if err := json.Unmarshal(response.Body.Bytes(), &reply); err != nil || response.Code != http.StatusOK ||
			reply.TaskID != reservation.TaskID || reply.Created == nil || *reply.Created {
			t.Fatalf("follow-up reservation: %d %s (%v)", response.Code, response.Body, err)
		}
	}
	if response := post(handler, "/tasks/init", "key", strings.Replace(followup, "new_issue_source", "source", 1)); response.Code != http.StatusConflict {
		t.Fatalf("conflicting explicit source: %d %s", response.Code, response.Body)
	}
	task, err := store.GetTaskByID(t.Context(), reservation.TaskID)
	if err != nil || task.SourceRepository != "owner/backend" || task.BaseBranch != "main" {
		t.Fatalf("saved source = %s:%s (%v)", task.SourceRepository, task.BaseBranch, err)
	}
}

func TestIntegrationSubmitReplay(t *testing.T) {
	var reactions atomic.Int32
	service, store, _ := newIssueFixture(t, []string{"maintainer"}, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost && r.URL.Path == "/repos/owner/tracker/issues/comments/100/reactions" {
			reactions.Add(1)
		}
		return false
	})
	handler := service.routes()
	id := reserveFixture(t, handler)
	body := fmt.Sprintf(`{"task_id":%q,"target":{"repository":"owner/tracker","type":"issue","number":42},
		"event":{"type":"issue_comment","id":"100"},"message":"first prompt","context":"opaque"}`, id)
	wrongEvent := strings.Replace(body, `"100"`, `"103"`, 1)
	if response := post(handler, "/tasks", "key", wrongEvent); response.Code != 409 {
		t.Fatalf("mismatched initial event ID: %d %s", response.Code, response.Body)
	}
	var group sync.WaitGroup
	const requests = 32
	replies := make(chan *httptest.ResponseRecorder, requests)
	for range requests {
		group.Go(func() { replies <- post(handler, "/tasks", "key", body) })
	}
	group.Wait()
	close(replies)
	first := <-replies
	for reply := range replies {
		if first.Code != 202 || reply.Code != 202 || first.Body.String() != reply.Body.String() {
			t.Fatalf("concurrent retries did not share one receipt: %d %s, %d %s", first.Code, first.Body, reply.Code, reply.Body)
		}
	}
	conflict := post(handler, "/tasks", "key", strings.Replace(body, "first prompt", "changed prompt", 1))
	if conflict.Code != 409 {
		t.Fatalf("different payload accepted on replay: %d %s", conflict.Code, conflict.Body)
	}
	if reactions.Load() != 1 {
		t.Fatalf("got %d reactions for one accepted comment", reactions.Load())
	}
	init := post(handler, "/tasks/init", "key", initIssue)
	if init.Code != 200 || !strings.Contains(init.Body.String(), `"created":false`) {
		t.Fatalf("initialized task did not resolve: %d %s", init.Code, init.Body)
	}
	followup := post(handler, "/tasks", "key", `{"task_id":"`+id+`","target":{"repository":"owner/tracker","type":"issue","number":42},
		"event":{"type":"issue_comment","id":"103"},"message":"Follow up"}`)
	if followup.Code != 202 || followup.Body.String() == first.Body.String() {
		t.Fatalf("follow-up did not queue separately: %d %s", followup.Code, followup.Body)
	}
	execution, err := store.GetExecutionByEvent(context.Background(), db.GetExecutionByEventParams{
		TargetRepository: "owner/tracker",
		EventType:        "issue_comment",
		EventID:          "100",
	})
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := db.NewCipher(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	message, err := cipher.Open("executions", execution.ID, "message", execution.Message)
	if err != nil || message != "first prompt" || bytes.Contains(execution.Message, []byte(message)) {
		t.Fatalf("message was not protected: %v", err)
	}
	if _, err := cipher.Open("executions", execution.ID, "context", execution.Message); err == nil {
		t.Fatal("ciphertext from the message authenticated as context")
	}
}

func TestIntegrationIssuePrompt(t *testing.T) {
	service := workerFixture(t)
	handler := service.Handler()
	id := reserveFixture(t, handler)
	body := fmt.Sprintf(`{"task_id":%q,"target":{"repository":"owner/tracker","type":"issue","number":42},
		"event":{"type":"issue_comment","id":"100"},"message":"Fix pagination.\nRun make test.","context":"Issue discussion"}`, id)
	legacy := strings.Replace(body, `"context":`, `"project_instruction":"Run lint","context":`, 1)
	if response := post(handler, "/tasks", "key", legacy); response.Code != http.StatusBadRequest {
		t.Fatalf("unexpected status for removed field: %d", response.Code)
	}
	response := post(handler, "/tasks", "key", body)
	if response.Code != http.StatusAccepted {
		t.Fatalf("submit: %d %s", response.Code, response.Body)
	}
	claim, err := service.claim(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	execution, err := service.store.GetExecutionByID(t.Context(), claim.ID)
	if err != nil {
		t.Fatal(err)
	}
	prompt, err := service.renderPrompt(execution)
	const want = "Fix pagination.\nRun make test.\n\nIssue discussion"
	if err != nil || prompt != want {
		t.Fatalf("prompt = %q, want %q (%v)", prompt, want, err)
	}
	service.cfg.IssueTemplate = template.Must(template.New("issue").Parse(
		"Request: {{ .UserRequest }}\nDiscussion: {{ .TaskContext }}"))
	prompt, err = service.renderPrompt(execution)
	const custom = "Request: Fix pagination.\nRun make test.\nDiscussion: Issue discussion"
	if err != nil || prompt != custom {
		t.Fatalf("custom prompt = %q, want %q (%v)", prompt, custom, err)
	}
}

func reserveFixture(t *testing.T, handler http.Handler) string {
	t.Helper()
	response := post(handler, "/tasks/init", "key", initIssue)
	if response.Code != 200 {
		t.Fatalf("fixture init: %d %s", response.Code, response.Body)
	}
	var reply common.InitResponse
	if err := json.Unmarshal(response.Body.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	return reply.TaskID
}

func TestIntegrationFinalizeIssue(t *testing.T) {
	var unavailable atomic.Bool
	service, store, closed := newIssueFixture(t, []string{"maintainer"}, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/repos/owner/tracker/issues/42" && unavailable.Swap(false) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
		return false
	})
	handler := service.routes()
	id := reserveFixture(t, handler)
	body := fmt.Sprintf(`{"task_id":%q,"target":{"repository":"owner/tracker","type":"issue","number":42},
		"event":{"type":"issue_comment","id":"100"},"message":"first prompt"}`, id)
	followup := strings.Replace(body, `"100"`, `"103"`, 1)
	reply := post(handler, "/tasks", "key", body)
	if reply.Code != 202 || post(handler, "/tasks", "key", followup).Code != 202 {
		t.Fatal("fixture did not queue both events")
	}
	finalize := `{"target":{"repository":"owner/tracker","type":"issue","number":42},"reason":"issue_closed"}`
	response := post(handler, "/tasks/finalize", "key", finalize)
	if response.Code != 409 {
		t.Fatalf("open issue closure: %d %s", response.Code, response.Body)
	}
	closed.Store(true)
	unavailable.Store(true)
	for range 2 {
		response = post(handler, "/tasks/finalize", "key", finalize)
		if response.Code != 202 {
			t.Fatalf("issue closure: %d %s", response.Code, response.Body)
		}
	}
	store = reopenFixture(t, service)
	handler = service.routes()
	for _, event := range []string{"100", "103"} {
		execution, err := store.GetExecutionByEvent(context.Background(), db.GetExecutionByEventParams{
			TargetRepository: "owner/tracker",
			EventType:        "issue_comment",
			EventID:          event,
		})
		if err != nil || execution.Status != "cancelled" {
			t.Fatalf("execution %s not cancelled: %s (%v)", event, execution.Status, err)
		}
	}
	replayed := post(handler, "/tasks", "key", body)
	if replayed.Code != 202 || replayed.Body.String() != reply.Body.String() {
		t.Fatalf("receipt changed after closure: %d %s", replayed.Code, replayed.Body)
	}
	next := strings.Replace(body, `"100"`, `"104"`, 1)
	response = post(handler, "/tasks", "key", next)
	if response.Code != 409 {
		t.Fatalf("closed issue accepted new work: %d %s", response.Code, response.Body)
	}
	closed.Store(false)
	if got := reserveFixture(t, handler); got != id {
		t.Fatalf("reopened issue reserved a different task: %s", got)
	}
	task, err := store.GetTaskByID(t.Context(), id)
	if err != nil || task.Lifecycle != "finalized" {
		t.Fatalf("replay or reservation reopened task: %s %v", task.Lifecycle, err)
	}
	queueFollowup(t, service, id, "104")
	task, err = store.GetTaskByID(t.Context(), id)
	if err != nil || task.Lifecycle != lifecycleOpen || task.FinalizationReason.Valid {
		t.Fatalf("reopened task: %s %v %v", task.Lifecycle, task.FinalizationReason, err)
	}
}

func TestIntegrationExpireReservation(t *testing.T) {
	service, store, _ := newIssueFixture(t, nil)
	handler := service.Handler()
	id := reserveFixture(t, handler)
	if err := service.expireTasks(context.Background(), time.Now().Add(49*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	task, err := store.GetTaskByID(context.Background(), id)
	if err != nil || task.Lifecycle != "finalized" || task.InitializedAt.Valid {
		t.Fatalf("unsubmitted reservation was not finalized: %q, %v", task.Lifecycle, err)
	}
	response := post(handler, "/tasks/init", "key", strings.Replace(initIssue, `"100"`, `"103"`, 1))
	if response.Code != 200 || !strings.Contains(response.Body.String(), id) {
		t.Fatalf("expired reservation: %d %s", response.Code, response.Body)
	}
	queueFollowup(t, service, id, "103")
	task, err = store.GetTaskByID(t.Context(), id)
	if err != nil || !task.InitializedAt.Valid || task.Lifecycle != lifecycleOpen {
		t.Fatalf("expired reservation did not resume: %q, %v", task.Lifecycle, err)
	}
}

func issueFixture(t *testing.T, allowed []string) (http.Handler, *db.Store) {
	t.Helper()
	service, store, _ := newIssueFixture(t, allowed)
	return service.routes(), store
}

func TestIntegrationResultCommentRetry(t *testing.T) {
	var sent atomic.Int32
	var saved atomic.Value
	api := func(w http.ResponseWriter, r *http.Request) bool {
		switch {
		case r.URL.Path == "/user":
			fmt.Fprint(w, `{"id":123,"login":"automation"}`)
		case r.URL.Path == "/repos/owner/tracker/issues/42/comments" && r.Method == "POST":
			var body struct{ Body string }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			saved.Store(body.Body)
			sent.Add(1)
			w.WriteHeader(http.StatusBadGateway)
		case r.URL.Path == "/repos/owner/tracker/issues/42/comments" && r.Method == "GET":
			fmt.Fprintf(w, `[{"id":456,"body":%q,"user":{"id":123}}]`, saved.Load())
		default:
			return false
		}
		return true
	}
	service, store, closed := newIssueFixture(t, nil, api)
	handler := service.Handler()
	id := reserveFixture(t, handler)
	body := fmt.Sprintf(`{"task_id":%q,"target":{"repository":"owner/tracker","type":"issue","number":42},
		"event":{"type":"issue_comment","id":"100"},"message":"never echo this"}`, id)
	if response := post(handler, "/tasks", "key", body); response.Code != 202 {
		t.Fatal(response.Body.String())
	}
	closed.Store(true)
	finalize := `{"target":{"repository":"owner/tracker","type":"issue","number":42},"reason":"issue_closed"}`
	if response := post(handler, "/tasks/finalize", "key", finalize); response.Code != 202 {
		t.Fatal(response.Body.String())
	}
	ctx := context.Background()
	now := time.Now().Unix()
	if err := service.deliverComments(ctx, now); err != nil {
		t.Fatal(err)
	}
	store = reopenFixture(t, service)
	if err := service.deliverComments(ctx, now+600); err != nil {
		t.Fatal(err)
	}
	execution, err := store.GetExecutionByEvent(ctx, db.GetExecutionByEventParams{
		TargetRepository: "owner/tracker",
		EventType:        "issue_comment",
		EventID:          "100",
	})
	if err != nil || execution.CommentState != "delivered" || sent.Load() != 1 {
		t.Fatalf("ambiguous create was not reconciled: state %q, sent %d, error %v", execution.CommentState, sent.Load(), err)
	}
	text, _ := saved.Load().(string)
	if !strings.Contains(text, "cancelled") || strings.Contains(text, "never echo this") {
		t.Fatal("cancellation comment exposed request text or omitted the result")
	}
}

func TestIntegrationProgressLabels(t *testing.T) {
	var mu sync.Mutex
	labels := map[string]bool{"unrelated": true}
	failNext := true
	api := func(w http.ResponseWriter, r *http.Request) bool {
		prefix := "/repos/owner/tracker/issues/42/labels"
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasPrefix(r.URL.Path, "/repos/owner/tracker/labels/"):
			fmt.Fprint(w, `{}`)
		case r.URL.Path == prefix && r.Method == "GET":
			fmt.Fprint(w, "[")
			separator := ""
			for label := range labels {
				fmt.Fprintf(w, `%s{"name":%q}`, separator, label)
				separator = ","
			}
			fmt.Fprint(w, "]")
		case r.URL.Path == prefix && r.Method == "POST":
			if failNext {
				failNext = false
				githubOutage(w)
				return true
			}
			var body []string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			for _, label := range body {
				labels[label] = true
			}
			fmt.Fprint(w, `[]`)
		case strings.HasPrefix(r.URL.Path, prefix+"/") && r.Method == "DELETE":
			delete(labels, strings.TrimPrefix(r.URL.Path, prefix+"/"))
			w.WriteHeader(http.StatusNoContent)
		default:
			return false
		}
		return true
	}
	service, _, closed := newIssueFixture(t, nil, api)
	service.cfg.Agent.Name = "abiline"
	handler := service.Handler()
	id := reserveFixture(t, handler)
	ctx := context.Background()
	now := time.Now().Unix()
	for _, instant := range []int64{now, now + 60} {
		if err := service.reconcileLabels(ctx, instant); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	hadAssigned := labels["abiline: assigned"]
	mu.Unlock()
	if !hadAssigned {
		t.Fatal("assigned label did not retry")
	}
	body := fmt.Sprintf(`{"task_id":%q,"target":{"repository":"owner/tracker","type":"issue","number":42},
		"event":{"type":"issue_comment","id":"100"},"message":"task"}`, id)
	if response := post(handler, "/tasks", "key", body); response.Code != 202 {
		t.Fatal(response.Body.String())
	}
	closed.Store(true)
	finalize := `{"target":{"repository":"owner/tracker","type":"issue","number":42},"reason":"issue_closed"}`
	if response := post(handler, "/tasks/finalize", "key", finalize); response.Code != 202 {
		t.Fatal(response.Body.String())
	}
	if err := service.reconcileLabels(ctx, now+61); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(labels) != 2 || !labels["unrelated"] || !labels["abiline: failed"] {
		t.Fatalf("managed labels did not converge: %v", labels)
	}
}

func TestIntegrationProvisionedCleanup(t *testing.T) {
	service := workerFixture(t)
	setAgentScript(t, service, ":")
	store := service.store
	directory := t.TempDir()
	service.cfg.Hooks.TimeoutSeconds = 3
	t.Setenv("HOME", directory)
	t.Setenv("ABI_AGENT_API_KEY", "controller-secret")

	handler := service.Handler()
	value := "line one\n$literal=#;\"\\\n"
	effect := filepath.Join(directory, "effect")
	service.cfg.TaskTags = map[string]TaskTagConfig{
		"fixture": {
			Setup: environmentCommand(t, map[string]string{
				"TASK_VALUE":  value,
				"TASK_EFFECT": effect,
				"TASK_EMPTY":  "",
			}),
			Cleanup: []string{"/bin/sh", "-euc", `
				test "$PWD" = /
				test -z "${ABI_AGENT_API_KEY+x}"
				test -z "$TASK_EMPTY"
				if [ ! -e "$TASK_EFFECT" ]; then : > "$TASK_EFFECT"; exit 1; fi
				printf '%s' "$TASK_VALUE" > "$TASK_EFFECT"`, "cleanup"},
		},
	}
	id := reserveTagged(t, service, "fixture")
	payload := fmt.Sprintf(`{"task_id":%q,"target":{"repository":"owner/tracker","type":"issue","number":42},
		"event":{"type":"issue_comment","id":"100"},"message":"coding request"}`, id)
	reply := post(handler, "/tasks", "key", payload)
	if reply.Code != http.StatusAccepted {
		t.Fatal(reply.Body.String())
	}
	ctx := t.Context()
	claim, err := service.claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.execute(ctx, claim.ID); err != nil {
		t.Fatal(err)
	}
	if err := service.requestFinalization(ctx, id, issueClosed, sql.NullInt64{}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	pending, err := store.ListPendingCleanup(ctx, now)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending cleanup: %d, %v", len(pending), err)
	}
	service.cfg.Environment.ReservedPrefixes = []string{"TASK_"}
	if err := service.cleanup(ctx, pending[0]); !errors.Is(err, runner.ErrInvalidEnvironment) {
		t.Fatalf("did not check stored values against the current environment policy: %v", err)
	}
	service.cfg.Environment.ReservedPrefixes = nil
	damaged := pending[0]
	damaged.SetupEnvironment = []byte{}
	if err := service.cleanup(ctx, damaged); err == nil {
		t.Fatal("empty environment ciphertext was accepted")
	}
	if err := service.cleanFinalizedTasks(ctx, now); err != nil {
		t.Fatal(err)
	}
	task, err := store.GetTaskByID(ctx, id)
	if err != nil || task.Lifecycle != "finalizing" || len(task.SetupEnvironment) == 0 {
		t.Fatalf("failed cleanup was not retained: %q, %v", task.Lifecycle, err)
	}
	store = reopenFixture(t, service)
	handler = service.Handler()
	service.systemdInvocation = testSystemdInvocation("a")
	rows, err := store.BeginCleanup(ctx, db.BeginCleanupParams{
		ID:                       id,
		CleanupBootID:            sql.NullString{String: service.bootID, Valid: true},
		CleanupSystemdInvocation: service.systemdInvocation,
	})
	if err != nil || rows != 1 {
		t.Fatalf("record interrupted cleanup: %d, %v", rows, err)
	}
	if err := service.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if pending, err := store.ListPendingCleanup(ctx, now+600); err != nil || len(pending) != 0 {
		t.Fatalf("same-boot restart released interrupted cleanup: %d, %v", len(pending), err)
	}
	service.systemdInvocation = testSystemdInvocation("b")
	if err := service.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if err := service.cleanFinalizedTasks(ctx, now+600); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(effect)
	if err != nil || string(got) != value {
		t.Fatalf("environment did not round-trip: %q, %v", got, err)
	}
	task, err = store.GetTaskByID(ctx, id)
	if err != nil || task.Lifecycle != "finalized" || len(task.SetupEnvironment) != 0 || task.WorkspaceSecrets != nil {
		t.Fatalf("cleanup did not finalize: %q, %v", task.Lifecycle, err)
	}
	replayed := post(handler, "/tasks", "key", payload)
	if replayed.Code != 202 || replayed.Body.String() != reply.Body.String() {
		t.Fatal("erasing setup changed the receipt")
	}
}

func TestIntegrationPrepareIssueWorkspace(t *testing.T) {
	service := workerFixture(t)
	handler := service.Handler()
	id := reserveFixture(t, handler)
	body := fmt.Sprintf(`{"task_id":%q,"target":{"repository":"owner/tracker","type":"issue","number":42},
		"event":{"type":"issue_comment","id":"100"},"message":"first prompt"}`, id)
	for _, submission := range []string{body, strings.Replace(body, `"100"`, `"103"`, 1)} {
		if response := post(handler, "/tasks", "key", submission); response.Code != 202 {
			t.Fatal(response.Body.String())
		}
	}
	ctx := context.Background()
	execution, err := service.claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	state, task, err := service.prepare(ctx, execution.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if !state.Created || task.ID != id || execution.EventID != "100" || !strings.HasPrefix(task.SessionID, "ses_") {
		t.Fatalf("wrong execution or workspace state: %s %s %s", task.ID, execution.EventID, task.SessionID)
	}
	workspace := service.workspace(task)
	if content, err := os.ReadFile(filepath.Join(workspace.Path, "README")); err != nil || string(content) != "base\n" {
		t.Fatalf("worktree did not check out verified base: %q, %v", content, err)
	}
	if _, err := service.claim(ctx); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("same task got concurrent work: %v", err)
	}
	state, sameTask, err := service.prepare(ctx, execution.TaskID)
	if err != nil || state.Created || state.Unpublished() || service.workspace(sameTask).Path != workspace.Path || task.SessionID != sameTask.SessionID {
		t.Fatalf("worktree or session was not reused: %v", err)
	}
	service.cfg.Workspace.GitCommand = []string{"/usr/bin/env", "/bin/false"}
	if _, _, err := service.prepare(ctx, execution.TaskID); !errors.Is(err, runner.ErrWorkspaceIdentity) {
		t.Fatalf("workspace verification bypassed the configured Git command: %v", err)
	}
}

func TestIntegrationWorkspaceSubmodules(t *testing.T) {
	source, module, nested := localRepository(t), localRepository(t), localRepository(t)
	for _, pair := range [][2]string{{module, nested}, {source, module}} {
		fixtureGit(t, pair[0], "-c", "protocol.file.allow=always", "submodule", "add", pair[1], "dep")
		fixtureGit(t, pair[0], "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "Pin dependency")
	}
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("enabled=%t", enabled), func(t *testing.T) {
			service := workerFixture(t)
			service.remoteURL = func(string) string { return source }
			handler := service.Handler()
			init := initIssue
			if enabled {
				init = strings.Replace(init, "{", `{"submodules":true,`, 1)
			}
			response := post(handler, "/tasks/init", "key", init)
			var reservation common.InitResponse
			if err := json.Unmarshal(response.Body.Bytes(), &reservation); err != nil || response.Code != 200 {
				t.Fatalf("init: %d %s (%v)", response.Code, response.Body, err)
			}
			id := reservation.TaskID
			body := fmt.Sprintf(`{"task_id":%q,"target":{"repository":"owner/tracker","type":"issue","number":42},
				"event":{"type":"issue_comment","id":"100"},"message":"Build dependencies"}`, id)
			if response := post(handler, "/tasks", "key", body); response.Code != 202 {
				t.Fatal(response.Body.String())
			}
			reopenFixture(t, service)
			if got := reserveFixture(t, handler); got != id {
				t.Fatalf("follow-up reserved a different task: %s", got)
			}
			if enabled {
				if _, _, err := service.prepare(t.Context(), id); err == nil {
					t.Fatal("controller accepted a local file submodule")
				}
				allowFixtureSubmodules(t)
			}
			_, task, err := service.prepare(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			workspace := service.workspace(task)
			for _, name := range []string{"dep/README", "dep/dep/README"} {
				data, err := os.ReadFile(filepath.Join(workspace.Path, name))
				if enabled && (err != nil || string(data) != "base\n") || !enabled && !os.IsNotExist(err) {
					t.Fatalf("%s = %q (%v)", name, data, err)
				}
			}
			if _, _, err := service.prepare(t.Context(), id); err != nil {
				t.Fatalf("reuse workspace: %v", err)
			}
			if enabled {
				module := filepath.Join(workspace.Path, "dep/dep")
				for _, name := range []string{"README", "new"} {
					if err := os.WriteFile(filepath.Join(module, name), []byte("partial"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				if err := workspace.ShelveChanges(t.Context(), "exec_interrupted"); err != nil {
					t.Fatal(err)
				}
				if _, _, err := service.prepare(t.Context(), id); err != nil {
					t.Fatalf("dirty submodule after interruption: %v", err)
				}
				fixtureGit(t, module, "cat-file", "-e", "stash:README")
				fixtureGit(t, module, "cat-file", "-e", "stash^3:new")
			}
		})
	}
}

func allowFixtureSubmodules(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte("#!/bin/sh\nGIT_ALLOW_PROTOCOL=file exec /usr/bin/git \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

func workerFixture(t *testing.T, extraHandlers ...func(http.ResponseWriter, *http.Request) bool) *Service {
	t.Helper()
	service, _, _ := newIssueFixture(t, nil, extraHandlers...)
	service.cfg.MaxConcurrent = 2
	service.cfg.WorktreesPath = filepath.Join(service.cfg.RootDirectory, "worktrees")
	service.cfg.RepositoriesPath = filepath.Join(service.cfg.RootDirectory, "repositories")
	service.cfg.Workspace.GitCommand = []string{"/usr/bin/git"}
	service.cfg.Hooks.Command = []string{"/bin/sh", "-s"}
	service.cfg.Hooks.TimeoutSeconds = 3
	service.cfg.Agent.TimeoutSeconds = 5
	service.cfg.Agent.EffortLevels = map[string]EffortLevelConfig{
		"default": {
			Model: "openai/gpt-6-luna",
		},
	}
	service.cfg.IssueTemplate = template.Must(template.New("issue").Parse(defaultPrompt))
	service.cfg.PRTemplate = service.cfg.IssueTemplate
	remote := localRepository(t)
	service.remoteURL = func(string) string { return remote }
	return service
}

func TestIntegrationTaskEffort(t *testing.T) {
	for _, tt := range []struct {
		effort string
		model  string
	}{
		{"", "provider/standard#low"},
		{"easy", "provider/small"},
		{"default", "provider/standard#low"},
		{"medium", "provider/standard#low"},
		{"hard", "provider/standard#high"},
	} {
		t.Run(tt.effort, func(t *testing.T) {
			var reply atomic.Value
			service := workerFixture(t, controlComment("103", "@abi task-status"), captureControlReply(t, &reply))
			service.cfg.Agent.EffortLevels = map[string]EffortLevelConfig{
				"easy": {
					Model: "provider/small",
				},
				"default": {
					Model:          "provider/standard",
					ReasoningLevel: "low",
				},
				"hard": {
					Model:          "provider/standard",
					ReasoningLevel: "high",
				},
			}
			setAgentScript(t, service, `[ "$7" = --model ] && [ "$8" = "`+tt.model+`" ] || exit 1`)
			if tt.effort != "" {
				body := strings.Replace(initIssue, "{", `{"effort":"`+tt.effort+`",`, 1)
				if got := post(service.Handler(), "/tasks/init", "key", body); got.Code != http.StatusOK {
					t.Fatalf("init: %d %s", got.Code, got.Body)
				}
				reopenFixture(t, service)
			}
			execution := executeIssueFixture(t, service)
			if execution.Status != "succeeded" {
				t.Fatalf("expected OpenCode model %s, execution %s", tt.model, execution.Status)
			}
			got := post(service.Handler(), "/tasks/control", "key", issueStatus)
			text, _ := reply.Load().(string)
			if got.Code != http.StatusNoContent || !strings.Contains(text, execution.ID) ||
				strings.Contains(text, "Effort:") != (tt.effort == "") {
				t.Fatalf("status: %d %q", got.Code, text)
			}
		})
	}
}

func TestIntegrationRunIssueFollowup(t *testing.T) {
	service := workerFixture(t)
	fake := filepath.Join(t.TempDir(), "fake-opencode")
	script := `#!/bin/sh
set -eu
[ "$ROLE" = "agent only" ]
[ "$1 $2 $3 $4 $5 $6 $7" = "run --standalone --session $4 --format json --model" ]
[ "$8" = "openai/gpt-6-luna" ]
[ -z "${ABI_AGENT_API_KEY+x}" ]
[ "$TASK_VALUE" = "saved" ]
[ -f README ]
case "$(cat)" in
  first*) printf '%s' "$4" > .git/test-session;;
  follow*) [ "$(cat .git/test-session)" = "$4" ];;
  wrong*) printf '{"type":"step_finish","sessionID":"ses_unexpected"}\n'; exit 0;;
  *) exit 20;;
esac
printf '{"type":"step_finish","sessionID":"%s"}\n' "$4"
`
	if err := os.WriteFile(fake, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	service.cfg.Agent.OpenCodeCommand = []string{"/usr/bin/env", "ROLE=agent only", fake}
	service.cfg.Hooks = HooksConfig{
		Command:        []string{"/usr/bin/env", "ROLE=hook", "/bin/sh", "-s"},
		TimeoutSeconds: 2,
		AfterCreate:    recordHook(t, "create"),
		BeforeRun:      recordHook(t, "before"),
		AfterRun:       recordHook(t, "after"),
	}
	handler := service.Handler()
	service.cfg.TaskTags = map[string]TaskTagConfig{
		"fixture": {Setup: environmentCommand(t, map[string]string{"TASK_VALUE": "saved"})},
	}
	id := reserveTagged(t, service, "fixture")
	body := fmt.Sprintf(`{"task_id":%q,"target":{"repository":"owner/tracker","type":"issue","number":42},
		"event":{"type":"issue_comment","id":"100"},"message":"first prompt"}`, id)
	followup := fmt.Sprintf(`{"task_id":%q,"target":{"repository":"owner/tracker","type":"issue","number":42},
		"event":{"type":"issue_comment","id":"103"},"message":"follow-up"}`, id)
	wrong := strings.NewReplacer(`"103"`, `"104"`, `"follow-up"`, `"wrong session"`).Replace(followup)
	for _, submission := range []string{body, followup, wrong} {
		if response := post(handler, "/tasks", "key", submission); response.Code != 202 {
			t.Fatal(response.Body.String())
		}
	}
	ctx := context.Background()
	for _, event := range []string{"100", "103", "104"} {
		claim, err := service.claim(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := service.execute(ctx, claim.ID); err != nil {
			t.Fatal(err)
		}
		execution, err := service.store.GetExecutionByEvent(ctx, db.GetExecutionByEventParams{
			TargetRepository: "owner/tracker",
			EventType:        "issue_comment",
			EventID:          event,
		})
		want := "succeeded"
		if event == "104" {
			want = "failed"
		}
		if err != nil || execution.Status != want || execution.CommentState != "pending" {
			t.Fatalf("no-change result: %s / %s (%v)", execution.Status, execution.CommentState, err)
		}
	}
	order, err := os.ReadFile(filepath.Join(service.cfg.WorktreesPath, id, ".git", "test-hooks"))
	if err != nil || string(order) != "create\nbefore\nafter\nbefore\nafter\nbefore\nafter\n" {
		t.Fatalf("unexpected hook sequence: %q, %v", order, err)
	}
}

func recordHook(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name+".sh")
	if err := os.WriteFile(path, []byte("[ \"$ROLE\" = hook ] && printf '%s\\n' "+name+" >> .git/test-hooks\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestIntegrationPreparePublication(t *testing.T) {
	for _, mode := range []string{"ambiguous draft", "closed draft", "rejected draft", "keep open"} {
		t.Run(mode, func(t *testing.T) { testDraftPublication(t, mode) })
	}
}

func testDraftPublication(t *testing.T, mode string) {
	var pull atomic.Value
	var creates atomic.Int32
	var remote string
	service := workerFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		if mode == "keep open" {
			if r.URL.Path == "/repos/owner/backend/pulls/12" {
				fmt.Fprint(w, `{"number":12,"state":"closed","base":{"repo":{"full_name":"owner/backend"}}}`)
				return true
			}
			if githubRecurringIssue(w, r, "Check links\nabi-keep-open: true") {
				return true
			}
		}
		if r.URL.Path != "/repos/owner/backend/pulls" {
			return false
		}
		if r.Method == "POST" {
			creates.Add(1)
			if mode == "rejected draft" {
				w.WriteHeader(http.StatusUnprocessableEntity)
				fmt.Fprint(w, `{"message":"Validation Failed"}`)
				return true
			}
			var request struct {
				Body  string
				Head  string
				Base  string
				Draft bool
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || !request.Draft {
				t.Error("expected draft creation")
			}
			prefix := "Closes "
			if mode == "keep open" {
				prefix = "Related to "
			}
			if !strings.HasPrefix(request.Body, prefix+"owner/tracker#42\n") {
				t.Errorf("wrong issue reference: %q", request.Body)
			}
			sha, err := exec.Command("git", "-C", remote, "rev-parse", "refs/heads/"+request.Head).Output()
			if err != nil {
				t.Error(err)
			}
			state := "open"
			if mode == "closed draft" {
				state = "closed"
			}
			pull.Store(fmt.Sprintf(`{"number":12,"state":%q,"draft":true,"body":%q,
				"base":{"ref":%q,"repo":{"full_name":"owner/backend"}},
				"head":{"ref":%q,"sha":%q,"repo":{"full_name":"owner/backend"}}}`,
				state, request.Body, request.Base, request.Head, strings.TrimSpace(string(sha))))
			w.WriteHeader(http.StatusBadGateway)
			return true
		}
		existing, _ := pull.Load().(string)
		fmt.Fprint(w, "["+existing+"]")
		return true
	})
	remote = service.remoteURL("")
	fake := filepath.Join(t.TempDir(), "fake-opencode")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\ncat >/dev/null\nprintf 'new\\n' > README\n"+
		"printf '{\"type\":\"text\",\"sessionID\":\"%s\",\"part\":{\"text\":\"Checks: passed.\"}}\\n' \"$4\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	service.cfg.Agent.OpenCodeCommand = []string{fake}
	handler := service.Handler()
	id := reserveFixture(t, handler)
	body := fmt.Sprintf(`{"task_id":%q,"target":{"repository":"owner/tracker","type":"issue","number":42},
		"event":{"type":"issue_comment","id":"100"},"message":"edit file"}`, id)
	if response := post(handler, "/tasks", "key", body); response.Code != 202 {
		t.Fatal(response.Body.String())
	}
	ctx := context.Background()
	claim, err := service.claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.execute(ctx, claim.ID); err != nil {
		t.Fatal(err)
	}
	execution, err := service.store.GetExecutionByID(ctx, claim.ID)
	if err != nil || execution.Status != "publishing" {
		t.Fatalf("no publication intent: %s (%v)", execution.Status, err)
	}
	now := time.Now().Unix()
	if err := service.publishPending(ctx, now); err != nil {
		t.Fatal(err)
	}
	reopenFixture(t, service)
	task, err := service.store.GetTaskByID(ctx, id)
	if err != nil || task.PublishedSha != execution.CandidateSha || task.PullNumber.Valid {
		t.Fatalf("push was not persisted independently of draft creation: %q, %v, %v", task.PublishedSha, task.PullNumber, err)
	}
	if mode == "closed draft" {
		response := post(service.Handler(), "/tasks/finalize", "key", `{"target":{"repository":"owner/backend","type":"pull_request",
			"number":12},"reason":"pr_closed"}`)
		if response.Code != 204 {
			t.Fatalf("draft already tracked: %d %s", response.Code, response.Body)
		}
		if output, err := exec.CommandContext(ctx, "git", "-C", remote, "branch", "-D", task.Branch).CombinedOutput(); err != nil {
			t.Fatalf("delete closed PR branch: %s (%v)", output, err)
		}
	}
	var logs bytes.Buffer
	service.logger = common.NewLogger(&logs)
	if err := service.publishPending(ctx, now+600); err != nil {
		t.Fatal(err)
	}
	execution, err = service.store.GetExecutionByID(ctx, claim.ID)
	wantStatus := "succeeded"
	if mode == "rejected draft" {
		wantStatus = "failed"
	} else {
		var event map[string]any
		if err := json.NewDecoder(&logs).Decode(&event); err != nil {
			t.Fatal(err)
		}
		if event["msg"] != "publication recorded" || event["task_id"] != id || event["execution_id"] != claim.ID ||
			event["github_issue"] != "owner/tracker#42" || event["github_pr"] != "owner/backend#12" {
			t.Fatalf("unexpected publication log: %v", event)
		}
	}
	if err != nil || execution.Status != wantStatus || creates.Load() != 1 {
		t.Fatalf("publication did not reconcile: %s, creates %d (%v)", execution.Status, creates.Load(), err)
	}
	if mode == "closed draft" {
		task, err := service.store.GetTaskByID(ctx, id)
		if err != nil || task.Lifecycle != lifecycleOpen || task.PullNumber.Int64 != 12 {
			t.Fatalf("recovering closed draft should keep issue task open: %q, %v, %v", task.Lifecycle, task.PullNumber, err)
		}
	} else if _, _, err := service.prepare(ctx, id); err != nil {
		t.Fatalf("confirmed push left workspace unusable: %v", err)
	}
	pending, err := service.store.ListPendingComments(ctx, now+600)
	if err != nil || len(pending) != 1 {
		t.Fatalf("publication lost the agent report: %v", err)
	}
	text, err := service.resultText(pending[0])
	if err != nil || !strings.Contains(text, "Checks: passed.") {
		t.Fatalf("publication lost the agent report: %v", err)
	}
	if mode == "keep open" {
		response := post(service.Handler(), "/tasks/finalize", "key", `{"target":{"repository":"owner/backend","type":"pull_request",
			"number":12},"reason":"pr_closed"}`)
		if response.Code != http.StatusAccepted {
			t.Fatalf("linked review closure: %d %s", response.Code, response.Body)
		}
		if err := service.cleanFinalizedTasks(ctx, now+600); err != nil {
			t.Fatal(err)
		}
		task, err := service.store.GetTaskByID(ctx, id)
		if err != nil || task.Lifecycle != lifecycleFinalized || task.SessionID != "" {
			t.Fatalf("workspace not cleaned after merge: %s (%v)", task.Lifecycle, err)
		}
	}
}

func TestIntegrationReservePullRequest(t *testing.T) {
	var sha, review string
	var superseded, protected, closed atomic.Bool
	var reactions, comments, branchChecks atomic.Int32
	service := workerFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/repos/owner/backend/issues/comments/200/reactions":
			reactions.Add(1)
			githubOutage(w)
		case "/graphql":
			var reaction struct {
				Query     string
				Variables struct{ ID string }
			}
			if err := json.NewDecoder(r.Body).Decode(&reaction); err != nil {
				t.Error(err)
			}
			if reaction.Variables.ID == "pr12" && strings.Contains(reaction.Query, "isInMergeQueue") {
				githubQueueStatus(w, "topic", sha, false)
				return true
			}
			if reaction.Variables.ID != "review-node" || !strings.Contains(reaction.Query, "EYES") {
				t.Errorf("review reaction: %+v", reaction)
			}
			reactions.Add(1)
			fmt.Fprint(w, `{"data":{"addReaction":{"reaction":{"id":"reaction-node"}}}}`)
		case "/repos/owner/backend/issues/12/comments":
			var comment struct{ Body string }
			want := "Working on it.\n\n<!-- abiline:feedback:pull_request_review:300 -->\n" + common.StatusMarker
			if comments.Load() == 0 {
				want = "[:eyes:](#issuecomment-200) Working on it.\n\n<!-- abiline:feedback:issue_comment:200 -->\n" + common.StatusMarker
			}
			if err := json.NewDecoder(r.Body).Decode(&comment); err != nil ||
				r.Method != http.MethodPost || comment.Body != want {
				t.Errorf("unexpected PR acknowledgment: %s %q (%v)", r.Method, comment.Body, err)
			}
			comments.Add(1)
			fmt.Fprint(w, `{"id":400}`)
		case "/repos/owner/backend/pulls/12", "/repos/owner/backend/pulls/13":
			if closed.Load() {
				fmt.Fprint(w, `{"number":12,"state":"closed","base":{"repo":{"full_name":"owner/backend"}}}`)
				return true
			}
			fork := r.URL.Path[len(r.URL.Path)-2:] == "13"
			source, number := "owner/backend", 12
			if fork {
				source, number = "contributor/backend", 13
			}
			fmt.Fprintf(w, `{"number":%d,"node_id":"pr12","state":"open","head":{"ref":"topic","sha":%q,"repo":{"full_name":%q}},
				"base":{"ref":"main","repo":{"full_name":"owner/backend"}}}`, number, sha, source)
		case "/repos/owner/backend":
			fmt.Fprint(w, `{"full_name":"owner/backend","default_branch":"main","permissions":{"push":true}}`)
		case "/repos/owner/backend/branches/topic":
			branchChecks.Add(1)
			fmt.Fprintf(w, `{"name":"topic","commit":{"sha":%q},"protected":%t}`, sha, protected.Load())
		case "/repos/owner/backend/pulls/12/reviews/300":
			fmt.Fprint(w, review)
		case "/repos/owner/backend/pulls/12/reviews":
			later := ""
			if superseded.Load() {
				later = `,{"id":301,"user":{"login":"maintainer","id":9},"state":"APPROVED",
					"commit_id":"` + sha + `","submitted_at":"2026-01-02T00:00:00Z"}`
			}
			fmt.Fprint(w, "["+review+later+"]")
		case "/repos/owner/backend/issues/comments/200", "/repos/owner/backend/issues/comments/201":
			fork := strings.HasSuffix(r.URL.Path, "201")
			id, number := 200, 12
			if fork {
				id, number = 201, 13
			}
			fmt.Fprintf(w, `{"id":%d,"user":{"login":"maintainer"},
				"issue_url":"https://api.github.com/repos/owner/backend/issues/%d"}`, id, number)
		default:
			if r.Method == http.MethodPost {
				t.Errorf("unexpected GitHub POST: %s", r.URL.Path)
			}
			return false
		}
		return true
	})
	ctx := t.Context()
	remote := service.remoteURL("")
	if output, err := exec.CommandContext(ctx, "git", "-C", remote, "branch", "topic", "main").CombinedOutput(); err != nil {
		t.Fatalf("create PR head: %s (%v)", output, err)
	}
	readHead := func() string {
		t.Helper()
		head, err := exec.CommandContext(ctx, "git", "-C", remote, "rev-parse", "refs/heads/topic").Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(head))
	}
	sha = readHead()
	handler := service.routes()
	request := `{"target":{"repository":"owner/backend","type":"pull_request","number":12},
		"source":{"repository":"ignore/this","base_branch":"other"},
		"event":{"type":"issue_comment","id":"200"}}`
	service.cfg.TaskTags = map[string]TaskTagConfig{
		"restricted": {
			Repositories: []string{"ignore/this"},
			Setup:        []string{"/bin/true"},
		},
	}
	restricted := strings.Replace(request, "{", `{"tag":"restricted",`, 1)
	if response := post(handler, "/tasks/init", "key", restricted); response.Code != http.StatusForbidden {
		t.Fatalf("PR used spoofed source to select a tag: %d %s", response.Code, response.Body)
	}
	response := post(handler, "/tasks/init", "key", request)
	if response.Code != 200 {
		t.Fatalf("standalone PR rejected: %d %s", response.Code, response.Body)
	}
	var reply common.InitResponse
	if err := json.Unmarshal(response.Body.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	task, err := service.store.GetTaskByID(ctx, reply.TaskID)
	if err != nil || task.Branch != "topic" || task.ExpectedSha != sha || task.SourceRepository != "owner/backend" {
		t.Fatalf("unexpected PR mapping: %s %s %s, %v", task.Branch, task.ExpectedSha, task.SourceRepository, err)
	}
	execution := fmt.Sprintf(`{"task_id":%q,"target":{"repository":"owner/backend","type":"pull_request","number":12},
		"event":{"type":"issue_comment","id":"200"},"message":"PR follow-up"}`, task.ID)
	wrongType := strings.Replace(execution, `"type":"issue_comment","id":"200"`,
		`"type":"pull_request_review","id":"200","head_sha":"`+sha+`"`, 1)
	if response := post(handler, "/tasks", "key", wrongType); response.Code != 409 {
		t.Fatalf("mismatched initial event type: %d %s", response.Code, response.Body)
	}
	if reactions.Load() != 0 || comments.Load() != 0 {
		t.Fatal("acknowledged PR before accepting a submission")
	}
	if response := post(handler, "/tasks", "key", execution); response.Code != 202 {
		t.Fatalf("PR comment did not queue: %d %s", response.Code, response.Body)
	}
	if reactions.Load() != 1 || comments.Load() != 1 {
		t.Fatalf("PR comment: got %d reactions and %d acknowledgments", reactions.Load(), comments.Load())
	}
	protected.Store(true)
	if response := post(handler, "/tasks/init", "key", request); response.Code != 409 {
		t.Fatalf("existing PR with protected head resolved: %d %s", response.Code, response.Body)
	}
	protected.Store(false)
	// Advance the standalone PR before the worker creates its first workspace.
	fixtureGit(t, remote, "checkout", "topic")
	if err := os.WriteFile(filepath.Join(remote, "README"), []byte("external\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, remote, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-am", "External update")
	fixtureGit(t, remote, "checkout", "main")
	sha = readHead()
	review = fmt.Sprintf(`{"id":300,"node_id":"review-node","user":{"login":"maintainer","id":9},"state":"CHANGES_REQUESTED",
		"commit_id":%q,"submitted_at":"2026-01-01T00:00:00Z"}`, sha)
	feedback := fmt.Sprintf(`{"task_id":%q,"target":{"repository":"owner/backend","type":"pull_request","number":12},
		"event":{"type":"pull_request_review","id":"300","head_sha":%q},"message":"address review feedback"}`, task.ID, sha)
	stale := strings.Replace(feedback, sha, task.PublishedSha, 1)
	if response := post(handler, "/tasks", "key", stale); response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "review does not match") {
		t.Fatalf("stale review: %d %s", response.Code, response.Body)
	}
	if response := post(handler, "/tasks", "key", feedback); response.Code != 202 {
		t.Fatalf("current review did not queue: %d %s", response.Code, response.Body)
	}
	if reactions.Load() != 2 || comments.Load() != 2 {
		t.Fatalf("after review: got %d reactions and %d acknowledgments", reactions.Load(), comments.Load())
	}
	for i, script := range []string{`test "$(cat README)" = external`, "echo changed > README"} {
		branchChecks.Store(0)
		setAgentScript(t, service, script)
		claim, err := service.claim(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := service.execute(ctx, claim.ID); err != nil {
			t.Fatal(err)
		}
		prepared, err := service.store.GetExecutionByID(ctx, claim.ID)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			stored, err := service.store.GetTaskByID(ctx, task.ID)
			if err != nil || prepared.Status != "succeeded" || stored.ExpectedSha != sha || stored.PublishedSha != sha {
				t.Fatalf("first run after push: status=%q expected=%q published=%q, %v", prepared.Status, stored.ExpectedSha, stored.PublishedSha, err)
			}
			if got := branchChecks.Load(); got != 1 {
				t.Fatalf("checked branch protection %d times, want once", got)
			}
		} else if prepared.Status != "publishing" {
			t.Fatalf("review was not staged for publication: %q", prepared.Status)
		}
	}
	superseded.Store(true)
	if err := service.publishPending(ctx, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	reviewExecution, err := service.store.GetExecutionByEvent(ctx, db.GetExecutionByEventParams{
		TargetRepository: "owner/backend",
		EventType:        eventPullReview,
		EventID:          "300",
	})
	if err != nil || reviewExecution.Status != "failed" {
		t.Fatalf("superseded review execution: %q, %v", reviewExecution.Status, err)
	}
	if head, err := service.workspace(task).RemoteHead(ctx, ""); err != nil || head != sha {
		t.Fatalf("superseded review changed remote head: %q, %v", head, err)
	}
	reviewInit := `{"target":{"repository":"owner/backend","type":"pull_request","number":12},
		"event":{"type":"pull_request_review","id":"300","head_sha":"` + sha + `"}}`
	if response := post(handler, "/tasks/init", "key", reviewInit); response.Code != 409 {
		t.Fatalf("superseded review was accepted: %d %s", response.Code, response.Body)
	}
	fork := strings.NewReplacer(`"number":12`, `"number":13`, `"200"`, `"201"`).Replace(request)
	if found := post(handler, "/tasks/init", "key", fork); found.Code != 409 {
		t.Fatalf("fork was not rejected: %d %s", found.Code, found.Body)
	}
	const closure = `{"target":{"repository":"owner/backend","type":"pull_request","number":12},"reason":"pr_closed"}`
	if got := post(handler, "/tasks/finalize", "key", closure); got.Code != http.StatusConflict {
		t.Fatalf("open PR closure: %d %s", got.Code, got.Body)
	}
	closed.Store(true)
	if got := post(handler, "/tasks/finalize", "key", closure); got.Code != http.StatusAccepted {
		t.Fatalf("PR closure: %d %s", got.Code, got.Body)
	}
	cleanTasks(t, service)
	task, err = service.store.GetTaskByID(ctx, task.ID)
	if err != nil || task.Lifecycle != "finalized" || task.FinalizationReason.String != pullClosed {
		t.Fatalf("PR task after closure: %q, %v, %v", task.Lifecycle, task.FinalizationReason, err)
	}
}

func fixtureGit(t *testing.T, repository string, args ...string) {
	t.Helper()
	if output, err := exec.Command("git", append([]string{"-C", repository}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("git %v: %s (%v)", args, output, err)
	}
}

func localRepository(t *testing.T) string {
	t.Helper()
	repository := t.TempDir()
	fixtureGit(t, repository, "init", "--initial-branch=main")
	if err := os.WriteFile(filepath.Join(repository, "README"), []byte("base\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, repository, "add", "README")
	fixtureGit(t, repository, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "Base")
	return repository
}

func newIssueFixture(t *testing.T, allowed []string, extraHandlers ...func(http.ResponseWriter, *http.Request) bool) (*Service, *db.Store, *atomic.Bool) {
	t.Helper()
	closed := &atomic.Bool{}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		for _, handler := range extraHandlers {
			if handler(w, r) {
				return
			}
		}
		switch r.URL.Path {
		case "/repos/owner/tracker/issues/42":
			state := "open"
			if closed.Load() {
				state = "closed"
			}
			fmt.Fprintf(w, `{"number":42,"state":%q}`, state)
		case "/repos/owner/backend":
			fmt.Fprint(w, `{"full_name":"Owner/Backend","default_branch":"main","permissions":{"push":true}}`)
		case "/repos/owner/backend/git/ref/heads/main":
			fmt.Fprint(w, `{"ref":"refs/heads/main","object":{"sha":"2222222222222222222222222222222222222222"}}`)
		case "/repos/owner/tracker/issues/comments/100/reactions", "/repos/owner/tracker/issues/comments/103/reactions",
			"/repos/owner/tracker/issues/comments/104/reactions":
			var reaction struct{ Content string }
			if err := json.NewDecoder(r.Body).Decode(&reaction); err != nil ||
				r.Method != http.MethodPost || reaction.Content != "eyes" {
				t.Errorf("unexpected reaction: %s %q (%v)", r.Method, reaction.Content, err)
			}
			fmt.Fprint(w, `{}`)
		case "/repos/owner/tracker/issues/comments/100", "/repos/owner/tracker/issues/comments/101",
			"/repos/owner/tracker/issues/comments/102", "/repos/owner/tracker/issues/comments/103",
			"/repos/owner/tracker/issues/comments/104":
			commentID := r.URL.Path[len(r.URL.Path)-3:]
			author, issue := "Maintainer", 42
			switch commentID {
			case "101":
				author = "Other"
			case "102":
				issue = 99
			}
			fmt.Fprintf(w, `{"id":%s,"user":{"login":%q},"issue_url":"https://api.github.com/repos/owner/tracker/issues/%d"}`,
				commentID, author, issue)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(api.Close)
	baseURL := api.URL + "/"
	path := filepath.Join(t.TempDir(), "abiline.sqlite")
	store, err := db.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &Config{
		APIKey:        "key",
		ControlBot:    "abi",
		EncryptionKey: make([]byte, 32),
		RootDirectory: filepath.Dir(path),
		DatabasePath:  path,
		Environment: EnvironmentConfig{
			TTLSeconds: 172800,
		},
	}
	if allowed != nil {
		cfg.GitHub = &GitHubConfig{
			AllowedUsers: allowed,
		}
	}
	logger := common.NewLogger(io.Discard)
	host, err := newGitHubHost(cfg, logger, github.WithHTTPClient(api.Client()), github.WithURLs(&baseURL, nil))
	if err != nil {
		t.Fatal(err)
	}
	service, err := newService(cfg, store, host, logger)
	if err != nil {
		t.Fatal(errors.Join(err, store.Close()))
	}
	t.Cleanup(func() {
		if err := service.store.Close(); err != nil {
			t.Error(err)
		}
	})
	return service, store, closed
}

func reopenFixture(t *testing.T, service *Service) *db.Store {
	t.Helper()
	if err := service.store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := db.Open(context.Background(), service.cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	service.store = store
	return store
}

func post(handler http.Handler, path, key, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
	request.Header.Set("Authorization", "Bearer "+key)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}
