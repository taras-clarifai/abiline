package server

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"gitlab.com/intmaker/abiline/pkg/common"
)

func TestGitLabLockedStateMappedToOpen(t *testing.T) {
	for _, tt := range []struct {
		state string
		want  string
	}{
		{"opened", "open"},
		{"locked", "open"},
		{"closed", "closed"},
		{"merged", "closed"},
		{"", ""},
		{"unknown", ""},
	} {
		if got := gitLabState(tt.state); got != tt.want {
			t.Errorf("gitLabState(%q) = %q, want %q", tt.state, got, tt.want)
		}
	}
}

func TestGitLabPullLockedState(t *testing.T) {
	sha := strings.Repeat("a", 40)
	host := gitLabFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v4/projects/7":
			fmt.Fprint(w, `{"id":7,"path_with_namespace":"team/sub/code","namespace":{"kind":"group"}}`)
		case "/api/v4/projects/7/merge_requests/45":
			fmt.Fprintf(w, `{"iid":45,"source_project_id":7,"target_project_id":7,"state":"locked","source_branch":"topic/fix","target_branch":"main","sha":%q,"title":"Fix","description":"body"}`, sha)
		default:
			t.Errorf("unexpected request %s", r.URL)
			http.NotFound(w, r)
		}
	})
	pull, err := host.getPull(t.Context(), "team/sub/code", 45)
	if err != nil {
		t.Fatalf("getPull locked MR: %v", err)
	}
	if pull.state != "open" {
		t.Fatalf("locked MR state = %q, want %q", pull.state, "open")
	}
	target := common.Target{
		Repository: "team/sub/code",
		Type:       targetPull,
		Number:     45,
	}
	if err := validatePull(target, pull); err != nil {
		t.Fatalf("validatePull rejected locked MR: %v", err)
	}
}
