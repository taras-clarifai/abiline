//go:build integration

package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
	"golang.org/x/time/rate"
)

func TestIntegrationBothProviders(t *testing.T) {
	gh, store, _ := newIssueFixture(t, []string{"maintainer"})
	gh.cfg.MaxConcurrent = 1
	gh.cfg.MaxQueued = 1
	gh.cfg.GitToken = "github-token"
	cfg := *gh.cfg
	cfg.GitHub = nil
	cfg.GitToken = "gitlab-token"
	cfg.DatabasePath = filepath.Join(filepath.Dir(cfg.DatabasePath), "gitlab.sqlite")
	cfg.GitLab = gitLabTestConfig(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("PRIVATE-TOKEN") != "gitlab-token" || r.Header.Get("Authorization") != "" {
			t.Error("wrong credentials for GitLab")
		}
		switch r.URL.Path {
		case "/api/v4/projects/7":
			fmt.Fprint(w, `{"id":7,"path_with_namespace":"owner/tracker","namespace":{"kind":"group"},"default_branch":"main","permissions":{"project_access":{"access_level":30}}}`)
		case "/api/v4/projects/7/issues/42":
			fmt.Fprint(w, `{"id":123,"project_id":7,"iid":42,"state":"opened"}`)
		case "/api/v4/projects/7/issues/42/notes/100":
			fmt.Fprint(w, `{"id":100,"project_id":7,"noteable_iid":42,"noteable_type":"Issue","author":{"id":1,"username":"alice"},"body":"@abi fix this","created_at":"2026-01-03T00:00:00Z","updated_at":"2026-01-03T00:00:00Z"}`)
		case "/api/v4/user":
			fmt.Fprint(w, `{"id":99}`)
		case "/api/v4/users/1":
			fmt.Fprint(w, `{"id":1,"username":"alice","bot":false}`)
		case "/api/v4/projects/7/issues/42/discussions":
			fmt.Fprint(w, `[]`)
		case "/api/v4/projects/7/repository/branches/main":
			fmt.Fprint(w, `{"name":"main","commit":{"id":"2222222222222222222222222222222222222222"}}`)
		case "/api/v4/projects/7/issues/42/notes/100/award_emoji":
			if r.Method == "GET" {
				fmt.Fprint(w, `[]`)
			} else {
				fmt.Fprint(w, `{}`)
			}
		case "/api/v4/projects/7/issues/42/notes", "/api/v4/projects/7/issues/42/notes/101":
			var note struct{ Body string }
			want := "task queue is full"
			if r.Method == "PUT" {
				want = "Accepted on retry"
			}
			if err := json.NewDecoder(r.Body).Decode(&note); err != nil || !strings.Contains(note.Body, want) {
				t.Errorf("unexpected GitLab feedback: %+v %v", note, err)
			}
			fmt.Fprint(w, `{"id":101}`)
		default:
			t.Errorf("unexpected GitLab request: %s", r.URL)
			http.NotFound(w, r)
		}
	})
	cfg.GitLab.AllowedGroups = []string{"owner"}
	ctx := t.Context()
	sibling, err := store.OpenSibling(ctx, cfg.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := sibling.Close(); err != nil {
			t.Error(err)
		}
	})
	gl, err := NewService(&cfg, sibling, gh.logger)
	if err != nil {
		t.Fatal(err)
	}
	handler := NewController(gh, gl).handler(rate.Inf)
	id := reserveFixture(t, handler)
	body := fmt.Sprintf(`{"task_id":%q,"target":{"repository":"owner/tracker","type":"issue","number":42},
		"event":{"type":"issue_comment","id":"100"},"message":"first prompt"}`, id)
	if r := post(handler, "/tasks", "key", body); r.Code != 202 {
		t.Fatalf("GitHub submission: %d %s", r.Code, r.Body)
	}
	const event = `{"project_id":7,"target":"issue","number":42,"event":"issue_comment","id":100}`
	if r := post(handler, "/events", "key", event); r.Code != 409 || !strings.Contains(r.Body.String(), "task queue is full") {
		t.Errorf("GitLab admission while queue full: %d %s", r.Code, r.Body)
	}
	first, err := gh.claim(ctx)
	if err != nil || first.TaskID != id {
		t.Fatalf("GitHub claim: %+v, %v", first, err)
	}
	r := post(handler, "/events", "key", event)
	if r.Code != 202 || strings.Contains(r.Body.String(), id) {
		t.Fatalf("GitLab submission with identical repository, issue and event: %d %s", r.Code, r.Body)
	}
	if replay := post(handler, "/tasks", "key", body); replay.Code != 202 {
		t.Fatalf("GitHub replay while GitLab queue full: %d %s", replay.Code, replay.Body)
	}
	if _, err := gl.claim(ctx); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("GitLab claim while GitHub busy: %v", err)
	}
	if err := gh.finish(ctx, first.ID, id, "succeeded", "done", "", false); err != nil {
		t.Fatal(err)
	}
	if next, err := gl.claim(ctx); err != nil || !strings.Contains(r.Body.String(), next.TaskID) {
		t.Fatalf("GitLab claim after GitHub finished: %+v, %v", next, err)
	}
	for _, s := range []*Service{gh, gl} {
		if strings.Contains(s.redact("github-token gitlab-token"), "token") {
			t.Error("provider credential exposed in feedback")
		}
	}
}

func TestIntegrationExecutionQueueLimit(t *testing.T) {
	service, _, _ := newIssueFixture(t, nil, func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/repos/owner/tracker/issues/43":
			fmt.Fprint(w, `{"number":43,"state":"open"}`)
		case "/repos/owner/tracker/issues/44":
			fmt.Fprint(w, `{"number":44,"state":"open"}`)
		case "/repos/owner/tracker/issues/comments/105":
			fmt.Fprint(w, `{"id":105,"user":{"login":"maintainer"},"issue_url":"https://api.github.com/repos/owner/tracker/issues/43"}`)
		case "/repos/owner/tracker/issues/comments/106":
			fmt.Fprint(w, `{"id":106,"user":{"login":"maintainer"},"issue_url":"https://api.github.com/repos/owner/tracker/issues/44"}`)
		case "/repos/owner/tracker/issues/comments/105/reactions":
			fmt.Fprint(w, `{}`)
		default:
			return false
		}
		return true
	})
	service.cfg.MaxQueued = 1
	service.cfg.MaxConcurrent = 2
	handler := service.routes()
	firstID := reserveFixture(t, handler)
	reserveSecond := strings.NewReplacer(`"number":42`, `"number":43`, `"100"`, `"105"`).Replace(initIssue)
	second := post(handler, "/tasks/init", "key", reserveSecond)
	var reservation common.InitResponse
	if err := json.Unmarshal(second.Body.Bytes(), &reservation); err != nil || second.Code != http.StatusOK || reservation.TaskID == "" {
		t.Fatalf("reserve second issue: %d %s (%v)", second.Code, second.Body, err)
	}
	taskIDs := [2]string{firstID, reservation.TaskID}

	const submit = `{"task_id":%q,"target":{"repository":"owner/tracker","type":"issue","number":%d},
		"event":{"type":"issue_comment","id":%q},"message":"queue this"}`
	inputs := [2]string{
		fmt.Sprintf(submit, taskIDs[0], 42, "100"),
		fmt.Sprintf(submit, taskIDs[1], 43, "105"),
	}
	var replies [2]*httptest.ResponseRecorder
	var group sync.WaitGroup
	for i, body := range inputs {
		group.Go(func() { replies[i] = post(handler, "/tasks", "key", body) })
	}
	group.Wait()
	accepted, rejected := 0, 1
	if replies[1].Code == http.StatusAccepted {
		accepted, rejected = 1, 0
	}
	if got := replies[accepted]; got.Code != http.StatusAccepted {
		t.Fatalf("submission with a free slot: %d %s", got.Code, got.Body)
	}
	if got := replies[rejected]; got.Code != http.StatusConflict || !strings.Contains(got.Body.String(), "task queue is full") {
		t.Fatalf("concurrent submission beyond capacity: %d %s", got.Code, got.Body)
	}

	store := reopenFixture(t, service)
	if replay := post(handler, "/tasks", "key", inputs[accepted]); replay.Code != http.StatusAccepted ||
		replay.Body.String() != replies[accepted].Body.String() {
		t.Fatalf("replay while full did not return the original receipt: %d %s", replay.Code, replay.Body)
	}
	reserveThird := strings.NewReplacer(`"number":42`, `"number":44`, `"100"`, `"106"`).Replace(initIssue)
	if got := post(handler, "/tasks/init", "key", reserveThird); got.Code != http.StatusConflict ||
		!strings.Contains(got.Body.String(), "task queue is full") {
		t.Fatalf("new reservation while full: %d %s", got.Code, got.Body)
	}
	if _, err := store.GetTaskByOrigin(t.Context(), db.GetTaskByOriginParams{
		OriginRepository: "owner/tracker",
		OriginType:       "issue",
		OriginNumber:     44,
	}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("rejected reservation left a task: %v", err)
	}

	claim, err := service.claim(t.Context())
	if err != nil || claim.TaskID != taskIDs[accepted] {
		t.Fatalf("claim: %+v (%v)", claim, err)
	}
	rerun := post(handler, "/tasks/init", "key", []string{initIssue, reserveSecond}[rejected])
	var resumed common.InitResponse
	if err := json.Unmarshal(rerun.Body.Bytes(), &resumed); err != nil || rerun.Code != http.StatusOK ||
		resumed.TaskID != taskIDs[rejected] || resumed.Created == nil || *resumed.Created {
		t.Fatalf("resume reservation after freeing a slot: %d %s (%v)", rerun.Code, rerun.Body, err)
	}
	if got := post(handler, "/tasks", "key", inputs[rejected]); got.Code != http.StatusAccepted {
		t.Fatalf("claim did not free a queue slot: %d %s", got.Code, got.Body)
	}
}

func TestIntegrationFullQueueDoesNotInterruptRunningTask(t *testing.T) {
	service := workerFixture(t, controlComment("103", "@abi task-restart Use pagination"))
	service.cfg.MaxQueued = 1
	claim, done := startActiveRun(t, service, ":")
	handler := service.Handler()
	queued := fmt.Sprintf(`{"task_id":%q,"target":{"repository":"owner/tracker","type":"issue","number":42},
		"event":{"type":"issue_comment","id":"104"},"message":"follow-up already queued"}`, claim.TaskID)
	if got := post(handler, "/tasks", "key", queued); got.Code != http.StatusAccepted {
		t.Fatalf("queue follow-up: %d %s", got.Code, got.Body)
	}
	if got := post(handler, "/tasks/control", "key", restartRequest); got.Code != http.StatusConflict ||
		!strings.Contains(got.Body.String(), "task queue is full") {
		t.Fatalf("restart while full: %d %s", got.Code, got.Body)
	}
	if run := service.currentRun(claim.TaskID); run == nil || run.executionID != claim.ID {
		t.Fatal("restart without a queue slot interrupted the running task")
	}
	if err := service.store.CancelQueuedExecutions(t.Context(), claim.TaskID); err != nil {
		t.Fatal(err)
	}
	if got := post(handler, "/tasks/control", "key", restartRequest); got.Code != http.StatusNoContent {
		t.Fatalf("restart after freeing a slot: %d %s", got.Code, got.Body)
	}
	checkStopped(t, service, claim, done)
	next, err := service.claim(t.Context())
	if err != nil || next.EventID != "103" {
		t.Fatalf("restart was not queued: %+v (%v)", next, err)
	}
}
