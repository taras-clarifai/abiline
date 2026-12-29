//go:build integration

package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gitlab.com/intmaker/abiline/pkg/common"
)

func TestIntegrationGitLabBotProfile(t *testing.T) {
	fixture := workerFixture(t)
	var lookups, writes atomic.Int32
	fixture.cfg.GitLab = gitLabTestConfig(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writes.Add(1)
			fmt.Fprint(w, `{"id":777}`)
			return
		}
		const author = `"author":{"id":80,"username":"alice"},"created_at":"2026-01-03T00:00:00Z","updated_at":"2026-01-03T00:00:00Z"`
		switch r.URL.Path {
		case "/api/v4/projects/7":
			fmt.Fprint(w, `{"id":7,"path_with_namespace":"team/code","namespace":{"kind":"group"}}`)
		case "/api/v4/projects/7/issues/5":
			fmt.Fprint(w, `{"id":123,"project_id":7,"iid":5,"state":"opened","title":"Fix it","description":"@abi task-start",`+author+`}`)
		case "/api/v4/projects/7/issues/5/notes/42":
			fmt.Fprint(w, `{"id":42,"project_id":7,"noteable_iid":5,"noteable_type":"Issue","body":"@abi task-status",`+author+`}`)
		case "/api/v4/users/80":
			switch lookups.Add(1) {
			case 1:
				w.WriteHeader(http.StatusServiceUnavailable)
			case 2:
				fmt.Fprint(w, `{"id":80,"username":"alice"}`)
			case 3:
				fmt.Fprint(w, `{"id":81,"username":"alice","bot":false}`)
			case 4:
				fmt.Fprint(w, `{"id":80,"username":"bob","bot":false}`)
			default:
				fmt.Fprint(w, `{"id":80,"username":"Alice","bot":true}`)
			}
		default:
			t.Errorf("unexpected GitLab request: %s", r.URL)
		}
	})
	s, err := NewService(fixture.cfg, fixture.store, fixture.logger)
	if err != nil {
		t.Fatal(err)
	}
	handler := s.routes()
	const note = `{"project_id":7,"target":"issue","number":5,"event":"issue_comment","id":42}`
	const open = `{"project_id":7,"target":"issue","number":5,"event":"issue_opened","id":123}`
	for range 4 {
		if got := post(handler, "/events", "key", note); got.Code != 502 {
			t.Fatalf("invalid profile: %d %s", got.Code, got.Body)
		}
	}
	for _, body := range []string{note, open, strings.Replace(note, "{", `{"skip_reason":"dispatch_failed",`, 1)} {
		if got := post(handler, "/events", "key", body); got.Code != 204 {
			t.Fatalf("bot event: %d %s", got.Code, got.Body)
		}
	}
	if lookups.Load() != 5 || writes.Load() != 0 {
		t.Fatalf("profile lookups=%d, provider writes=%d", lookups.Load(), writes.Load())
	}
}

func TestIntegrationGitLabNoteFeedback(t *testing.T) {
	fixture := workerFixture(t)
	var awards []string
	var reply string
	var closed atomic.Bool
	cfg := fixture.cfg
	cfg.GitLab = gitLabTestConfig(t, func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/api/v4/")
		switch {
		case path == "user", path == "users/1":
			fmt.Fprint(w, `{"id":1,"username":"alice","bot":false}`)
		case path == "projects/7":
			fmt.Fprint(w, `{"id":7,"path_with_namespace":"team/code","namespace":{"kind":"group"},"default_branch":"main","permissions":{"group_access":{"access_level":30}}}`)
		case path == "projects/7/repository/branches/main":
			fmt.Fprintf(w, `{"name":"main","commit":{"id":%q}}`, strings.Repeat("a", 40))
		case path == "projects/7/issues/5/discussions":
			fmt.Fprint(w, `[]`)
		case path == "projects/7/issues/5":
			if closed.Load() {
				fmt.Fprint(w, `{"id":123,"project_id":7,"iid":5,"state":"closed"}`)
				return
			}
			fmt.Fprint(w, `{"id":123,"project_id":7,"iid":5,"state":"opened","author":{"id":1,"username":"alice"},"description":"@abi task-start\nEdited request","lock_version":1,"created_at":"2026-01-03T00:00:00Z","updated_at":"2026-01-03T00:00:00Z"}`)
		case path == "projects/7/issues/5/notes" && r.Method == "POST",
			path == "projects/7/issues/5/notes/111" && r.Method == "PUT":
			var note struct{ Body string }
			if err := json.NewDecoder(r.Body).Decode(&note); err != nil {
				t.Error(err)
			}
			reply = note.Body
			fmt.Fprint(w, `{"id":111}`)
		case path == "projects/7/issues/5/notes/96/award_emoji" && r.Method == "GET":
			fmt.Fprint(w, `[{"id":201,"name":"zzz","user":{"id":1}}]`)
		case path == "projects/7/issues/5/notes/96/award_emoji/201" && r.Method == "DELETE":
			w.WriteHeader(http.StatusForbidden)
		case strings.HasSuffix(path, "/award_emoji"):
			var emoji struct{ Name string }
			if err := json.NewDecoder(r.Body).Decode(&emoji); err != nil || r.Method != "POST" {
				t.Errorf("award: %s %v", r.Method, err)
			}
			awards = append(awards, path+":"+emoji.Name)
			if strings.Contains(path, "/94/") {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case strings.HasPrefix(path, "projects/7/issues/5/notes/"):
			id := strings.TrimPrefix(path, "projects/7/issues/5/notes/")
			body := map[string]string{
				"91":  "@abi task-status",
				"92":  "hey @ABI!",
				"93":  "@abi task-stop",
				"94":  "@abi",
				"95":  "thanks",
				"96":  "@abi fix it\nabi-repo: team/code\neffort: high",
				"97":  "@abi fix it",
				"98":  "@abi task-restart\nabi-effort: high",
				"99":  "@abi task-status\n\n<!-- abiline:execution:exec_one -->",
				"111": "@abi task-status",
			}[id]
			fmt.Fprintf(w, `{"id":%s,"noteable_iid":5,"project_id":7,"noteable_type":"Issue","body":%q,"author":{"id":1,"username":"alice"},"created_at":"2026-01-03T00:00:00Z","updated_at":"2026-01-03T00:00:00Z"}`, id, body)
		default:
			t.Errorf("unexpected GitLab request: %s", path)
		}
	})
	s, err := NewService(cfg, fixture.store, fixture.logger)
	if err != nil {
		t.Fatal(err)
	}
	// Restoring updated_at must not authorize the edit or block new comments.
	const open = `{"project_id":7,"target":"issue","number":5,"event":"issue_opened","id":123}`
	if got := post(s.routes(), "/events", "key", open); got.Code != 403 || len(awards) != 0 || reply != "" {
		t.Fatalf("edited issue: %d %s, awards=%v reply=%q", got.Code, got.Body, awards, reply)
	}
	for _, id := range []int{91, 92, 93, 94, 95} {
		awards, reply = nil, ""
		body := fmt.Sprintf(`{"project_id":7,"target":"issue","number":5,"event":"issue_comment","id":%d}`, id)
		if got := post(s.routes(), "/events", "key", body); got.Code != 204 {
			t.Fatalf("note %d: %d %s", id, got.Code, got.Body)
		}
		prefix := fmt.Sprintf("projects/7/issues/5/notes/%d/award_emoji:", id)
		want := prefix + "eyes"
		if id == 95 {
			want = ""
		} else if id != 91 {
			want += "," + prefix + "zzz"
		}
		if strings.Join(awards, ",") != want {
			t.Errorf("note %d awards: got %v, want %s", id, awards, want)
		}
		if id == 94 && (!strings.Contains(reply, ":eyes:") || !strings.Contains(reply, ":zzz:") || !strings.Contains(reply, "note_94")) {
			t.Errorf("missing reaction fallback: %q", reply)
		}
		if (id == 92 || id == 94) && !strings.Contains(reply, "Start a comment") || id == 95 && reply != "" {
			t.Errorf("unexpected feedback for note %d: %q", id, reply)
		}
	}
	const work = `{"project_id":7,"target":"issue","number":5,"event":"issue_comment","id":96}`
	target := common.Target{
		Repository: "team/code",
		Type:       targetIssue,
		Number:     5,
	}
	const event = `{"project_id":7,"target":"issue","number":5,"event":"issue_comment","id":98}`
	if got := post(s.routes(), "/events", "key", event); got.Code != 204 || !strings.Contains(reply, "No restart was queued") {
		t.Fatalf("token owner restart: %d %q", got.Code, reply)
	}
	// A webhook can beat the create response (99), or a stored reply can lose its marker (111).
	awards, reply = nil, ""
	for _, id := range []string{"99", "111"} {
		for _, prefix := range []string{`{`, `{"skip_reason":"dispatch_failed",`} {
			request := strings.Replace(strings.Replace(event, "98", id, 1), "{", prefix, 1)
			if got := post(s.routes(), "/events", "key", request); got.Code != 204 || len(awards) != 0 || reply != "" {
				t.Fatalf("generated note %s: %d awards=%v reply=%q", id, got.Code, awards, reply)
			}
		}
	}
	const failed = `{"project_id":7,"target":"issue","number":5,"event":"issue_comment","id":97,"skip_reason":"dispatch_failed"}`
	if got := post(s.routes(), "/events", "key", failed); got.Code != 204 || !strings.Contains(reply, "abi-cli") {
		t.Fatalf("failed dispatch: %d %q", got.Code, reply)
	}
	closed.Store(true)
	if got := post(s.routes(), "/events", "key", work); got.Code != 409 || !strings.Contains(reply, "issue must be open") {
		t.Fatalf("closed issue: %d %q", got.Code, reply)
	}
	checkGeneratedComment(t, s, target, 111, reply, time.Time{})
	closed.Store(false)
	if got := post(s.routes(), "/events", "key", work); got.Code != 202 ||
		!strings.Contains(reply, "#note_96") || !strings.Contains(reply, "Accepted on retry") || !strings.Contains(reply, "Did you mean `abi-effort:`") {
		t.Fatalf("missing correction without delete permission: %d %q", got.Code, reply)
	}
	checkGeneratedComment(t, s, target, 111, reply, time.Time{})
	reply = ""
	if got := post(s.routes(), "/events", "key", strings.Replace(failed, "97", "96", 1)); got.Code != 204 || reply != "" {
		t.Fatalf("failure report after acceptance: %d %q", got.Code, reply)
	}
}

func TestIntegrationGitLabGroupBoundary(t *testing.T) {
	fixture := workerFixture(t)
	var reactions, replies atomic.Int32
	fixture.cfg.GitLab = gitLabTestConfig(t, func(w http.ResponseWriter, r *http.Request) {
		switch path := strings.TrimPrefix(r.URL.EscapedPath(), "/api/v4/projects/"); path {
		case "/api/v4/users/1":
			fmt.Fprint(w, `{"id":1,"username":"alice","bot":false}`)
		case "1":
			fmt.Fprint(w, `{"id":1,"path_with_namespace":"team-other/project","namespace":{"kind":"group"}}`)
		case "2":
			fmt.Fprint(w, `{"id":2,"path_with_namespace":"team/project","namespace":{"kind":"user"}}`)
		case "3":
			fmt.Fprint(w, `{"id":4,"path_with_namespace":"team/project","namespace":{"kind":"group"}}`)
		case "5":
			fmt.Fprint(w, `{"id":5,"path_with_namespace":"team/sub/tracker","namespace":{"kind":"group"}}`)
		case "5/issues/1", "5/issues/2":
			source := "other/repo"
			issue := strings.TrimPrefix(path, "5/issues/")
			if issue == "2" {
				source = "team/code"
			}
			fmt.Fprintf(w, `{"id":4%s,"project_id":5,"iid":%s,"state":"opened","author":{"id":1,"username":"alice"},"description":"@abi task-start\nFix it\nabi-repo: %s","created_at":"2026-01-03T00:00:00Z","updated_at":"2026-01-03T00:00:00Z"}`, issue, issue, source)
		case "team%2Fcode":
			fmt.Fprint(w, `{"id":6,"path_with_namespace":"team/different","namespace":{"kind":"group"}}`)
		case "5/issues/1/award_emoji", "5/issues/2/award_emoji":
			reactions.Add(1)
			if path == "5/issues/1/award_emoji" {
				w.WriteHeader(http.StatusForbidden)
			} else {
				w.WriteHeader(http.StatusNoContent)
			}
		case "5/issues/1/notes", "5/issues/2/notes":
			var note struct{ Body string }
			want := "abi-repo:"
			if path == "5/issues/2/notes" {
				want = "not found"
			}
			if err := json.NewDecoder(r.Body).Decode(&note); err != nil || !strings.Contains(note.Body, want) ||
				strings.Contains(note.Body, "#note_") {
				t.Errorf("invalid issue feedback: %+v %v", note, err)
			}
			replies.Add(1)
			fmt.Fprint(w, `{"id":71}`)
		default:
			t.Errorf("unexpected GitLab request: %s", r.URL)
			http.NotFound(w, r)
		}
	})
	s, err := NewService(fixture.cfg, fixture.store, fixture.logger)
	if err != nil {
		t.Fatal(err)
	}
	handler := s.routes()
	for _, tt := range []struct{ project, issue, want int }{
		{0, 1, 400}, {1, 1, 403}, {2, 1, 403}, {3, 1, 404}, {5, 1, 400}, {5, 2, 404},
	} {
		body := fmt.Sprintf(`{"project_id":%d,"target":"issue","number":%d,"event":"issue_opened","id":4%d}`, tt.project, tt.issue, tt.issue)
		if got := post(handler, "/events", "key", body); got.Code != tt.want {
			t.Errorf("%s: got %d %s", body, got.Code, got.Body)
		}
	}
	if reactions.Load() != 4 || replies.Load() != 2 {
		t.Fatalf("issue feedback: reactions=%d replies=%d", reactions.Load(), replies.Load())
	}
	for _, id := range []int64{1, 2, 3, 4, 6} {
		if _, err := s.store.GetGitLabProjectPath(t.Context(), id); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("unexpected project binding for %d: %v", id, err)
		}
	}
}

func gitLabFixtureHead(t *testing.T, remote string) string {
	t.Helper()
	head, err := exec.Command("git", "-C", remote, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(head))
}

func TestIntegrationGitLabSourceIdentity(t *testing.T) {
	fixture := workerFixture(t)
	var moved atomic.Bool
	head := gitLabFixtureHead(t, fixture.remoteURL(""))
	cfg := fixture.cfg
	cfg.GitLab = gitLabTestConfig(t, func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimPrefix(r.URL.Path, "/api/v4/projects/") {
		case "/api/v4/users/1":
			fmt.Fprint(w, `{"id":1,"username":"alice","bot":false}`)
		case "7":
			path := "team/sub/code"
			if moved.Load() {
				path = "team/sub/moved"
			}
			fmt.Fprintf(w, `{"id":7,"path_with_namespace":%q,"namespace":{"kind":"group"},"default_branch":"main","permissions":{"project_access":{"access_level":30}}}`, path)
		case "8":
			fmt.Fprint(w, `{"id":8,"path_with_namespace":"team/sub/code","namespace":{"kind":"group"}}`)
		case "7/repository/branches/main":
			fmt.Fprintf(w, `{"name":"main","commit":{"id":%q}}`, head)
		case "7/issues/5":
			fmt.Fprint(w, `{"id":123,"project_id":7,"iid":5,"title":"Fix it","state":"opened","author":{"id":1,"username":"alice"},"description":"@abi task-start","lock_version":0,"created_at":"2026-01-03T00:00:00Z","updated_at":"2026-01-03T00:00:00Z"}`)
		case "7/issues/5/award_emoji":
			fmt.Fprint(w, `{}`)
		default:
			t.Errorf("unexpected request %s", r.URL)
		}
	})
	s, err := NewService(cfg, fixture.store, fixture.logger)
	if err != nil {
		t.Fatal(err)
	}
	s.remoteURL = fixture.remoteURL
	body := `{"project_id":7,"target":"issue","number":5,"event":"issue_opened","id":123}`
	if got := post(s.routes(), "/events", "key", body); got.Code != 202 {
		t.Fatalf("dispatch: %d %s", got.Code, got.Body)
	}
	ctx := t.Context()
	claim, err := s.claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	moved.Store(true)
	if _, _, err := s.prepare(ctx, claim.TaskID); !errors.Is(err, errNotFound) {
		t.Errorf("expected moved project rejection, got %v", err)
	}
	moved.Store(false)
	_, task, err := s.prepare(ctx, claim.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if update, err := s.issueBranchHead(ctx, task); err != nil || update != "" {
		t.Fatalf("unexpected base update: %s %v", update, err)
	}
	moved.Store(true)
	if _, err := s.issueBranchHead(ctx, task); err == nil {
		t.Error("accepted a moved project during sync")
	}
	moved.Store(false)
	fixtureGit(t, s.remoteURL(""), "-c", "user.name=Other", "-c", "user.email=other@localhost", "commit", "--allow-empty", "-m", "different project")
	if _, err := s.issueBranchHead(ctx, task); err == nil {
		t.Error("accepted a Git head unrelated to the configured project")
	}
	reopenFixture(t, fixture)
	restarted, err := NewService(cfg, fixture.store, fixture.logger)
	if err != nil {
		t.Fatal(err)
	}
	replacement := strings.Replace(body, `"project_id":7`, `"project_id":8`, 1)
	if got := post(restarted.routes(), "/events", "key", replacement); got.Code != 409 {
		t.Errorf("replacement after restart: %d %s", got.Code, got.Body)
	}
	moved.Store(true)
	closeEvent := `{"project_id":7,"target":"issue","number":5,"event":"closed"}`
	if got := post(restarted.routes(), "/events", "key", closeEvent); got.Code != 404 {
		t.Errorf("renamed project after restart: %d %s", got.Code, got.Body)
	}
	moved.Store(false)
	cfg.GitLab.AllowedGroups = []string{"other"}
	if got := post(restarted.routes(), "/events", "key", body); got.Code != 403 {
		t.Errorf("replay after group removal: %d %s", got.Code, got.Body)
	}
}

func TestIntegrationGitLabDispatch(t *testing.T) {
	var clearedSleep atomic.Bool
	fixture := workerFixture(t)
	remote := fixture.remoteURL("")
	base := gitLabFixtureHead(t, remote)
	var merged, status, result, labeled atomic.Bool
	var mr, branch, sha, review atomic.Value
	var creates, reactions, calls, profiles atomic.Int32
	cfg := fixture.cfg
	cfg.Agent.Name = "abi"
	cfg.GitToken = "provider-key"
	cfg.GitLab = gitLabTestConfig(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("PRIVATE-TOKEN") != "provider-key" {
			t.Error("missing provider credential")
		}
		path := strings.TrimPrefix(r.URL.Path, "/api/v4/projects/")
		switch {
		case r.URL.Path == "/api/graphql":
			fmt.Fprint(w, review.Load())
		case r.URL.Path == "/api/v4/user":
			fmt.Fprint(w, `{"id":1,"username":"alice"}`)
		case r.URL.Path == "/api/v4/users/1":
			profiles.Add(1)
			fmt.Fprint(w, `{"id":1,"username":"alice","bot":false}`)
		case path == "7":
			fmt.Fprint(w, `{"id":7,"path_with_namespace":"Team/Issues/Tracker","namespace":{"kind":"group"}}`)
		case path == "9":
			fmt.Fprint(w, `{"id":9,"path_with_namespace":"team-other/tracker","namespace":{"kind":"group"}}`)
		case path == "7/issues/5" && r.Method == "GET":
			fmt.Fprint(w, `{"id":123,"project_id":7,"iid":5,"title":"Fix it","state":"opened","author":{"id":1,"username":"alice"},"description":"@abi task-start\nabi-repo: team/sub/code\nabi-effort: hard","created_at":"2026-01-03T00:00:00Z","updated_at":"2026-01-03T00:00:00Z"}`)
		case path == "7/issues/5/notes/50":
			fmt.Fprint(w, `{"id":50,"project_id":7,"noteable_iid":5,"noteable_type":"Issue","author":{"id":1,"username":"alice"},"body":"@abi check the test","created_at":"2026-01-03T00:00:00Z","updated_at":"2026-01-03T00:00:00Z"}`)
		case path == "7/issues/5/notes/51":
			at := time.Now().UTC().Format(time.RFC3339)
			fmt.Fprintf(w, `{"id":51,"project_id":7,"noteable_iid":5,"noteable_type":"Issue","author":{"id":1,"username":"alice"},"body":"@abi task-restart\n\nabi-effort: high","created_at":%q,"updated_at":%q}`, at, at)
		case path == "7/issues/5/notes/52":
			at := time.Now().UTC().Format(time.RFC3339)
			fmt.Fprintf(w, `{"id":52,"project_id":7,"noteable_iid":5,"noteable_type":"Issue","author":{"id":1,"username":"alice"},"body":"@abi task-restart\nabi-repo: team/sub/web","created_at":%q,"updated_at":%q}`, at, at)
		case path == "10" || path == "team/sub/web":
			fmt.Fprint(w, `{"id":10,"path_with_namespace":"team/sub/web","namespace":{"kind":"group"},"default_branch":"main","permissions":{"group_access":{"access_level":30}}}`)
		case path == "8" || r.URL.EscapedPath() == "/api/v4/projects/team%2Fsub%2Fcode":
			fmt.Fprint(w, `{"id":8,"path_with_namespace":"team/sub/code","namespace":{"kind":"group"},"default_branch":"main","permissions":{"group_access":{"access_level":30}}}`)
		case path == "8/repository/branches/main" || path == "10/repository/branches/main":
			fmt.Fprintf(w, `{"name":"main","protected":true,"commit":{"id":%q}}`, base)
		case path == "8/merge_requests" && r.Method == "POST":
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !strings.HasPrefix(body["title"], "Draft: ") ||
				!strings.HasPrefix(body["description"], "Closes team/issues/tracker#5\n") {
				t.Errorf("draft: %v, %v", body, err)
			}
			creates.Add(1)
			head, err := exec.Command("git", "-C", remote, "rev-parse", "refs/heads/"+body["source_branch"]).Output()
			if err != nil {
				t.Error(err)
			}
			sha.Store(strings.TrimSpace(string(head)))
			branch.Store(body["source_branch"])
			mr.Store(fmt.Sprintf(`{"iid":5,"source_project_id":8,"target_project_id":8,"source_branch":%q,"target_branch":"main","sha":%q,"description":%q,"state":"opened"}`, branch.Load(), sha.Load(), body["description"]))
			w.WriteHeader(503) // Draft created but receipt lost.
		case path == "8/merge_requests":
			if mr.Load() == nil {
				fmt.Fprint(w, "[]")
			} else {
				fmt.Fprintf(w, "[%s]", mr.Load())
			}
		case r.Method == "PUT" && (path == "8/merge_requests/5" || path == "7/issues/5"):
			var labels map[string]string
			if json.NewDecoder(r.Body).Decode(&labels) != nil || labels["add_labels"] == "" || labels["remove_labels"] == "" {
				t.Error("expected incremental label update")
			}
			labeled.Store(true)
			fmt.Fprint(w, `{}`)
		case path == "8/merge_requests/5":
			body := mr.Load().(string)
			if merged.Load() {
				body = strings.Replace(body, `"opened"`, `"merged"`, 1)
			}
			fmt.Fprint(w, body)
		case strings.HasPrefix(path, "8/repository/branches/"):
			fmt.Fprintf(w, `{"name":%q,"can_push":true,"commit":{"id":%q}}`, branch.Load(), sha.Load())
		case path == "7/issues/5/notes/777" && r.Method == "PUT":
			var note struct{ Body string }
			if err := json.NewDecoder(r.Body).Decode(&note); err != nil || !strings.Contains(note.Body, "Accepted on retry") {
				t.Errorf("invalid retry correction: %+v %v", note, err)
			}
			fmt.Fprint(w, `{"id":777}`)
		case path == "7/issues/5/notes/50/award_emoji/1234" && r.Method == "DELETE":
			clearedSleep.Store(true)
			w.WriteHeader(http.StatusNoContent)
		case path == "7/issues/5/notes/50/award_emoji" && r.Method == "GET":
			fmt.Fprint(w, `[{"id":23,"name":"zzz","user":{"id":2}},{"id":1234,"name":"zzz","user":{"id":1}}]`)
		case strings.HasSuffix(path, "/award_emoji"):
			var emoji struct{ Name string }
			if err := json.NewDecoder(r.Body).Decode(&emoji); err != nil || r.Method != "POST" {
				t.Errorf("award: %s %v", r.Method, err)
			}
			switch path {
			case "8/merge_requests/5/notes/40/award_emoji", "8/merge_requests/5/notes/41/award_emoji", "8/merge_requests/5/notes/43/award_emoji",
				"7/issues/5/award_emoji", "7/issues/5/notes/51/award_emoji", "7/issues/5/notes/52/award_emoji":
				if emoji.Name != "eyes" {
					t.Errorf("wrong reaction: %s %q", path, emoji.Name)
				}
			case "7/issues/5/notes/50/award_emoji":
			default:
				t.Errorf("unexpected reaction target: %s", path)
			}
			reactions.Add(1)
			fmt.Fprint(w, `{}`)
		case strings.HasSuffix(path, "/notes") && r.Method == "POST":
			var note struct{ Body string }
			if err := json.NewDecoder(r.Body).Decode(&note); err != nil {
				t.Error(err)
			}
			if path == "7/issues/5/notes" && strings.Contains(note.Body, "team/sub/code/-/merge_requests/5") {
				result.Store(true)
			}
			if path == "8/merge_requests/5/notes" && strings.Contains(note.Body, "task_") {
				status.Store(true)
			}
			fmt.Fprint(w, `{"id":777}`)
		case path == "8/merge_requests/5/notes/43":
			fmt.Fprint(w, `{"id":43,"author":{"id":1,"username":"alice"},"noteable_type":"MergeRequest","noteable_iid":5,"project_id":8,
				"body":"@abi fix the review comments","created_at":"2026-01-03T00:00:00Z","updated_at":"2026-01-03T00:00:01Z"}`)
		case path == "8/merge_requests/5/notes/44":
			http.Error(w, "private note lookup failure", http.StatusNotFound)
		case strings.HasPrefix(path, "8/merge_requests/5/notes/"):
			id := strings.TrimPrefix(path, "8/merge_requests/5/notes/")
			author, command := "alice", "@abi fix feedback"
			if id == "41" {
				command = "@abi task-status"
			}
			if id == "42" {
				author = "mallory"
			}
			fmt.Fprintf(w, `{"id":%s,"author":{"id":1,"username":%q},"noteable_type":"MergeRequest","noteable_iid":5,"project_id":8,"body":%q,"created_at":"2026-01-03T00:00:00Z","updated_at":"2026-01-03T00:00:00Z"}`, id, author, command)
		case path == "8/merge_requests/5/discussions":
			fmt.Fprint(w, `[{"notes":[{"id":16,"author":{"id":1,"username":"alice"},"body":"manual suggestion"},
				{"id":17,"author":{"id":1,"username":"alice"},"body":"hidden\n\n<!-- abiline:status -->"},
				{"id":18,"author":{"id":1,"username":"alice"},"body":"hidden\n\n<!-- abiline:execution:exec_one -->"}]},
				{"notes":[{"id":19,"type":"DiffNote","resolvable":true,"author":{"username":"bob"},"position":{"new_path":"pkg/auth.go","new_line":17},"body":"validate input"},{"id":20,"internal":true,"body":"hidden"}]},
				{"notes":[{"id":21,"resolved":true,"body":"hidden"},{"id":22,"body":"hidden"}]},
				{"notes":[{"id":40,"body":"hidden"}]},{"notes":[{"id":41,"body":"hidden"}]}]`)
		case path == "8/merge_requests/5/diffs":
			fmt.Fprint(w, `[{"new_path":"pkg/other.go"}]`)
		case strings.HasSuffix(path, "/notes") || strings.HasSuffix(path, "/discussions"):
			fmt.Fprint(w, "[]")
		default:
			t.Errorf("unexpected GitLab request: %s %s", r.Method, path)
			http.NotFound(w, r)
		}
	})
	s, err := NewService(cfg, fixture.store, fixture.logger)
	if err != nil {
		t.Fatal(err)
	}
	s.remoteURL = fixture.remoteURL
	setAgentScript(t, s, "echo changed > README")
	handler := s.routes()
	send := func(body string, want int) string {
		t.Helper()
		r := post(handler, "/events", "key", body)
		if r.Code != want {
			t.Fatalf("%s: got %d %s", body, r.Code, r.Body)
		}
		return r.Body.String()
	}
	const open = `{"project_id":7,"target":"issue","number":5,"event":"issue_opened","id":123}`
	const note = `{"project_id":8,"target":"pull_request","number":5,"event":"issue_comment","id":40}`
	ctx := t.Context()
	if post(handler, "/events", "bad", open).Code != 401 || post(handler, "/tasks", "key", open).Code != 404 {
		t.Fatal("expected only authenticated events")
	}
	send(strings.Replace(open, `{`, `{"message":"injected",`, 1), 400)
	send(strings.Replace(open, `"project_id":7`, `"project_id":9`, 1), 403)
	calls.Store(0)
	first := send(open, 202)
	t.Logf("opening command: %d GitLab requests", calls.Load())
	if profiles.Load() != 1 || calls.Load()-profiles.Load() > 6 {
		t.Errorf("opening command used %d GitLab requests including %d profile lookups", calls.Load(), profiles.Load())
	}
	claim, err := s.claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.execute(ctx, claim.ID); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	for _, at := range []int64{now, now + 600} {
		if err := s.publishPending(ctx, at); err != nil {
			t.Fatal(err)
		}
	}
	task, err := s.store.GetTaskByID(ctx, claim.TaskID)
	if err != nil || task.PullNumber.Int64 != 5 || creates.Load() != 1 || task.Effort != "hard" {
		t.Fatalf("draft not recovered: %v %d %v", task.PullNumber, creates.Load(), err)
	}
	if err := s.deliverComments(ctx, now+600); err != nil || !result.Load() {
		t.Fatalf("missing result: %v", err)
	}
	if err := s.reconcileLabels(ctx, now+600); err != nil || !labeled.Load() {
		t.Fatalf("missing label: %v", err)
	}
	const followIssue = `{"project_id":7,"target":"issue","number":5,"event":"issue_comment","id":50}`
	cfg.GitLab.AllowedGroups = []string{"team/issues"}
	send(followIssue, 403)
	if reactions.Load() != 3 {
		t.Fatalf("expected opening eyes and rejected follow-up eyes + zzz, got %d", reactions.Load())
	}
	cfg.GitLab.AllowedGroups = []string{"team"}
	calls.Store(0)
	if replay := send(open, 202); replay != first || calls.Load() != 0 {
		t.Fatal("replayed delivery changed receipt")
	}
	send(strings.Replace(note, "40", "42", 1), 403)
	send(strings.Replace(note, "40", "41", 1), 204)
	if !status.Load() {
		t.Fatal("no MR status reply")
	}
	calls.Store(0)
	send(strings.Replace(note, "40", "777", 1), 204)
	if calls.Load() != 0 {
		t.Fatal("stored status reply required another GitLab request")
	}
	send(note, 202)
	t.Logf("MR follow-up: %d GitLab requests", calls.Load())
	if n := calls.Load(); n > 12 {
		t.Errorf("MR follow-up used %d GitLab requests", n)
	}
	follow, err := s.claim(ctx)
	if err != nil || follow.TaskID != task.ID || reactions.Load() != 5 {
		t.Fatalf("wrong task or reaction count: %v %d", err, reactions.Load())
	}
	row, err := s.store.GetExecutionByID(ctx, follow.ID)
	if err != nil {
		t.Fatal(err)
	}
	prompt, err := s.renderPrompt(row)
	if err != nil || !strings.Contains(prompt, "manual suggestion") || !strings.Contains(prompt, "validate input") || !strings.Contains(prompt, "pkg/auth.go:17") || !strings.Contains(prompt, "pkg/other.go") || strings.Contains(prompt, "hidden") {
		t.Fatalf("context: %q, %v", prompt, err)
	}
	if err := s.execute(ctx, follow.ID); err != nil {
		t.Fatal(err)
	}
	summary := strings.Replace(note, "40", "43", 1)
	const unedited = `{"data":{"note":{"id":"gid://gitlab/Note/43","body":"@abi fix the review comments",
		"author":{"id":"gid://gitlab/User/1"},"reviewId":"gid://gitlab/Review/7","lastEditedBy":null}}}`
	if body := send(strings.Replace(note, "40", "44", 1), 404); !strings.Contains(body, "GitLab returned 404") || strings.Contains(body, "private") {
		t.Fatalf("missing comment: %s", body)
	}
	for _, invalid := range []string{
		`{"errors":[{"message":"private GraphQL failure"}]}`,
		strings.Replace(unedited, `:null`, `:{"id":"private"}`, 1),
	} {
		review.Store(invalid)
		if body := send(summary, 502); !strings.Contains(body, "review summary") || strings.Contains(body, "private") {
			t.Fatalf("unverifiable summary: %s", body)
		}
	}
	review.Store(strings.Replace(unedited, `:null`, `:{"id":"gid://gitlab/User/1"}`, 1))
	if body := send(summary, 409); !strings.Contains(body, "edited") {
		t.Fatalf("edited summary: %s", body)
	}
	review.Store(unedited)
	send(summary, 202)
	if resumed := executeNext(t, s, "succeeded"); resumed.TaskID != task.ID || resumed.EventID != "43" {
		t.Fatal("review summary did not resume the issue task")
	}
	send(followIssue, 202)
	if !clearedSleep.Load() {
		t.Fatal("successful retry left the bot's zzz on note 50")
	}
	active, done := startQueuedRun(t, s, ":")
	send(`{"project_id":7,"target":"issue","number":5,"event":"issue_comment","id":51}`, 204)
	checkStopped(t, s, active, done)
	restart, err := s.claim(ctx)
	if err != nil || restart.TaskID != active.TaskID || restart.EventID != "51" {
		t.Fatalf("restart: %+v %v", restart, err)
	}
	replacement, err := s.store.GetExecutionByID(ctx, restart.ID)
	if err != nil {
		t.Fatal(err)
	}
	prompt, err = s.renderPrompt(replacement)
	if err != nil || !strings.Contains(prompt, "check the test") || !strings.Contains(prompt, "Fix it") || strings.Contains(prompt, "abi-effort: high") {
		t.Fatalf("restart prompt: %q, %v", prompt, err)
	}
	setAgentScript(t, s, ":")
	if err := s.execute(ctx, restart.ID); err != nil {
		t.Fatal(err)
	}
	merged.Store(true)
	send(`{"project_id":8,"target":"pull_request","number":5,"event":"closed"}`, 204)
	task, err = s.store.GetTaskByID(ctx, task.ID)
	if err != nil || task.Lifecycle != lifecycleOpen {
		t.Fatalf("linked MR merge should keep issue task open: %s %v", task.Lifecycle, err)
	}
	send(`{"project_id":7,"target":"issue","number":5,"event":"issue_comment","id":52}`, 204)
	cleanTasks(t, s)
	switched := executeNext(t, s, "succeeded")
	if switched.TaskID != task.ID || switched.SourceRepository != "team/sub/web" || switched.PullNumber.Valid {
		t.Fatalf("repository restart: %s %s %v", switched.TaskID, switched.SourceRepository, switched.PullNumber)
	}
	if profiles.Load() != 1 {
		t.Fatalf("expected one profile lookup for alice, got %d", profiles.Load())
	}
}

func TestIntegrationGitLabExistingMR(t *testing.T) {
	for _, ending := range []string{"task-finish", "closed", "merged", "merge release", "base mismatch"} {
		t.Run(ending, func(t *testing.T) { testGitLabExistingMR(t, ending) })
	}
}

func testGitLabExistingMR(t *testing.T, ending string) {
	fixture := workerFixture(t)
	sha := gitLabFixtureHead(t, fixture.remoteURL(""))
	fixtureGit(t, fixture.remoteURL(""), "branch", "topic", sha)
	base, apiHead := "main", sha
	if ending == "merge release" || ending == "base mismatch" {
		base = "release"
		remote := fixture.remoteURL("")
		fixtureGit(t, remote, "checkout", "-b", base)
		fixtureGit(t, remote, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-m", "New release")
		if ending == "merge release" {
			apiHead = gitLabFixtureHead(t, remote)
		}
	}
	var calls atomic.Int32
	var awards []string
	var fork atomic.Bool
	var state atomic.Value
	state.Store("opened")
	fixture.cfg.GitLab = gitLabTestConfig(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch path := strings.TrimPrefix(r.URL.Path, "/api/v4/"); path {
		case "users/1":
			fmt.Fprint(w, `{"id":1,"username":"alice","bot":false}`)
		case "projects/7":
			fmt.Fprint(w, `{"id":7,"path_with_namespace":"team/sub/code","namespace":{"kind":"group"},"default_branch":"main","permissions":{"project_access":{"access_level":30}}}`)
		case "projects/7/repository/branches/topic":
			fmt.Fprintf(w, `{"name":"topic","can_push":true,"commit":{"id":%q}}`, sha)
		case "projects/7/repository/branches/release":
			fmt.Fprintf(w, `{"name":"release","commit":{"id":%q}}`, apiHead)
		case "projects/7/merge_requests/6":
			if fork.Load() {
				fmt.Fprint(w, `{"iid":6,"source_project_id":8,"target_project_id":7,"state":"opened"}`)
				return
			}
			fmt.Fprintf(w, `{"iid":6,"source_project_id":7,"target_project_id":7,"source_branch":"topic","target_branch":%q,"state":%q,"sha":%q}`, base, state.Load(), sha)
		case "projects/7/merge_requests/6/diffs", "projects/7/merge_requests/6/discussions":
			fmt.Fprint(w, `[]`)
		case "projects/7/merge_requests/6/notes":
			fmt.Fprint(w, `{"id":25}`)
		default:
			if note, ok := strings.CutSuffix(path, "/award_emoji"); ok {
				var emoji struct{ Name string }
				if err := json.NewDecoder(r.Body).Decode(&emoji); err != nil || r.Method != "POST" {
					t.Errorf("award: %s %v", r.Method, err)
				}
				awards = append(awards, strings.TrimPrefix(note, "projects/7/merge_requests/6/notes/")+":"+emoji.Name)
				fmt.Fprint(w, `{}`)
				return
			}
			id := strings.TrimPrefix(path, "projects/7/merge_requests/6/notes/")
			command := "check this branch"
			if base == "release" {
				command += `\nabi-merge: true`
			}
			if id == "2" || id == "4" {
				command = "task-finish"
			}
			kind := ""
			if id == "5" {
				kind = "DiffNote"
			}
			fmt.Fprintf(w, `{"id":%s,"noteable_iid":6,"project_id":7,"noteable_type":"MergeRequest","type":%q,"body":"@abi %s","author":{"id":1,"username":"alice"},"created_at":"2026-01-03T00:00:00Z","updated_at":"2026-01-03T00:00:00Z","internal":%t}`, id, kind, command, id == "3")
		}
	})
	host, err := newGitLabHost(fixture.cfg, fixture.store)
	if err != nil {
		t.Fatal(err)
	}
	fixture.provider = host
	handler := fixture.routes()
	send := func(id, want int) {
		t.Helper()
		body := fmt.Sprintf(`{"project_id":7,"target":"pull_request","number":6,"event":"issue_comment","id":%d}`, id)
		if got := post(handler, "/events", "key", body); got.Code != want {
			t.Fatalf("note %d: %d %s", id, got.Code, got.Body)
		}
	}
	send(3, 404)
	calls.Store(0)
	send(1, 202)
	if base == "release" {
		setAgentScript(t, fixture, `test "$(git rev-parse HEAD^2)" = "`+apiHead+`"`)
		if ending == "base mismatch" {
			failed := executeNext(t, fixture, "failed")
			result, err := fixture.store.GetPublicationResult(t.Context(), failed.ID)
			if err != nil {
				t.Fatal(err)
			}
			detail, err := fixture.cipher.Open("executions", failed.ID, "error", result.Error)
			if err != nil || detail != errMergeBase.Error() {
				t.Fatalf("unexpected failure: %q, %v", detail, err)
			}
		} else {
			executeNext(t, fixture, "succeeded")
		}
		return
	}
	t.Logf("new MR task: %d GitLab requests", calls.Load())
	if n := calls.Load(); n > 10 {
		t.Errorf("new MR task used %d GitLab requests", n)
	}
	send(1, 202)
	setAgentScript(t, fixture, `test "$(git branch --show-current)" = topic`)
	execution := executeNext(t, fixture, "succeeded")
	if ending != "task-finish" {
		const closure = `{"project_id":7,"target":"pull_request","number":6,"event":"closed"}`
		if got := post(handler, "/events", "key", closure); got.Code != http.StatusConflict {
			t.Fatalf("open MR closure: %d %s", got.Code, got.Body)
		}
		state.Store(ending)
		if got := post(handler, "/events", "key", closure); got.Code != http.StatusAccepted {
			t.Fatalf("MR closure: %d %s", got.Code, got.Body)
		}
		cleanTasks(t, fixture)
		task, err := fixture.store.GetTaskByID(t.Context(), execution.TaskID)
		if err != nil || task.Lifecycle != "finalized" || task.FinalizationReason.String != pullClosed {
			t.Fatalf("MR task after closure: %q, %v, %v", task.Lifecycle, task.FinalizationReason, err)
		}
		if ending == "closed" {
			state.Store("opened")
			send(7, 202)
			if resumed := executeNext(t, fixture, "succeeded"); resumed.TaskID != task.ID {
				t.Fatalf("reopened MR changed task ID: %s", resumed.TaskID)
			}
		}
		return
	}
	send(2, 204)
	cleanTasks(t, fixture)
	send(2, 204)
	send(4, 204)
	send(5, 204)
	fork.Store(true)
	send(6, 409)
	task, err := fixture.store.GetTaskByID(t.Context(), execution.TaskID)
	if err != nil || task.Lifecycle != "finalized" || strings.Join(awards, ",") != "1:eyes,2:eyes,4:eyes,4:zzz,5:eyes,5:zzz,6:eyes,6:zzz" {
		t.Fatalf("finish: %v %s reactions=%v", err, task.Lifecycle, awards)
	}
}
