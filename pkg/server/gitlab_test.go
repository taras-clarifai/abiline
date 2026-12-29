package server

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
	"gitlab.com/intmaker/abiline/pkg/mention"
)

func gitLabTestConfig(t *testing.T, handler http.HandlerFunc) *GitLabConfig {
	t.Helper()
	api := httptest.NewServer(handler)
	t.Cleanup(api.Close)
	cfg := &GitLabConfig{
		AllowedUsers:  []string{"alice"},
		AllowedGroups: []string{"team"},
	}
	if err := cfg.validate(); err != nil {
		t.Fatal(err)
	}
	cfg.URL = api.URL
	return cfg
}

func gitLabFixture(t *testing.T, handler http.HandlerFunc) *gitLabHost {
	t.Helper()
	cfg := &Config{
		GitLab:   gitLabTestConfig(t, handler),
		GitToken: "private",
	}
	store, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "tasks.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	if _, err := store.BindGitLabProject(t.Context(), db.BindGitLabProjectParams{
		Path:      "team/sub/code",
		ProjectID: 7,
	}); err != nil {
		t.Fatal(err)
	}
	host, err := newGitLabHost(cfg, store)
	if err != nil {
		t.Fatal(err)
	}
	return host
}

func TestGitLabCommandIdentity(t *testing.T) {
	const issue = `{"id":123,"project_id":7,"iid":5,"title":"Fix it","description":"@abi task-start","state":"opened",`
	const note = `{"id":123,"project_id":7,"noteable_iid":5,"noteable_type":"Issue","body":"@abi fix it",`
	const identity = `"author":{"id":1,"username":"alice"},"created_at":"2026-01-03T00:00:00Z","updated_at":"2026-01-03T00:00:00Z"}`
	target := common.Target{
		Repository: "team/sub/code",
		Type:       targetIssue,
		Number:     5,
	}
	for _, tt := range []struct{ name, from, to string }{
		{"wrong project", `"project_id":7`, `"project_id":8`},
		{"wrong target", `iid":5`, `iid":6`},
		{"confidential", `"id":123`, `"id":123,"confidential":true`},
		{"edited", `"updated_at":"2026`, `"updated_at":"2027`},
		{"missing update time", `"updated_at"`, `"absent"`},
		{"missing creation time", `"created_at"`, `"absent"`},
		{"missing author", `"author"`, `"absent"`},
		{"invalid author", `"id":1,`, `"id":0,`},
		{"bot", `"username":"alice"`, `"username":"alice","bot":true`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			host := gitLabFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v4/projects/7" {
					fmt.Fprint(w, `{"id":7,"path_with_namespace":"team/sub/code","namespace":{"kind":"group"}}`)
					return
				}
				if r.URL.Path == "/api/v4/users/1" {
					t.Error("invalid trigger should not require an author lookup")
					fmt.Fprint(w, `{"id":1,"username":"alice","bot":false}`)
					return
				}
				prefix := issue
				if strings.HasSuffix(r.URL.Path, "/notes/123") {
					prefix = note
				}
				fmt.Fprint(w, strings.Replace(prefix+identity, tt.from, tt.to, 1))
			})
			host.cfg.ControlBot = "abi"
			if i, err := host.issue(t.Context(), target.Repository, target.Number); err == nil {
				s := Service{
					cfg:      host.cfg,
					provider: host,
				}
				if _, _, err := s.issueStart(t.Context(), i, common.TriggerEvent{
					ID: "123",
				}); err == nil {
					t.Error("accepted opening command")
				}
			}
			if _, err := host.comment(t.Context(), target, 123); err == nil {
				t.Error("accepted comment command")
			}
		})
	}
}

func gitLabReviewFixture(t *testing.T, restNote, graphqlResponse string) *gitLabHost {
	t.Helper()
	return gitLabFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v4/projects/7":
			fmt.Fprint(w, `{"id":7,"path_with_namespace":"team/sub/code","namespace":{"kind":"group"}}`)
		case "/api/v4/projects/7/merge_requests/5/notes/5000000001":
			fmt.Fprint(w, restNote)
		case "/api/graphql":
			const wantQuery = `query($id: NoteID!) { note(id: $id) { id body reviewId author { id } lastEditedBy { id } } }`
			var query struct {
				Query     string
				Variables struct{ ID string }
			}
			if graphqlResponse == "" || r.Method != "POST" || json.NewDecoder(r.Body).Decode(&query) != nil ||
				query.Variables.ID != "gid://gitlab/Note/5000000001" || strings.Join(strings.Fields(query.Query), " ") != wantQuery {
				t.Errorf("unexpected GraphQL request: %+v", query)
			}
			fmt.Fprint(w, graphqlResponse)
		default:
			t.Errorf("unexpected request %s", r.URL)
		}
	})
}

func TestGitLabReviewSummary(t *testing.T) {
	const note = `{"id":5000000001,"project_id":7,"noteable_iid":5,"noteable_type":"MergeRequest","type":null,
		"body":"@abi fix feedback","author":{"id":1,"username":"alice"},
		"created_at":"2026-01-03T00:00:00.000Z","updated_at":"2026-01-03T00:00:00.001Z"}`
	const review = `{"data":{"note":{"id":"gid://gitlab/Note/5000000001","body":"@abi fix feedback",
		"author":{"id":"gid://gitlab/User/1"},"reviewId":"gid://gitlab/Review/42","lastEditedBy":null}}}`
	withEditor := func(editor string) string {
		return strings.Replace(review, `"lastEditedBy":null`, `"lastEditedBy":`+editor, 1)
	}
	target := common.Target{
		Repository: "team/sub/code",
		Type:       targetPull,
		Number:     5,
	}
	for _, tt := range []struct {
		name, rest, graphql string
		wantErr             error
	}{
		{"ordinary comment", strings.Replace(note, "00.001Z", "00.000Z", 1), "", nil},
		{"summary", note, review, nil},
		{"disallowed author", strings.Replace(note, "alice", "mallory", 1), "", errNotAllowed},
		{"missing username", strings.Replace(note, "alice", "", 1), "", errNotAllowed},
		{"edited by author", note, withEditor(`{"id":"gid://gitlab/User/1"}`), errConflict},
		{"edited by another user", note, withEditor(`{"id":"gid://gitlab/User/2"}`), errConflict},
		{"missing editor field", note, strings.Replace(review, `"lastEditedBy"`, `"missing"`, 1), errGitLab},
		{"malformed editor", note, withEditor(`false`), errGitLab},
		{"empty editor", note, withEditor(`{}`), errGitLab},
		{"null editor ID", note, withEditor(`{"id":null}`), errGitLab},
		{"wrong editor type", note, withEditor(`{"id":"gid://gitlab/Note/1"}`), errGitLab},
		{"zero editor ID", note, withEditor(`{"id":"gid://gitlab/User/0"}`), errGitLab},
		{"noncanonical editor ID", note, withEditor(`{"id":"gid://gitlab/User/01"}`), errGitLab},
		{"overflowing editor ID", note, withEditor(`{"id":"gid://gitlab/User/9223372036854775808"}`), errGitLab},
		{"missing review", note, strings.Replace(review, `"gid://gitlab/Review/42"`, `null`, 1), errConflict},
		{"invalid review", note, strings.Replace(review, "Review/42", "Note/42", 1), errConflict},
		{"overflowing review ID", note, strings.Replace(review, "Review/42", "Review/9223372036854775808", 1), errConflict},
		{"different note", note, strings.Replace(review, "Note/5000000001", "Note/2", 1), errGitLab},
		{"different author", note, strings.Replace(review, "User/1", "User/2", 1), errGitLab},
		{"different body", note, strings.Replace(review, "fix feedback", "fix feedback ", 1), errConflict},
		{"partial response", note, strings.Replace(review, `{`, `{"errors":[{"message":"private"}],`, 1), errGitLab},
		{"unavailable note", note, `{"data":{"note":null}}`, errGitLab},
		{"malformed response", note, `private`, errGitLab},
		{"inline", strings.Replace(note, `null`, `"DiffNote"`, 1), "", errNotFound},
		{"position", strings.Replace(note, `{`, `{"position":{},`, 1), "", errNotFound},
		{"thread", strings.Replace(note, `null`, `"DiscussionNote"`, 1), "", errNotFound},
		{"internal", strings.Replace(note, `{`, `{"internal":true,`, 1), "", errNotFound},
		{"wrong project", strings.Replace(note, `"project_id":7`, `"project_id":8`, 1), "", errNotFound},
		{"missing creation time", strings.Replace(note, "created_at", "absent", 1), "", errNotFound},
		{"missing update time", strings.Replace(note, "updated_at", "absent", 1), "", errNotFound},
		{"backdated update", strings.Replace(note, "00.000Z", "00.002Z", 1), "", errNotFound},
	} {
		t.Run(tt.name, func(t *testing.T) {
			host := gitLabReviewFixture(t, tt.rest, tt.graphql)
			comment, err := host.comment(t.Context(), target, 5000000001)
			if !errors.Is(err, tt.wantErr) || err != nil && strings.Contains(err.Error(), "private") {
				t.Fatalf("got %v, want %v", err, tt.wantErr)
			}
			if err == nil && (comment.authorID != 1 || comment.body != "@abi fix feedback" || comment.inline) {
				t.Fatalf("unexpected comment: %+v", comment)
			}
		})
	}
}

func TestGitLabBoundedContext(t *testing.T) {
	var calls atomic.Int32
	var oversized atomic.Bool
	host := gitLabFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v4/projects/7" {
			fmt.Fprint(w, `{"id":7,"path_with_namespace":"team/sub/code","namespace":{"kind":"group"}}`)
			return
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		calls.Add(1)
		if page < 12 {
			w.Header().Set("X-Next-Page", strconv.Itoa(page+1))
		}
		if oversized.Load() {
			fmt.Fprintf(w, `[{"notes":[{"id":2,"body":"%s"}]}]`, strings.Repeat("x", 2<<20))
			return
		}
		fmt.Fprint(w, `[{"notes":[{"id":2,"internal":true,"body":"hidden"}]}]`)
	})
	target := common.Target{
		Repository: "team/sub/code",
		Type:       targetIssue,
		Number:     5,
	}
	event := common.TriggerEvent{
		Type: eventIssueComment,
		ID:   "123",
	}
	text, err := host.taskContext(t.Context(), target, event, "title", "body")
	if err != nil || calls.Load() > 4 || !strings.Contains(text, "title") || strings.Contains(text, "hidden") {
		t.Fatalf("context after %d pages: %q, %v", calls.Load(), text, err)
	}
	oversized.Store(true)
	calls.Store(0)
	text, err = host.taskContext(t.Context(), target, event, "title", "body")
	if err != nil || calls.Load() != 1 || !strings.Contains(text, "title") || strings.Contains(text, "xxx") {
		t.Fatalf("oversized discussion: %q, %v", text, err)
	}
}

func TestGitLabDiscussionSkipsOverBudgetNotes(t *testing.T) {
	host := gitLabFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v4/projects/7":
			fmt.Fprint(w, `{"id":7,"path_with_namespace":"team/sub/code","namespace":{"kind":"group"}}`)
		case "/api/v4/projects/7/issues/5/discussions":
			fmt.Fprint(w, `[{"notes":[`)
			// Generated reports alone would exhaust the raw Markdown budget.
			marker := "\n\n<!-- abiline:execution:exec_one -->"
			report := strings.Repeat("x", 8192-len(marker)) + marker
			for id := 1; id <= 16; id++ {
				fmt.Fprintf(w, `{"id":%d,"body":%q,"author":{"id":1,"username":"alice"}},`, id, report)
			}
			fmt.Fprintf(w, `
				{"id":17,"body":%q,"author":{"id":3,"username":"oversized"}},
				{"id":18,"body":"<!-- private --> useful note","author":{"id":4,"username":"contributor"}}
			]}]`, strings.Repeat("x", mention.MaxInputBytes+1))
		default:
			t.Errorf("unexpected request %s", r.URL)
			http.NotFound(w, r)
		}
	})
	target := common.Target{
		Repository: "team/sub/code",
		Type:       targetIssue,
		Number:     5,
	}
	event := common.TriggerEvent{
		Type: eventIssueComment,
		ID:   "123",
	}
	text, err := host.taskContext(t.Context(), target, event, "title", "body")
	if err != nil || strings.Contains(text, "oversized") ||
		strings.Contains(text, "private") || !strings.Contains(text, "contributor: useful note") {
		t.Fatalf("unexpected discussion context: %.200s, %v", text, err)
	}
}

// TestGitLabTaskContextOversizedBody guards against the regression where an
// issue/MR body over mention.MaxInputBytes was silently blanked in the task
// context header instead of being truncated.
func TestGitLabTaskContextOversizedBody(t *testing.T) {
	host := gitLabFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v4/projects/7":
			fmt.Fprint(w, `{"id":7,"path_with_namespace":"team/sub/code","namespace":{"kind":"group"}}`)
		case "/api/v4/projects/7/issues/5/discussions":
			fmt.Fprint(w, `[]`)
		default:
			t.Errorf("unexpected request %s", r.URL)
			http.NotFound(w, r)
		}
	})
	target := common.Target{
		Repository: "team/sub/code",
		Type:       targetIssue,
		Number:     5,
	}
	event := common.TriggerEvent{
		Type: eventIssueComment,
		ID:   "123",
	}
	body := "Fix the API\n<!-- hidden -->\n" + strings.Repeat("c", mention.MaxInputBytes)
	text, err := host.taskContext(t.Context(), target, event, "title", body)
	if err != nil {
		t.Fatalf("taskContext: %v", err)
	}
	if !strings.Contains(text, "Fix the API") {
		t.Errorf("oversized body lost its description: %q", text)
	}
	if !strings.Contains(text, "[truncated]") {
		t.Errorf("oversized body was not truncated: %q", text)
	}
	if strings.Contains(text, "hidden") {
		t.Errorf("HTML leaked into context: %q", text)
	}
}

func TestGitLabBranchPermissions(t *testing.T) {
	const repo = "team/sub/code"
	sha := strings.Repeat("b", 40)
	host := gitLabFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.EscapedPath() {
		case "/api/v4/projects/7":
			fmt.Fprint(w, `{"id":7,"path_with_namespace":"team/sub/code","namespace":{"kind":"group"},"default_branch":"main","permissions":{"project_access":{"access_level":30}}}`)
		case "/api/v4/projects/7/merge_requests/45":
			fmt.Fprint(w, `{"iid":45,"source_project_id":23,"target_project_id":7,"state":"opened"}`)
		case "/api/v4/projects/7/repository/branches/topic%2Ffix":
			fmt.Fprintf(w, `{"name":"topic/fix","can_push":true,"commit":{"id":%q}}`, sha)
		case "/api/v4/projects/7/repository/branches/release":
			fmt.Fprintf(w, `{"name":"release","protected":true,"can_push":true,"commit":{"id":%q}}`, sha)
		case "/api/v4/projects/7/repository/branches/locked":
			fmt.Fprintf(w, `{"name":"locked","can_push":false,"commit":{"id":%q}}`, sha)
		default:
			t.Errorf("unexpected request %s", r.URL)
			http.NotFound(w, r)
		}
	})
	for _, tt := range []struct {
		ref, head string
		want      error
	}{
		{"main", sha, errDefaultBranch},
		{"release", sha, errProtectedBranch},
		{"locked", sha, errNoPushAccess},
		{"topic/fix", sha, nil},
		{"topic/fix", strings.Repeat("c", 40), errBranchMoved},
	} {
		if err := host.verifyWritableHead(t.Context(), repo, tt.ref, tt.head); !errors.Is(err, tt.want) {
			t.Fatalf("%s: %v", tt.ref, err)
		}
	}
	if _, err := host.getPull(t.Context(), repo, 45); !errors.Is(err, errConflict) {
		t.Fatalf("fork MR: %v", err)
	}
}

func TestGitLabResultRecovery(t *testing.T) {
	const marker = "<!-- abiline:execution:exec_one -->"
	var writes atomic.Int32
	host := gitLabFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v4/projects/7":
			fmt.Fprint(w, `{"id":7,"path_with_namespace":"team/sub/code","namespace":{"kind":"group"}}`)
		case "/api/v4/user":
			fmt.Fprint(w, `{"id":99}`)
		case "/api/v4/projects/7/issues/5/notes":
			if r.Method == "POST" {
				writes.Add(1)
				var note struct{ Body string }
				if err := json.NewDecoder(r.Body).Decode(&note); err != nil || strings.Contains(note.Body, "/close") || strings.Contains(note.Body, "/assign") {
					t.Errorf("quick action in generated note: %v", err)
				}
				w.WriteHeader(503)
				return
			}
			if r.URL.Query().Get("page") == "1" {
				w.Header().Set("X-Next-Page", "2")
				fmt.Fprintf(w, `[{"id":9,"author":{"id":99},"body":%q},{"id":8,"author":{"id":1},"body":%q}]`,
					"@abi explain this marker: "+marker, marker)
			} else {
				fmt.Fprintf(w, `[{"id":7,"author":{"id":99},"body":%q}]`, marker)
			}
		default:
			t.Errorf("unexpected request %s", r.URL)
		}
	})
	target := common.Target{
		Repository: "team/sub/code",
		Type:       targetIssue,
		Number:     5,
	}
	if _, err := host.postComment(t.Context(), target, "report\r/close\n  /assign me\n"+marker); !errors.Is(err, errGitLab) || !host.retryable(err) || host.retryable(gitLabStatus(403)) {
		t.Fatalf("retry classification: %v", err)
	}
	if writes.Load() != 1 {
		t.Fatal("retried a write before checking for an existing result")
	}
	comment, err := host.findResultComment(t.Context(), target, marker, sql.NullInt64{})
	if err != nil || comment.id != 7 || comment.body != marker {
		t.Fatalf("recovered %+v, %v", comment, err)
	}
}

func TestGitLabClientBoundaries(t *testing.T) {
	var calls atomic.Int32
	cfg := gitLabTestConfig(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Path {
		case "/gitlab/api/v4/projects/7":
			http.Redirect(w, r, "/redirect", http.StatusFound)
		case "/gitlab/api/v4/projects/8":
			http.Error(w, "private response", http.StatusForbidden)
		case "/gitlab/api/v4/projects/9":
			fmt.Fprint(w, "null")
		default:
			t.Errorf("unexpected request %s", r.URL)
		}
	})
	cfg.URL += "/gitlab"
	host, err := newGitLabHost(&Config{
		GitLab:   cfg,
		GitToken: "private",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{7, 8, 9} {
		_, err := host.fetchProject(t.Context(), id, "")
		if err == nil || strings.Contains(err.Error(), "private") || id == 8 && host.retryable(err) {
			t.Fatalf("project %d: unexpected error %v", id, err)
		}
	}
	if calls.Load() != 3 {
		t.Fatalf("unexpected redirects or retries: %d calls", calls.Load())
	}
}

func TestGitLabIncompleteLookup(t *testing.T) {
	host := gitLabFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v4/projects/7":
			fmt.Fprint(w, `{"id":7,"path_with_namespace":"team/sub/code","namespace":{"kind":"group"},"default_branch":"main","permissions":{"group_access":{"access_level":30}}}`)
		case "/api/v4/projects/7/merge_requests":
			if r.URL.Query().Get("source_branch") != "fix/topic" {
				t.Error("missing source branch filter")
			}
			w.Header().Set("Link", `<https://other.invalid/page/2>; rel="next"`)
			fmt.Fprint(w, `[]`)
		default:
			t.Errorf("unexpected request %s", r.URL)
		}
	})
	_, err := host.findPull(t.Context(), db.Task{
		SourceRepository: "team/sub/code",
		Branch:           "fix/topic",
	})
	if !errors.Is(err, errGitLab) {
		t.Fatalf("incomplete draft lookup: %v", err)
	}
}

func TestGitLabFeedbackWithoutBody(t *testing.T) {
	host := gitLabFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v4/projects/7":
			fmt.Fprint(w, `{"id":7,"path_with_namespace":"team/sub/code","namespace":{"kind":"group"}}`)
		case "POST /api/v4/projects/7/issues/5/award_emoji", "PUT /api/v4/projects/7/issues/5":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
	})
	target := common.Target{
		Repository: "team/sub/code",
		Type:       targetIssue,
		Number:     5,
	}
	event := common.TriggerEvent{
		Type: common.EventIssueOpened,
		ID:   "123",
	}
	if err := host.react(t.Context(), target, event, ""); err != nil {
		t.Error(err)
	}
	if err := host.applyLabel(t.Context(), target, "abi: in progress"); err != nil {
		t.Error(err)
	}
}

func TestGitLabConfig(t *testing.T) {
	t.Setenv("STATE_DIRECTORY", filepath.Join(t.TempDir(), "state"))
	t.Setenv("ABI_AGENT_API_KEY", "key")
	t.Setenv("GITHUB_PAT", "")
	t.Setenv("GITLAB_TOKEN", "test-token")
	t.Setenv("TASK_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	const config = `agent: {opencode_command: [/bin/false]}
gitlab:
  allowed_usernames: [user.name]
  url: https://git.example.test:8443/gitlab
  allowed_groups: [Group/sub, other]
task_tags:
  db: {repositories: [group/sub/project], cleanup: [/bin/true]}`
	configs, err := LoadConfigs(strings.NewReader(config))
	if err != nil {
		t.Fatal(err)
	}
	cfg := configs[0]
	if cfg.DatabasePath == filepath.Join(os.Getenv("STATE_DIRECTORY"), "abiline.sqlite") || common.ValidateEnvironmentName("GITLAB_TOKEN") {
		t.Fatal("GitLab shares GitHub state or exposes the provider token")
	}
	if cfg.authorize("User.Name") != nil || !errors.Is(cfg.authorize("bob"), errNotAllowed) {
		t.Fatal("GitLab allowlist was not enforced")
	}
	for _, repo := range []string{"group/sub/project", "GROUP/SUB/nested/project", "other/repo"} {
		if !cfg.validRepository(repo) {
			t.Errorf("rejected allowed repository %s", repo)
		}
	}
	for _, repo := range []string{"group/sub", "group/submarine/repo", "group/repo", "other/", "other//repo", "other/../repo", "other/%2Frepo"} {
		if cfg.validRepository(repo) {
			t.Errorf("allowed repository %s", repo)
		}
	}
	for _, invalid := range []string{
		"github: {allowed_usernames: [user.name]}\n" + config,
		strings.Replace(config, "https:", "http:", 1),
		strings.Replace(config, "[Group/sub, other]", "[]", 1),
		strings.Replace(config, "other", "group/..", 1),
		strings.Replace(config, "other", "group/*", 1),
		strings.Replace(config, "other", "group/", 1),
		strings.Replace(config, "Group/sub", "different", 1),
		strings.Replace(config, "allowed_groups: [Group/sub, other]", "projects: {7: group/sub/project}", 1),
		strings.Replace(config, "[user.name]", "[]", 1),
	} {
		if _, err := LoadConfigs(strings.NewReader(invalid)); err == nil {
			t.Errorf("accepted invalid configuration: %s", invalid)
		}
	}
}

func TestBothProviders(t *testing.T) {
	t.Setenv("STATE_DIRECTORY", filepath.Join(t.TempDir(), "state"))
	t.Setenv("ABI_AGENT_API_KEY", "key")
	t.Setenv("GITHUB_PAT", "github-token")
	t.Setenv("GITLAB_TOKEN", "gitlab-token")
	t.Setenv("TASK_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	const config = `agent: {opencode_command: [/bin/false]}
github: {allowed_usernames: [alice]}
gitlab: {allowed_usernames: [bob.smith], allowed_groups: [team]}
task_tags:
  db: {repositories: [github:team/app, gitlab:team/sub/code], cleanup: [/bin/true]}`
	providers, err := LoadConfigs(strings.NewReader(config))
	if err != nil {
		t.Fatal(err)
	}
	if len(providers) != 2 {
		t.Fatal("expected both providers")
	}
	gh, gl := providers[0], providers[1]
	if gh.GitToken != "github-token" || gl.GitToken != "gitlab-token" || gh.DatabasePath == gl.DatabasePath ||
		gh.gitBase() != "https://github.com" || gl.gitBase() != "https://gitlab.com" {
		t.Fatal("provider credentials, remotes or databases are not isolated")
	}
	if gh.authorize("alice") != nil || gl.authorize("bob.smith") != nil ||
		!errors.Is(gh.authorize("bob.smith"), errNotAllowed) || !errors.Is(gl.authorize("alice"), errNotAllowed) {
		t.Fatal("provider allowlists are not isolated")
	}
	if _, err := gh.taskTag("db", "team/app"); err != nil {
		t.Fatal(err)
	}
	if _, err := gl.taskTag("db", "team/app"); !errors.Is(err, errTagNotAllowed) {
		t.Fatal("GitHub tag access leaked to GitLab")
	}
	if _, err := gl.taskTag("db", "team/sub/code"); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{
		strings.Replace(config, "alice", "bad.name", 1),
		strings.Replace(config, "gitlab:team/sub/code", "gitlab:other/code", 1),
		strings.Replace(config, "github:team/app", "team/app", 1),
	} {
		if _, err := LoadConfigs(strings.NewReader(invalid)); err == nil {
			t.Errorf("accepted invalid configuration: %s", invalid)
		}
	}
	for _, name := range []string{"GITHUB_PAT", "GITLAB_TOKEN"} {
		t.Run(name, func(t *testing.T) {
			for _, value := range []string{"", "key", os.Getenv("TASK_ENCRYPTION_KEY")} {
				t.Setenv(name, value)
				if _, err := LoadConfigs(strings.NewReader(config)); err == nil {
					t.Errorf("accepted missing or shared %s", name)
				}
			}
		})
	}
	t.Setenv("GITLAB_TOKEN", os.Getenv("GITHUB_PAT"))
	if _, err := LoadConfigs(strings.NewReader(config)); !errors.Is(err, errProviderTokens) {
		t.Fatalf("shared provider token: %v", err)
	}
}
