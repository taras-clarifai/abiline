package abicli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/go-github/v93/github"
	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/mention"
)

func TestSubmitRejectsWorkflowSetup(t *testing.T) {
	for _, flag := range []string{"--env-file", "--cleanup-file"} {
		err := Run(t.Context(), []string{"submit", "--state", "unread", flag, "unused"}, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "flag provided but not defined") {
			t.Errorf("expected unsupported flag %s, got %v", flag, err)
		}
	}
}

func TestNewReservationRejectsMismatchedTag(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"task_id":"task_42","created":true,"tag":"other"}`)
	}))
	defer server.Close()
	t.Setenv("ABI_SERVER_URL", server.URL)
	t.Setenv("ABI_AGENT_API_KEY", "test-key")
	client, err := newAPI(io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	reservation := common.InitRequest{
		Tag: "db",
	}
	state := filepath.Join(t.TempDir(), "state.json")
	if err := client.reserve(t.Context(), state, common.SubmitRequest{}, reservation); !errors.Is(err, errInvalidInit) {
		t.Fatalf("mismatched tag on new task: %v", err)
	}
}

func TestStatusDispatch(t *testing.T) {
	t.Setenv("ABI_BOT_LOGIN", "alice")
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var body struct {
			Target  common.Target
			Event   common.TriggerEvent
			Command string
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil ||
			r.URL.Path != "/tasks/control" || r.Header.Get("Authorization") != "Bearer test-key" ||
			body.Command != "status" || body.Target.Repository != "owner/repo" || body.Target.Number != 42 ||
			body.Target.Type != "issue" || body.Event.ID != "123" || body.Event.Type != issueCommentEvent {
			t.Errorf("unexpected request %s: %+v (%v)", r.URL, body, err)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	setEvent(t, "issue_comment", `{"action":"created","repository":{"full_name":"owner/repo"},
		"issue":{"number":42},"comment":{"id":123,"body":"   @HELPER\n Task-Status \r\n","user":{"login":"alice"}}}`)
	t.Setenv("ABI_SERVER_URL", server.URL)
	t.Setenv("ABI_AGENT_API_KEY", "test-key")
	t.Setenv("GITHUB_OUTPUT", filepath.Join(t.TempDir(), "output"))
	path := filepath.Join(t.TempDir(), "state.json")
	err := run(t.Context(), []string{"init", "--state", path, "--bot", "helper"}, io.Discard, githubTestClient(t, server.URL))
	if err != nil || calls.Load() != 1 {
		t.Fatalf("status: %d requests, %v", calls.Load(), err)
	}
	for _, file := range []string{path, os.Getenv("GITHUB_OUTPUT")} {
		if _, err := os.Stat(file); !os.IsNotExist(err) {
			t.Fatalf("unexpected workflow state %s: %v", file, err)
		}
	}
}

func TestServerIgnoresGeneratedComment(t *testing.T) {
	var inits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/owner/repo/issues/42/comments":
			fmt.Fprint(w, "[]")
			return
		case "/tasks/init":
			inits.Add(1)
		case "/tasks":
		default:
			t.Errorf("unexpected request to %s", r.URL)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	t.Setenv("ABI_SERVER_URL", server.URL)
	t.Setenv("ABI_AGENT_API_KEY", "key")
	t.Setenv("GITHUB_OUTPUT", filepath.Join(t.TempDir(), "output"))
	client, err := newAPI(io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(t.TempDir(), "state")
	for _, user := range []string{`{"login":"alice"}`, `{"login":"robot","type":"Bot"}`} {
		setEvent(t, issueCommentEvent, fmt.Sprintf(`{"action":"created","repository":{"full_name":"owner/repo"},
			"issue":{"number":42},"comment":{"id":123,"body":"@abi do work\n\n<!-- abiline:execution:exec_one -->","user":%s}}`, user))
		if err := run(t.Context(), []string{"init", "--state", state}, io.Discard, githubTestClient(t, server.URL)); err != nil {
			t.Fatal(err)
		}
	}
	if inits.Load() != 2 {
		t.Fatalf("expected the server to decide both events, got %d reservations", inits.Load())
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatal("ignored comment left a state file")
	}
	if _, err := os.Stat(os.Getenv("GITHUB_OUTPUT")); !os.IsNotExist(err) {
		t.Fatal("ignored comment produced a task ID")
	}
	if err := client.queue(t.Context(), []byte("{}"), "task_42"); err != nil {
		t.Fatal(err)
	}
}

func TestStopDispatch(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var body struct{ Command string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || r.URL.Path != "/tasks/control" || body.Command != "stop" {
			t.Errorf("unexpected request %s: %+v (%v)", r.URL, body, err)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	t.Setenv("ABI_SERVER_URL", server.URL)
	t.Setenv("ABI_AGENT_API_KEY", "test-key")
	t.Setenv("ABI_GH_TOKEN", "")
	for _, command := range []string{"task-stop", "TASK-CANCEL", "Task-Abort"} {
		setEvent(t, "issue_comment", fmt.Sprintf(`{"action":"created","repository":{"full_name":"owner/repo"},
			"issue":{"number":42,"pull_request":{}},"comment":{"id":123,"body":" @abi\t%s\n","user":{"login":"alice"}}}`, command))
		if err := Run(t.Context(), []string{"init", "--state", filepath.Join(t.TempDir(), "state")}, io.Discard); err != nil {
			t.Errorf("%s: %v", command, err)
		}
	}
	if calls.Load() != 3 {
		t.Errorf("got %d commands", calls.Load())
	}
}

func TestFinishDispatch(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var body common.ControlRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || r.URL.Path != "/tasks/control" ||
			body.Command != "finish" || body.Event.ID != "123" || body.Message != "" || body.Context != "" {
			t.Errorf("unexpected request %s: %+v (%v)", r.URL, body, err)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	t.Setenv("ABI_SERVER_URL", server.URL)
	t.Setenv("ABI_AGENT_API_KEY", "test-key")
	t.Setenv("ABI_GH_TOKEN", "")
	setEvent(t, "issue_comment", `{"action":"created","repository":{"full_name":"owner/repo"},
		"issue":{"number":42},"comment":{"id":123,"body":"   @helper\n TaSk-FiNiSh  \r\n","user":{"login":"alice"}}}`)
	args := []string{"init", "--bot", "helper", "--state", filepath.Join(t.TempDir(), "state")}
	if err := Run(t.Context(), args, io.Discard); err != nil || calls.Load() != 1 {
		t.Fatalf("finish: %d requests, %v", calls.Load(), err)
	}
}

func TestControlsRequirePrefixAndWholeBody(t *testing.T) {
	t.Setenv("GITHUB_EVENT_NAME", issueCommentEvent)
	gh := githubTestClient(t, "http://localhost")
	for _, body := range []string{
		"@abi status", "@abi stop", "@abi cancel", "@abi abort", "@abi finish", "@abi restart", "@abi restart work",
		"@abi task-finish <xyz>", "@abi task-finish <LoginForm />", "@abi task-finish <b>the migration</b>",
		"@abi task-stop <worker>", "@abi task-cancel <!-- note -->", "@abi task-abort\nabi-tag: db\ncheck first",
		"@abi task-status\nabi-repo: a/b\n<!-- note -->", "<!-- prefix --> @abi task-finish", "@abi <!-- note --> task-restart work",
		"@abi task- finish", "@abi task-task-stop", "@abi task-restartable work",
	} {
		t.Run(body, func(t *testing.T) {
			var event githubEvent
			payload := fmt.Sprintf(`{"action":"created","repository":{"full_name":"a/b"},"issue":{"number":42},
				"comment":{"id":123,"body":%q,"user":{"login":"alice"}}}`, body)
			if err := json.Unmarshal([]byte(payload), &event); err != nil {
				t.Fatal(err)
			}
			d, err := resolveDispatch(t.Context(), event, initOptions{bot: "abi"}, gh, io.Discard)
			if err != nil || d.control != "" || d.message == "" {
				t.Errorf("expected work, got control=%q message=%q err=%v", d.control, d.message, err)
			}
			if got := d.commentBody(body); got == "" {
				t.Errorf("ordinary comment dropped from context: %q", body)
			}
		})
	}
}

func TestRestartDispatch(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/owner/repo/issues/42/comments":
			fmt.Fprint(w, `[{"id":100,"body":"@helper task-stop retrying uploads"},
				{"id":101,"body":"@helper TASK-RESTART\tprevious request"},{"id":102,"body":"@helper task-restart"},
				{"id":103,"body":"@helper task-cancel"},{"id":104,"body":"trigger duplicate"}]`)
		case "/tasks/control":
			calls.Add(1)
			var body struct {
				Command, Message, Context string
				Event                     common.TriggerEvent
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Command != "restart" || body.Event.ID != "104" {
				t.Errorf("restart request: %+v %v", body, err)
			}
			if calls.Load() == 2 {
				if body.Message != "" || body.Context != "" {
					t.Errorf("unexpected replacement instructions: %+v", body)
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if body.Message != "Use `Map<T>`\nKeep  spaces." {
				t.Errorf("restart message: %q", body.Message)
			}
			if !strings.Contains(body.Context, "Issue details") || !strings.Contains(body.Context, "@helper task-stop retrying uploads") ||
				strings.Contains(strings.ToLower(body.Context), "restart") || strings.Contains(body.Context, "cancel") ||
				strings.Contains(body.Context, "trigger duplicate") {
				t.Errorf("unexpected restart context: %q", body.Context)
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("ABI_SERVER_URL", server.URL)
	t.Setenv("ABI_AGENT_API_KEY", "test-key")
	for _, message := range []string{"   @helper\ttask-ReSTART\n  Use `Map<T>`\nKeep  spaces.\nabi-tag: test\nabi-repo: a/b", "@helper task-restart \t"} {
		setEvent(t, "issue_comment", fmt.Sprintf(`{"action":"created","repository":{"full_name":"owner/repo"},
			"issue":{"number":42,"body":"Issue details"},"comment":{"id":104,"body":%q,"user":{"login":"alice"}}}`, message))
		path := filepath.Join(t.TempDir(), "state")
		args := []string{"init", "--state", path, "--bot", "helper"}
		if err := run(t.Context(), args, io.Discard, githubTestClient(t, server.URL)); err != nil {
			t.Error(err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("unexpected workflow state: %v", err)
		}
	}
	if calls.Load() != 2 {
		t.Errorf("got %d restart requests", calls.Load())
	}
}

func TestIssueOpenedDispatch(t *testing.T) {
	for _, tt := range []struct {
		body    string
		message string
	}{
		{"@helper task-start", "Fix API"},
		{"  @helper task-start  ", "Fix API"},
		{"@helper task-start\nFix pagination", "Fix pagination"},
		{"Fix pagination\r\n@HELPER\tTASK-START  \r\nAdd tests", "Fix pagination\r\nAdd tests"},
		{"Fix pagination\n@helper task-start", "Fix pagination"},
		{"@helper task-start now", ""},
		{"Example: @helper task-start", ""},
		{"@helper task-stop", ""},
		{"@abi task-start", ""},
		{"@helper task-start\n@helper task-start", ""},
		{"> @helper task-start", ""},
		{"```\n@helper task-start\n```", ""},
		{"    @helper task-start", ""},
		{"<!--\n@helper task-start\n-->", ""},
		{"<details>\n\n@helper task-start\n\n</details>", ""},
		{"<details>\n\nabi-tag: db\n\n</details>\n\n@helper task-start", "Fix API"},
		{"@helper task-start <!-- example -->", ""},
	} {
		t.Run(tt.body, func(t *testing.T) {
			setEvent(t, "issues", fmt.Sprintf(`{"action":"opened","repository":{"full_name":"a/b"},
				"issue":{"id":123,"number":42,"title":"Fix API","body":%q,"user":{"login":"alice"}}}`, tt.body))
			event, err := readEvent()
			if err != nil {
				t.Fatal(err)
			}
			d, err := resolveDispatch(t.Context(), event, initOptions{bot: "helper"}, nil, io.Discard)
			if err != nil || d.message != tt.message || d.control != "" || (d.event.ID == "") != (tt.message == "") || len(d.directives.Tags) != 0 {
				t.Fatalf("message=%q control=%q event=%+v tags=%v err=%v", d.message, d.control, d.event, d.directives.Tags, err)
			}
		})
	}
}

func TestIssueOpenedEligibility(t *testing.T) {
	for _, tt := range []struct {
		action  string
		fields  string
		wantErr error
	}{
		{"edited", `"id":123`, errInvalidEvent},
		{"reopened", `"id":123`, errInvalidEvent},
		{"opened", `"id":123,"pull_request":{}`, errInvalidEvent},
		{"opened", `"id":0`, errInvalidEvent},
		{"opened", `"id":123`, nil},
	} {
		setEvent(t, "issues", fmt.Sprintf(`{"action":%q,"repository":{"full_name":"a/b"},
			"issue":{%s,"number":42,"title":"Fix API","body":"@abi task-start","user":{"login":"robot","type":"Bot"}}}`, tt.action, tt.fields))
		event, err := readEvent()
		if err != nil {
			t.Fatal(err)
		}
		d, err := resolveDispatch(t.Context(), event, initOptions{bot: "abi"}, nil, io.Discard)
		if !errors.Is(err, tt.wantErr) || err == nil && d.event.ID != "123" {
			t.Errorf("%s %s: event=%+v, got %v, want %v", tt.action, tt.fields, d.event, err, tt.wantErr)
		}
	}
}

func TestIssueDispatch(t *testing.T) {
	const eventFormat = `{
	  "action":"created","repository":{"full_name":"owner/repo","default_branch":"main"},
	  "issue":{"number":42,"title":"Fix API","body":"Visible <details><summary>Hide</summary> secret</details> description\n@abi task-start\nabi-tag: old-cache\n@abi task-restart Old instructions"},
	  "comment":{"id":9007199254740993,"body":%q,"user":{"login":"alice"}}
	}`
	const command = "@ABI fix <span>hidden command</span> pagination"
	for _, tt := range []struct {
		name    string
		body    string
		source  string
		args    []string
		tag     string
		effort  string
		created bool
	}{
		{
			name:    "same repository",
			body:    command,
			source:  `,"new_issue_source":{"repository":"owner/repo","base_branch":""}`,
			created: true,
		},
		{
			name:    "comment overrides configured repository",
			body:    command + "\r\nabi-repo: Org/Backend  ",
			source:  `,"new_issue_source":{"repository":"Org/Backend","base_branch":""}`,
			args:    []string{"--source", "owner/default"},
			created: true,
		},
		{
			name:    "comment selects a task tag",
			body:    command + "\nabi-tag: postgres",
			source:  `,"new_issue_source":{"repository":"owner/repo","base_branch":""}`,
			tag:     "postgres",
			created: true,
		},
		{
			name:    "comment selects effort",
			body:    command + "\nabi-effort: easy",
			source:  `,"new_issue_source":{"repository":"owner/repo","base_branch":""}`,
			effort:  "easy",
			created: true,
		},
		{
			name:    "low effort selects easy",
			body:    command + "\nabi-effort: low",
			source:  `,"new_issue_source":{"repository":"owner/repo","base_branch":""}`,
			effort:  "easy",
			created: true,
		},
		{
			name:    "legacy effort selects default",
			body:    command + "\nabi-effort: medium",
			source:  `,"new_issue_source":{"repository":"owner/repo","base_branch":""}`,
			effort:  "default",
			created: true,
		},
		{
			name:    "normal effort selects default",
			body:    command + "\nabi-effort: normal",
			source:  `,"new_issue_source":{"repository":"owner/repo","base_branch":""}`,
			effort:  "default",
			created: true,
		},
		{
			name:    "high effort selects hard",
			body:    command + "\nabi-effort: high",
			source:  `,"new_issue_source":{"repository":"owner/repo","base_branch":""}`,
			effort:  "hard",
			created: true,
		},
		{
			name:    "xhigh effort selects hard",
			body:    command + "\nabi-effort: xhigh",
			source:  `,"new_issue_source":{"repository":"owner/repo","base_branch":""}`,
			effort:  "hard",
			created: true,
		},
		{
			name:    "comment overrides configured tag and repository",
			body:    "@abi\r\nabi-tag:  db-v2  \r\nabi-effort: default  \r\nabi-repo: Org/Backend\r\nfix pagination",
			source:  `,"new_issue_source":{"repository":"Org/Backend","base_branch":"stable"}`,
			args:    []string{"--tag", "cache", "--source", "owner/default", "--base", "stable"},
			tag:     "db-v2",
			effort:  "default",
			created: true,
		},
		{
			name:    "configured defaults",
			body:    command,
			source:  `,"new_issue_source":{"repository":"owner/backend","base_branch":"stable"}`,
			args:    []string{"--source", "owner/backend", "--base", "stable"},
			created: true,
		},
		{
			name: "invalid directive on follow-up",
			body: command + "\nabi-repo: https://github.com/owner/other",
		},
		{
			name: "invalid tag on follow-up",
			body: command + "\nabi-tag: db,cache",
			tag:  "postgres",
		},
		{
			name:   "follow-up without a tag uses the saved tag",
			body:   command,
			source: `,"new_issue_source":{"repository":"owner/repo","base_branch":""}`,
			tag:    "postgres",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var inits, submits atomic.Int32
			submissions := make(chan []byte, 3)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/repos/owner/repo/issues/42/comments":
					if r.Header.Get("Authorization") == "Bearer test-key" {
						t.Error("Abiline key sent to GitHub")
					}
					fmt.Fprint(w, `[{"id":123,"body":"Earlier <!-- hidden --> discussion","user":{"login":"bob"}},
						{"id":124,"body":"@abi task-stop"},{"id":125,"body":"@ABI task-cancel "},{"id":126,"body":"  @abi\ntask-abort"},
						{"id":127,"body":" @abi\ttask-finish "},{"id":128,"body":"@abi task-finish the docs"},
						{"id":129,"body":"@abi TASK-START"},{"id":130,"body":"@abi task-status\nKeep this discussion"},
						{"id":131,"body":"hidden result\n\n<!-- abiline:execution:exec_one -->"},
						{"id":9007199254740993,"body":"trigger duplicate","user":{"login":"alice"}}]`)
				case "/tasks/init":
					inits.Add(1)
					var body json.RawMessage
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					want := `{"target":{"repository":"owner/repo","type":"issue","number":42}` + tt.source +
						`,"event":{"type":"issue_comment","id":"9007199254740993"}`
					if tt.created && tt.tag != "" {
						want += `,"tag":"` + tt.tag + `"`
					}
					if tt.effort != "" {
						want += `,"effort":"` + tt.effort + `"`
					}
					want += "}"
					if string(body) != want || r.Header.Get("Authorization") != "Bearer test-key" {
						t.Errorf("unexpected init request: %s", body)
					}
					fmt.Fprintf(w, `{"task_id":"task_42","created":%t,"tag":%q}`, tt.created, tt.tag)
				case "/tasks":
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Error(err)
					}
					submissions <- body
					if tt.created && submits.Add(1) == 1 {
						w.WriteHeader(http.StatusBadGateway)
						return
					}
					w.WriteHeader(http.StatusAccepted)
					fmt.Fprint(w, `{"task_id":"task_42","execution_id":"exec_42","status":"queued"}`)
				default:
					t.Errorf("unexpected request %s", r.URL)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			setEvent(t, "issue_comment", fmt.Sprintf(eventFormat, tt.body))
			t.Setenv("ABI_SERVER_URL", server.URL)
			t.Setenv("ABI_AGENT_API_KEY", "test-key")
			t.Setenv("ABI_BOT_LOGIN", "alice")
			t.Setenv("ABI_SUBMODULES", "")
			t.Setenv("ABI_TASK_TAG", "")
			dir := t.TempDir()
			statePath := filepath.Join(dir, "state.json")
			outputPath := filepath.Join(dir, "output")
			t.Setenv("GITHUB_OUTPUT", outputPath)
			var log bytes.Buffer
			client := githubTestClient(t, server.URL)
			initArgs := append([]string{"init", "--state", statePath}, tt.args...)
			if err := run(t.Context(), initArgs, &log, client); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(statePath)
			if err != nil || info.Mode().Perm() != 0600 {
				t.Fatalf("state is not private: %v, %v", info, err)
			}
			output, err := os.ReadFile(outputPath)
			wantOutput := "task_id=task_42\n"
			if tt.tag != "" {
				wantOutput += "task_tag=" + tt.tag + "\n"
			}
			if err != nil || string(output) != wantOutput {
				t.Fatalf("unexpected Actions outputs: %s (%v)", output, err)
			}
			args := []string{"submit", "--state", statePath}
			if err := Run(t.Context(), args, &log); err != nil {
				t.Fatal(err)
			}
			body := <-submissions
			var submitted struct {
				Message string          `json:"message"`
				Context string          `json:"context"`
				Setup   json.RawMessage `json:"setup"`
			}
			if err := json.Unmarshal(body, &submitted); err != nil {
				t.Fatal(err)
			}
			if strings.Join(strings.Fields(submitted.Message), " ") != "fix pagination" {
				t.Errorf("message = %q", submitted.Message)
			}
			for _, text := range []string{"Fix API", "Visible", "description", "Earlier", "discussion", "@abi task-finish the docs", "Keep this discussion"} {
				if !strings.Contains(submitted.Context, text) {
					t.Errorf("missing %q in context %q", text, submitted.Context)
				}
			}
			for _, text := range []string{"secret", "<", "hidden", "trigger duplicate", "task-stop", "task-cancel", "task-abort",
				"@abi\ttask-finish", "task-start", "task-restart", "Old instructions", "old-cache", "task-status"} {
				if strings.Contains(strings.ToLower(submitted.Context), strings.ToLower(text)) {
					t.Errorf("found %q in context %q", text, submitted.Context)
				}
			}
			if submitted.Setup != nil {
				t.Errorf("submission sent setup: %s", submitted.Setup)
			}
			if tt.created && !bytes.Equal(body, <-submissions) {
				t.Fatal("automatic replay changed the submission")
			}
			if err := Run(t.Context(), []string{"submit", "--state", statePath}, &log); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(body, <-submissions) || inits.Load() != 1 {
				t.Fatal("replay changed the submission or reserved again")
			}
			for _, text := range []string{"test-key", "pagination", "Fix API"} {
				if strings.Contains(log.String(), text) {
					t.Errorf("log exposed %q", text)
				}
			}
		})
	}
}

func TestInitRejectsInvalidSubmodules(t *testing.T) {
	t.Setenv("ABI_SUBMODULES", "ture")
	err := Run(t.Context(), []string{"init", "--state", filepath.Join(t.TempDir(), "state.json")}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "ABI_SUBMODULES") {
		t.Fatalf("init error = %v; want an error naming ABI_SUBMODULES", err)
	}
}

func TestInitTaskTag(t *testing.T) {
	t.Setenv("ABI_TASK_TAG", "default")
	for _, invalid := range []string{"db,cache", "../postgres", "a b", "postgres.test", strings.Repeat("x", 65)} {
		if _, err := parseInitOptions([]string{"--state", "state.json", "--tag", invalid}, io.Discard); err == nil {
			t.Errorf("accepted tag %q", invalid)
		}
	}
	if _, err := parseInitOptions([]string{"--state", "state.json", "--tag", "db", "--tag", "cache"}, io.Discard); err == nil {
		t.Fatal("accepted multiple tags")
	}
	options, err := parseInitOptions([]string{"--state", "state.json", "--tag", "postgres"}, io.Discard)
	if err != nil || options.tag != "postgres" {
		t.Fatalf("explicit tag did not override the default: %q, %v", options.tag, err)
	}
}

func TestNewIssueRejectsInvalidDirective(t *testing.T) {
	for _, directive := range []string{
		"abi-repo:", "abi-repo: org/..", "abi-repo: org/code\nabi-repo: org/other",
		"abi-tag:", "abi-tag: ../db", "abi-tag: db,cache", "abi-tag: db\nabi-tag: db", "abi-tag: db\nabi-repo: org/code\nabi-tag: cache",
		"abi-effort:", "abi-effort: extreme", "abi-effort: easy\nabi-effort: hard",
	} {
		t.Run(directive, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/owner/repo/issues/42/comments":
					fmt.Fprint(w, "[]")
				case "/tasks/init":
					var body map[string]json.RawMessage
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["new_issue_source"] != nil || body["source"] != nil {
						t.Errorf("invalid directive could create a task: %s (%v)", body, err)
					}
					w.WriteHeader(http.StatusBadRequest)
				default:
					t.Errorf("unexpected request %s", r.URL)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			setEvent(t, "issue_comment", fmt.Sprintf(`{"action":"created","repository":{"full_name":"owner/repo","default_branch":"main"},
				"issue":{"number":42},"comment":{"id":123,"user":{"login":"alice"},"body":%q}}`, "@abi add tests\n"+directive))
			t.Setenv("ABI_SERVER_URL", server.URL)
			t.Setenv("ABI_AGENT_API_KEY", "test-key")
			statePath := filepath.Join(t.TempDir(), "state.json")
			err := run(t.Context(), []string{"init", "--state", statePath}, io.Discard, githubTestClient(t, server.URL))
			want := "abi-repo: owner/repo"
			if strings.HasPrefix(directive, "abi-tag:") {
				want = "abi-tag: name"
			} else if strings.HasPrefix(directive, "abi-effort:") {
				want = "abi-effort:"
			}
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("init error = %v; want an error naming %q", err, want)
			}
		})
	}
}

func TestIssueDirectivesRequireStandalonePlainText(t *testing.T) {
	tests := []struct {
		body    string
		message string
		source  string
	}{
		{
			body:    "@abi\nabi-repo: org/repo\nAdd tests",
			message: "Add tests",
			source:  "org/repo",
		},
		{
			body:    "@abi keep these fields\nrepo: org/repo\ntag: db",
			message: "keep these fields\nrepo: org/repo\ntag: db",
		},
		{
			body:    "@abi show this example\n\n```yaml\nabi-repo: org/repo\nabi-tag: db\nabi-effort: hard\n```",
			message: "show this example\n\n```yaml\nabi-repo: org/repo\nabi-tag: db\nabi-effort: hard\n```",
		},
		{
			body:    "@abi document `config\nabi-repo: org/repo\nabi-tag: db\n`",
			message: "document `config\nabi-repo: org/repo\nabi-tag: db\n`",
		},
		{
			body:    "@abi abi-repo: org/repo",
			message: "abi-repo: org/repo",
		},
		{
			body:    "@abi abi-tag: db\n\n> abi-tag: cache\n\n  abi-tag: indented",
			message: "abi-tag: db\n\n> abi-tag: cache\n\n  abi-tag: indented",
		},
		{
			body:    "@abi add tests\n\n<!-- note\nabi-repo: org/repo\nabi-tag: db\n-->",
			message: "add tests",
		},
	}
	for _, tt := range tests {
		t.Run(tt.body, func(t *testing.T) {
			_, got, directives := mention.Parse(tt.body, "abi", true)
			if got != tt.message {
				t.Errorf("message = %q; want %q", got, tt.message)
			}
			if len(directives.Tags) != 0 {
				t.Errorf("unexpected tag directives: %q", directives.Tags)
			}
			sources := directives.Repos
			if tt.source == "" && len(sources) != 0 ||
				tt.source != "" && (len(sources) != 1 || sources[0] != tt.source) {
				t.Errorf("sources = %q; want %q", sources, tt.source)
			}
		})
	}
}

func TestFailedSubmissionReportsAfterReplay(t *testing.T) {
	var attempts, reports atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/tasks" {
			attempts.Add(1)
			w.WriteHeader(http.StatusBadGateway)
			fmt.Fprint(w, `{"error":"private error"}`)
			return
		}
		var report map[string]any
		if err := json.NewDecoder(r.Body).Decode(&report); err != nil || r.URL.Path != "/tasks/control" ||
			report["command"] != "skipped" || report["skip_reason"] != "dispatch_failed" || attempts.Load() != 2 {
			t.Errorf("unexpected report: %v %v", report, err)
		}
		reports.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	t.Setenv("ABI_SERVER_URL", server.URL)
	t.Setenv("ABI_AGENT_API_KEY", "test-key")
	state := filepath.Join(t.TempDir(), "state")
	const data = `{"request":{"task_id":"task_42","target":{"repository":"a/b","type":"issue","number":42},
		"event":{"type":"issue_comment","id":"123"},"message":"private prompt"}}`
	if err := os.WriteFile(state, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Run(t.Context(), []string{"submit", "--state", state}, io.Discard); err == nil || reports.Load() != 1 {
		t.Fatalf("submission err=%v reports=%d", err, reports.Load())
	}
}

func TestSkippedMentionFeedback(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body common.ControlRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || r.URL.Path != "/tasks/control" ||
			body.Command != "skipped" || body.Event.ID != "123" || body.Message != "" || body.Context != "" {
			t.Errorf("unexpected request %s: %+v (%v)", r.URL, body, err)
		}
		calls.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	t.Setenv("ABI_SERVER_URL", server.URL)
	t.Setenv("ABI_AGENT_API_KEY", "test-key")
	for _, body := range []string{"@abi", "hello @ABI!", "@abi\nabi-tag: db", "@abigail", "ordinary", "<!-- @abi -->"} {
		setEvent(t, issueCommentEvent, fmt.Sprintf(`{"action":"created","repository":{"full_name":"a/b"},
			"issue":{"number":42},"comment":{"id":123,"body":%q,"user":{"login":"alice"}}}`, body))
		if err := Run(t.Context(), []string{"init", "--state", filepath.Join(t.TempDir(), "state")}, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 3 {
		t.Fatalf("got %d feedback requests", calls.Load())
	}
}

func TestIssueDispatchSkipsWithoutCredentials(t *testing.T) {
	for _, body := range []string{
		"thanks @abi",
		"abi-repo: org/code\n@abi do work\nabi-tag: postgres",
		"@abigail do work",
		"<details>@abi hidden</details>",
		"@abi <!-- empty -->",
		"@abi\nabi-tag: postgres\nabi-repo: org/code",
	} {
		t.Run(body, func(t *testing.T) {
			event := fmt.Sprintf(`{"action":"created","repository":{"full_name":"owner/repo"},"issue":{"number":42},
				"comment":{"id":123,"user":{"login":"alice"},"body":%q}}`, body)
			setEvent(t, "issue_comment", event)
			t.Setenv("ABI_AGENT_API_KEY", "")
			t.Setenv("ABI_GH_TOKEN", "")
			state := filepath.Join(t.TempDir(), "state.json")
			if err := Run(t.Context(), []string{"init", "--state", state}, io.Discard); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(state); !os.IsNotExist(err) {
				t.Fatalf("state was created for skipped event: %v", err)
			}
		})
	}
}

func TestIssueDispatchRejectsMissingIssue(t *testing.T) {
	setEvent(t, "issue_comment", `{"action":"created","repository":{"full_name":"owner/repo"},
		"comment":{"id":123,"user":{"login":"alice"},"body":"@abi add tests"}}`)
	statePath := filepath.Join(t.TempDir(), "state.json")
	if err := Run(t.Context(), []string{"init", "--state", statePath}, io.Discard); !errors.Is(err, errInvalidEvent) {
		t.Fatalf("init error = %v; want %v", err, errInvalidEvent)
	}
	if _, err := os.Stat(statePath); !os.IsNotExist(err) {
		t.Fatalf("invalid event created state: %v", err)
	}
}

func TestGitHubClientUsesPrefixedToken(t *testing.T) {
	t.Setenv("ABI_GH_TOKEN", "")
	if _, err := githubClient(nil); err == nil || !strings.Contains(err.Error(), "ABI_GH_TOKEN") {
		t.Fatalf("missing token error = %v; want an error naming ABI_GH_TOKEN", err)
	}
	t.Setenv("ABI_GH_TOKEN", "test-token")
	if _, err := githubClient(nil); err != nil {
		t.Fatal(err)
	}
}

func TestPlainTextDropsHTMLSubtrees(t *testing.T) {
	for _, tt := range []struct{ input, want string }{
		{`A <div title=">"><b>secret</b><!--hidden--></div> B`, "A  B"},
		{`A <script>if (a < b) secret();</script><br> B`, "A  B"},
		{`A <div><span>secret</div> still hidden`, "A"},
		{`A <div>secret`, "A"},
		{`A <div title="secret`, "A"},
		{`A <img src="secret"> B`, "A  B"},
		{`2 < 5 &lt;literal&gt;`, `2 < 5 &lt;literal&gt;`},
		{"A <span>`<Example />` <https://example.test></span> B", "A  B"},
	} {
		if got := mention.PlainText(tt.input); got != tt.want {
			t.Errorf("plainText(%q) = %q; want %q", tt.input, got, tt.want)
		}
	}
}

func TestCommandPreservesMarkdown(t *testing.T) {
	for _, tt := range []struct{ input, want string }{
		{"@abi fix `List<T>` but do not change the public API", "fix `List<T>` but do not change the public API"},
		{"@abi use `` `<Widget />` `` and preserve the styles", "use `` `<Widget />` `` and preserve the styles"},
		{"@abi See <https://example.test/guide> then add tests", "See <https://example.test/guide> then add tests"},
		{"@abi Ask <dev@example.test> before merging", "Ask <dev@example.test> before merging"},
		{"@abi Read [the guide](<https://example.test/guide>) first", "Read [the guide](<https://example.test/guide>) first"},
		{"@abi update\n```ts\ntype X = Box<Item>\n```\nPreserve the API.", "update\n```ts\ntype X = Box<Item>\n```\nPreserve the API."},
		{"@abi update\n\n> ~~~jsx\n> <Widget />\n> ~~~\n\nKeep the styles.", "update\n\n> ~~~jsx\n> <Widget />\n> ~~~\n\nKeep the styles."},
		{"@abi update\n\n    <Widget />\n\nKeep the styles.", "update\n\n    <Widget />\n\nKeep the styles."},
	} {
		if _, got, _ := mention.Parse(tt.input, "abi", false); got != tt.want {
			t.Errorf("command(%q) = %q; want %q", tt.input, got, tt.want)
		}
	}
}

func githubTestClient(t *testing.T, address string) *github.Client {
	t.Helper()
	baseURL := address + "/"
	client, err := github.NewClient(github.WithURLs(&baseURL, &baseURL))
	if err != nil {
		t.Fatal(err)
	}
	return client
}
