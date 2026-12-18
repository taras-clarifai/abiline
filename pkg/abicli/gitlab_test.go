package abicli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitlab.com/intmaker/abiline/pkg/common"
)

func TestGitLabIssueLabelUpdate(t *testing.T) {
	const payload = `{
		"object_kind":"issue","event_type":"issue","project":{"id":7},
		"object_attributes":{"id":101,"iid":4,"action":"update","state":"opened","type":"Issue","description":"private\n\n@abi task-start"},
		"changes":{"labels":{"previous":[],"current":[{"title":"abi: in progress"}]}},
		"id":"999","ref":"master","variables":{}
	}`
	path := filepath.Join(t.TempDir(), "payload")
	if err := os.WriteFile(path, []byte(payload), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ABI_SERVER_URL", "invalid")
	var log bytes.Buffer
	if err := Run(t.Context(), []string{"gitlab", "--event", path}, &log); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), "issue update") || strings.Contains(log.String(), "private") {
		t.Fatalf("expected a safe skip reason for a label change, got %q", log.String())
	}
}

func TestGitLabDispatch(t *testing.T) {
	t.Setenv("ABI_BOT_LOGIN", "")
	for _, tt := range []struct {
		payload, want string
	}{
		{`"object_kind":"note","merge_request":{"iid":3},"object_attributes":{"id":91,"noteable_type":"MergeRequest","action":"create","note":"@abi fix private bug"}`, `{"project_id":7,"target":"pull_request","number":3,"event":"issue_comment","id":91}`},
		{`"object_kind":"note","issue":{"iid":4},"object_attributes":{"id":92,"noteable_type":"Issue","action":"create","note":"@abi task-status"}`, `{"project_id":7,"target":"issue","number":4,"event":"issue_comment","id":92}`},
		{`"object_kind":"note","user":{"username":"alice"},"issue":{"iid":4},"object_attributes":{"id":93,"noteable_type":"Issue","action":"create","note":"@abi task-restart\n\nabi-effort: high"}`, `{"project_id":7,"target":"issue","number":4,"event":"issue_comment","id":93}`},
		{`"object_kind":"note","user":{"username":"alice"},"issue":{"iid":4},"object_attributes":{"id":94,"noteable_type":"Issue","action":"create","note":"hey @ABI!"}`, `{"project_id":7,"target":"issue","number":4,"event":"issue_comment","id":94}`},
		{`"object_kind":"note","user":{"username":"alice"},"issue":{"iid":4},"object_attributes":{"id":95,"noteable_type":"Issue","action":"create","note":"@abi\nabi-tag: db"}`, `{"project_id":7,"target":"issue","number":4,"event":"issue_comment","id":95}`},
		{`"object_kind":"note","object_attributes":{"action":"create","noteable_type":"Issue","note":"@abigail and user@abi.com"}`, ""},
		{`"object_kind":"issue","object_attributes":{"id":101,"iid":4,"action":"open","description":"private\n@abi task-start"}`, ""},
		{`"object_kind":"merge_request","object_attributes":{"iid":3,"action":"merge"}`, `{"project_id":7,"target":"pull_request","number":3,"event":"closed"}`},
		{`"object_kind":"issue","object_attributes":{"iid":4,"action":"close"}`, `{"project_id":7,"target":"issue","number":4,"event":"closed"}`},
		{`"object_kind":"note","object_attributes":{"action":"update","note":"@abi task-stop"}`, ""},
		{`"object_kind":"note","object_attributes":{"action":"create","noteable_type":"Issue","note":"normal comment"}`, ""},
		{`"object_kind":"note","object_attributes":{"action":"create","noteable_type":"Issue","note":"@abi task-stop","internal":true}`, ""},
		{`"object_kind":"note","issue":{"iid":4,"confidential":true},"object_attributes":{"id":92,"action":"create","noteable_type":"Issue","note":"@abi task-status"}`, ""},
		{`"object_kind":"note","user":{"bot":true},"merge_request":{"iid":4},"object_attributes":{"id":92,"action":"create","noteable_type":"MergeRequest","note":"@abi task-status"}`, ""},
		{`"object_kind":"note","user":{"username":"Abi"},"issue":{"iid":4},"object_attributes":{"id":92,"action":"create","noteable_type":"Issue","note":"@abi task-status"}`, ""},
		{`"object_kind":"note","user":{"username":"reporter"},"issue":{"iid":4},"object_attributes":{"id":92,"action":"create","noteable_type":"Issue","note":"Execution succeeded.\n\n@abi task-status\n\n<!-- abiline:execution:exec_one -->"}`, ""},
		{`"object_kind":"note","user":{"username":"reporter"},"merge_request":{"iid":3},"object_attributes":{"id":92,"action":"create","noteable_type":"MergeRequest","note":"@abi fix private bug\n\n<!-- abiline:execution:exec_one -->\n"}`, ""},
		{`"object_kind":"note","user":{"username":"reporter"},"issue":{"iid":4},"object_attributes":{"id":92,"action":"create","noteable_type":"Issue","note":"@abi task-status\n\n<!-- abiline:status -->"}`, ""},
		{`"object_kind":"note","merge_request":{"iid":4},"object_attributes":{"id":92,"action":"create","type":"DiffNote","noteable_type":"MergeRequest","note":"@abi task-status"}`, `{"project_id":7,"target":"pull_request","number":4,"event":"issue_comment","id":92}`},
		{`"object_kind":"note","object_attributes":{"action":"create","noteable_type":"Commit","note":"@abi task-status"}`, ""},
		{`"object_kind":"issue","object_attributes":{"id":101,"iid":4,"action":"open","confidential":true,"description":"private\n@abi task-start"}`, ""},
		{`"object_kind":"merge_request","object_attributes":{"action":"update"}`, ""},
	} {
		var got string
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/events" || r.Header.Get("Authorization") != "Bearer key" {
				t.Errorf("unexpected dispatch to %s", r.URL)
			}
			var body json.RawMessage
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			got = string(body)
			w.WriteHeader(202)
		}))
		t.Setenv("ABI_AGENT_API_KEY", "key")
		t.Setenv("ABI_SERVER_URL", api.URL)
		path := filepath.Join(t.TempDir(), "payload")
		if err := os.WriteFile(path, []byte(`{"id":"999","project":{"id":7},`+tt.payload+`}`), 0600); err != nil {
			t.Fatal(err)
		}
		var log bytes.Buffer
		err := Run(t.Context(), []string{"gitlab", "--event", path}, &log)
		api.Close()
		if err != nil || got != tt.want || strings.Contains(log.String(), "private") {
			t.Fatalf("%s: sent %q, err=%v log=%s", tt.payload, got, err, &log)
		}
		if got != "" && !strings.Contains(log.String(), "GitLab project=7 target=") {
			t.Errorf("missing event identity in dispatch log: %s", log.String())
		}
	}
	if err := Run(t.Context(), []string{"gitlab", "--event", "/dev/null"}, io.Discard); err == nil {
		t.Fatal("accepted empty hook")
	}
}

func TestGitLabAutomationLogin(t *testing.T) {
	t.Setenv("ABI_BOT_LOGIN", "project_bot_123")
	t.Setenv("ABI_SERVER_URL", "invalid")
	const payload = `{"object_kind":"note","user":{"username":"Project_Bot_123"},"project":{"id":7},
		"merge_request":{"iid":3},"object_attributes":{"id":92,"action":"create","noteable_type":"MergeRequest","note":"@abi task-stop"}}`
	path := filepath.Join(t.TempDir(), "payload")
	if err := os.WriteFile(path, []byte(payload), 0600); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	if err := Run(t.Context(), []string{"gitlab", "--event", path}, &log); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), "automation account") || !strings.Contains(log.String(), "note_id=92") ||
		!strings.Contains(log.String(), "username matches") {
		t.Fatalf("expected automation login skip with note ID, got %q", log.String())
	}
}

func TestGitLabReportsFailedDispatchOnlyForMentions(t *testing.T) {
	var reports int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ref common.EventReference
		if err := json.NewDecoder(r.Body).Decode(&ref); err != nil {
			t.Error(err)
		}
		if ref.SkipReason == "" {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if ref.Event != "issue_comment" || ref.ID != 101 || ref.SkipReason != "dispatch_failed" {
			t.Errorf("unexpected failure report: %+v", ref)
		}
		reports++
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	t.Setenv("ABI_SERVER_URL", server.URL)
	t.Setenv("ABI_AGENT_API_KEY", "key")
	path := filepath.Join(t.TempDir(), "payload")
	for _, action := range []string{"create", "close"} {
		payload := `{"object_kind":"issue","project":{"id":7},"object_attributes":{"iid":4,"action":"close"}}`
		if action == "create" {
			payload = `{"object_kind":"note","project":{"id":7},"issue":{"iid":4},"object_attributes":{"id":101,"action":"create","noteable_type":"Issue","note":"@abi Fix it"}}`
		}
		if err := os.WriteFile(path, []byte(payload), 0600); err != nil {
			t.Fatal(err)
		}
		if err := Run(t.Context(), []string{"gitlab", "--event", path}, io.Discard); err == nil {
			t.Fatal("expected dispatch error")
		}
	}
	if reports != 1 {
		t.Fatalf("got %d failure reports, want 1", reports)
	}
}
