//go:build integration

package server

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestIntegrationInterruptedHeadSync(t *testing.T) {
	for _, mode := range []string{"fast forward", "rebase", "unignored file", "unpublished commit"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			service, draft := publishedDraftFixture(t)
			task, err := service.store.GetTaskByID(ctx, draft.Load().ID)
			if err != nil {
				t.Fatal(err)
			}
			space := service.workspace(task)
			remote := space.Remote
			if mode != "rebase" {
				fixtureGit(t, remote, "checkout", "-b", "update", task.Branch)
			}
			update := func(name, content string) string {
				t.Helper()
				if err := os.WriteFile(filepath.Join(remote, name), []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
				fixtureGit(t, remote, "add", name)
				fixtureGit(t, remote, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "External update")
				fixtureGit(t, remote, "branch", "-f", task.Branch, "HEAD")
				head, err := space.RemoteHead(ctx, "")
				if err != nil {
					t.Fatal(err)
				}
				return head
			}
			head := update("README", "external\n")
			if mode == "unignored file" {
				first := update(".gitignore", "cache\n")
				if err := space.SyncHead(ctx, "", first); err != nil {
					t.Fatal(err)
				}
				if err := service.recordPublishedHead(ctx, task.ID, first); err != nil {
					t.Fatal(err)
				}
				space.Expected, space.Published = first, first
				cache := filepath.Join(space.Path, "cache")
				if err := os.WriteFile(cache, []byte("local"), 0600); err != nil {
					t.Fatal(err)
				}
				head = update(".gitignore", "")
				if err := space.SyncHead(ctx, "", head); err == nil {
					t.Fatal("accepted newly visible file")
				}
				if _, _, err := service.prepare(ctx, task.ID); err == nil {
					t.Fatal("recovered a dirty workspace")
				}
				if data, err := os.ReadFile(cache); err != nil || string(data) != "local" {
					t.Fatalf("local file changed: %q, %v", data, err)
				}
				if err := os.Remove(cache); err != nil {
					t.Fatal(err)
				}
			} else if err := space.SyncHead(ctx, "", head); err != nil {
				t.Fatal(err)
			}
			// Reopen with checkout completed but the new head not yet recorded in SQLite.
			reopenFixture(t, service)
			updated := task
			updated.PublishedSha = head
			draft.Store(&updated)
			if mode == "unpublished commit" {
				fixtureGit(t, space.Path, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-m", "Private")
			}
			body := fmt.Sprintf(`{"task_id":%q,"target":{"repository":"owner/tracker","type":"issue","number":42},
				"event":{"type":"issue_comment","id":"103"},"message":"Follow up"}`, task.ID)
			if got := post(service.routes(), "/tasks", "key", body); got.Code != http.StatusAccepted {
				t.Fatalf("follow-up: %d %s", got.Code, got.Body)
			}
			setAgentScript(t, service, `test "$(cat README)" = external`)
			claim, err := service.claim(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := service.execute(ctx, claim.ID); err != nil {
				t.Fatal(err)
			}
			stored, err := service.store.GetTaskByID(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			execution, err := service.store.GetExecutionByID(ctx, claim.ID)
			if err != nil {
				t.Fatal(err)
			}
			want := "succeeded"
			if mode == "unpublished commit" {
				want, head = "failed", task.PublishedSha
			}
			if execution.Status != want || stored.ExpectedSha != head || stored.PublishedSha != head || stored.SessionID != task.SessionID {
				t.Fatalf("after recovery: status=%q expected=%q published=%q, want %q at %q", execution.Status, stored.ExpectedSha, stored.PublishedSha, want, head)
			}
		})
	}
}
