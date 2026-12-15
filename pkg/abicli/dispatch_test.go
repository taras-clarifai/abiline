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
)

func TestIssueDispatch(t *testing.T) {
	const eventFormat = `{
	  "action":"created","repository":{"full_name":"owner/repo","default_branch":"main"},
	  "issue":{"number":42,"title":"Fix API","body":"Visible <details><summary>Hide</summary> secret</details> description"},
	  "comment":{"id":9007199254740993,"body":%q,"user":{"login":"alice"}}
	}`
	const command = "@ABI fix <span>hidden command</span> pagination"
	for _, tt := range []struct {
		name   string
		body   string
		source string
		args   []string
		setup  bool
	}{
		{
			name:   "same repository",
			body:   command,
			source: `,"new_issue_source":{"repository":"owner/repo","base_branch":""}`,
			setup:  true,
		},
		{
			name:   "comment overrides configured repository",
			body:   command + "\r\nrepo: Org/Backend  ",
			source: `,"new_issue_source":{"repository":"Org/Backend","base_branch":""}`,
			args:   []string{"--source", "owner/default"},
			setup:  true,
		},
		{
			name:   "configured defaults",
			body:   command,
			source: `,"new_issue_source":{"repository":"owner/backend","base_branch":"stable"}`,
			args:   []string{"--source", "owner/backend", "--base", "stable"},
			setup:  true,
		},
		{
			name: "invalid directive on follow-up",
			body: command + "\nrepo: https://github.com/owner/other",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			setup := tt.setup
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
						{"id":9007199254740993,"body":"trigger duplicate","user":{"login":"alice"}}]`)
				case "/tasks/init":
					inits.Add(1)
					var body json.RawMessage
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					want := `{"target":{"repository":"owner/repo","type":"issue","number":42}` + tt.source +
						`,"event":{"type":"issue_comment","id":"9007199254740993"}}`
					if string(body) != want || r.Header.Get("Authorization") != "Bearer test-key" {
						t.Errorf("unexpected init request: %s", body)
					}
					fmt.Fprintf(w, `{"task_id":"task_42","setup_required":%t}`, setup)
				case "/tasks":
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Error(err)
					}
					submissions <- body
					if setup && submits.Add(1) == 1 {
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
			t.Setenv("ABI_BOT_LOGIN", "abiline-bot")
			t.Setenv("ABI_SUBMODULES", "")
			const instruction = "Use make test.\nKeep {{ .UserRequest }} literal."
			t.Setenv("ABI_PROJECT_INSTRUCTION", instruction+"\n")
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
			t.Setenv("ABI_PROJECT_INSTRUCTION", "")
			info, err := os.Stat(statePath)
			if err != nil || info.Mode().Perm() != 0600 {
				t.Fatalf("state is not private: %v, %v", info, err)
			}
			output, err := os.ReadFile(outputPath)
			if err != nil || string(output) != fmt.Sprintf("task_id=task_42\nsetup_required=%t\n", setup) {
				t.Fatalf("unexpected Actions outputs: %s (%v)", output, err)
			}
			envPath := filepath.Join(dir, "env.json")
			cleanupPath := filepath.Join(dir, "cleanup.sh")
			if setup {
				if err := os.WriteFile(envPath, []byte(`{"DB_NAME":"private-resource"}`), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(cleanupPath, []byte("delete-db \"$DB_NAME\"\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			args := []string{"submit", "--state", statePath, "--env-file", envPath, "--cleanup-file", cleanupPath}
			if err := Run(t.Context(), args, &log); err != nil {
				t.Fatal(err)
			}
			body := <-submissions
			var submitted struct {
				Message            string          `json:"message"`
				ProjectInstruction string          `json:"project_instruction"`
				Context            string          `json:"context"`
				Setup              json.RawMessage `json:"setup"`
			}
			if err := json.Unmarshal(body, &submitted); err != nil {
				t.Fatal(err)
			}
			if strings.Join(strings.Fields(submitted.Message), " ") != "fix pagination" {
				t.Errorf("message = %q", submitted.Message)
			}
			if submitted.ProjectInstruction != instruction {
				t.Errorf("project instruction = %q", submitted.ProjectInstruction)
			}
			for _, text := range []string{"Fix API", "Visible", "description", "Earlier", "discussion"} {
				if !strings.Contains(submitted.Context, text) {
					t.Errorf("missing %q in context %q", text, submitted.Context)
				}
			}
			for _, text := range []string{"secret", "<", "hidden", "trigger duplicate"} {
				if strings.Contains(submitted.Context, text) {
					t.Errorf("found %q in context %q", text, submitted.Context)
				}
			}
			if setup {
				if string(submitted.Setup) != `{"environment":{"DB_NAME":"private-resource"},"cleanup":"delete-db \"$DB_NAME\"\n"}` {
					t.Errorf("setup = %s", submitted.Setup)
				}
				if !bytes.Equal(body, <-submissions) {
					t.Fatal("automatic replay changed the submission")
				}
			} else if submitted.Setup != nil {
				t.Errorf("follow-up sent setup: %s", submitted.Setup)
			}
			if err := Run(t.Context(), []string{"submit", "--state", statePath}, &log); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(body, <-submissions) || inits.Load() != 1 {
				t.Fatal("replay changed the submission or reserved again")
			}
			for _, text := range []string{"test-key", "private-resource", "delete-db", "pagination", "Use make test"} {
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

func TestNewIssueRejectsInvalidRepositoryDirective(t *testing.T) {
	for _, directive := range []string{"repo:", "repo: org/..", "repo: org/code\nrepo: org/other"} {
		t.Run(directive, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/owner/repo/issues/42/comments":
					fmt.Fprint(w, "[]")
				case "/tasks/init":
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
			t.Setenv("ABI_BOT_LOGIN", "abiline-bot")
			statePath := filepath.Join(t.TempDir(), "state.json")
			err := run(t.Context(), []string{"init", "--state", statePath}, io.Discard, githubTestClient(t, server.URL))
			if err == nil || !strings.Contains(err.Error(), "repo: owner/repo") {
				t.Fatalf("init error = %v; want a repository directive error", err)
			}
		})
	}
}

func TestIssueSourceDirectiveRequiresStandalonePlainText(t *testing.T) {
	tests := []struct {
		body    string
		message string
		source  string
	}{
		{
			body:    "@abi\nrepo: org/repo\nAdd tests",
			message: "Add tests",
			source:  "org/repo",
		},
		{
			body:    "@abi show this example\n\n```yaml\nrepo: org/repo\n```",
			message: "show this example\n\n```yaml\nrepo: org/repo\n```",
		},
		{
			body:    "@abi document `config\nrepo: org/repo\n`",
			message: "document `config\nrepo: org/repo\n`",
		},
		{
			body:    "@abi repo: org/repo",
			message: "repo: org/repo",
		},
		{
			body:    "@abi add tests\n\n<!-- note\nrepo: org/repo\n-->",
			message: "add tests",
		},
	}
	for _, tt := range tests {
		t.Run(tt.body, func(t *testing.T) {
			body, sources := splitIssueSource(plainText(tt.body))
			if got := commandText(body, "abi"); got != tt.message {
				t.Errorf("message = %q; want %q", got, tt.message)
			}
			if tt.source == "" && len(sources) != 0 ||
				tt.source != "" && (len(sources) != 1 || sources[0] != tt.source) {
				t.Errorf("sources = %q; want %q", sources, tt.source)
			}
		})
	}
}

func TestIssueDispatchSkipsWithoutCredentials(t *testing.T) {
	tests := []struct{ author, body string }{
		{"alice", "thanks @abi"},
		{"alice", "@abigail do work"},
		{"alice", "<details>@abi hidden</details>"},
		{"alice", "@abi <!-- empty -->"},
		{"Abiline-Bot", "@abi do work"},
	}
	for _, tt := range tests {
		t.Run(tt.body+tt.author, func(t *testing.T) {
			event := fmt.Sprintf(`{"action":"created","repository":{"full_name":"owner/repo"},"issue":{"number":42},
				"comment":{"id":123,"user":{"login":%q},"body":%q}}`, tt.author, tt.body)
			setEvent(t, "issue_comment", event)
			t.Setenv("ABI_AGENT_API_KEY", "")
			t.Setenv("ABI_GH_TOKEN", "")
			t.Setenv("ABI_BOT_LOGIN", "abiline-bot")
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
		if got := plainText(tt.input); got != tt.want {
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
		if got := command(tt.input, "abi"); got != tt.want {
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
