//go:build integration

package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"gitlab.com/intmaker/abiline/pkg/common"
)

// gitLabClosedNoteBody maps a control note ID to its body so a single fake GitLab
// API can serve distinct issue and merge-request targets.
func gitLabClosedNoteBody(id string) string {
	switch id {
	case "60", "70":
		return "@abi task-status"
	case "61", "71":
		return "@abi task-stop"
	case "62", "72":
		return "@abi task-finish"
	case "63", "73":
		return "@abi task-restart try again"
	case "65", "75":
		return "@abi task-restart"
	default:
		return "@abi fix the bug"
	}
}

// TestIntegrationGitLabControlOnClosedTarget verifies that GitLab control comments
// (task-status, task-stop, task-finish) succeed on closed issues and merged merge
// requests, matching the GitHub control path which has no open-state requirement.
// task-restart and regular work comments remain state-gated and must still be
// rejected with 409 so the fix does not widen admission for non-control requests.
func TestIntegrationGitLabControlOnClosedTarget(t *testing.T) {
	fixture := workerFixture(t)
	var replies, eyes, sleeping atomic.Int32
	var statusReply atomic.Value
	cfg := fixture.cfg
	cfg.Agent.Name = "abi"
	cfg.GitToken = "provider-key"
	cfg.GitLab = gitLabTestConfig(t, func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/api/v4/projects/")
		switch {
		case r.URL.Path == "/api/v4/users/1":
			fmt.Fprint(w, `{"id":1,"username":"alice","bot":false}`)
		case path == "7":
			fmt.Fprint(w, `{"id":7,"path_with_namespace":"team/sub/code","namespace":{"kind":"group"}}`)
		case strings.HasSuffix(path, "/award_emoji"):
			var emoji struct{ Name string }
			if err := json.NewDecoder(r.Body).Decode(&emoji); err != nil {
				t.Error(err)
			}
			switch emoji.Name {
			case "eyes":
				eyes.Add(1)
			case "zzz":
				sleeping.Add(1)
			default:
				t.Errorf("unexpected reaction: %q", emoji.Name)
			}
			fmt.Fprint(w, `{}`)
		case strings.HasSuffix(path, "/notes") && r.Method == "POST":
			var note struct{ Body string }
			if err := json.NewDecoder(r.Body).Decode(&note); err != nil {
				t.Error(err)
			}
			replies.Add(1)
			if strings.Contains(common.CommentMarker(note.Body), ":status:") && strings.HasSuffix(note.Body, common.StatusMarker) {
				statusReply.Store(note.Body)
			} else if !strings.Contains(note.Body, "#note_") ||
				!strings.Contains(note.Body, "no active OpenCode run") && !strings.Contains(note.Body, "no task to finish") &&
					!strings.Contains(note.Body, "issue must be open") && !strings.Contains(note.Body, "request is not open") {
				t.Errorf("missing explanation for closed target: %q", note.Body)
			}
			fmt.Fprint(w, `{"id":777}`)
		case path == "7/issues/9" && r.Method == "GET":
			fmt.Fprint(w, `{"id":91,"project_id":7,"iid":9,"title":"Closed bug","state":"closed","author":{"id":1,"username":"alice"},"description":"@abi task-start","created_at":"2026-01-03T00:00:00Z","updated_at":"2026-01-03T00:00:00Z"}`)
		case path == "7/merge_requests/5" && r.Method == "GET":
			fmt.Fprintf(w, `{"iid":5,"source_project_id":7,"target_project_id":7,"source_branch":"topic","target_branch":"main","sha":%q,"state":"merged","title":"Merged work","description":"fix"}`, strings.Repeat("a", 40))
		case strings.HasPrefix(path, "7/issues/9/notes/"):
			id := strings.TrimPrefix(path, "7/issues/9/notes/")
			fmt.Fprintf(w, `{"id":%s,"project_id":7,"noteable_iid":9,"noteable_type":"Issue","author":{"id":1,"username":"alice"},"body":%q,"created_at":"2026-01-03T00:00:00Z","updated_at":"2026-01-03T00:00:00Z"}`, id, gitLabClosedNoteBody(id))
		case strings.HasPrefix(path, "7/merge_requests/5/notes/"):
			id := strings.TrimPrefix(path, "7/merge_requests/5/notes/")
			fmt.Fprintf(w, `{"id":%s,"project_id":7,"noteable_iid":5,"noteable_type":"MergeRequest","author":{"id":1,"username":"alice"},"body":%q,"created_at":"2026-01-03T00:00:00Z","updated_at":"2026-01-03T00:00:00Z"}`, id, gitLabClosedNoteBody(id))
		default:
			t.Errorf("unexpected GitLab request: %s %s", r.Method, path)
			http.NotFound(w, r)
		}
	})
	s, err := NewService(cfg, fixture.store, fixture.logger)
	if err != nil {
		t.Fatal(err)
	}
	handler := s.routes()
	postNote := func(target string, number, id, want int) {
		t.Helper()
		body := fmt.Sprintf(`{"project_id":7,"target":%q,"number":%d,"event":"issue_comment","id":%d}`, target, number, id)
		got := post(handler, "/events", "key", body)
		if got.Code != want {
			t.Fatalf("note %d (%s %d): got %d %s, want %d", id, target, number, got.Code, got.Body, want)
		}
	}
	// Closed issue: control commands succeed; restart and work comments stay rejected.
	postNote("issue", 9, 60, 204)
	postNote("issue", 9, 61, 204)
	postNote("issue", 9, 62, 204)
	postNote("issue", 9, 63, 409)
	postNote("issue", 9, 64, 409)
	postNote("issue", 9, 65, 409)
	// Merged merge request: control commands succeed; restart stays rejected.
	postNote("pull_request", 5, 70, 204)
	postNote("pull_request", 5, 71, 204)
	postNote("pull_request", 5, 72, 204)
	postNote("pull_request", 5, 73, 409)
	postNote("pull_request", 5, 74, 409)
	postNote("pull_request", 5, 75, 409)
	// All mentions get eyes. Rejected work and controls with no task also get zzz.
	if eyes.Load() != 12 || sleeping.Load() != 10 {
		t.Fatalf("reactions: eyes=%d zzz=%d, want 12 and 10", eyes.Load(), sleeping.Load())
	}
	if replies.Load() != 12 {
		t.Fatalf("got %d replies, want 2 status replies and 10 explanations", replies.Load())
	}
	text, _ := statusReply.Load().(string)
	if !strings.Contains(text, "No task is tracked") {
		t.Fatalf("missing task-status reply on closed target: %q", text)
	}
	// Control commands must not have queued any execution on a closed target.
	if _, err := s.claim(t.Context()); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("control on closed target queued work: %v", err)
	}
}
