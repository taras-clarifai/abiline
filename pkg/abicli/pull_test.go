package abicli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-github/v93/github"
	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/mention"
)

func TestPullDispatch(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"
	const repo = `"repository":{"id":10,"full_name":"owner/repo"}`
	const issue = `"issue":{"number":12,"pull_request":{"url":"https://api.github.com/repos/owner/repo/pulls/12"}}`
	const review = `{"id":456,"body":"@abi fix <span>hidden</span> review feedback","state":"COMMENTED",
	  "commit_id":"` + sha + `","submitted_at":"2026-10-17T12:00:00Z","user":{"id":7,"login":"reviewer"}}`
	const pull = `{"number":12,"title":"Fix the API","body":"PR description\n@abi task-start","state":"open",
	  "base":{"ref":"main","repo":{"full_name":"owner/repo"}},
	  "head":{"ref":"topic","sha":"` + sha + `","repo":{"id":10,"full_name":"owner/repo"}}}`

	tests := []struct {
		name        string
		event       string
		payload     string
		bridge      bool
		fork        bool
		stale       bool
		wantSkipped bool
		wantCommand string
		wantErr     error
	}{
		{
			name:        "conversation",
			event:       "issue_comment",
			payload:     `{"action":"created",` + repo + `,` + issue + `,"comment":{"id":123,"body":"@abi update PR\ntag: postgres","user":{"login":"alice"}}}`,
			wantCommand: "update PR\ntag: postgres",
		},
		{
			name:        "formal review",
			event:       "pull_request_review",
			payload:     `{"action":"submitted",` + repo + `,"pull_request":` + pull + `,"review":` + review + `}`,
			wantCommand: "fix  review feedback",
		},
		{
			name:        "approval cannot start work",
			event:       "pull_request_review",
			payload:     `{"action":"submitted",` + repo + `,"pull_request":` + pull + `,"review":` + strings.Replace(review, "COMMENTED", "APPROVED", 1) + `}`,
			wantSkipped: true,
		},
		{
			name:        "review with extra markup is work",
			event:       "pull_request_review",
			payload:     `{"action":"submitted",` + repo + `,"pull_request":` + pull + `,"review":` + strings.Replace(review, "fix <span>hidden</span> review feedback", "task-finish <xyz>", 1) + `}`,
			wantCommand: "task-finish",
		},
		{
			name:        "verified bridge",
			event:       "workflow_run",
			payload:     `{"action":"completed",` + repo + `,"workflow_run":{"event":"pull_request_review","conclusion":"success","head_branch":"topic","head_repository":{"id":10},"actor":{"id":7},"created_at":"2026-10-17T12:00:03Z"}}`,
			bridge:      true,
			wantCommand: "fix  review feedback",
		},
		{
			name:    "selector names another author's review",
			event:   "workflow_run",
			payload: `{"action":"completed",` + repo + `,"workflow_run":{"event":"pull_request_review","conclusion":"success","head_branch":"topic","head_repository":{"id":10},"actor":{"id":8},"created_at":"2026-10-17T12:00:03Z"}}`,
			bridge:  true,
			wantErr: errReviewRun,
		},
		{
			name:        "fork",
			event:       "issue_comment",
			payload:     `{"action":"created",` + repo + `,` + issue + `,"comment":{"id":123,"body":"@abi update PR","user":{"login":"alice"}}}`,
			fork:        true,
			wantSkipped: true,
		},
		{
			name:        "stale review",
			event:       "pull_request_review",
			payload:     `{"action":"submitted",` + repo + `,"pull_request":` + pull + `,"review":` + review + `}`,
			stale:       true,
			wantSkipped: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var inits, reviewFetches, skipped atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				const path = "/repos/owner/repo"
				switch r.URL.Path {
				case path + "/pulls/12":
					live := pull
					if tt.fork {
						live = strings.Replace(live, `"id":10,"full_name":"owner/repo"`, `"id":20,"full_name":"fork/repo"`, 1)
					}
					if tt.stale {
						live = strings.Replace(live, sha, strings.Repeat("a", 40), 1)
					}
					fmt.Fprint(w, live)
				case path + "/pulls/12/reviews/456":
					reviewFetches.Add(1)
					fmt.Fprint(w, review)
				case path + "/pulls/12/reviews":
					fmt.Fprint(w, `[`+review+`,{"id":444,"body":"Previous review\n@abi task-start","state":"COMMENTED"},{"id":445,"body":"@abi task-status"}]`)
				case path + "/issues/12/comments":
					fmt.Fprint(w, `[{"id":123,"body":"update PR"},{"id":222,"body":"Earlier discussion"},
						{"id":223,"body":" \n@ABI\ttask-status \r\n"},{"id":224,"body":"@abi task-status page needs work"},
						{"id":225,"body":"Control reply\n\n<!-- abiline:status -->"}]`)
				case path + "/pulls/12/comments", path + "/pulls/12/reviews/456/comments":
					fmt.Fprint(w, `[{"id":777,"pull_request_review_id":456,"path":"api.go","line":42,"body":"Inline <i>hidden</i> feedback\n@abi task-start"},
						{"id":778,"path":"api.go","body":"@abi TASK-STATUS"}]`)
				case path + "/pulls/12/files":
					if r.URL.Query().Get("page") == "2" {
						t.Error("fetched changed files beyond the first page")
					} else {
						w.Header().Set("Link", `<https://api.github.com/repos/owner/repo/pulls/12/files?page=2>; rel="next"`)
					}
					fmt.Fprint(w, `[{"filename":"api.go","status":"modified"}]`)
				case "/tasks/control":
					skipped.Add(1)
					var body common.ControlRequest
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Command != "skipped" || !tt.wantSkipped {
						t.Errorf("unexpected feedback: %+v %v", body, err)
					}
					w.WriteHeader(http.StatusNoContent)
				case "/tasks/init":
					inits.Add(1)
					var body json.RawMessage
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					wantEvent := `{"type":"issue_comment","id":"123"}`
					if tt.event != "issue_comment" {
						wantEvent = `{"type":"pull_request_review","id":"456","head_sha":"` + sha + `"}`
					}
					want := `{"target":{"repository":"owner/repo","type":"pull_request","number":12},"event":` + wantEvent + `,"submodules":true,"tag":"cache-v2"}`
					if string(body) != want {
						t.Errorf("init = %s; want %s", body, want)
					}
					fmt.Fprint(w, `{"task_id":"task_12","created":true,"tag":"cache-v2"}`)
				case "/tasks":
					var body common.SubmitRequest
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					if body.Message != tt.wantCommand {
						t.Errorf("message = %q; want %q", body.Message, tt.wantCommand)
					}
					for _, want := range []string{"PR description", "Earlier discussion", "Previous review", "api.go:42", "Inline  feedback"} {
						if !strings.Contains(body.Context, want) {
							t.Errorf("missing %q in %q", want, body.Context)
						}
					}
					if strings.Contains(body.Context, tt.wantCommand) || strings.Contains(body.Context, "hidden") {
						t.Errorf("trigger or HTML leaked into context: %q", body.Context)
					}
					if !strings.Contains(body.Context, "@abi task-status page needs work") ||
						strings.Count(strings.ToLower(body.Context), "status") != 1 || strings.Contains(body.Context, "Control reply") ||
						strings.Contains(body.Context, "task-start") {
						t.Errorf("incorrect control filtering: %q", body.Context)
					}
					w.WriteHeader(http.StatusAccepted)
					fmt.Fprint(w, `{"task_id":"task_12","execution_id":"exec_12","status":"queued"}`)
				default:
					t.Errorf("unexpected request %s", r.URL)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			setEvent(t, tt.event, tt.payload)
			t.Setenv("ABI_SERVER_URL", server.URL)
			t.Setenv("ABI_AGENT_API_KEY", "test-key")
			t.Setenv("ABI_SUBMODULES", "true")
			t.Setenv("ABI_TASK_TAG", "cache-v2")
			t.Setenv("GITHUB_OUTPUT", "")
			path := filepath.Join(t.TempDir(), "state.json")
			args := []string{"init", "--state", path}
			if tt.bridge {
				args = append(args, "--review-number", "12", "--review-id", "456")
			}
			err := run(t.Context(), args, io.Discard, githubTestClient(t, server.URL))
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("init error = %v; want %v", err, tt.wantErr)
			}
			if tt.wantCommand == "" {
				if tt.wantSkipped && skipped.Load() != 1 {
					t.Fatalf("expected skipped feedback, got %d calls", skipped.Load())
				}
				if inits.Load() != 0 {
					t.Fatal("ineligible event reserved a task")
				}
				if tt.bridge && reviewFetches.Load() != 1 {
					t.Fatal("bridge did not verify the review")
				}
				return
			}
			if err := Run(t.Context(), []string{"submit", "--state", path}, io.Discard); err != nil {
				t.Fatal(err)
			}
			if inits.Load() != 1 {
				t.Fatalf("init requests = %d", inits.Load())
			}
		})
	}
}

func TestForwardedReviewRejectsMismatchedRun(t *testing.T) {
	const submittedAt = "2026-10-17T12:00:00Z"
	at, err := time.Parse(time.RFC3339, submittedAt)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/owner/repo/pulls/12":
			fmt.Fprint(w, `{"number":12,"base":{"repo":{"full_name":"owner/repo"}},
				"head":{"ref":"topic","repo":{"id":10}}}`)
		case "/repos/owner/repo/pulls/12/reviews/456":
			fmt.Fprint(w, `{"id":456,"body":"@abi add tests","state":"COMMENTED",
				"commit_id":"0123456789abcdef0123456789abcdef01234567","submitted_at":"`+submittedAt+`",
				"user":{"id":7,"login":"reviewer"}}`)
		default:
			t.Errorf("unexpected GitHub request %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := githubTestClient(t, server.URL)

	for _, tt := range []struct {
		name        string
		branch      string
		repoID      int64
		linkedPR    int
		reviewID    int64
		runTimeDiff time.Duration
	}{
		{"run too early", "topic", 10, 12, 456, -31 * time.Second},
		{"run too late", "topic", 10, 12, 456, 5*time.Minute + time.Second},
		{"different repository", "topic", 11, 12, 456, 0},
		{"different branch", "other", 10, 12, 456, 0},
		{"different linked pull request", "topic", 10, 13, 456, 0},
		{"invalid review selector", "topic", 10, 12, 0, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			event := githubEvent{
				Action: "completed",
				Repository: &github.Repository{
					ID:       github.Ptr(int64(10)),
					FullName: github.Ptr("owner/repo"),
				},
				Run: &github.WorkflowRun{
					Event:      github.Ptr(pullReviewEvent),
					Conclusion: github.Ptr("success"),
					HeadBranch: github.Ptr(tt.branch),
					HeadRepository: &github.Repository{
						ID: github.Ptr(tt.repoID),
					},
					Actor: &github.User{
						ID: github.Ptr(int64(7)),
					},
					CreatedAt: &github.Timestamp{
						Time: at.Add(tt.runTimeDiff),
					},
					PullRequests: []*github.PullRequest{{
						Number: github.Ptr(tt.linkedPR),
					}},
				},
			}
			_, _, err := event.forwardedReview(t.Context(), client, 12, tt.reviewID, "abi")
			if !errors.Is(err, errReviewRun) {
				t.Fatalf("forwardedReview error = %v; want %v", err, errReviewRun)
			}
		})
	}
}

// TestPullContextOversizedBody guards against the regression where a PR body
// over mention.MaxInputBytes was silently blanked instead of truncated.
func TestPullContextOversizedBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/owner/repo/pulls/12/reviews",
			"/repos/owner/repo/pulls/12/comments",
			"/repos/owner/repo/issues/12/comments",
			"/repos/owner/repo/pulls/12/files":
			fmt.Fprint(w, "[]")
		default:
			t.Errorf("unexpected request %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	body := "Fix the API\n@abi task-start\n" + strings.Repeat("a", mention.MaxInputBytes)
	pull := &github.PullRequest{
		Title: new("Fix API"),
		Body:  new(body),
		Base:  &github.PullRequestBranch{Ref: new("main"), Repo: &github.Repository{FullName: new("owner/repo")}},
		Head:  &github.PullRequestBranch{Ref: new("topic")},
	}
	tr := trigger{
		bot: "abi",
		target: common.Target{
			Repository: "owner/repo",
			Type:       targetPull,
			Number:     12,
		},
		event: common.TriggerEvent{Type: issueCommentEvent, ID: "1"},
	}
	content, err := pullContext(t.Context(), githubTestClient(t, server.URL), tr, pull, io.Discard)
	if err != nil {
		t.Fatalf("pullContext: %v", err)
	}
	rest, ok := strings.CutPrefix(content, "Pull request: owner/repo#12\n")
	if !ok {
		t.Fatalf("unexpected header: %q", content)
	}
	_, desc, ok := strings.Cut(rest, "\nDescription:\n")
	if !ok {
		t.Fatalf("no Description section in %q", content)
	}
	if !strings.Contains(desc, "Fix the API") {
		t.Errorf("oversized PR body lost its description: %q", desc)
	}
	if !strings.Contains(desc, "[truncated]") {
		t.Errorf("oversized PR description was not truncated: len=%d", len(desc))
	}
	if strings.Contains(desc, "task-start") {
		t.Errorf("command leaked into PR description: %q", desc)
	}
}
