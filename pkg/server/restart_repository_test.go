//go:build integration

package server

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"gitlab.com/intmaker/abiline/pkg/db"
)

func restartRepositoryAPI(w http.ResponseWriter, r *http.Request) bool {
	switch r.URL.Path {
	case "/repos/owner/web":
		fmt.Fprint(w, `{"full_name":"owner/web","default_branch":"main","permissions":{"push":true}}`)
	case "/repos/owner/web/git/ref/heads/main":
		fmt.Fprint(w, `{"ref":"refs/heads/main","object":{"sha":"2222222222222222222222222222222222222222"}}`)
	case "/repos/owner/backend":
		fmt.Fprint(w, `{"full_name":"owner/backend","default_branch":"stable","permissions":{"push":true}}`)
	case "/repos/owner/backend/git/ref/heads/stable":
		fmt.Fprint(w, `{"ref":"refs/heads/stable","object":{"sha":"1111111111111111111111111111111111111111"}}`)
	default:
		return false
	}
	return true
}

func TestIntegrationRestartQueuedReturnUsesDefaultBranch(t *testing.T) {
	s := workerFixture(t, restartRepositoryAPI,
		controlComment("103", "@abi task-restart Use pagination\nabi-repo: owner/web"),
		controlComment("104", "@abi task-restart Use pagination\nabi-repo: owner/backend"))
	fixtureGit(t, s.remoteURL(""), "branch", "stable")
	setAgentScript(t, s, ":")
	first := executeIssueFixture(t, s)
	if first.Status != "succeeded" {
		t.Fatal(first.Status)
	}
	for _, id := range []string{"103", "104"} {
		body := strings.Replace(restartRequest, "103", id, 1)
		if got := post(s.routes(), "/tasks/control", "key", body); got.Code != 204 {
			t.Fatalf("restart %s: %d %s", id, got.Code, got.Body)
		}
	}
	cleanTasks(t, s)
	if next := executeNext(t, s, "succeeded"); next.SourceRepository != "owner/web" {
		t.Fatalf("first switch: %s", next.SourceRepository)
	}
	cleanTasks(t, s)
	executeNext(t, s, "succeeded")
	task, err := s.store.GetTaskByID(t.Context(), first.TaskID)
	if err != nil || task.SourceRepository != "owner/backend" || task.BaseBranch != "stable" {
		t.Fatalf("return switch: %s:%s (%v)", task.SourceRepository, task.BaseBranch, err)
	}
}

func TestIntegrationRestartRejectsSamePullNumberInOldRepository(t *testing.T) {
	s, draft := publishedDraftFixture(t)
	_, err := s.prepareExecution(t.Context(), db.GetExecutionByIDRow{
		TaskID:           draft.Load().ID,
		TargetType:       targetPull,
		TargetRepository: "owner/old",
		TargetNumber:     12,
		EventType:        eventIssueComment,
	})
	if !errors.Is(err, errConflict) {
		t.Fatalf("stale pull comment: got %v, want conflict", err)
	}
}
