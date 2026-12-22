//go:build integration

package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gitlab.com/intmaker/abiline/pkg/common"
)

func TestIntegrationDirectiveSuggestions(t *testing.T) {
	const restart = "repo: private/project"
	var replies []string
	s := workerFixture(t,
		controlComment("100", "@abi Update repository\nrepo: private/project\ntag: postgres\neffort: high\ntag: cache"),
		controlComment("103", "@abi task-restart\n"+restart),
		controlComment("104", "@abi Follow up\nrepo: not a path\ntag: two words\neffort: someday\n> repo: private/quoted\n\n```\ntag: example\n```"),
		func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != "/repos/owner/tracker/issues/42/comments" || r.Method != http.MethodPost {
				return false
			}
			var note struct{ Body string }
			if err := json.NewDecoder(r.Body).Decode(&note); err != nil {
				t.Error(err)
			}
			replies = append(replies, note.Body)
			fmt.Fprintf(w, `{"id":%d}`, 200+len(replies))
			return true
		})
	id := queueIssueExecution(t, s)
	request := strings.Replace(restartRequest, "Use pagination", restart, 1)
	for range 2 {
		if got := post(s.routes(), "/tasks/control", "key", request); got.Code != 204 {
			t.Fatalf("restart: %d %s", got.Code, got.Body)
		}
	}
	queueFollowup(t, s, id, "104")
	if len(replies) != 2 || !strings.Contains(replies[0], "Did you mean") ||
		strings.Count(replies[0], "abi-tag:") != 1 || !strings.Contains(replies[0], "abi-effort:") ||
		!strings.Contains(replies[0], "abi-repo:") || !strings.Contains(replies[1], "Did you mean `abi-repo:`") {
		t.Fatalf("unexpected suggestions: %q", replies)
	}
	for _, reply := range replies {
		if strings.Contains(reply, "private") || strings.Contains(reply, "postgres") || strings.Contains(reply, ":zzz:") {
			t.Fatalf("unexpected reply content: %q", reply)
		}
	}
}

func TestIntegrationFailedReservationSuggestsRepository(t *testing.T) {
	var reply atomic.Value
	s := workerFixture(t, controlComment("100", "@abi Update repository\nrepo: owner/backend"), captureControlReply(t, &reply))
	init := strings.Replace(initIssue, "owner/backend", "owner/missing", 1)
	got := post(s.routes(), "/tasks/init", "key", init)
	body, _ := reply.Load().(string)
	if got.Code != 404 || !strings.Contains(body, "Did you mean `abi-repo:`") || !strings.Contains(body, ":zzz:") {
		t.Fatalf("rejected reservation: %d %q", got.Code, body)
	}
}

func TestIntegrationFailedFeedbackRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, body, command string
		wantEyes, wantPosts int32
	}{
		{"redelivery", "hello @abi!", "skipped", 2, 2},
		{"maintenance", "hello @abi!", "skipped", 2, 2},
		{"lost reply receipt", "hello @abi!", "skipped", 2, 1},
		{"ignored control", "@abi task-stop", "stop", 2, 2},
		{"partial failure", "hello @abi!", "skipped", 1, 2},
		{"accepted fallback", "@abi task-finish", "finish", 2, 1},
		{"permissions restored", "hello @abi!", "skipped", 2, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reactions, replies atomic.Int32
			var saved atomic.Value
			failure := http.StatusServiceUnavailable
			if tc.name == "permissions restored" {
				failure = http.StatusForbidden
			}
			service := workerFixture(t, controlComment("103", tc.body), func(w http.ResponseWriter, r *http.Request) bool {
				switch r.URL.Path {
				case "/repos/owner/tracker/issues/comments/103/reactions":
					if reactions.Add(1) == 1 && tc.name != "partial failure" || tc.name == "accepted fallback" {
						w.Header().Set("Retry-After", "60")
						w.WriteHeader(failure)
						return true
					}
					fmt.Fprint(w, `{}`)
				case "/user":
					fmt.Fprint(w, `{"id":99}`)
				case "/repos/owner/tracker/issues/42/comments":
					if r.Method == "GET" {
						if tc.name == "lost reply receipt" || tc.name == "accepted fallback" {
							fmt.Fprintf(w, `[{"id":123,"user":{"id":99},"body":%q}]`, saved.Load())
						} else {
							fmt.Fprintf(w, `[{"id":124,"user":{"id":98},"body":%q}]`, saved.Load())
						}
						return true
					}
					var note struct{ Body string }
					if err := json.NewDecoder(r.Body).Decode(&note); err != nil || strings.Contains(note.Body, ":zzz:") != (tc.command != "finish") {
						t.Errorf("unexpected reply: %+v %v", note, err)
					}
					saved.Store(note.Body)
					if replies.Add(1) == 1 {
						w.WriteHeader(failure)
						return true
					}
					fmt.Fprint(w, `{"id":123}`)
				default:
					return false
				}
				return true
			})
			if tc.command == "finish" {
				queueIssueExecution(t, service)
			}
			send := func() {
				t.Helper()
				if got := post(service.routes(), "/tasks/control", "key", strings.Replace(issueStatus, "status", tc.command, 1)); got.Code != 204 {
					t.Fatal(got.Code)
				}
			}
			send()
			if tc.name == "maintenance" || tc.name == "permissions restored" {
				reopenFixture(t, service)
				if err := service.deliverComments(t.Context(), time.Now().Add(time.Hour).Unix()); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "permissions restored" && replies.Load() != 1 {
				t.Fatal("automatic retry after permission denial")
			}
			if tc.name != "maintenance" {
				send()
			}
			if reactions.Load() != tc.wantEyes || replies.Load() != tc.wantPosts {
				t.Fatalf("recovery: reactions=%d replies=%d", reactions.Load(), replies.Load())
			}
			send()
			if reactions.Load() != tc.wantEyes || replies.Load() != tc.wantPosts {
				t.Fatal("duplicate feedback after successful recovery")
			}
		})
	}
}

func TestIntegrationStatusReplyRecovery(t *testing.T) {
	for _, tc := range []struct {
		name      string
		saved     bool
		wantPosts int32
	}{
		{"failed post", false, 3},
		{"lost receipt", true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts, reactions atomic.Int32
			var previous, pending atomic.Value
			s, _, _ := newIssueFixture(t, nil, controlComment("103", "@abi task-status"), func(w http.ResponseWriter, r *http.Request) bool {
				switch r.URL.Path {
				case "/user":
					fmt.Fprint(w, `{"id":99}`)
				case "/repos/owner/tracker/issues/comments/103/reactions":
					reactions.Add(1)
					return false
				case "/repos/owner/tracker/issues/42/comments":
					if r.Method == http.MethodGet {
						fmt.Fprintf(w, `[{"id":123,"user":{"id":99},"body":%q},{"id":456,"user":{"id":98},"body":%q}`, previous.Load(), pending.Load())
						if tc.saved {
							fmt.Fprintf(w, `,{"id":124,"user":{"id":99},"body":%q}`, pending.Load())
						}
						fmt.Fprint(w, `]`)
						return true
					}
					var note struct{ Body string }
					if err := json.NewDecoder(r.Body).Decode(&note); err != nil {
						t.Error(err)
					}
					switch posts.Add(1) {
					case 1:
						previous.Store(note.Body)
						fmt.Fprint(w, `{"id":123}`)
					case 2:
						pending.Store(note.Body)
						w.WriteHeader(http.StatusServiceUnavailable)
					default:
						fmt.Fprint(w, `{"id":124}`)
					}
				default:
					return false
				}
				return true
			})
			for range 2 {
				if got := post(s.routes(), "/tasks/control", "key", issueStatus); got.Code != 204 {
					t.Fatalf("status: %d %s", got.Code, got.Body)
				}
			}
			reopenFixture(t, s)
			for i := 1; i <= 2; i++ {
				if err := s.deliverComments(t.Context(), time.Now().Add(time.Duration(i)*time.Hour).Unix()); err != nil {
					t.Fatal(err)
				}
			}
			if posts.Load() != tc.wantPosts || reactions.Load() != 2 {
				t.Fatalf("got %d posts and %d reactions", posts.Load(), reactions.Load())
			}
			body := pending.Load().(string)
			if !strings.Contains(body, "No task is tracked") || !strings.Contains(common.CommentMarker(body), "issue_comment:103") {
				t.Fatalf("missing status or event marker: %q", body)
			}
			checkGeneratedComment(t, s, common.Target{
				Repository: "owner/tracker",
				Type:       targetIssue,
				Number:     42,
			}, 124, body, time.Time{})
		})
	}
}

func TestIntegrationMismatchedControlFeedback(t *testing.T) {
	var reply atomic.Value
	var eyes atomic.Int32
	service := workerFixture(t, controlComment("103", "@abi task-status"), controlComment("104", "never mind"),
		captureControlReply(t, &reply), func(w http.ResponseWriter, r *http.Request) bool {
			if strings.HasSuffix(r.URL.Path, "/reactions") {
				eyes.Add(1)
			}
			return false
		})
	for _, id := range []string{"103", "104"} {
		if got := post(service.routes(), "/tasks/control", "key", strings.Replace(finishRequest, "103", id, 1)); got.Code != 400 {
			t.Fatalf("mismatched control: %d %s", got.Code, got.Body)
		}
	}
	text, _ := reply.Load().(string)
	if eyes.Load() != 1 || !strings.Contains(text, ":zzz:") || !strings.Contains(text, "#issuecomment-103") {
		t.Fatalf("got %d reactions and reply %q", eyes.Load(), text)
	}
}

func TestIntegrationSkippedReviewFeedback(t *testing.T) {
	var reviews, pages, reactions, replies atomic.Int32
	var head atomic.Value
	service, draft := publishedDraftFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/repos/owner/backend/pulls/12/reviews/300", "/repos/owner/backend/pulls/12/reviews/301":
			reviews.Add(1)
			id, state := 300, "CHANGES_REQUESTED"
			if strings.HasSuffix(r.URL.Path, "/301") {
				id, state = 301, "APPROVED"
			}
			fmt.Fprintf(w, `{"id":%d,"body":"@abi task-stop","node_id":"node-%d","user":{"id":8,"login":"maintainer"},
				"state":%q,"commit_id":%q,"submitted_at":"2026-01-01T00:00:00Z"}`, id, id, state, head.Load())
		case "/repos/owner/backend/pulls/12/reviews":
			pages.Add(1)
			fmt.Fprint(w, `[{"id":300,"state":"CHANGES_REQUESTED","user":{"id":8}},{"id":301,"state":"APPROVED","user":{"id":8}}]`)
		case "/graphql":
			var body struct{ Variables struct{ ID string } }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Variables.ID != fmt.Sprintf("node-%d", 300+reactions.Load()) {
				t.Errorf("review ID: %+v %v", body, err)
			}
			reactions.Add(1)
			fmt.Fprint(w, `{"data":{"addReaction":{"reaction":{"id":"reaction"}}}}`)
		case "/repos/owner/backend/issues/12/comments":
			var note struct{ Body string }
			if err := json.NewDecoder(r.Body).Decode(&note); err != nil || !strings.Contains(note.Body, ":zzz:") {
				t.Errorf("skipped reply: %+v %v", note, err)
			}
			replies.Add(1)
			fmt.Fprint(w, `{"id":123}`)
		default:
			return false
		}
		return true
	})
	head.Store(draft.Load().PublishedSha)
	for _, tc := range []struct {
		id      int
		command string
		code    int
	}{
		{300, "stop", 409},
		{301, "skipped", 204},
	} {
		body := fmt.Sprintf(`{"target":{"repository":"owner/backend","type":"pull_request","number":12},
			"event":{"type":"pull_request_review","id":"%d","head_sha":%q},"command":%q}`, tc.id, head.Load(), tc.command)
		if got := post(service.routes(), "/tasks/control", "key", body); got.Code != tc.code {
			t.Fatalf("review %d: %d %s", tc.id, got.Code, got.Body)
		}
	}
	if reviews.Load() != 2 || pages.Load() != 1 || reactions.Load() != 2 || replies.Load() != 2 {
		t.Fatalf("reviews=%d pages=%d reactions=%d replies=%d", reviews.Load(), pages.Load(), reactions.Load(), replies.Load())
	}
}
