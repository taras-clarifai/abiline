//go:build integration

package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
)

const issueStatus = `{"target":{"repository":"Owner/Tracker","type":"issue","number":42},
	"event":{"type":"issue_comment","id":"103"},"command":"status"}`

func controlComment(id, body string, posted ...time.Time) func(http.ResponseWriter, *http.Request) bool {
	return func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/repos/owner/tracker/issues/comments/"+id {
			return false
		}
		created := time.Now()
		if len(posted) > 0 {
			created = posted[0]
		}
		fmt.Fprintf(w, `{"id":%s,"body":%q,"created_at":%q,"user":{"login":"maintainer"},
			"issue_url":"https://api.github.com/repos/owner/tracker/issues/42"}`, id, body, created.UTC().Format(time.RFC3339))
		return true
	}
}

func captureControlReply(t *testing.T, reply *atomic.Value) func(http.ResponseWriter, *http.Request) bool {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/repos/owner/tracker/issues/42/comments" || r.Method != http.MethodPost {
			return false
		}
		var comment struct{ Body string }
		if err := json.NewDecoder(r.Body).Decode(&comment); err != nil {
			t.Error(err)
		}
		reply.Store(comment.Body)
		fmt.Fprint(w, `{"id":123}`)
		return true
	}
}

func TestIntegrationDelayedControlsLeaveNewRunAlone(t *testing.T) {
	earlier := time.Now().Add(-time.Minute)
	var reply atomic.Value
	service := workerFixture(t, controlComment("103", "@abi task-stop", earlier),
		controlComment("104", "@abi task-restart Use pagination", earlier), captureControlReply(t, &reply))
	claim, _ := startActiveRun(t, service, ":")
	for _, body := range []string{
		strings.Replace(issueStatus, "status", "stop", 1),
		strings.Replace(restartRequest, "103", "104", 1),
	} {
		got := post(service.Handler(), "/tasks/control", "key", body)
		if got.Code != 204 || service.currentRun(claim.TaskID) == nil {
			t.Fatalf("delayed control interrupted new run: %s (%d)", body, got.Code)
		}
	}
	if text, _ := reply.Load().(string); !strings.Contains(text, "newer") || !strings.Contains(text, "task-restart") {
		t.Fatalf("missing delayed restart explanation: %q", text)
	}
	if _, err := service.store.GetExecutionByEvent(t.Context(), db.GetExecutionByEventParams{
		TargetRepository: "owner/tracker",
		EventType:        eventIssueComment,
		EventID:          "104",
	}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("delayed restart queued a replacement: %v", err)
	}
}

func startRunFinishingOnDemand(t *testing.T, service *Service) (db.ClaimExecutionRow, <-chan error) {
	t.Helper()
	service.cfg.Agent.TimeoutSeconds = 30
	queueIssueExecution(t, service)
	// The script announces startup, then blocks until .git/finish appears, so the test can end the
	// run on demand while a control event is still pinned to it during remote verification.
	setAgentScript(t, service, "touch .git/started\nwhile [ ! -f .git/finish ]; do sleep 0.05; done")
	ctx, cancel := context.WithCancel(t.Context())
	claim, err := service.claim(ctx)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- service.execute(ctx, claim.ID)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	timeout := time.After(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(service.cfg.WorktreesPath, claim.TaskID, ".git/started")); err == nil {
			return claim, done
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		select {
		case <-timeout:
			t.Fatal("OpenCode did not start")
		case err := <-done:
			t.Fatalf("unexpected worker exit: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestIntegrationStaleRestartAfterRunEnds(t *testing.T) {
	earlier := time.Now().Add(-time.Minute)
	var reply atomic.Value
	entered, release := make(chan struct{}), make(chan struct{})
	service := workerFixture(t,
		func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != "/repos/owner/tracker/issues/comments/104" {
				return false
			}
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
			}
			fmt.Fprintf(w, `{"id":104,"body":%q,"created_at":%q,"user":{"login":"maintainer"},
				"issue_url":"https://api.github.com/repos/owner/tracker/issues/42"}`,
				"@abi task-restart Use pagination", earlier.UTC().Format(time.RFC3339))
			return true
		},
		captureControlReply(t, &reply))
	claim, _ := startRunFinishingOnDemand(t, service)
	handler := service.Handler()
	restart := strings.Replace(restartRequest, "103", "104", 1)
	code := make(chan int, 1)
	go func() { code <- post(handler, "/tasks/control", "key", restart).Code }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("stale restart verification did not start")
	}
	if run := service.currentRun(claim.TaskID); run == nil {
		close(release)
		t.Fatal("stale restart did not pin the active run before verification")
	}
	if err := os.WriteFile(filepath.Join(service.cfg.WorktreesPath, claim.TaskID, ".git/finish"), nil, 0600); err != nil {
		close(release)
		t.Fatal(err)
	}
	timeout := time.After(5 * time.Second)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for service.currentRun(claim.TaskID) != nil {
		select {
		case <-timeout:
			close(release)
			t.Fatal("OpenCode did not end during verification")
		case <-ticker.C:
		}
	}
	close(release)
	select {
	case c := <-code:
		if c != 204 {
			t.Fatalf("stale restart: %d", c)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stale restart did not return")
	}
	if _, err := service.store.GetExecutionByEvent(t.Context(), db.GetExecutionByEventParams{
		TargetRepository: "owner/tracker",
		EventType:        eventIssueComment,
		EventID:          "104",
	}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("stale restart queued a replacement: %v", err)
	}
	text, _ := reply.Load().(string)
	if !strings.Contains(text, "newer") || !strings.Contains(text, "task-restart") {
		t.Fatalf("missing stale restart explanation: %q", text)
	}
}

func TestIntegrationStaleRestartIdleTask(t *testing.T) {
	earlier := time.Now().Add(-time.Minute)
	var reply atomic.Value
	service := workerFixture(t, controlComment("104", "@abi task-restart Use pagination", earlier),
		captureControlReply(t, &reply))
	setAgentScript(t, service, ":")
	first := executeIssueFixture(t, service)
	if service.currentRun(first.TaskID) != nil {
		t.Fatal("expected no active run before stale restart")
	}
	handler := service.Handler()
	restart := strings.Replace(restartRequest, "103", "104", 1)
	if got := post(handler, "/tasks/control", "key", restart); got.Code != 204 {
		t.Fatalf("stale idle restart: %d %s", got.Code, got.Body)
	}
	if _, err := service.store.GetExecutionByEvent(t.Context(), db.GetExecutionByEventParams{
		TargetRepository: "owner/tracker",
		EventType:        eventIssueComment,
		EventID:          "104",
	}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("stale idle restart queued a replacement: %v", err)
	}
	text, _ := reply.Load().(string)
	if !strings.Contains(text, "newer") || !strings.Contains(text, "task-restart") {
		t.Fatalf("missing stale idle restart explanation: %q", text)
	}
}

func TestIntegrationStaleRestartRunEndsDuringVerificationNoPin(t *testing.T) {
	earlier := time.Now().Add(-time.Minute)
	var reply atomic.Value
	entered, release := make(chan struct{}), make(chan struct{})
	service := workerFixture(t,
		func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != "/repos/owner/tracker/issues/comments/104" {
				return false
			}
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
			}
			fmt.Fprintf(w, `{"id":104,"body":%q,"created_at":%q,"user":{"login":"maintainer"},
				"issue_url":"https://api.github.com/repos/owner/tracker/issues/42"}`,
				"@abi task-restart Use pagination", earlier.UTC().Format(time.RFC3339))
			return true
		},
		captureControlReply(t, &reply))
	taskID := queueIssueExecution(t, service)
	service.cfg.Agent.TimeoutSeconds = 30
	setAgentScript(t, service, "touch .git/started\nwhile [ ! -f .git/finish ]; do sleep 0.05; done")
	handler := service.Handler()
	restart := strings.Replace(restartRequest, "103", "104", 1)
	code := make(chan int, 1)
	go func() { code <- post(handler, "/tasks/control", "key", restart).Code }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("stale restart verification did not start")
	}
	if run := service.currentRun(taskID); run != nil {
		close(release)
		t.Fatal("expected no pinned run before verification")
	}
	ctx, cancel := context.WithCancel(t.Context())
	claim, err := service.claim(ctx)
	if err != nil {
		cancel()
		close(release)
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- service.execute(ctx, claim.ID); close(done) }()
	timeout := time.After(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(service.cfg.WorktreesPath, claim.TaskID, ".git/started")); err == nil {
			break
		} else if !os.IsNotExist(err) {
			close(release)
			cancel()
			t.Fatal(err)
		}
		select {
		case <-timeout:
			close(release)
			cancel()
			t.Fatal("OpenCode did not start during verification")
		case err := <-done:
			close(release)
			cancel()
			t.Fatalf("unexpected worker exit: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := os.WriteFile(filepath.Join(service.cfg.WorktreesPath, claim.TaskID, ".git/finish"), nil, 0600); err != nil {
		close(release)
		cancel()
		t.Fatal(err)
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	timeout = time.After(5 * time.Second)
	for service.currentRun(claim.TaskID) != nil {
		select {
		case <-timeout:
			close(release)
			cancel()
			t.Fatal("OpenCode did not end during verification")
		case <-ticker.C:
		}
	}
	cancel()
	if err := <-done; err != nil {
		close(release)
		t.Fatal(err)
	}
	close(release)
	select {
	case c := <-code:
		if c != 204 {
			t.Fatalf("stale restart no-pin: %d", c)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stale restart no-pin did not return")
	}
	if _, err := service.store.GetExecutionByEvent(t.Context(), db.GetExecutionByEventParams{
		TargetRepository: "owner/tracker",
		EventType:        eventIssueComment,
		EventID:          "104",
	}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("stale restart no-pin queued a replacement: %v", err)
	}
	text, _ := reply.Load().(string)
	if !strings.Contains(text, "newer") || !strings.Contains(text, "task-restart") {
		t.Fatalf("missing stale restart no-pin explanation: %q", text)
	}
}

func TestIntegrationControlMustMatchVerifiedBody(t *testing.T) {
	for _, test := range []struct {
		body, request string
	}{
		{"@abi finish", finishRequest},
		{"@abi task-finish <xyz>", finishRequest},
		{"@abi task-finish\ntag: db", finishRequest},
		{"@other task-finish", finishRequest},
		{"@abi task-status", finishRequest},
		{"@abi task-restart Use cursors", restartRequest},
		{"@abi task-stop <worker>", strings.Replace(issueStatus, "status", "stop", 1)},
	} {
		t.Run(test.body, func(t *testing.T) {
			service := workerFixture(t, controlComment("103", test.body))
			id := queueIssueExecution(t, service)
			if got := post(service.Handler(), "/tasks/control", "key", test.request); got.Code != 400 {
				t.Errorf("mismatched command: %d", got.Code)
			}
			task, err := service.store.GetTaskByID(t.Context(), id)
			if err != nil || task.Lifecycle != lifecycleOpen {
				t.Fatalf("mismatched command changed task: %s %v", task.Lifecycle, err)
			}
		})
	}
}

func startActiveRun(t *testing.T, service *Service, script string) (db.ClaimExecutionRow, <-chan error) {
	t.Helper()
	queueIssueExecution(t, service)
	return startQueuedRun(t, service, script)
}

func startQueuedRun(t *testing.T, service *Service, script string) (db.ClaimExecutionRow, <-chan error) {
	t.Helper()
	service.cfg.Agent.TimeoutSeconds = 30
	setAgentScript(t, service, script+"\ntouch .git/started\nexec sleep 30")
	ctx, cancel := context.WithCancel(t.Context())
	claim, err := service.claim(ctx)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- service.execute(ctx, claim.ID)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	timeout := time.After(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(service.cfg.WorktreesPath, claim.TaskID, ".git/started")); err == nil {
			return claim, done
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		select {
		case <-timeout:
			t.Fatal("OpenCode did not start")
		case err := <-done:
			t.Fatalf("unexpected worker exit: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestIntegrationGitHubIgnoredStop(t *testing.T) {
	var reply atomic.Value
	var eyes atomic.Int32
	service := workerFixture(t, controlComment("103", "@abi task-stop"), captureControlReply(t, &reply),
		func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == "/repos/owner/tracker/issues/comments/103/reactions" {
				eyes.Add(1)
			}
			return false
		})
	for range 2 {
		if got := post(service.Handler(), "/tasks/control", "key", strings.Replace(issueStatus, "status", "stop", 1)); got.Code != 204 {
			t.Fatalf("stop: %d %s", got.Code, got.Body)
		}
	}
	text, _ := reply.Load().(string)
	if eyes.Load() != 1 || !strings.Contains(text, ":zzz:") || !strings.Contains(text, "#issuecomment-103") ||
		!strings.Contains(text, "no active OpenCode run") {
		t.Fatalf("ignored stop: %d reactions, reply %q", eyes.Load(), text)
	}
}

func TestIntegrationGitHubSkippedMentions(t *testing.T) {
	var reactions, replies atomic.Int32
	service := workerFixture(t, controlComment("103", "hello @ABI!"), controlComment("104", "@abi fix this"),
		controlComment("105", "@abigail"), func(w http.ResponseWriter, r *http.Request) bool {
			switch r.URL.Path {
			case "/repos/owner/tracker/issues/comments/103/reactions", "/repos/owner/tracker/issues/comments/104/reactions":
				reactions.Add(1)
				return false
			case "/repos/owner/tracker/issues/42/comments":
				var note struct{ Body string }
				if err := json.NewDecoder(r.Body).Decode(&note); err != nil || !strings.Contains(note.Body, ":zzz:") {
					t.Errorf("missing skipped feedback: %+v %v", note, err)
				}
				missing := strings.Contains(note.Body, "#issuecomment-103") && strings.Contains(note.Body, "Start a comment")
				unknown := strings.Contains(note.Body, "#issuecomment-104") && strings.Contains(note.Body, "unknown task tag")
				if !missing && !unknown {
					t.Errorf("missing skip reason: %q", note.Body)
				}
				replies.Add(1)
				fmt.Fprint(w, `{"id":200}`)
				return true
			}
			return false
		})
	handler := service.routes()
	for range 2 {
		skip := strings.Replace(issueStatus, "status", "skipped", 1)
		if got := post(handler, "/tasks/control", "key", skip); got.Code != 204 {
			t.Fatalf("skipped mention: %d %s", got.Code, got.Body)
		}
		if got := post(handler, "/tasks/control", "key", strings.Replace(skip, "103", "105", 1)); got.Code != 400 {
			t.Fatalf("accepted unrelated comment: %d", got.Code)
		}
		invalid := strings.Replace(initIssue, `"100"`, `"104"`, 1)
		invalid = strings.Replace(invalid, "{", `{"tag":"unknown",`, 1)
		if got := post(handler, "/tasks/init", "key", invalid); got.Code != 400 {
			t.Fatalf("invalid task tag: %d", got.Code)
		}
	}
	if reactions.Load() != 2 || replies.Load() != 2 {
		t.Fatalf("got %d eyes and %d sleeping replies", reactions.Load(), replies.Load())
	}
}

func TestIntegrationStatusDuringOpenCode(t *testing.T) {
	var last atomic.Value
	service := workerFixture(t, controlComment("103", "@abi task-status"), func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/repos/owner/tracker/issues/42/comments" {
			return false
		}
		var comment struct{ Body string }
		if err := json.NewDecoder(r.Body).Decode(&comment); err != nil {
			t.Error(err)
		}
		last.Store(comment.Body)
		fmt.Fprint(w, `{"id":123}`)
		return true
	})
	claim, _ := startActiveRun(t, service, ":")
	got := post(service.Handler(), "/tasks/control", "key", issueStatus)
	text, _ := last.Load().(string)
	if got.Code != 204 || !strings.Contains(text, claim.ID) || !strings.Contains(text, "OpenCode: running") {
		t.Fatalf("active status: %d %q", got.Code, text)
	}
}

func TestIntegrationRateLimitedReactionDoesNotSuppressStatus(t *testing.T) {
	var reactions, replies atomic.Int32
	service := workerFixture(t, controlComment("103", "@abi task-status"), func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/repos/owner/tracker/issues/comments/103/reactions":
			if replies.Load() == 0 {
				t.Error("optional reaction preceded the status reply")
			}
			reactions.Add(1)
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", fmt.Sprint(time.Now().Add(time.Minute).Unix()))
			w.WriteHeader(http.StatusForbidden)
		case "/repos/owner/tracker/issues/42/comments":
			replies.Add(1)
			fmt.Fprint(w, `{"id":123}`)
		default:
			return false
		}
		return true
	})
	queueIssueExecution(t, service)
	for range 2 {
		if got := post(service.Handler(), "/tasks/control", "key", issueStatus); got.Code != 204 {
			t.Fatalf("status: %d %s", got.Code, got.Body)
		}
	}
	if replies.Load() != 2 || reactions.Load() == 0 {
		t.Fatalf("got %d replies and %d reactions", replies.Load(), reactions.Load())
	}
}

func TestIntegrationStatusAfterConcurrentFinish(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var last atomic.Value
	service := workerFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/repos/owner/tracker/issues/comments/103":
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
			}
		case "/repos/owner/tracker/issues/42/comments":
			var comment struct{ Body string }
			if err := json.NewDecoder(r.Body).Decode(&comment); err != nil {
				t.Error(err)
			}
			last.Store(comment.Body)
			fmt.Fprint(w, `{"id":123}`)
			return true
		}
		return false
	}, controlComment("103", "@abi task-status"), controlComment("104", "@abi task-finish"))
	queueIssueExecution(t, service)
	handler := service.Handler()
	done := make(chan int, 1)
	go func() { done <- post(handler, "/tasks/control", "key", issueStatus).Code }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("status verification did not start")
	}
	finish := post(handler, "/tasks/control", "key", strings.Replace(finishRequest, "103", "104", 1))
	close(release)
	code := <-done
	text, _ := last.Load().(string)
	if code != 204 || finish.Code != 204 || !strings.Contains(text, "Lifecycle: finalized") || !strings.Contains(text, "cancelled") {
		t.Fatalf("status %d after finish %d: %s", code, finish.Code, text)
	}
}

func TestIntegrationStatusControl(t *testing.T) {
	var reactions, replies atomic.Int32
	var last atomic.Value
	service, store, _ := newIssueFixture(t, []string{"maintainer"}, controlComment("103", "@abi task-status"), func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/repos/owner/tracker/issues/comments/103/reactions":
			reactions.Add(1)
			return false // Fixture verifies the eyes reaction.
		case "/repos/owner/tracker/issues/42/comments":
			var comment struct{ Body string }
			if err := json.NewDecoder(r.Body).Decode(&comment); err != nil {
				t.Error(err)
			}
			last.Store(comment.Body)
			replies.Add(1)
			w.WriteHeader(http.StatusBadGateway)
			return true
		}
		return false
	})
	handler := service.Handler()
	for _, test := range []struct {
		key, id string
		want    int
	}{
		{"wrong", "103", 401},
		{"key", "101", 403},
		{"key", "102", 400},
		{"key", "103", 204},
	} {
		body := strings.Replace(issueStatus, "103", test.id, 1)
		if got := post(handler, "/tasks/control", test.key, body); got.Code != test.want {
			t.Fatalf("status: want %d, got %d %s", test.want, got.Code, got.Body)
		}
	}
	if replies.Load() != 1 || reactions.Load() != 1 || !strings.Contains(last.Load().(string), "No task") {
		t.Fatal("expected one acknowledgment and a no-task reply")
	}
	id := queueIssueExecution(t, service)
	if got := post(handler, "/tasks/control", "key", issueStatus); got.Code != 204 {
		t.Fatalf("status: %d %s", got.Code, got.Body)
	}
	text := last.Load().(string)
	for _, want := range []string{id, "open", "Effort: default", "queued", "Elapsed", "OpenCode: inactive", "<!-- abiline:status -->"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in %q", want, text)
		}
	}
	if replies.Load() != 2 || reactions.Load() != 2 || strings.Contains(text, "Update repository") {
		t.Fatalf("unexpected status feedback: %s", text)
	}
	if _, err := store.GetExecutionByEvent(t.Context(), db.GetExecutionByEventParams{
		TargetRepository: "owner/tracker",
		EventType:        eventIssueComment,
		EventID:          "103",
	}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unexpected execution for status: %v", err)
	}
	service.cfg.MaxConcurrent = 1
	claim, err := service.claim(t.Context())
	if err != nil || claim.EventID != "100" {
		t.Fatalf("status disturbed queue: %s %v", claim.EventID, err)
	}
}

func TestIntegrationStatusPrioritizesPublicationOnLinkedPull(t *testing.T) {
	var last atomic.Value
	service := workerFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/repos/owner/backend/issues/comments/200":
			fmt.Fprint(w, `{"id":200,"body":"@abi task-status","user":{"login":"maintainer"},"issue_url":"https://api.github.com/repos/owner/backend/issues/12"}`)
		case "/repos/owner/backend/issues/12/comments":
			var comment struct{ Body string }
			if err := json.NewDecoder(r.Body).Decode(&comment); err != nil {
				t.Error(err)
			}
			last.Store(comment.Body)
			fmt.Fprint(w, `{"id":201}`)
		default:
			return false
		}
		return true
	})
	setAgentScript(t, service, "echo changed > README")
	execution := executeIssueFixture(t, service)
	handler := service.Handler()
	followup := `{"task_id":"` + execution.TaskID + `","target":{"repository":"owner/tracker","type":"issue","number":42},
		"event":{"type":"issue_comment","id":"104"},"message":"next"}`
	if got := post(handler, "/tasks", "key", followup); got.Code != 202 {
		t.Fatal(got.Body.String())
	}
	if err := service.store.RecordAssociatedPull(t.Context(), db.RecordAssociatedPullParams{
		ID: execution.TaskID,
		PullNumber: sql.NullInt64{
			Int64: 12,
			Valid: true,
		},
	}); err != nil {
		t.Fatal(err)
	}
	body := `{"target":{"repository":"owner/backend","type":"pull_request","number":12},
		"event":{"type":"issue_comment","id":"200"},"command":"status"}`
	got := post(handler, "/tasks/control", "key", body)
	text, _ := last.Load().(string)
	if got.Code != 204 || !strings.Contains(text, execution.ID) || !strings.Contains(text, "publishing") ||
		!strings.Contains(text, "OpenCode: inactive") {
		t.Fatalf("PR status: %d %q", got.Code, text)
	}
}

func TestIntegrationReviewStatus(t *testing.T) {
	var reactions, replies atomic.Int32
	var corrected atomic.Bool
	var skipped atomic.Value
	var head atomic.Value
	service, draft := publishedDraftFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/repos/owner/backend/pulls/12/reviews/300":
			fmt.Fprintf(w, `{"id":300,"body":"@abi task-status","node_id":"review-node","user":{"login":"maintainer"},"state":"COMMENTED",
				"commit_id":%q,"submitted_at":"2026-01-01T00:00:00Z"}`, head.Load())
		case "/repos/owner/backend/pulls/12/reviews/301":
			fmt.Fprintf(w, `{"id":301,"body":"@abi task-stop","node_id":"review-node","user":{"login":"maintainer"},"state":"COMMENTED",
				"commit_id":%q,"submitted_at":"2026-01-01T00:00:00Z"}`, head.Load())
		case "/graphql":
			var body struct {
				Query     string
				Variables struct{ ID string }
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil ||
				body.Variables.ID != "review-node" || !strings.Contains(body.Query, "EYES") {
				t.Errorf("review reaction: %+v %v", body, err)
			}
			reactions.Add(1)
			fmt.Fprint(w, `{"errors":[{"message":"denied"}]}`)
		case "/repos/owner/backend/issues/comments/201":
			var note struct{ Body string }
			if err := json.NewDecoder(r.Body).Decode(&note); err != nil || r.Method != "PATCH" ||
				strings.Contains(note.Body, ":zzz:") || !strings.Contains(note.Body, "#pullrequestreview-300") {
				t.Errorf("invalid correction: %s %+v %v", r.Method, note, err)
			}
			corrected.Store(true)
			fmt.Fprint(w, `{"id":201}`)
		case "/repos/owner/backend/issues/12/comments":
			var note struct{ Body string }
			if err := json.NewDecoder(r.Body).Decode(&note); err != nil {
				t.Error(err)
			}
			skipped.Store(note.Body)
			replies.Add(1)
			fmt.Fprint(w, `{"id":201}`)
		default:
			return false
		}
		return true
	})
	head.Store(draft.Load().PublishedSha)
	body := `{"target":{"repository":"owner/backend","type":"pull_request","number":12},
		"event":{"type":"pull_request_review","id":"300","head_sha":"` + draft.Load().PublishedSha + `"},"command":"status"}`
	handler := service.Handler()
	if got := post(handler, "/tasks/control", "key", strings.Replace(body, "status", "finish", 1)); got.Code != 400 {
		t.Fatalf("mismatched review: %d %s", got.Code, got.Body)
	}
	if text, _ := skipped.Load().(string); !strings.Contains(text, ":zzz:") || !strings.Contains(text, "#pullrequestreview-300") {
		t.Fatalf("mismatched review feedback: %q", text)
	}
	if got := post(handler, "/tasks/control", "key", body); got.Code != 204 {
		t.Fatalf("status: %d %s", got.Code, got.Body)
	}
	if !corrected.Load() {
		t.Fatal("status retry left a sleeping reply")
	}
	head.Store(strings.Repeat("a", 40))
	if got := post(handler, "/tasks/control", "key", body); got.Code != 409 {
		t.Fatalf("stale review: %d %s", got.Code, got.Body)
	}
	if reactions.Load() != 2 || replies.Load() != 2 {
		t.Fatalf("got %d reactions and %d replies", reactions.Load(), replies.Load())
	}
	stale := strings.NewReplacer(`"300"`, `"301"`, "status", "stop", draft.Load().PublishedSha, head.Load().(string)).Replace(body)
	if got := post(handler, "/tasks/control", "key", stale); got.Code != 409 {
		t.Fatalf("stale control: %d %s", got.Code, got.Body)
	}
	text, _ := skipped.Load().(string)
	if reactions.Load() != 3 || replies.Load() != 3 || !strings.Contains(text, "#pullrequestreview-301") ||
		!strings.Contains(text, ":zzz:") || !strings.Contains(text, ":eyes:") {
		t.Fatalf("stale control feedback: %d reactions, %d replies: %q", reactions.Load(), replies.Load(), text)
	}
}

func TestIntegrationStopOpenCode(t *testing.T) {
	var reactions atomic.Int32
	service := workerFixture(t, controlComment("103", " \n@ABI\tTask-Cancel  "), func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/repos/owner/tracker/issues/comments/103/reactions" {
			return false
		}
		reactions.Add(1)
		githubOutage(w)
		return true
	})
	service.cfg.GitHub = &GitHubConfig{
		AllowedUsers: []string{"maintainer"},
	}
	claim, done := startActiveRun(t, service, `
echo committed > README
git -c user.name=Fixture -c user.email=fixture@example.invalid commit -qam partial
echo changed > README
echo untracked > new
mkdir .abiline
echo saved > .abiline/scratch`)
	handler := service.Handler()
	stop := strings.Replace(issueStatus, "status", "stop", 1)
	if got := post(handler, "/tasks/control", "key", strings.Replace(stop, "103", "101", 1)); got.Code != 403 {
		t.Fatalf("unauthorized stop: %d %s", got.Code, got.Body)
	}
	if got := post(handler, "/tasks/control", "key", stop); got.Code != 204 {
		t.Fatalf("stop: %d %s", got.Code, got.Body)
	}
	checkStopped(t, service, claim, done)
	if reactions.Load() != 1 {
		t.Fatalf("got %d reactions", reactions.Load())
	}
	_, task, err := service.prepare(t.Context(), claim.TaskID)
	if err != nil || task.Lifecycle != lifecycleOpen {
		t.Fatalf("cannot continue stopped task: %s %v", task.Lifecycle, err)
	}
	space := service.workspace(task)
	fixtureGit(t, space.Path, "rev-parse", "--verify", "refs/stash")
	fixtureGit(t, space.Path, "rev-parse", "--verify", "refs/abiline/cancelled/"+claim.ID)
	if text, err := os.ReadFile(filepath.Join(space.Path, ".abiline/scratch")); err != nil || string(text) != "saved\n" {
		t.Fatalf("scratch lost: %q %v", text, err)
	}
	if _, err := service.claim(t.Context()); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("stop queued work: %v", err)
	}
}

func checkStopped(t *testing.T, service *Service, claim db.ClaimExecutionRow, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("OpenCode did not stop")
	}
	execution, err := service.store.GetExecutionByID(t.Context(), claim.ID)
	if err != nil || execution.Status != "cancelled" || execution.CandidateSha != "" {
		t.Fatalf("stopped execution: %s candidate %q, %v", execution.Status, execution.CandidateSha, err)
	}
}

const finishRequest = `{"target":{"repository":"owner/tracker","type":"issue","number":42},
	"event":{"type":"issue_comment","id":"103"},"command":"finish"}`

func captureEyesFallback(t *testing.T, replies *atomic.Int32) func(http.ResponseWriter, *http.Request) bool {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/repos/owner/tracker/issues/42/comments" || r.Method != http.MethodPost {
			return false
		}
		var reply struct{ Body string }
		if err := json.NewDecoder(r.Body).Decode(&reply); err != nil || !strings.Contains(reply.Body, "[:eyes:](#issuecomment-103)") {
			t.Errorf("unexpected fallback: %+v %v", reply, err)
		}
		replies.Add(1)
		fmt.Fprint(w, `{"id":207}`)
		return true
	}
}

func TestIntegrationFinishActiveTask(t *testing.T) {
	var reactions, replies atomic.Int32
	service := workerFixture(t, controlComment("103", "@abi task-finish"), func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/repos/owner/tracker/issues/comments/103/reactions" {
			return false
		}
		reactions.Add(1)
		githubOutage(w)
		return true
	}, captureEyesFallback(t, &replies))
	service.cfg.GitHub = &GitHubConfig{
		AllowedUsers: []string{"maintainer"},
	}
	claim, done := startActiveRun(t, service, "echo partial > README")
	handler := service.Handler()
	followup := `{"task_id":"` + claim.TaskID + `","target":{"repository":"owner/tracker","type":"issue","number":42},
		"event":{"type":"issue_comment","id":"104"},"message":"next"}`
	if got := post(handler, "/tasks", "key", followup); got.Code != 202 {
		t.Fatal(got.Body.String())
	}
	if got := post(handler, "/tasks/control", "key", strings.Replace(finishRequest, "103", "101", 1)); got.Code != 403 {
		t.Fatalf("unauthorized finish: %d %s", got.Code, got.Body)
	}
	for range 2 {
		if got := post(handler, "/tasks/control", "key", finishRequest); got.Code != 204 {
			t.Fatalf("finish: %d %s", got.Code, got.Body)
		}
	}
	checkStopped(t, service, claim, done)
	queued, err := service.store.GetExecutionByEvent(t.Context(), db.GetExecutionByEventParams{
		TargetRepository: "owner/tracker",
		EventType:        eventIssueComment,
		EventID:          "104",
	})
	if err != nil || queued.Status != "cancelled" {
		t.Fatalf("queued follow-up: %s %v", queued.Status, err)
	}
	cleanTasks(t, service)
	task, err := service.store.GetTaskByID(t.Context(), claim.TaskID)
	if err != nil || task.Lifecycle != "finalized" || reactions.Load() != 1 || replies.Load() != 1 {
		t.Fatalf("task: %s, reactions: %d, replies: %d, %v", task.Lifecycle, reactions.Load(), replies.Load(), err)
	}
	if got := reserveFixture(t, handler); got != claim.TaskID {
		t.Fatalf("admission after finish: got task %s", got)
	}
}

func TestIntegrationFinishIdleTaskCleanup(t *testing.T) {
	service := workerFixture(t, controlComment("103", "@abi task-finish"))
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	service.cfg.Workspace.CleanupCommand = []string{"/bin/sh", "-euc", `
		test -z "${DB_NAME+x}"
		echo "workspace $1" >> "$HOME/cleaned"`, "cleanup"}
	service.cfg.TaskTags = map[string]TaskTagConfig{
		"db": {
			Setup:   environmentCommand(t, map[string]string{"DB_NAME": "fixture"}),
			Cleanup: []string{"/bin/sh", "-euc", `echo "$DB_NAME $1" >> "$HOME/cleaned"`, "cleanup"},
		},
	}
	setAgentScript(t, service, ":")
	id := reserveTagged(t, service, "db")
	runTaggedExecution(t, service, id, "100", "succeeded")
	handler := service.Handler()
	if got := post(handler, "/tasks/control", "key", finishRequest); got.Code != 204 {
		t.Fatalf("finish: %d %s", got.Code, got.Body)
	}
	ctx := t.Context()
	store := reopenFixture(t, service)
	task, err := store.GetTaskByID(ctx, id)
	if err != nil || task.Lifecycle != "finalizing" || len(task.SetupEnvironment) == 0 {
		t.Fatalf("expected pending cleanup with saved environment: %s %v", task.Lifecycle, err)
	}
	if err := service.cleanFinalizedTasks(ctx, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	closure := `{"target":{"repository":"owner/tracker","type":"issue","number":42},"reason":"issue_closed"}`
	if got := post(handler, "/tasks/finalize", "key", closure); got.Code != 202 {
		t.Fatalf("later closure: %d %s", got.Code, got.Body)
	}
	if err := service.cleanFinalizedTasks(ctx, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	task, err = store.GetTaskByID(ctx, id)
	if err != nil || task.Lifecycle != "finalized" || task.SetupEnvironment != nil {
		t.Fatalf("cleanup: %s %v", task.Lifecycle, err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "cleaned")); err != nil || string(data) != "workspace "+id+"\nfixture "+id+"\n" {
		t.Fatalf("cleanup: %q %v", data, err)
	}
}

func TestIntegrationFinishFromLinkedReview(t *testing.T) {
	var head atomic.Value
	service, draft := publishedDraftFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/repos/owner/backend/pulls/12/reviews/300":
			fmt.Fprintf(w, `{"id":300,"body":" @helper TASK-FINISH ","node_id":"review-node","user":{"login":"maintainer"},"state":"COMMENTED",
				"commit_id":%q,"submitted_at":"2026-01-01T00:00:00Z"}`, head.Load())
		case "/graphql":
			fmt.Fprint(w, `{"data":{"addReaction":{"reaction":{"id":"reaction-node"}}}}`)
		default:
			return false
		}
		return true
	})
	head.Store(draft.Load().PublishedSha)
	service.cfg.ControlBot = "helper"
	body := `{"target":{"repository":"owner/backend","type":"pull_request","number":12},
		"event":{"type":"pull_request_review","id":"300","head_sha":"` + draft.Load().PublishedSha + `"},"command":"finish"}`
	if got := post(service.Handler(), "/tasks/control", "key", body); got.Code != 204 {
		t.Fatalf("finish: %d %s", got.Code, got.Body)
	}
	cleanTasks(t, service)
	task, err := service.store.GetTaskByID(t.Context(), draft.Load().ID)
	if err != nil || task.Lifecycle != "finalized" || task.PublishedSha != draft.Load().PublishedSha {
		t.Fatalf("issue task: %s %v", task.Lifecycle, err)
	}
}

func TestIntegrationFinishFromDetachedPull(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	service, draft := publishedDraftFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/repos/owner/backend/issues/comments/200" {
			return false
		}
		close(entered)
		select {
		case <-release:
		case <-r.Context().Done():
		}
		fmt.Fprint(w, `{"id":200,"body":"@abi task-finish","user":{"login":"maintainer"},
			"issue_url":"https://api.github.com/repos/owner/backend/issues/12"}`)
		return true
	})
	id := draft.Load().ID
	expireForCleanup(t, service)
	cleanTasks(t, service)
	queueFollowup(t, service, id, "103")
	body := `{"target":{"repository":"owner/backend","type":"pull_request","number":12},
		"event":{"type":"issue_comment","id":"200"},"command":"finish"}`
	done := make(chan int, 1)
	go func() { done <- post(service.routes(), "/tasks/control", "key", body).Code }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("finish verification did not start")
	}
	rows, err := service.store.ReplaceClosedIssueBranch(t.Context(), db.ReplaceClosedIssueBranchParams{
		ID: id,
		PullNumber: sql.NullInt64{
			Int64: 12,
			Valid: true,
		},
		Branch: "agent/new",
	})
	close(release)
	if code := <-done; err != nil || rows != 1 || code != http.StatusNoContent {
		t.Fatalf("replaced %d branches (%v), finish status %d", rows, err, code)
	}
	setAgentScript(t, service, ":")
	executeNext(t, service, "succeeded")
}

func TestIntegrationFinishBeforePublication(t *testing.T) {
	service := workerFixture(t, controlComment("103", "@abi task-finish"))
	setAgentScript(t, service, "echo candidate > README")
	execution := executeIssueFixture(t, service)
	if execution.Status != "publishing" {
		t.Fatalf("expected a pending publication, got %s", execution.Status)
	}
	if got := post(service.Handler(), "/tasks/control", "key", finishRequest); got.Code != 204 {
		t.Fatalf("finish: %d %s", got.Code, got.Body)
	}
	ctx := t.Context()
	task, err := service.store.GetTaskByID(ctx, execution.TaskID)
	if err != nil || task.Lifecycle != "finalizing" {
		t.Fatalf("cleanup did not wait for publication: %s %v", task.Lifecycle, err)
	}
	now := time.Now().Unix()
	if err := service.publishPending(ctx, now); err != nil {
		t.Fatal(err)
	}
	cleanTasks(t, service)
	task, err = service.store.GetTaskByID(ctx, execution.TaskID)
	if err != nil || task.Lifecycle != "finalized" || task.PublishedSha != "" || task.PullNumber.Valid {
		t.Fatalf("task after publication: %s, SHA %q, PR %v, %v", task.Lifecycle, task.PublishedSha, task.PullNumber, err)
	}
	pending, err := service.store.ListPendingComments(ctx, now)
	if err != nil || len(pending) != 1 || pending[0].Status != "cancelled" {
		t.Fatalf("expected a cancellation comment: %v %v", pending, err)
	}
	if text, err := service.resultText(pending[0]); err != nil || strings.Contains(text, "closed") {
		t.Fatalf("cancellation on an open issue: %q %v", text, err)
	}
}

func TestIntegrationRestartIdleTask(t *testing.T) {
	service := workerFixture(t, controlComment("103", "@abi task-restart Use pagination\nabi-merge: true"),
		controlComment("104", "@abi task-restart\n\nabi-effort: high"))
	setAgentScript(t, service, ":")
	first := executeIssueFixture(t, service)
	handler := service.Handler()
	for _, test := range []struct{ event, body string }{
		{"103", restartRequest},
		{"104", `{"target":{"repository":"owner/tracker","type":"issue","number":42},
			"event":{"type":"issue_comment","id":"104"},"command":"restart"}`},
	} {
		for range 2 {
			if got := post(handler, "/tasks/control", "key", test.body); got.Code != 204 {
				t.Fatalf("restart: %d %s", got.Code, got.Body)
			}
		}
		next := executeNext(t, service, "succeeded")
		if next.MergeBase != (test.event == "103") {
			t.Fatalf("restart %s: merge=%t", test.event, next.MergeBase)
		}
		message, discussion, err := service.executionInput(next)
		if err != nil || next.TaskID != first.TaskID || next.EventID != test.event ||
			message != "Use pagination" || discussion != "Issue details" {
			t.Fatalf("restart %s: got event %s, message %q, discussion %q (%v)", test.event, next.EventID, message, discussion, err)
		}
		if _, err := service.claim(t.Context()); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("duplicate restart: %v", err)
		}
	}
}

func TestIntegrationRestartSwitchesIssueRepository(t *testing.T) {
	ctx := t.Context()
	s := workerFixture(t, controlComment("103", "@abi task-restart\nabi-repo: Owner/Backend"),
		func(w http.ResponseWriter, r *http.Request) bool {
			switch r.URL.Path {
			case "/repos/owner/tracker":
				fmt.Fprint(w, `{"full_name":"owner/tracker","default_branch":"issues","permissions":{"push":true}}`)
			case "/repos/owner/tracker/git/ref/heads/issues":
				fmt.Fprint(w, `{"ref":"refs/heads/issues","object":{"sha":"1111111111111111111111111111111111111111"}}`)
			case "/repos/owner/backend":
				fmt.Fprint(w, `{"full_name":"owner/backend","default_branch":"main","permissions":{"push":true}}`)
			default:
				return false
			}
			return true
		})
	tracker, backend := localRepository(t), s.remoteURL("")
	fixtureGit(t, tracker, "branch", "-m", "issues")
	head := advanceBase(t, backend)
	s.remoteURL = func(repo string) string {
		if repo == "owner/backend" {
			return backend
		}
		return tracker
	}
	init := `{"target":{"repository":"owner/tracker","type":"issue","number":42},
		"new_issue_source":{"repository":"owner/tracker"},"event":{"type":"issue_comment","id":"100"}}`
	got := post(s.routes(), "/tasks/init", "key", init)
	var reservation common.InitResponse
	if err := json.Unmarshal(got.Body.Bytes(), &reservation); err != nil || got.Code != 200 {
		t.Fatalf("reserve tracker: %d %s (%v)", got.Code, got.Body, err)
	}
	queueFollowup(t, s, reservation.TaskID, "100")
	setAgentScript(t, s, `test "$(cat README)" = base`)
	first := executeNext(t, s, "succeeded")
	old, err := s.store.GetTaskByID(ctx, first.TaskID)
	if err != nil || old.SourceRepository != "owner/tracker" || old.SessionID == "" {
		t.Fatalf("initial workspace: %s %s (%v)", old.SourceRepository, old.SessionID, err)
	}

	restart := strings.Replace(issueStatus, "status", "restart", 1)
	for range 2 {
		if got := post(s.routes(), "/tasks/control", "key", restart); got.Code != 204 {
			t.Fatalf("restart: %d %s", got.Code, got.Body)
		}
	}
	reopenFixture(t, s)
	cleanTasks(t, s)
	setAgentScript(t, s, `test "$(cat README)" = upstream`)
	next := executeNext(t, s, "succeeded")
	message, _, err := s.executionInput(next)
	if err != nil || next.TaskID != old.ID || message != "Follow up" || next.TargetRepository != "owner/tracker" {
		t.Fatalf("restarted request: %s %q %s (%v)", next.TaskID, message, next.TargetRepository, err)
	}
	task, err := s.store.GetTaskByID(ctx, old.ID)
	if err != nil || task.SourceRepository != "owner/backend" || task.BaseBranch != "main" ||
		task.ExpectedSha != head || task.SessionID == old.SessionID || task.Branch == old.Branch {
		t.Fatalf("restarted workspace: %s:%s %s %s (%v)", task.SourceRepository, task.BaseBranch, task.ExpectedSha, task.SessionID, err)
	}
	queueFollowup(t, s, task.ID, "104")
	if follow := executeNext(t, s, "succeeded"); follow.EventID != "104" || follow.SourceRepository != "owner/backend" {
		t.Fatalf("follow-up: %s %s", follow.EventID, follow.SourceRepository)
	}
}

func TestIntegrationRestartRepositoryWaitsForEarlierWork(t *testing.T) {
	s, draft := publishedDraftFixture(t, restartRepositoryAPI,
		controlComment("103", "@abi task-restart Use pagination\nabi-repo: owner/web"),
		controlComment("105", "@abi Follow up"))
	id := draft.Load().ID
	queueFollowup(t, s, id, "104")
	active, done := startQueuedRun(t, s, ":")
	queueFollowup(t, s, id, "105")
	if got := post(s.routes(), "/tasks/control", "key", restartRequest); got.Code != 204 {
		t.Fatalf("restart: %d %s", got.Code, got.Body)
	}
	checkStopped(t, s, active, done)
	setAgentScript(t, s, ":")
	if prior := executeNext(t, s, "succeeded"); prior.EventID != "105" || prior.SourceRepository != "owner/backend" {
		t.Fatalf("earlier work: %s %s", prior.EventID, prior.SourceRepository)
	}
	if _, err := s.claim(t.Context()); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("restart claimed before cleanup: %v", err)
	}
	cleanTasks(t, s)
	next := executeNext(t, s, "succeeded")
	if next.EventID != "103" || next.SourceRepository != "owner/web" || next.PullNumber.Valid {
		t.Fatalf("replacement: %s %s %v", next.EventID, next.SourceRepository, next.PullNumber)
	}
	pending, err := s.store.ListPendingComments(t.Context(), time.Now().Unix())
	if err != nil || len(pending) != 4 || pending[0].SourceRepository != "owner/backend" || pending[0].PullNumber.Int64 != 12 {
		t.Fatalf("lost original draft link: %v %v", pending, err)
	}
}

func TestIntegrationInvalidRestartRepositoryKeepsRun(t *testing.T) {
	for _, tt := range []struct {
		repo string
		want int
	}{
		{"owner/..", 400},
		{"owner/web\nabi-repo: owner/backend", 400},
		{"owner/missing", 404},
		{"owner/restricted", 403},
	} {
		t.Run(tt.repo, func(t *testing.T) {
			s := workerFixture(t, controlComment("103", "@abi task-restart Use pagination\nabi-repo: "+tt.repo))
			s.cfg.TaskTags = map[string]TaskTagConfig{
				"db": {
					Repositories: []string{"owner/backend", "owner/missing"},
					Cleanup:      []string{"/bin/true"},
				},
			}
			id := reserveTagged(t, s, "db")
			queueFollowup(t, s, id, "100")
			startQueuedRun(t, s, ":")
			if got := post(s.routes(), "/tasks/control", "key", restartRequest); got.Code != tt.want || s.currentRun(id) == nil {
				t.Fatalf("invalid restart: %d %s", got.Code, got.Body)
			}
			if queued, err := s.store.TaskHasQueuedExecution(t.Context(), id); err != nil || queued {
				t.Fatalf("unexpected replacement: %v %v", queued, err)
			}
		})
	}
}

func TestIntegrationControlDuringPublication(t *testing.T) {
	service := workerFixture(t, controlComment("103", "@abi task-stop"), controlComment("104", "@abi task-restart Use pagination"))
	var logs strings.Builder
	service.logger = common.NewLogger(&logs)
	setAgentScript(t, service, "echo changed > README")
	execution := executeIssueFixture(t, service)
	handler := service.Handler()
	for _, body := range []string{
		strings.Replace(issueStatus, "status", "stop", 1),
		strings.Replace(restartRequest, "103", "104", 1),
	} {
		if got := post(handler, "/tasks/control", "key", body); got.Code != 204 {
			t.Fatalf("control: %d %s", got.Code, got.Body)
		}
	}
	current, err := service.store.GetExecutionByID(t.Context(), execution.ID)
	if err != nil || current.Status != "publishing" || current.CandidateSha != execution.CandidateSha ||
		!strings.Contains(logs.String(), "ignored") {
		t.Fatalf("publication: %s, %v, logs: %s", current.Status, err, logs.String())
	}
	if next, err := service.store.GetExecutionByEvent(t.Context(), db.GetExecutionByEventParams{
		TargetRepository: "owner/tracker",
		EventType:        eventIssueComment,
		EventID:          "104",
	}); err != nil || next.Status != "queued" || next.TaskID != execution.TaskID {
		t.Fatalf("restart did not queue behind publication: %s %v", next.Status, err)
	}
}

const restartRequest = `{"target":{"repository":"owner/tracker","type":"issue","number":42},
	"event":{"type":"issue_comment","id":"103"},"command":"restart","message":"Use pagination","context":"Issue details"}`

func TestIntegrationRestartPreservesInterruptedFiles(t *testing.T) {
	for name, script := range map[string]string{
		"intent to add":        "echo partial > new\ngit add -N new",
		"changed ignore rules": "echo new > .gitignore\necho partial > new",
	} {
		t.Run(name, func(t *testing.T) {
			service := workerFixture(t, controlComment("103", "@abi task-restart Use pagination"))
			claim, done := startActiveRun(t, service, script)
			if got := post(service.Handler(), "/tasks/control", "key", restartRequest); got.Code != 204 {
				t.Fatal(got.Code)
			}
			checkStopped(t, service, claim, done)
			next, err := service.claim(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			setAgentScript(t, service, `test ! -e new
				test ! -e .gitignore
				test "$(git show stash:new 2>/dev/null || git show stash^3:new)" = partial`)
			if err := service.execute(t.Context(), next.ID); err != nil {
				t.Fatal(err)
			}
			execution, err := service.store.GetExecutionByID(t.Context(), next.ID)
			if err != nil || execution.Status != "succeeded" {
				t.Fatalf("replacement: %s %v", execution.Status, err)
			}
		})
	}
}

func TestIntegrationFailedShelvingBlocksFollowup(t *testing.T) {
	for _, control := range []struct {
		name    string
		comment string
		request string
	}{
		{"stop", "@abi task-stop", strings.Replace(issueStatus, "status", "stop", 1)},
		{"restart", "@abi task-restart Use pagination", restartRequest},
	} {
		t.Run(control.name, func(t *testing.T) {
			s := workerFixture(t, controlComment("103", control.comment), emptyPullList)
			s.cfg.Workspace.GitCommand = []string{"/bin/sh", "-ec", `case " $* " in *" stash "*) exit 1 ;; esac
exec /usr/bin/git "$@"`, "git"}
			claim, done := startActiveRun(t, s, "echo stopped > README")
			queueFollowup(t, s, claim.TaskID, "104")
			if got := post(s.Handler(), "/tasks/control", "key", control.request); got.Code != 204 {
				t.Fatal(got.Code, got.Body.String())
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if detail := executionFailure(t, s, claim.ID); !strings.Contains(detail, "reconciliation") {
				t.Fatal(detail)
			}
			reopenFixture(t, s)
			setAgentScript(t, s, "echo overwritten > README")
			next := executeNext(t, s, "failed")
			if detail := executionFailure(t, s, next.ID); !strings.Contains(detail, "reconciliation") {
				t.Fatal(detail)
			}
			path := filepath.Join(s.cfg.WorktreesPath, claim.TaskID)
			if data, err := os.ReadFile(filepath.Join(path, "README")); err != nil || string(data) != "stopped\n" {
				t.Fatalf("stopped changes were overwritten: %q (%v)", data, err)
			}
			if _, err := s.queueManualPublish(t.Context(), claim.TaskID); !errors.Is(err, errCheckoutHold) {
				t.Fatalf("manual publication bypassed the hold: %v", err)
			}
			fixtureGit(t, path, "restore", "README")
			if _, _, err := s.prepare(t.Context(), claim.TaskID); err != nil {
				t.Fatalf("reconciled checkout still blocked: %v", err)
			}
			if err := os.WriteFile(filepath.Join(path, "README"), []byte("new work"), 0600); err != nil {
				t.Fatal(err)
			}
			if state, _, err := s.prepare(t.Context(), claim.TaskID); err != nil || !state.Unpublished() {
				t.Fatalf("could not resume new work: %v", err)
			}
		})
	}
}

func TestIntegrationUnsafeRestartRequiresReconciliation(t *testing.T) {
	service := workerFixture(t, controlComment("103", "@abi task-restart Use pagination"))
	claim, done := startActiveRun(t, service, "echo partial > README\ngit checkout -qb other")
	if got := post(service.Handler(), "/tasks/control", "key", restartRequest); got.Code != 204 {
		t.Fatal(got.Code)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := service.claim(t.Context()); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("replacement became runnable in an unsafe workspace: %v", err)
	}
	pending, err := service.store.ListPendingComments(t.Context(), time.Now().Unix())
	if err != nil || len(pending) != 2 {
		t.Fatalf("missing outcomes: %d %v", len(pending), err)
	}
	for _, execution := range pending {
		text, err := service.resultText(execution)
		if err != nil || !strings.Contains(text, "reconciliation") {
			t.Errorf("missing reconciliation message: %q %v", text, err)
		}
	}
	if data, err := os.ReadFile(filepath.Join(service.cfg.WorktreesPath, claim.TaskID, "README")); err != nil || string(data) != "partial\n" {
		t.Fatalf("lost changes: %q %v", data, err)
	}
}

func TestIntegrationRestartOpenCode(t *testing.T) {
	var reactions, replies atomic.Int32
	service := workerFixture(t, controlComment("103", "@abi task-restart Use pagination\nabi-repo: Owner/Backend"), func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/repos/owner/tracker/issues/comments/103/reactions" {
			return false
		}
		reactions.Add(1)
		githubOutage(w)
		return true
	}, captureEyesFallback(t, &replies))
	claim, done := startActiveRun(t, service, "echo partial > README\necho temporary > new\ngit add new")
	ctx := t.Context()
	handler := service.Handler()
	empty := strings.Replace(restartRequest, "Use pagination", "  ", 1)
	if got := post(handler, "/tasks/control", "key", empty); got.Code != 400 {
		t.Fatalf("empty restart: %d %s", got.Code, got.Body)
	}
	for range 2 {
		if got := post(handler, "/tasks/control", "key", restartRequest); got.Code != 204 {
			t.Fatalf("restart: %d %s", got.Code, got.Body)
		}
	}
	checkStopped(t, service, claim, done)
	if reactions.Load() != 1 || replies.Load() != 1 {
		t.Fatalf("got %d reactions and %d fallback replies", reactions.Load(), replies.Load())
	}
	reopenFixture(t, service)
	next, err := service.claim(ctx)
	if err != nil || next.EventID != "103" || next.TaskID != claim.TaskID {
		t.Fatalf("replacement: %+v %v", next, err)
	}
	service.cfg.Agent.OpenCodeCommand = []string{"/bin/sh", "-ec", `
		test "$(cat)" = "Use pagination

Issue details"
		test "$(cat README)" = base
		test ! -e new
		echo replacement > README
		printf '{"type":"step_finish","sessionID":"%s"}\n' "$4"`, "agent"}
	if err := service.execute(ctx, next.ID); err != nil {
		t.Fatal(err)
	}
	current, err := service.store.GetExecutionByID(ctx, next.ID)
	if err != nil || current.Status != "publishing" || current.CandidateSha == "" {
		t.Fatalf("replacement was not ready for publication: %s %v", current.Status, err)
	}
}

func TestIntegrationRejectedRestartKeepsRun(t *testing.T) {
	var closed atomic.Bool
	var corrected atomic.Bool
	service := workerFixture(t, controlComment("103", "@abi task-restart Use pagination"), func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/repos/owner/tracker/issues/42/comments" && r.Method == "POST" {
			fmt.Fprint(w, `{"id":207}`)
			return true
		}
		if r.URL.Path == "/repos/owner/tracker/issues/comments/207" && r.Method == "PATCH" {
			var note struct{ Body string }
			if err := json.NewDecoder(r.Body).Decode(&note); err != nil || strings.Contains(note.Body, ":zzz:") ||
				!strings.Contains(note.Body, "#issuecomment-103") {
				t.Errorf("invalid correction: %+v %v", note, err)
			}
			corrected.Store(true)
			fmt.Fprint(w, `{"id":207}`)
			return true
		}
		if closed.Load() && r.URL.Path == "/repos/owner/tracker/issues/42" {
			fmt.Fprint(w, `{"number":42,"state":"closed"}`)
			return true
		}
		return false
	})
	claim, done := startActiveRun(t, service, ":")
	closed.Store(true)
	handler := service.Handler()
	if got := post(handler, "/tasks/control", "key", restartRequest); got.Code != 409 {
		t.Fatalf("closed issue restart: %d %s", got.Code, got.Body)
	}
	closed.Store(false)
	if got := post(handler, "/tasks/control", "key", restartRequest); got.Code != 204 {
		t.Fatalf("retry: %d %s", got.Code, got.Body)
	}
	checkStopped(t, service, claim, done)
	next, err := service.claim(t.Context())
	if err != nil || next.EventID != "103" {
		t.Fatalf("retry did not replace the original run: %+v %v", next, err)
	}
	if !corrected.Load() {
		t.Fatal("successful restart left a sleeping reply")
	}
}

func TestIntegrationReplayedStopCannotCancelLaterWork(t *testing.T) {
	service := workerFixture(t, controlComment("103", "@abi task-stop"), controlComment("104", "@abi task-abort"))
	handler := service.Handler()
	stop := strings.Replace(issueStatus, "status", "stop", 1)
	if got := post(handler, "/tasks/control", "key", stop); got.Code != 204 {
		t.Fatalf("stop on untracked issue: %d %s", got.Code, got.Body)
	}
	reopenFixture(t, service)
	claim, done := startActiveRun(t, service, ":")
	if got := post(handler, "/tasks/control", "key", stop); got.Code != 204 {
		t.Fatalf("replayed stop: %d %s", got.Code, got.Body)
	}
	target := common.Target{
		Repository: "owner/tracker",
		Type:       targetIssue,
		Number:     42,
	}
	if status, err := service.taskStatus(t.Context(), target); err != nil || !strings.Contains(status, "OpenCode: running") {
		t.Fatalf("replay disturbed current run: %s %v", status, err)
	}
	if got := post(handler, "/tasks/control", "key", strings.Replace(stop, "103", "104", 1)); got.Code != 204 {
		t.Fatalf("new stop: %d %s", got.Code, got.Body)
	}
	checkStopped(t, service, claim, done)
}
