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
	"sync/atomic"
	"testing"
	"time"

	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
)

func publishedDraftFixture(t *testing.T, handlers ...func(http.ResponseWriter, *http.Request) bool) (*Service, *atomic.Pointer[db.Task]) {
	t.Helper()
	var draft atomic.Pointer[db.Task]
	service := workerFixture(t, append(handlers, func(w http.ResponseWriter, r *http.Request) bool {
		task := draft.Load()
		if task == nil {
			return false
		}
		switch r.URL.Path {
		case "/repos/owner/backend/pulls":
			if r.Method == http.MethodGet {
				fmt.Fprint(w, "[]")
				return true
			}
			fallthrough
		case "/repos/owner/backend/pulls/12":
			fmt.Fprintf(w, `{"number":12,"state":"open","draft":true,
				"base":{"ref":%q,"repo":{"full_name":"owner/backend"}},
				"head":{"ref":%q,"sha":%q,"repo":{"full_name":"owner/backend"}}}`, task.BaseBranch, task.Branch, task.PublishedSha)
		case "/repos/owner/backend/branches/" + task.Branch:
			fmt.Fprintf(w, `{"name":%q,"commit":{"sha":%q}}`, task.Branch, task.PublishedSha)
		case "/repos/owner/backend/issues/comments/200", "/repos/owner/backend/issues/comments/201":
			id, number := 200, 12
			if strings.HasSuffix(r.URL.Path, "/201") {
				id, number = 201, 13
			}
			fmt.Fprintf(w, `{"id":%d,"user":{"login":"maintainer"},
				"issue_url":"https://api.github.com/repos/owner/backend/issues/%d"}`, id, number)
		default:
			return false
		}
		return true
	})...)
	setAgentScript(t, service, "echo changed > README")
	execution := executeIssueFixture(t, service)
	task, err := service.store.GetTaskByID(t.Context(), execution.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	task.PublishedSha = execution.CandidateSha
	draft.Store(&task)
	if err := service.publishPending(t.Context(), time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	return service, &draft
}

func TestIntegrationLinkedPullAdmission(t *testing.T) {
	service, draft := publishedDraftFixture(t)
	id := draft.Load().ID
	handler := service.Handler()
	const trigger = `"target":{"repository":"owner/backend","type":"pull_request","number":12},
		"event":{"type":"issue_comment","id":"200"}`
	response := post(handler, "/tasks/init", "key", "{"+trigger+"}")
	var reply common.InitResponse
	if err := json.Unmarshal(response.Body.Bytes(), &reply); err != nil || response.Code != 200 ||
		reply.TaskID != id || reply.SetupRequired == nil || *reply.SetupRequired {
		t.Fatalf("linked PR did not resolve to the issue task: %d %s", response.Code, response.Body)
	}
	body := fmt.Sprintf(`{"task_id":%q,%s,"message":"Update draft"}`, id, trigger)
	if response := post(handler, "/tasks", "key", body); response.Code != 202 {
		t.Errorf("linked PR rejected: %d %s", response.Code, response.Body)
	}
	unrelated := strings.NewReplacer(`"number":12`, `"number":13`, `"200"`, `"201"`).Replace(body)
	if response := post(handler, "/tasks", "key", unrelated); response.Code != 404 {
		t.Errorf("unrelated PR: got %d %s, want 404", response.Code, response.Body)
	}
}

func TestIntegrationClosureDuringInitialization(t *testing.T) {
	const sha = "2222222222222222222222222222222222222222"
	for _, test := range []struct {
		name           string
		initBody       string
		finalizeBody   string
		validationPath string
		origin         db.GetTaskByOriginParams
	}{
		{
			name:           "issue",
			initBody:       initIssue,
			finalizeBody:   `{"target":{"repository":"owner/tracker","type":"issue","number":42},"reason":"issue_closed"}`,
			validationPath: "/repos/owner/backend/git/ref/heads/main",
			origin: db.GetTaskByOriginParams{
				OriginRepository: "owner/tracker",
				OriginType:       "issue",
				OriginNumber:     42,
			},
		},
		{
			name: "standalonePullRequest",
			initBody: `{"target":{"repository":"owner/backend","type":"pull_request","number":12},
				"event":{"type":"issue_comment","id":"200"}}`,
			finalizeBody:   `{"target":{"repository":"owner/backend","type":"pull_request","number":12},"reason":"pr_closed"}`,
			validationPath: "/repos/owner/backend/branches/topic",
			origin: db.GetTaskByOriginParams{
				OriginRepository: "owner/backend",
				OriginType:       "pull_request",
				OriginNumber:     12,
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			var signalValidation sync.Once
			var pullClosed atomic.Bool
			service, store, issueClosed := newIssueFixture(t, []string{"maintainer"}, func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path == test.validationPath {
					signalValidation.Do(func() { close(entered) })
					select {
					case <-release:
					case <-r.Context().Done():
						return true
					}
				}
				switch r.URL.Path {
				case "/repos/owner/backend/pulls/12":
					state := "open"
					if pullClosed.Load() {
						state = "closed"
					}
					fmt.Fprintf(w, `{"number":12,"state":%q,"head":{"ref":"topic","sha":%q,"repo":{"full_name":"owner/backend"}},
						"base":{"ref":"main","repo":{"full_name":"owner/backend"}}}`, state, sha)
				case "/repos/owner/backend/branches/topic":
					fmt.Fprintf(w, `{"name":"topic","commit":{"sha":%q},"protected":false}`, sha)
				case "/repos/owner/backend/issues/comments/200":
					fmt.Fprint(w, `{"id":200,"user":{"login":"maintainer"},
						"issue_url":"https://api.github.com/repos/owner/backend/issues/12"}`)
				default:
					return false
				}
				return true
			})
			handler := service.Handler()
			done := make(chan struct{})
			var initialized *httptest.ResponseRecorder
			go func() {
				defer close(done)
				initialized = post(handler, "/tasks/init", "key", test.initBody)
			}()
			resume := sync.OnceFunc(func() { close(release) })
			defer func() {
				resume()
				<-done
			}()
			select {
			case <-entered:
			case <-done:
				t.Fatalf("init completed before validation paused: %d %s", initialized.Code, initialized.Body)
			case <-time.After(5 * time.Second):
				t.Fatal("init did not reach GitHub validation")
			}

			issueClosed.Store(true)
			pullClosed.Store(true)
			finalized := post(handler, "/tasks/finalize", "key", test.finalizeBody)
			if finalized.Code != http.StatusNoContent {
				t.Errorf("finalize while validation is paused: got %d %s, want 204", finalized.Code, finalized.Body)
			}
			resume()
			<-done

			if initialized.Code != http.StatusConflict {
				t.Errorf("init after closure: got %d %s, want 409", initialized.Code, initialized.Body)
			}
			task, err := store.GetTaskByOrigin(t.Context(), test.origin)
			if !errors.Is(err, sql.ErrNoRows) {
				t.Errorf("init after closure persisted a task or lookup failed: task %q, error %v", task.ID, err)
			}
		})
	}
}
