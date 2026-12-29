package server

import (
	"testing"

	"gitlab.com/intmaker/abiline/pkg/db"
)

func TestPublicationIssueReference(t *testing.T) {
	for _, tt := range []struct {
		origin, source string
		keepOpen       bool
		title, line    string
	}{
		{"owner/repo", "Owner/Repo", false, "Implement #42", "Closes #42"},
		{"team/sub/code", "team/sub/code", false, "Implement #42", "Closes #42"},
		{"team/sub/code", "team/other/code", false, "Implement team/sub/code#42", "Closes team/sub/code#42"},
		{"team/sub/code", "team/sub/code", true, "Work on #42", "Related to #42"},
		{"owner/tracker", "owner/repo", true, "Work on owner/tracker#42", "Related to owner/tracker#42"},
	} {
		task := db.Task{
			ID:               "task_1",
			OriginRepository: tt.origin,
			OriginNumber:     42,
			SourceRepository: tt.source,
			KeepOpen:         tt.keepOpen,
		}
		title, body := publicationText(task)
		if title != tt.title || body != tt.line+"\n\n"+publicationMarker(task.ID) {
			t.Errorf("%s to %s (keep open %t): got %q, %q", tt.origin, tt.source, tt.keepOpen, title, body)
		}
	}
}
