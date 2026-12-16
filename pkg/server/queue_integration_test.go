//go:build integration

package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
)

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
	service.cfg.Server.MaxQueued = 1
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
	service.cfg.Server.MaxQueued = 1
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
