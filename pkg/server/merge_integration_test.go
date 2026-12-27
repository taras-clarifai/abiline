//go:build integration

package server

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gitlab.com/intmaker/abiline/pkg/runner"
)

func TestIntegrationMergeBase(t *testing.T) {
	for _, mode := range []string{"merge", "merge only", "review", "conflict", "push rejected", "checkout blocked", "agent error", "restart", "manual publish", "unsafe edit", "up to date", "unpublished", "auto-merge"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			var current atomic.Pointer[runner.Workspace]
			s, draft := publishedDraftFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
				if mode == "auto-merge" && r.URL.Path == "/repos/owner/backend/pulls/12" {
					space := current.Load()
					fmt.Fprintf(w, `{"number":12,"state":"open","auto_merge":{},"base":{"ref":"main","repo":{"full_name":"owner/backend"}},
						"head":{"ref":%q,"sha":%q,"repo":{"full_name":"owner/backend"}}}`, space.Branch, space.Published)
					return true
				}
				if r.URL.Path == "/repos/owner/backend/pulls/12/reviews/300" {
					fmt.Fprintf(w, `{"id":300,"user":{"login":"maintainer"},"state":"COMMENTED",
						"body":"@abi Follow up\nabi-merge: true","commit_id":%q,"submitted_at":"2026-01-01T00:00:00Z"}`, current.Load().Published)
					return true
				}
				if r.URL.Path != "/repos/owner/backend/issues/comments/200" {
					return false
				}
				fmt.Fprint(w, `{"id":200,"user":{"login":"maintainer"},"body":"@abi Follow up\nabi-merge: true",
					"issue_url":"https://api.github.com/repos/owner/backend/issues/12"}`)
				return true
			}, liveDraftHead(t, &current))
			task, err := s.store.GetTaskByID(ctx, draft.Load().ID)
			if err != nil {
				t.Fatal(err)
			}
			space := s.workspace(task)
			current.Store(&space)
			if mode != "up to date" {
				name := ".env.production"
				if mode == "conflict" {
					name = "README"
				}
				if err := os.WriteFile(filepath.Join(space.Remote, name), []byte("upstream\n"), 0600); err != nil {
					t.Fatal(err)
				}
				fixtureGit(t, space.Remote, "add", name)
				fixtureGit(t, space.Remote, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "Upstream")
			}
			event := `{"type":"issue_comment","id":"200"}`
			if mode == "review" {
				event = fmt.Sprintf(`{"type":"pull_request_review","id":"300","head_sha":%q}`, task.PublishedSha)
			}
			body := fmt.Sprintf(`{"task_id":%q,"target":{"repository":"owner/backend","type":"pull_request","number":12},
				"event":%s,"message":"Follow up"}`, task.ID, event)
			if got := post(s.routes(), "/tasks", "key", body); got.Code != http.StatusAccepted {
				t.Fatal(got.Body.String())
			}
			switch mode {
			case "unpublished":
				path := filepath.Join(space.Path, "README")
				if err := os.WriteFile(path, []byte("partial"), 0600); err != nil {
					t.Fatal(err)
				}
				setAgentScript(t, s, "echo overwritten > README")
				failed := executeNext(t, s, "failed")
				if detail := executionFailure(t, s, failed.ID); !strings.Contains(detail, "without `abi-merge: true`") {
					t.Fatalf("missing retry instructions: %q", detail)
				}
				if head, err := space.RemoteHead(ctx, ""); err != nil || head != task.PublishedSha {
					t.Fatalf("merged over unpublished work: %s (%v)", head, err)
				}
				queueFollowup(t, s, task.ID, "103")
				setAgentScript(t, s, `test "$(cat README)" = partial`)
				executeNext(t, s, "publishing")
			case "restart":
				claim, err := s.claim(ctx)
				if err != nil {
					t.Fatal(err)
				}
				head, err := space.MergeBase(ctx, "", task.BaseBranch, "", func(context.Context, string) error { return nil })
				if err != nil {
					t.Fatal(err)
				}
				reopenFixture(t, s)
				s.bootID = "after-reboot"
				if err := s.Recover(ctx); err != nil {
					t.Fatal(err)
				}
				interrupted, err := s.store.GetExecutionByID(ctx, claim.ID)
				if err != nil || interrupted.Status != "failed" {
					t.Fatalf("interrupted execution: %s (%v)", interrupted.Status, err)
				}
				_, recovered, err := s.prepare(ctx, task.ID)
				if err != nil || head == "" || recovered.PublishedSha != head || recovered.ExpectedSha != head {
					t.Fatalf("recovered published=%s expected=%s, want %s (%v)", recovered.PublishedSha, recovered.ExpectedSha, head, err)
				}
				if remote, err := space.RemoteHead(ctx, ""); err != nil || remote != head {
					t.Fatalf("remote after restart: %s (%v)", remote, err)
				}
			case "manual publish":
				setAgentScript(t, s, "echo followup > changes\nexit 1")
				executeNext(t, s, "failed")
				sha, err := publishWithWorkers(t, s, task.ID)
				if err != nil || sha == "" {
					t.Fatalf("manual publication: %s (%v)", sha, err)
				}
				fixtureGit(t, space.Remote, "merge-base", "--is-ancestor", task.BaseBranch, sha)
				fixtureGit(t, space.Remote, "cat-file", "-e", sha+":changes")
			case "checkout blocked":
				path := filepath.Join(space.Path, ".env.production")
				if err := os.MkdirAll(filepath.Join(space.Path, ".git", "info"), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(space.Path, ".git", "info", "exclude"), []byte(".env.production\n"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("local"), 0600); err != nil {
					t.Fatal(err)
				}
				setAgentScript(t, s, "touch ran")
				executeNext(t, s, "failed")
				if data, err := os.ReadFile(path); err != nil || string(data) != "local" {
					t.Fatalf("lost local file: %q, %v", data, err)
				}
				if got, err := space.ReuseHead(ctx); err != nil || got != space.Expected {
					t.Fatalf("checkout: %s (%v)", got, err)
				}
				if head, err := space.RemoteHead(ctx, ""); err != nil || head == task.PublishedSha {
					t.Fatalf("remote head: %s (%v)", head, err)
				}
				comments, err := s.store.ListPendingComments(ctx, time.Now().Unix())
				if err != nil || len(comments) != 2 {
					t.Fatalf("missing result: %d (%v)", len(comments), err)
				}
				if text, err := s.resultText(comments[1]); err != nil || !strings.Contains(text, "Pushed the base branch merge") {
					t.Fatalf("unexpected result: %s (%v)", text, err)
				}
			case "conflict", "push rejected", "agent error", "auto-merge":
				setAgentScript(t, s, "exit 1")
				if mode == "push rejected" {
					fixtureGit(t, space.Remote, "config", "receive.denyCurrentBranch", "refuse")
					fixtureGit(t, space.Remote, "checkout", task.Branch)
				}
				if mode != "agent error" {
					setAgentScript(t, s, "touch ran")
				}
				failed := executeNext(t, s, "failed")
				result, err := s.store.GetPublicationResult(ctx, failed.ID)
				if err != nil {
					t.Fatal(err)
				}
				detail, err := s.cipher.Open("executions", failed.ID, "error", result.Error)
				if err != nil || mode == "conflict" && !strings.Contains(detail, runner.ErrMergeConflict.Error()) {
					t.Fatalf("unexpected failure: %q, %v", detail, err)
				}
				if mode == "auto-merge" && !strings.Contains(detail, "auto-merge") {
					t.Fatalf("unexpected base merge failure: %q", detail)
				}
				stored, err := s.store.GetTaskByID(ctx, task.ID)
				if err != nil {
					t.Fatal(err)
				}
				head, err := space.RemoteHead(ctx, "")
				if err != nil || (head != task.PublishedSha) != (mode == "agent error") ||
					stored.PublishedSha != head || stored.ExpectedSha != head {
					t.Fatalf("remote=%s published=%s expected=%s, %v", head, stored.PublishedSha, stored.ExpectedSha, err)
				}
				if got, err := s.workspace(stored).ReuseHead(ctx); err != nil || got != head {
					t.Fatalf("checkout: %q, %v", got, err)
				}
			case "up to date", "merge only":
				setAgentScript(t, s, ":")
				run := executeNext(t, s, "succeeded")
				head, err := space.RemoteHead(ctx, "")
				if err != nil || (head != task.PublishedSha) != (mode == "merge only") {
					t.Fatalf("remote head: %s (%v)", head, err)
				}
				comments, err := s.store.ListPendingComments(ctx, time.Now().Unix())
				if err != nil || len(comments) != 2 || comments[1].ID != run.ID {
					t.Fatalf("missing result comment: %d (%v)", len(comments), err)
				}
				text, err := s.resultText(comments[1])
				if err != nil || strings.Contains(text, "Pushed the base branch merge") != (mode == "merge only") {
					t.Fatalf("unexpected result: %s (%v)", text, err)
				}
			case "unsafe edit":
				setAgentScript(t, s, `echo private > .env.production
git -c user.name=Agent -c user.email=agent@example.invalid commit -am "Private edit"`)
				executeNext(t, s, "failed")
				if _, err := publishWithWorkers(t, s, task.ID); err == nil || !strings.Contains(err.Error(), "unpublished commit changes a restricted path") {
					t.Fatalf("unsafe manual publication: %v", err)
				}
			default:
				setAgentScript(t, s, `test "$(git rev-parse HEAD)" = "$(git ls-remote origin "refs/heads/$(git branch --show-current)" | cut -f1)"
test "$(cat .env.production)" = upstream
test "$(cat README)" = changed
echo followup > changes`)
				next := executeNext(t, s, "publishing")
				if err := s.publishPending(ctx, time.Now().Unix()); err != nil {
					t.Fatal(err)
				}
				if head, err := space.RemoteHead(ctx, ""); err != nil || head != next.CandidateSha {
					t.Fatalf("remote head: %s (%v)", head, err)
				}
				fixtureGit(t, space.Remote, "merge-base", "--is-ancestor", task.BaseBranch, next.CandidateSha)
				fixtureGit(t, space.Remote, "merge-base", "--is-ancestor", task.PublishedSha, next.CandidateSha)
			}
		})
	}
}
