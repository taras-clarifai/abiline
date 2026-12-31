//go:build integration

package server

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gitlab.com/intmaker/abiline/pkg/db"
	"gitlab.com/intmaker/abiline/pkg/runner"
)

func githubQueueStatus(w http.ResponseWriter, branch, sha string, queued bool) {
	fmt.Fprintf(w, `{"data":{"node":{"id":"pr12","baseRefName":"main","headRefName":%q,"headRefOid":%q,"isInMergeQueue":%t}}}`,
		branch, sha, queued)
}

func TestIntegrationRunGitHubAutoMerge(t *testing.T) {
	for _, mode := range []string{"default", "enabled", "lost creation", "lost activation", "rejected", "draft", "merged", "early close",
		"changed head", "retargeted", "wrong response base", "wrong response head", "cancelled after crash", "lost queue",
		"unprocessable", "rate limited", "rate limited 403", "read outage"} {
		t.Run(mode, func(t *testing.T) {
			const body = "Check links\nabi-keep-open: true\nabi-repo: owner/backend"
			var head, branch, pull atomic.Value
			var creates, requests atomic.Int32
			var unqueued atomic.Pointer[runner.Workspace]
			var handler http.Handler
			s := workerFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
				if branch, ok := strings.CutPrefix(r.URL.Path, "/repos/owner/backend/branches/"); ok {
					fmt.Fprintf(w, `{"name":%q,"commit":{"sha":%q}}`, branch, head.Load())
					return true
				}
				switch r.URL.Path {
				case "/repos/owner/backend":
					fmt.Fprintf(w, `{"full_name":"owner/backend","default_branch":"main","permissions":{"push":true},
						"allow_squash_merge":%t,"allow_rebase_merge":true}`, mode != "enabled")
				case "/graphql":
					var req struct {
						Query     string
						Variables struct{ Input map[string]string }
					}
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Error(err)
					}
					if strings.Contains(req.Query, "isInMergeQueue") && !strings.Contains(req.Query, "mutation") {
						queued := mode == "lost queue" || mode == "enabled" && unqueued.Load() == nil
						githubQueueStatus(w, branch.Load().(string), head.Load().(string), queued)
						return true
					}
					if !strings.Contains(req.Query, "enablePullRequestAutoMerge") {
						return githubRecurringIssue(w, r, body)
					}
					requests.Add(1)
					input := req.Variables.Input
					method := "SQUASH"
					if mode == "enabled" {
						method = "REBASE"
					}
					if input["pullRequestId"] != "pr12" || input["expectedHeadOid"] != head.Load() || input["mergeMethod"] != method ||
						!strings.Contains(req.Query, "baseRefName") || !strings.Contains(req.Query, "headRefOid") {
						t.Errorf("wrong auto-merge target: %+v", input)
					}
					respond := func(state string) {
						base, sha := "main", head.Load().(string)
						if mode == "wrong response base" {
							base = "release"
						}
						if mode == "wrong response head" {
							sha = strings.Repeat("3", 40)
						}
						fmt.Fprintf(w, `{"data":{"enablePullRequestAutoMerge":{"pullRequest":{
							"id":"pr12","baseRefName":%q,"headRefName":%q,"headRefOid":%q,%s}}}}`, base, branch.Load(), sha, state)
					}
					switch mode {
					case "lost activation", "cancelled after crash":
						pull.Store(strings.Replace(pull.Load().(string), "{", `{"auto_merge":{},`, 1))
						w.WriteHeader(http.StatusBadGateway)
					case "lost queue", "read outage":
						w.WriteHeader(http.StatusBadGateway)
					case "unprocessable":
						fmt.Fprint(w, `{"errors":[{"type":"UNPROCESSABLE","message":"private response"}]}`)
					case "rate limited":
						if requests.Load() == 1 {
							fmt.Fprint(w, `{"errors":[{"type":"RATE_LIMITED"}]}`)
							return true
						}
						respond(`"autoMergeRequest":{"enabledAt":"2026-01-03T00:00:00Z"}`)
					case "rate limited 403":
						if requests.Load() == 1 {
							w.Header().Set("X-RateLimit-Remaining", "0")
							w.Header().Set("X-RateLimit-Reset", fmt.Sprint(time.Now().Add(-time.Minute).Unix()))
							w.WriteHeader(http.StatusForbidden)
							fmt.Fprint(w, `{"message":"API rate limit exceeded"}`)
							return true
						}
						respond(`"autoMergeRequest":{"enabledAt":"2026-01-03T00:00:00Z"}`)
					case "rejected":
						fmt.Fprint(w, `{"errors":[{"type":"FORBIDDEN","message":"private response"}]}`)
					case "merged":
						respond(`"merged":true`)
					case "early close":
						pull.Store(strings.Replace(pull.Load().(string), `"open"`, `"closed"`, 1))
						const closure = `{"target":{"repository":"owner/backend","type":"pull_request","number":12},"reason":"pr_closed"}`
						if got := post(handler, "/tasks/finalize", "key", closure); got.Code != 202 {
							t.Errorf("closure: %d %s", got.Code, got.Body)
						}
						respond(`"isInMergeQueue":true`)
					default:
						respond(`"autoMergeRequest":{"enabledAt":"2026-01-03T00:00:00Z"}`)
					}
				case "/repos/owner/backend/pulls":
					if r.Method == http.MethodGet {
						existing, _ := pull.Load().(string)
						fmt.Fprint(w, "["+existing+"]")
						return true
					}
					creates.Add(1)
					var req struct {
						Body, Head, Base string
						Draft            bool
					}
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Draft != (mode == "default") ||
						!strings.HasPrefix(req.Body, "Related to owner/tracker#42\n") {
						t.Errorf("unexpected PR: %+v %v", req, err)
					}
					branch.Store(req.Head)
					pull.Store(fmt.Sprintf(`{"node_id":"pr12","number":12,"state":"open","draft":%t,"body":%q,
						"base":{"ref":%q,"repo":{"full_name":"owner/backend"}},
						"head":{"ref":%q,"sha":%q,"repo":{"full_name":"owner/backend"}}}`,
						req.Draft || mode == "draft", req.Body, req.Base, req.Head, head.Load()))
					if mode == "changed head" {
						pull.Store(strings.Replace(pull.Load().(string), head.Load().(string), strings.Repeat("3", 40), 1))
					}
					if mode == "lost creation" {
						w.WriteHeader(http.StatusBadGateway)
					} else {
						fmt.Fprint(w, pull.Load())
					}
				case "/repos/owner/backend/pulls/12":
					if space := unqueued.Load(); space != nil {
						sha, err := space.RemoteHead(t.Context(), "")
						if err != nil {
							t.Error(err)
						}
						fmt.Fprint(w, strings.Replace(pull.Load().(string), head.Load().(string), sha, 1))
						return true
					}
					if mode == "read outage" && requests.Load() > 0 {
						githubOutage(w)
						return true
					}
					if mode == "retargeted" {
						fmt.Fprint(w, strings.Replace(pull.Load().(string), `"main"`, `"release"`, 1))
						return true
					}
					fmt.Fprint(w, pull.Load())
				default:
					return githubRecurringIssue(w, r, body)
				}
				return true
			})
			run := githubAutoRun
			if mode == "default" {
				run = githubRun
			}
			handler = s.routes()
			if r := post(handler, "/tasks/run", "key", run); r.Code != 202 {
				t.Fatalf("run: %d %s", r.Code, r.Body)
			}
			setAgentScript(t, s, "echo updated > README")
			execution := executeNext(t, s, "publishing")
			head.Store(execution.CandidateSha)
			if mode == "enabled" {
				queueFollowup(t, s, execution.TaskID, "103")
			}
			ctx := t.Context()
			now := time.Now().Unix()
			if mode == "cancelled after crash" {
				interruptAutoMerge(t, s, now)
				pull.Store(strings.Replace(pull.Load().(string), `"auto_merge":{},`, "", 1))
			} else if err := s.publishPending(ctx, now); err != nil {
				t.Fatal(err)
			}
			reopenFixture(t, s)
			s.bootID = "after-reboot"
			if err := s.Recover(ctx); err != nil {
				t.Fatal(err)
			}
			for tick := 1; tick <= maxPublicationAttempts*2+2; tick++ {
				if err := s.publishPending(ctx, now+int64(tick)*600); err != nil {
					t.Fatal(err)
				}
			}
			want := int32(1)
			if mode == "default" || mode == "draft" || mode == "changed head" || mode == "retargeted" {
				want = 0
			} else if mode == "rate limited" || mode == "rate limited 403" {
				want = 2
			}
			if requests.Load() != want || creates.Load() != 1 {
				t.Fatalf("created %d PRs, requested auto-merge %d times", creates.Load(), requests.Load())
			}
			task, err := s.store.GetTaskByID(ctx, execution.TaskID)
			closed := mode == "merged" || mode == "early close"
			if err != nil || task.PullNumber.Int64 != 12 || !task.KeepOpen || (task.Lifecycle == lifecycleFinalizing) != closed {
				t.Fatalf("linked PR: %v lifecycle: %s (%v)", task.PullNumber, task.Lifecycle, err)
			}
			comments, err := s.store.ListPendingComments(ctx, now+600)
			if err != nil || len(comments) != 1 {
				t.Fatalf("result comments: %d %v", len(comments), err)
			}
			text, err := s.resultText(comments[0])
			if err != nil || !strings.Contains(text, "owner/backend/pull/12") || strings.Contains(text, "private response") {
				t.Fatalf("result: %s %v", text, err)
			}
			failure := mode == "rejected" || mode == "draft" || mode == "changed head" || mode == "retargeted" ||
				mode == "wrong response base" || mode == "wrong response head" || mode == "unprocessable" ||
				mode == "cancelled after crash" || mode == "read outage"
			if (comments[0].Status == "failed") != failure || strings.Contains(text, "auto-merge") != (mode != "default") {
				t.Fatalf("unexpected result: %s", text)
			}
			if mode == "changed head" {
				next := strings.Replace(githubAutoRun, "91", "92", 1)
				if got := post(handler, "/tasks/run", "key", next); got.Code != 204 {
					t.Fatalf("open PR: %d %s", got.Code, got.Body)
				}
				pull.Store(strings.Replace(pull.Load().(string), `"open"`, `"closed"`, 1))
				if got := post(handler, "/tasks/run", "key", next); got.Code != 202 {
					t.Fatalf("after closure: %d %s", got.Code, got.Body)
				}
			}
			if mode == "enabled" {
				pull.Store(strings.Replace(pull.Load().(string), "{", `{"auto_merge":{},`, 1))
				setAgentScript(t, s, "echo follow-up > README")
				follow := executeNext(t, s, "publishing")
				if err := s.publishPending(ctx, now+1200); err != nil {
					t.Fatal(err)
				}
				if detail := executionFailure(t, s, follow.ID); !strings.Contains(detail, "auto-merge") {
					t.Fatalf("queued follow-up: %s", detail)
				}
				pull.Store(strings.Replace(pull.Load().(string), `"auto_merge":{},`, "", 1))
				if _, err := publishWithWorkers(t, s, task.ID); err == nil || !strings.Contains(err.Error(), "auto-merge") {
					t.Fatalf("manual publish: %v", err)
				}
				space := s.workspace(task)
				if sha, err := space.RemoteHead(ctx, ""); err != nil || sha != execution.CandidateSha {
					t.Fatalf("remote changed during auto-merge: %s %v", sha, err)
				}
				unqueued.Store(&space)
				sha, err := publishWithWorkers(t, s, task.ID)
				if err != nil || sha == "" || sha == execution.CandidateSha || requests.Load() != 1 {
					t.Fatalf("retry after disabling auto-merge: %s %v, activation requests: %d", sha, err, requests.Load())
				}
				fixtureGit(t, space.Remote, "grep", "-q", "^follow-up$", sha, "--", "README")
			}
		})
	}
}

// Stop at the point where the provider may have accepted the write but no outcome has been recorded.
func interruptAutoMerge(t *testing.T, s *Service, now int64) {
	t.Helper()
	ctx := t.Context()
	pending, err := s.store.ListPendingPublications(ctx, now)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending publications: %d %v", len(pending), err)
	}
	if err := s.store.BeginPublicationAttempt(ctx, db.BeginPublicationAttemptParams{
		ID: pending[0].ID,
		PublishBootID: sql.NullString{
			String: s.bootID,
			Valid:  true,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.publish(ctx, &pending[0]); err == nil {
		t.Fatal("expected a lost response")
	}
}

func TestIntegrationRunAutoMergePriorBranch(t *testing.T) {
	s := workerFixture(t, emptyPullList, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/repos/owner/backend/pulls" && r.Method == http.MethodPost {
			w.WriteHeader(http.StatusUnprocessableEntity)
			fmt.Fprint(w, `{"message":"Draft unavailable"}`)
			return true
		}
		return githubRecurringIssue(w, r, "Check links\nabi-keep-open: true\nabi-repo: owner/backend")
	})
	setAgentScript(t, s, "echo previous-edits > README")
	execution := executeIssueFixture(t, s)
	ctx := t.Context()
	if err := s.publishPending(ctx, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	task, err := s.store.GetTaskByID(ctx, execution.TaskID)
	if err != nil || !hasUnlinkedBranch(task) {
		t.Fatalf("expected a pushed branch without a PR: %s %v", task.PublishedSha, err)
	}
	if r := post(s.routes(), "/tasks/run", "key", githubAutoRun); r.Code != 409 {
		t.Fatalf("auto-merge on prior branch: %d %s", r.Code, r.Body)
	}
	if r := post(s.routes(), "/tasks/run", "key", githubRun); r.Code != 202 {
		t.Fatalf("regular run: %d %s", r.Code, r.Body)
	}
}

func TestIntegrationRunGitLabAutoMerge(t *testing.T) {
	for _, mode := range []string{"preparing", "retargeted", "wrong base", "wrong head", "wrong MR", "wrong project",
		"rejected", "inactive", "merged", "lost activation", "unconfirmed", "delayed SHA", "missing SHA"} {
		t.Run(mode, func(t *testing.T) { runGitLabAutoMerge(t, mode) })
	}
}

func runGitLabAutoMerge(t *testing.T, mode string) {
	const body = "Update docs\nabi-keep-open: true"
	fixture := workerFixture(t)
	base := gitLabFixtureHead(t, fixture.remoteURL(""))
	var head, mr atomic.Value
	var creates, requests atomic.Int32
	fixture.cfg.GitLab = gitLabTestConfig(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v4/projects/7":
			fmt.Fprint(w, `{"id":7,"path_with_namespace":"team/code","namespace":{"kind":"group"},"default_branch":"main","permissions":{"project_access":{"access_level":30}}}`)
		case "/api/v4/projects/7/issues/5":
			fmt.Fprintf(w, `{"id":123,"project_id":7,"iid":5,"state":"opened","author":{"id":1,"username":"alice"},"description":%q,
				"created_at":"2026-01-03T00:00:00Z","updated_at":"2026-01-03T00:00:00Z"}`, body)
		case "/api/v4/users/1":
			fmt.Fprint(w, `{"id":1,"username":"alice","bot":false}`)
		case "/api/graphql":
			fmt.Fprintf(w, `{"data":{"workItem":{"widgets":[{"description":%q,"edited":false}]}}}`, body)
		case "/api/v4/projects/7/repository/branches/main":
			fmt.Fprintf(w, `{"name":"main","commit":{"id":%q}}`, base)
		case "/api/v4/projects/7/merge_requests":
			if r.Method == http.MethodGet {
				fmt.Fprint(w, "[]")
				return
			}
			creates.Add(1)
			var data map[string]string
			if err := json.NewDecoder(r.Body).Decode(&data); err != nil || data["title"] != "Work on #5" ||
				!strings.HasPrefix(data["description"], "Related to #5\n") {
				t.Errorf("unexpected MR: %v %v", data, err)
			}
			mr.Store(fmt.Sprintf(`{"iid":23,"source_project_id":7,"target_project_id":7,"source_branch":%q,"target_branch":"main","sha":%q,"description":%q,"state":"opened"}`,
				data["source_branch"], head.Load(), data["description"]))
			if mode == "delayed SHA" || mode == "missing SHA" {
				fmt.Fprint(w, strings.Replace(mr.Load().(string), head.Load().(string), "", 1))
				return
			}
			fmt.Fprint(w, mr.Load())
		case "/api/v4/projects/7/merge_requests/23":
			if mode == "missing SHA" {
				fmt.Fprint(w, strings.Replace(mr.Load().(string), head.Load().(string), "", 1))
				return
			}
			if mode == "retargeted" {
				fmt.Fprint(w, strings.Replace(mr.Load().(string), `"main"`, `"release"`, 1))
				return
			}
			fmt.Fprint(w, mr.Load())
		case "/api/v4/projects/7/merge_requests/23/merge":
			var data struct {
				AutoMerge bool `json:"auto_merge"`
				SHA       string
			}
			if err := json.NewDecoder(r.Body).Decode(&data); err != nil || r.Method != http.MethodPut || !data.AutoMerge || data.SHA != head.Load() {
				t.Errorf("wrong auto-merge request: %s %+v %v", r.Method, data, err)
			}
			if requests.Add(1) == 1 && mode == "preparing" {
				w.WriteHeader(http.StatusMethodNotAllowed) // GitLab is still preparing the MR.
				return
			}
			response := strings.Replace(mr.Load().(string), "{", `{"merge_when_pipeline_succeeds":true,`, 1)
			switch mode {
			case "wrong base":
				response = strings.Replace(response, `"main"`, `"release"`, 1)
			case "wrong head":
				response = strings.Replace(response, head.Load().(string), strings.Repeat("3", 40), 1)
			case "wrong MR":
				response = strings.Replace(response, `"iid":23`, `"iid":24`, 1)
			case "wrong project":
				response = strings.Replace(response, `"target_project_id":7`, `"target_project_id":8`, 1)
			case "rejected":
				w.WriteHeader(http.StatusForbidden)
				return
			case "lost activation", "unconfirmed":
				if mode == "lost activation" {
					mr.Store(response)
				}
				w.WriteHeader(http.StatusBadGateway)
				return
			case "inactive":
				response = mr.Load().(string)
			case "merged":
				response = strings.Replace(mr.Load().(string), `"opened"`, `"merged"`, 1)
			}
			fmt.Fprint(w, response)
		default:
			t.Errorf("unexpected GitLab request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	})
	s, err := NewService(fixture.cfg, fixture.store, fixture.logger)
	if err != nil {
		t.Fatal(err)
	}
	s.remoteURL = fixture.remoteURL
	if r := post(s.routes(), "/tasks/run", "key", `{"project_id":7,"issue":5,"run_id":91,"auto_merge":true}`); r.Code != 202 {
		t.Fatalf("run: %d %s", r.Code, r.Body)
	}
	setAgentScript(t, s, "echo updated > README")
	execution := executeNext(t, s, "publishing")
	head.Store(execution.CandidateSha)
	ctx := t.Context()
	now := time.Now().Unix()
	for tick := range maxPublicationAttempts * 2 {
		if err := s.publishPending(ctx, now+int64(tick)*600); err != nil {
			t.Fatal(err)
		}
	}
	result, err := s.store.GetExecutionByID(ctx, execution.ID)
	want, calls := "failed", int32(1)
	switch mode {
	case "preparing":
		want, calls = "succeeded", 2
	case "retargeted", "missing SHA":
		calls = 0
	case "merged", "lost activation", "delayed SHA":
		want = "succeeded"
	}
	if err != nil || result.Status != want || result.PullNumber.Int64 != 23 || requests.Load() != calls || creates.Load() != 1 {
		t.Fatalf("auto-merge: status %s MR %v creates %d requests %d (%v)", result.Status, result.PullNumber, creates.Load(), requests.Load(), err)
	}
}
