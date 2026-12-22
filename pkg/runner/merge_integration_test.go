//go:build integration

package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func publishedSubmoduleWorkspace(t *testing.T) Workspace {
	t.Helper()
	root := t.TempDir()
	w := Workspace{
		Path:       filepath.Join(root, "checkout"),
		Repository: filepath.Join(root, "controller"),
		Remote:     buildWorkspaceWithSubmoduleFixture(t),
		GitBase:    "https://github.com",
		Branch:     "topic",
		BaseBranch: "topic",
		Submodules: true,
		GitCommand: []string{"/bin/sh", "-ec", `test -z "${GIT_CONFIG_COUNT-}"; exec /usr/bin/git "$@"`, "git"},
	}
	fixtureGit(t, w.Remote, "branch", w.Branch)
	head, err := w.Create(t.Context(), "controller-only")
	if err != nil {
		t.Fatal(err)
	}
	w.Expected, w.Published = head, head
	return w
}

func TestIntegrationMergeSubmodulePin(t *testing.T) {
	ctx := t.Context()
	w := publishedSubmoduleWorkspace(t)
	dep := filepath.Join(w.Remote, "dep")
	fixtureGit(t, dep, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-m", "New pin")
	pin := fixtureGitOutput(t, dep, "rev-parse", "HEAD")
	fixtureGit(t, w.Remote, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-am", "Update pin")
	base := fixtureGitOutput(t, w.Remote, "rev-parse", "HEAD")
	authorize := func(context.Context, string) error { return nil }
	if _, err := w.MergeBase(ctx, "controller-only", "main", base, authorize); !errors.Is(err, ErrSubmodules) {
		t.Fatalf("unavailable pin: %v", err)
	}
	if got, err := w.RemoteHead(ctx, ""); err != nil || got != w.Published {
		t.Fatalf("published unavailable pin: %s (%v)", got, err)
	}
	fixtureGit(t, dep, "push", "origin", "HEAD:refs/heads/update")
	head, err := w.MergeBase(ctx, "controller-only", "main", base, authorize)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := w.RemoteHead(ctx, ""); err != nil || got != head {
		t.Fatalf("remote head %s, want %s (%v)", got, head, err)
	}
	if got := fixtureGitOutput(t, w.Remote, "rev-parse", "topic:dep"); got != pin {
		t.Fatalf("published pin %s, want %s", got, pin)
	}
	if got := fixtureGitOutput(t, filepath.Join(w.Path, "dep"), "rev-parse", "HEAD"); got != pin {
		t.Fatalf("checked out %s, want %s", got, pin)
	}
}

func TestIntegrationMergeAddedSubmoduleCancellation(t *testing.T) {
	ctx := t.Context()
	w := publishedSubmoduleWorkspace(t)
	fixtureGit(t, w.Remote, "submodule", "add", localRepositoryFixture(t), "newdep")
	fixtureGit(t, w.Remote, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "New dependency")
	fixtureGit(t, w.Remote, "branch", "release")
	head, err := w.MergeBase(ctx, "controller-only", "release", "", func(context.Context, string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	w.Expected, w.Published = head, head
	if err := w.ClearSync(ctx, head); err != nil {
		t.Fatal(err)
	}
	dep := filepath.Join(w.Path, "newdep")
	if err := os.WriteFile(filepath.Join(dep, "draft"), []byte("draft"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := w.ShelveChanges(ctx, "cancelled"); err != nil {
		t.Fatal(err)
	}
	if got, err := w.ReuseHead(ctx); err != nil || got != head {
		t.Fatalf("after cancellation: %s (%v)", got, err)
	}
	if got := fixtureGitOutput(t, dep, "show", "stash^3:draft"); got != "draft" {
		t.Fatalf("lost submodule draft: %s", got)
	}
}
