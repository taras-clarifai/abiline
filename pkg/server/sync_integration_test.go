//go:build integration

package server

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"gitlab.com/intmaker/abiline/pkg/runner"
)

func TestIntegrationSyncSubmodules(t *testing.T) {
	ctx := t.Context()
	service, draft := publishedDraftFixture(t)
	task, err := service.store.GetTaskByID(ctx, draft.Load().ID)
	if err != nil {
		t.Fatal(err)
	}
	space := service.workspace(task)
	space.Submodules = true
	space.GitCommand = []string{"/bin/sh", "-ec", `test -z "${GIT_CONFIG_COUNT-}"; exec /usr/bin/git "$@"`, "git"}
	remote := space.Remote
	fixtureGit(t, remote, "checkout", "-b", "update", task.Branch)
	module, nested := localRepository(t), localRepository(t)
	commit := func(path string) {
		t.Helper()
		fixtureGit(t, path, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-am", "Update dependency")
	}
	for _, pair := range [][2]string{{module, nested}, {remote, module}} {
		fixtureGit(t, pair[0], "-c", "protocol.file.allow=always", "submodule", "add", pair[1], "dep")
		commit(pair[0])
	}
	moduleHead := func() string {
		t.Helper()
		fixtureGit(t, remote, "branch", "-f", task.Branch, "HEAD")
		head, err := space.RemoteHead(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		return head
	}
	head := moduleHead()
	if err := space.SyncHead(ctx, "private-token", syncTarget(task, head)); !errors.Is(err, runner.ErrSubmodules) {
		t.Fatalf("local file submodule: %v", err)
	}
	if changed, err := space.HasChanges(ctx); err != nil || changed {
		t.Fatalf("failed submodule fetch changed workspace: %v, %v", changed, err)
	}
	allowFixtureSubmodules(t)
	local := filepath.Join(space.Path, "dep")
	if err := os.MkdirAll(filepath.Join(space.Path, ".git", "info"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(space.Path, ".git", "info", "exclude"), []byte("dep/\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(local, 0700); err != nil {
		t.Fatal(err)
	}
	private := filepath.Join(local, "private")
	if err := os.WriteFile(private, []byte("local"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := space.SyncHead(ctx, "private-token", syncTarget(task, head)); !errors.Is(err, runner.ErrUnpublishedWorkspace) {
		t.Fatalf("existing ignored directory: %v", err)
	}
	if err := os.Remove(private); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(local); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"base\n", "new pin\n"} {
		if want != "base\n" {
			if err := os.WriteFile(filepath.Join(remote, "dep", "README"), []byte(want), 0600); err != nil {
				t.Fatal(err)
			}
			commit(filepath.Join(remote, "dep"))
			fixtureGit(t, filepath.Join(remote, "dep"), "push", "origin", "HEAD:refs/heads/update")
			commit(remote)
			head = moduleHead()
		}
		if err := space.SyncHead(ctx, "private-token", syncTarget(task, head)); err != nil {
			t.Fatal(err)
		}
		for name, content := range map[string]string{"dep/README": want, "dep/dep/README": "base\n"} {
			data, err := os.ReadFile(filepath.Join(space.Path, name))
			if err != nil || string(data) != content {
				t.Fatalf("%s = %q, want %q (%v)", name, data, content, err)
			}
		}
		space.Expected, space.Published = head, head
		if _, err := space.ReuseHead(ctx); err != nil {
			t.Fatal(err)
		}
	}
	fixtureGit(t, remote, "rm", "-f", "dep")
	commit(remote)
	if err := space.SyncHead(ctx, "private-token", syncTarget(task, moduleHead())); !errors.Is(err, runner.ErrSubmoduleRemoval) {
		t.Fatalf("unexpected submodule removal result: %v", err)
	}
	if changed, err := space.HasChanges(ctx); err != nil || changed {
		t.Fatalf("submodule removal changed workspace: %v, %v", changed, err)
	}
	if err := os.Rename(local, filepath.Join(space.Path, ".git", "missing-dep")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(local, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := space.ReuseHead(ctx); !errors.Is(err, runner.ErrSubmodules) {
		t.Fatalf("missing dependency at reuse: %v", err)
	}
}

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
				if err := space.SyncHead(ctx, "", syncTarget(task, first)); err != nil {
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
				if err := space.SyncHead(ctx, "", syncTarget(task, head)); err == nil {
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
			} else if err := space.SyncHead(ctx, "", syncTarget(task, head)); err != nil {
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
