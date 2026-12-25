//go:build integration

package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"gitlab.com/intmaker/abiline/pkg/common"
)

// TestIntegrationSubmitSizeLimit verifies that POST /tasks enforces the same
// server-side message/context size limits as the restart, GitLab and issue-run
// admission paths. Oversized payloads must be rejected before anything is
// persisted, while payloads at exactly the limit are still accepted.
func TestIntegrationSubmitSizeLimit(t *testing.T) {
	service, store, _ := newIssueFixture(t, []string{"maintainer"})
	handler := service.routes()
	id := reserveFixture(t, handler)

	maxMessage := strings.Repeat("m", common.MaxMessageBytes)
	maxContext := strings.Repeat("c", common.MaxContextBytes)

	for _, test := range []struct {
		name, event, message, context string
		accepted                      bool
	}{
		{"oversized message", "100", strings.Repeat("m", common.MaxMessageBytes+1), "", false},
		{"oversized context", "100", "go", strings.Repeat("c", common.MaxContextBytes+1), false},
		{"oversized message with context", "100", strings.Repeat("m", common.MaxMessageBytes+1), maxContext, false},
		{"message at limit", "100", maxMessage, "", true},
		{"context at limit", "103", "go", maxContext, true},
		{"message and context at limit", "104", maxMessage, maxContext, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			body, err := json.Marshal(common.SubmitRequest{
				TaskID:  id,
				Target:  common.Target{Repository: "owner/tracker", Type: "issue", Number: 42},
				Event:   common.TriggerEvent{Type: "issue_comment", ID: test.event},
				Message: test.message,
				Context: test.context,
			})
			if err != nil {
				t.Fatal(err)
			}
			reply := post(handler, "/tasks", "key", string(body))
			want := http.StatusBadRequest
			if test.accepted {
				want = http.StatusAccepted
			}
			if reply.Code != want {
				t.Fatalf("status %d, want %d: %s", reply.Code, want, reply.Body)
			}
		})
	}

	queued, err := store.CountQueuedExecutions(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if queued != 3 {
		t.Fatalf("queued executions = %d, want 3 (oversized payloads must not be persisted)", queued)
	}
}
