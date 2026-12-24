package abicli

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-github/v93/github"
	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/mention"
)

func TestIssueStartFollowupContext(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "[]")
	}))
	defer server.Close()
	tr := trigger{
		bot: "abi",
		target: common.Target{
			Repository: "owner/repo",
			Type:       targetIssue,
			Number:     42,
		},
	}
	for _, tt := range []struct {
		body, description string
	}{
		{"@abi task-start\nabi-tag: db", ""},
		{"@abi task-start\nabi-tag: db\nFix pagination", "Fix pagination"},
		{"@abi task-start\nFix pagination\n @ABI\tTASK-START \r\n@abi task-finish", "Fix pagination"},
		{"@abi task-start\n\n```\n@abi task-stop\n```\n\n> @abi task-status", "```\n@abi task-stop\n```\n\n> @abi task-status"},
	} {
		issue := &github.Issue{
			Title: new("Fix API"),
			Body:  new(tt.body),
		}
		content, err := issueContext(t.Context(), githubTestClient(t, server.URL), tr, issue, io.Discard)
		_, got, ok := strings.Cut(content, "\nDescription:\n")
		if err != nil || !ok || strings.TrimSuffix(got, "\n\nDiscussion:") != tt.description {
			t.Errorf("body %q: unexpected follow-up context %q (%v)", tt.body, content, err)
		}
	}
}

func TestDiscussionUsesRecentPagesBeforeTrigger(t *testing.T) {
	start := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if page == 0 {
			page = 1
		}
		w.Header().Set("Content-Type", "application/json")
		if page < 13 {
			w.Header().Set("Link", fmt.Sprintf("<%s?page=%d>; rel=\"next\", <%s?page=13>; rel=\"last\"",
				r.URL.Path, page+1, r.URL.Path))
		}
		comments := make([]string, 100)
		for i := range comments {
			id := (page-1)*100 + i + 1
			at := start.Add(time.Duration(id) * time.Second)
			comments[i] = fmt.Sprintf(`{"id":%d,"body":"Comment %d.","created_at":%q}`, id, id, at.Format(time.RFC3339))
		}
		fmt.Fprintf(w, "[%s]", strings.Join(comments, ","))
	}))
	defer server.Close()

	content, err := issueContext(t.Context(), githubTestClient(t, server.URL), trigger{
		target: common.Target{
			Repository: "owner/repo",
			Type:       targetIssue,
			Number:     42,
		},
		event: common.TriggerEvent{
			Type: issueCommentEvent,
			ID:   "1105",
		},
		at: start.Add(1105 * time.Second),
	}, &github.Issue{}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	newest := strings.Index(content, "Comment 1104.")
	nextPage := strings.Index(content, "Comment 1100.")
	if newest < 0 || nextPage <= newest || !strings.Contains(content, "Comment 1085.") || strings.Contains(content, "Comment 1105.") ||
		strings.Contains(content, "Comment 1106.") || strings.Contains(content, "Comment 1084.") {
		t.Fatalf("unexpected discussion context: %q", content)
	}
	if count := requests.Load(); count > 4 {
		t.Errorf("made %d requests to collect recent context; want at most 4", count)
	}
}

// TestIssueContextOversizedBody guards against the regression introduced by the
// Markdown DoS guard: an issue body over mention.MaxInputBytes must still render
// a truncated Description instead of being silently blanked.
func TestIssueContextOversizedBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "[]")
	}))
	defer server.Close()
	body := "Fix the API\n<!-- hidden -->\n@abi task-start\n" + strings.Repeat("a", mention.MaxInputBytes)
	tr := trigger{
		bot: "abi",
		target: common.Target{
			Repository: "owner/repo",
			Type:       targetIssue,
			Number:     42,
		},
		event: common.TriggerEvent{Type: issueCommentEvent, ID: "1"},
	}
	issue := &github.Issue{Title: new("Fix API"), Body: new(body)}
	content, err := issueContext(t.Context(), githubTestClient(t, server.URL), tr, issue, io.Discard)
	if err != nil {
		t.Fatalf("issueContext: %v", err)
	}
	rest, ok := strings.CutPrefix(content, "Issue: owner/repo#42\n")
	if !ok {
		t.Fatalf("unexpected header: %q", content)
	}
	_, desc, ok := strings.Cut(rest, "\nDescription:\n")
	if !ok {
		t.Fatalf("no Description section in %q", content)
	}
	description := strings.SplitN(desc, "\n\nDiscussion:", 2)[0]
	if !strings.Contains(description, "Fix the API") {
		t.Errorf("oversized body lost its description: %q", description)
	}
	if !strings.Contains(description, "[truncated]") {
		t.Errorf("oversized description was not truncated: len=%d", len(description))
	}
	if strings.Contains(description, "task-start") || strings.Contains(description, "hidden") {
		t.Errorf("command or HTML leaked into description: %q", description)
	}
}

// TestIssueContextOversizedComment ensures an over-budget discussion comment is
// still rendered (truncated) in the Discussion section instead of vanishing.
func TestIssueContextOversizedComment(t *testing.T) {
	big := strings.Repeat("b", mention.MaxInputBytes+1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `[{"id":5,"body":%q,"created_at":"2026-01-01T00:00:00Z","user":{"login":"alice"}}]`, big)
	}))
	defer server.Close()
	tr := trigger{
		bot: "abi",
		target: common.Target{
			Repository: "owner/repo",
			Type:       targetIssue,
			Number:     42,
		},
		event: common.TriggerEvent{Type: issueCommentEvent, ID: "1"},
	}
	issue := &github.Issue{Title: new("Fix API"), Body: new("small body")}
	content, err := issueContext(t.Context(), githubTestClient(t, server.URL), tr, issue, io.Discard)
	if err != nil {
		t.Fatalf("issueContext: %v", err)
	}
	disc, _, ok := strings.Cut(content, "\nDiscussion:\n")
	if !ok {
		t.Fatalf("no Discussion section in %q", content)
	}
	discussion := content[len(disc)+len("\nDiscussion:\n"):]
	if !strings.Contains(discussion, "alice") || !strings.Contains(discussion, "[truncated]") {
		t.Errorf("oversized comment vanished from discussion: %q", discussion)
	}
}
