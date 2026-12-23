//go:build integration

package server

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-github/v93/github"
	"gitlab.com/intmaker/abiline/pkg/db"
	"gitlab.com/intmaker/abiline/pkg/runner"
)

func githubAppService(t *testing.T, fixture *Service, cfg *Config) *Service {
	t.Helper()
	baseURL := fixture.provider.(*githubHost).github.BaseURL()
	host, err := newGitHubHost(cfg, fixture.logger, github.WithURLs(&baseURL, nil))
	if err != nil {
		t.Fatal(err)
	}
	s, err := newService(cfg, fixture.store, host, fixture.logger)
	if err != nil {
		t.Fatal(err)
	}
	s.remoteURL = fixture.remoteURL
	return s
}

func TestIntegrationGitHubAppCommentRetry(t *testing.T) {
	t.Setenv("GITHUB_PAT", "")
	configs, err := LoadConfigs(strings.NewReader(githubAppYAML(t)))
	if err != nil {
		t.Fatal(err)
	}
	var tokens, posts, lookups atomic.Int32
	fixture, store, _ := newIssueFixture(t, nil, func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/app/installations/456/access_tokens":
			fmt.Fprintf(w, `{"token":"installation-%d","expires_at":%q}`, tokens.Add(1), time.Now().Add(time.Hour).Format(time.RFC3339))
		case "/repos/owner/tracker/issues/42/comments":
			if r.Method == http.MethodPost && posts.Add(1) == 1 {
				w.WriteHeader(http.StatusUnauthorized)
				return true
			}
			if r.Header.Get("Authorization") != "Bearer installation-2" {
				t.Error("retry did not use a refreshed installation token")
			}
			if r.Method == http.MethodGet {
				lookups.Add(1)
				fmt.Fprint(w, "[]")
			} else {
				if lookups.Load() != 1 {
					t.Error("replayed comment without checking for an existing reply")
				}
				fmt.Fprint(w, `{"id":456}`)
			}
		default:
			return false
		}
		return true
	})
	s := githubAppService(t, fixture, configs[0])
	queueIssueExecution(t, s)
	ctx := t.Context()
	claim, err := s.claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.FinishExecution(ctx, db.FinishExecutionParams{
		ID:     claim.ID,
		Status: "succeeded",
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	for i, want := range []string{"pending", "delivered"} {
		if err := s.deliverComments(ctx, now+int64(i)*600); err != nil {
			t.Fatal(err)
		}
		execution, err := store.GetExecutionByEvent(ctx, db.GetExecutionByEventParams{
			TargetRepository: "owner/tracker",
			EventType:        eventIssueComment,
			EventID:          "100",
		})
		if err != nil || execution.CommentState != want || posts.Load() != int32(i+1) || tokens.Load() != int32(i+1) {
			t.Fatalf("delivery %d: state %q, %d posts, %d tokens, %v", i+1, execution.CommentState, posts.Load(), tokens.Load(), err)
		}
	}
}

func TestIntegrationGitHubAppWorkspaceSecrets(t *testing.T) {
	t.Setenv("GITHUB_PAT", "")
	configs, err := LoadConfigs(strings.NewReader(githubAppYAML(t)))
	if err != nil {
		t.Fatal(err)
	}
	var issued atomic.Int32
	fixture := workerFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/app/installations/456/access_tokens" {
			return false
		}
		fmt.Fprintf(w, `{"token":"installation-%d","expires_at":%q}`, issued.Add(1), time.Now().Add(time.Hour).Format(time.RFC3339))
		return true
	})
	s := githubAppService(t, fixture, configs[0])
	setAgentScript(t, s, "echo installation-1 > README")
	first := executeIssueFixture(t, s)
	detail := executionFailure(t, s, first.ID)
	if !strings.Contains(detail, "pending file matches a protected value") {
		t.Fatalf("initial publication: %s", detail)
	}
	history, err := s.store.GetProtectedTokens(t.Context())
	if err != nil || len(history) == 0 || strings.Contains(string(history), "installation-1") {
		t.Fatalf("missing or unprotected token history: %v", err)
	}

	reopenFixture(t, fixture)
	restarted := githubAppService(t, fixture, configs[0])
	if restarted.redact("installation-1") != "[redacted]" || issued.Load() != 1 {
		t.Error("pending feedback must redact the previous token before any API calls")
	}
	queueFollowup(t, restarted, first.TaskID, "103")
	setAgentScript(t, restarted, `printf '{"type":"text","sessionID":"%s","part":{"text":"Found %s"}}\n' "$4" "$(cat README)"`)
	second := executeNext(t, restarted, "failed")
	if issued.Load() != 2 || second.CandidateSha != "" || executionFailure(t, restarted, second.ID) != detail {
		t.Fatal("the previous installation token must still block publication after restart")
	}
	pending, err := restarted.store.ListPendingComments(t.Context(), time.Now().Unix())
	if err != nil || len(pending) != 2 {
		t.Fatalf("pending comments: %d, %v", len(pending), err)
	}
	text, err := restarted.resultText(pending[1])
	if err != nil || !strings.Contains(text, "Found [redacted]") || strings.Contains(text, "installation-1") {
		t.Fatalf("previous installation token not redacted: %v", err)
	}
	if _, err := publishWithWorkers(t, restarted, first.TaskID); err == nil || !strings.Contains(err.Error(), detail) {
		t.Fatalf("manual publication after restart: %v", err)
	}
}

func TestIntegrationGitHubAppTokenExpiry(t *testing.T) {
	t.Setenv("GITHUB_PAT", "")
	configs, err := LoadConfigs(strings.NewReader(githubAppYAML(t)))
	if err != nil {
		t.Fatal(err)
	}
	fixture, store, _ := newIssueFixture(t, nil)
	ctx := t.Context()
	history := fmt.Sprintf(`{"expired-token":1,"active-token":%d}`, time.Now().Add(time.Hour).Unix())
	if err := store.SaveProtectedTokens(ctx, fixture.cipher.Seal("protected_tokens", "1", "history", history)); err != nil {
		t.Fatal(err)
	}
	s := githubAppService(t, fixture, configs[0])
	if s.redact("expired-token active-token") != "expired-token [redacted]" {
		t.Error("only unexpired tokens should remain protected after restart")
	}
	saved, err := store.GetProtectedTokens(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pruned, err := s.cipher.Open("protected_tokens", "1", "history", saved)
	if err != nil || strings.Contains(pruned, "expired-token") || !strings.Contains(pruned, "active-token") {
		t.Fatalf("token history was not pruned: %v", err)
	}
}

func TestIntegrationGitHubAppPublication(t *testing.T) {
	t.Setenv("GITHUB_PAT", "unused-pat")
	configs, err := LoadConfigs(strings.NewReader(githubAppYAML(t)))
	if err != nil {
		t.Fatal(err)
	}
	var tokens atomic.Int32
	var draft atomic.Pointer[db.Task]
	fixture := workerFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/app/installations/456/access_tokens" {
			tokens.Add(1)
			fmt.Fprintf(w, `{"token":"installation-secret","expires_at":%q}`, time.Now().Add(time.Hour).Format(time.RFC3339))
			return true
		}
		if r.Header.Get("Authorization") != "Bearer installation-secret" {
			t.Errorf("missing installation authentication for %s", r.URL.Path)
		}
		if r.URL.Path == "/repos/owner/tracker/issues/43" {
			w.WriteHeader(http.StatusUnauthorized)
			return true
		}
		if r.URL.Path != "/repos/owner/backend/pulls" {
			return false
		}
		if r.Method == http.MethodGet {
			fmt.Fprint(w, "[]")
		} else {
			task := draft.Load()
			fmt.Fprintf(w, `{"number":12,"state":"open","draft":true,"base":{"ref":"main","repo":{"full_name":"owner/backend"}},
				"head":{"ref":%q,"sha":%q,"repo":{"full_name":"owner/backend"}}}`, task.Branch, task.ExpectedSha)
		}
		return true
	})
	s := githubAppService(t, fixture, configs[0])

	// Require the scoped installation credential even though the fixture remote is a local repository.
	dir := t.TempDir()
	header := base64.StdEncoding.EncodeToString([]byte("x-access-token:installation-secret"))
	script := `#!/bin/sh
set -eu
case " $* " in
  *" fetch "*" ` + s.remoteURL("") + ` "*|*" ls-remote "*|*" push "*)
    test "${GIT_CONFIG_KEY_0-}" = http.https://github.com/.extraHeader
    test "${GIT_CONFIG_VALUE_0-}" = "Authorization: Basic ` + header + `"
    ;;
esac
exec /usr/bin/git "$@"
`
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	setAgentScript(t, s, `test -z "${GITHUB_PAT+x}${GIT_CONFIG_COUNT+x}"
echo update > README`)
	execution := executeIssueFixture(t, s)
	if execution.Status != "publishing" {
		t.Fatalf("expected a publication candidate, got %s", execution.Status)
	}
	task, err := s.store.GetTaskByID(t.Context(), execution.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	task.ExpectedSha = execution.CandidateSha
	draft.Store(&task)
	if err := s.publishPending(t.Context(), time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	published, err := s.store.GetTaskByID(t.Context(), task.ID)
	if err != nil || published.PullNumber.Int64 != 12 || published.PublishedSha != execution.CandidateSha || tokens.Load() != 1 {
		t.Fatalf("published PR %d with %d tokens: %v", published.PullNumber.Int64, tokens.Load(), err)
	}
	if s.redact("installation-secret unused-pat") != "[redacted] [redacted]" {
		t.Error("provider credentials exposed in feedback")
	}
	space := s.workspace(published)
	env, err := s.prepareExecutionEnvironment(t.Context(), space, published)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.issue(t.Context(), "owner/tracker", 43); err == nil || !s.retryable(err) {
		t.Fatal("publication must be able to retry a rejected installation token during validation")
	}
	if s.redact("installation-secret") != "[redacted]" {
		t.Error("feedback exposed the rejected token")
	}
	if err := os.WriteFile(filepath.Join(space.Path, "README"), []byte("installation-secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.prepareCandidate(t.Context(), "next", space, env); !errors.Is(err, runner.ErrUnsafeChanges) {
		t.Fatalf("expected publication to block the credential used at checkout: %v", err)
	}
}
