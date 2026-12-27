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
	"sync/atomic"
	"testing"
)

func TestRunIssue(t *testing.T) {
	for _, tt := range []struct {
		name, repo, project, submodules, body string
		args                                  []string
	}{
		{"GitHub", "owner/repo", "", "", `{"repository":"owner/repo","issue":42,"run_id":91}`, nil},
		{"GitHub submodules", "owner/repo", "", " TRUE ", `{"repository":"owner/repo","issue":42,"run_id":91,"submodules":true}`, nil},
		{"GitHub auto-merge", "owner/repo", "", "false", `{"repository":"owner/repo","issue":42,"run_id":91,"auto_merge":true}`, []string{"--auto-merge"}},
		{"GitLab", "", "7", "true", `{"project_id":7,"issue":42,"run_id":91}`, nil},
		{"GitLab auto-merge", "", "9", "", `{"project_id":7,"issue":42,"run_id":91,"auto_merge":true}`, []string{"--project-id", "7", "--auto-merge"}},
		{"GitLab dispatch project", "", "9", "", `{"project_id":7,"issue":42,"run_id":91}`, []string{"--project-id", "7"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body json.RawMessage
				if r.Method != "POST" || r.URL.Path != "/tasks/run" || r.Header.Get("Authorization") != "Bearer key" ||
					json.NewDecoder(r.Body).Decode(&body) != nil || string(body) != tt.body {
					t.Errorf("unexpected request %s %s %s", r.Method, r.URL.Path, body)
				}
				if calls.Add(1) == 1 {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				w.WriteHeader(http.StatusAccepted)
				w.Write([]byte(`{"task_id":"task_test","execution_id":"exec_test","status":"queued"}`))
			}))
			defer server.Close()
			t.Setenv("ABI_SERVER_URL", server.URL)
			t.Setenv("ABI_AGENT_API_KEY", "key")
			t.Setenv("GITHUB_REPOSITORY", tt.repo)
			t.Setenv("GITHUB_RUN_ID", "91")
			t.Setenv("ABI_SUBMODULES", tt.submodules)
			t.Setenv("CI_PROJECT_ID", tt.project)
			t.Setenv("CI_PIPELINE_ID", "91")
			var log bytes.Buffer
			args := append([]string{"run", "--issue", "42"}, tt.args...)
			if err := Run(t.Context(), args, &log); err != nil || !strings.Contains(log.String(), "execution exec_test is queued") {
				t.Fatalf("run: %s (%v)", &log, err)
			}
			for _, invalid := range [][]string{{"run"}, {"run", "--issue", "-1"}, append(args, "--message", "ignored")} {
				if err := Run(t.Context(), invalid, &log); err == nil {
					t.Errorf("accepted %v", invalid)
				}
			}
			if calls.Load() != 2 {
				t.Errorf("got %d requests", calls.Load())
			}
		})
	}
}

func TestRunIssueRejectsInvalidSubmodules(t *testing.T) {
	t.Setenv("GITHUB_REPOSITORY", "owner/repo")
	t.Setenv("CI_PROJECT_ID", "")
	t.Setenv("ABI_SUBMODULES", "ture")
	if err := Run(t.Context(), []string{"run", "--issue", "42"}, io.Discard); err != errSubmodules {
		t.Fatalf("invalid ABI_SUBMODULES: %v", err)
	}
}

func TestFinalize(t *testing.T) {
	tests := []struct {
		name       string
		event      string
		payload    string
		wantBody   string
		wantStatus int
		wantError  bool
	}{
		{
			name:       "closed issue",
			event:      "issues",
			payload:    `{"action":"closed","repository":{"full_name":"owner/repo"},"issue":{"number":42}}`,
			wantBody:   `{"target":{"repository":"owner/repo","type":"issue","number":42},"reason":"issue_closed"}`,
			wantStatus: http.StatusAccepted,
		},
		{
			name:       "merged PR without nested number",
			event:      "pull_request_target",
			payload:    `{"action":"closed","repository":{"full_name":"owner/repo"},"number":12,"pull_request":{"merged":true}}`,
			wantBody:   `{"target":{"repository":"owner/repo","type":"pull_request","number":12},"reason":"pr_closed"}`,
			wantStatus: http.StatusNoContent,
		},
		{
			name:      "unrelated action",
			event:     "issues",
			payload:   `{"action":"opened","repository":{"full_name":"owner/repo"},"issue":{"number":42}}`,
			wantError: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Method != "POST" || r.URL.Path != "/tasks/finalize" || r.Header.Get("Authorization") != "Bearer test-key" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				}
				var body json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || string(body) != tt.wantBody {
					t.Errorf("request body = %s, err = %v", body, err)
				}
				w.Header().Set("X-Request-ID", "request-42")
				w.WriteHeader(tt.wantStatus)
			}))
			defer server.Close()
			setEvent(t, tt.event, tt.payload)
			t.Setenv("ABI_SERVER_URL", server.URL)
			t.Setenv("ABI_AGENT_API_KEY", "test-key")
			var log bytes.Buffer
			err := Run(t.Context(), []string{"finalize"}, &log)
			if (err != nil) != tt.wantError {
				t.Fatalf("Run error = %v", err)
			}
			if tt.wantError {
				if calls.Load() != 0 {
					t.Fatal("sent a request for an unrelated event")
				}
				return
			}
			if calls.Load() != 1 || !strings.Contains(log.String(), "request-42") || strings.Contains(log.String(), "test-key") {
				t.Fatalf("calls = %d, log = %q", calls.Load(), &log)
			}
		})
	}
}

func setEvent(t *testing.T, name, payload string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "event.json")
	if err := os.WriteFile(path, []byte(payload), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GITHUB_EVENT_NAME", name)
	t.Setenv("GITHUB_EVENT_PATH", path)
}
