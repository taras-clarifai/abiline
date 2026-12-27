//go:build integration

package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func commitModule(t *testing.T, dir, message string) {
	t.Helper()
	fixtureGit(t, dir, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-am", message, "--allow-empty")
}

func TestIntegrationRefreshSubmoduleRefs(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	w := Workspace{
		Path:       filepath.Join(root, "checkout"),
		Repository: filepath.Join(root, "controller"),
		Remote:     buildWorkspaceWithNestedSubmoduleFixture(t),
		GitBase:    "https://github.com",
		Branch:     "task",
		BaseBranch: "main",
		Submodules: true,
		GitCommand: []string{"/bin/sh", "-ec", `test -z "${GIT_CONFIG_COUNT-}"; exec /usr/bin/git "$@"`, "git"},
	}
	module := fixtureGitOutput(t, w.Remote, "config", "-f", ".gitmodules", "submodule.dep.url")
	nested := fixtureGitOutput(t, module, "config", "-f", ".gitmodules", "submodule.dep.url")
	fixtureGit(t, module, "branch", "obsolete")
	fixtureGit(t, module, "branch", "release")
	fixtureGit(t, w.Remote, "config", "-f", ".gitmodules", "submodule.dep.url", "file://"+module)
	fixtureGit(t, w.Remote, "config", "-f", ".gitmodules", "submodule.dep.shallow", "true")
	commitModule(t, w.Remote, "Recommend a shallow clone")
	head, err := w.Create(ctx, "controller-only")
	if err != nil {
		t.Fatal(err)
	}
	w.Expected = head
	local := filepath.Join(w.Path, "dep")
	check := func(repo, ref, want string) {
		t.Helper()
		if got := fixtureGitOutput(t, repo, "rev-parse", ref); got != want {
			t.Fatalf("%s %s = %s, want %s", repo, ref, got, want)
		}
	}
	pin := fixtureGitOutput(t, module, "rev-parse", "HEAD")
	check(local, "origin/release", pin)
	if err := w.RefreshSubmoduleRefs(ctx, "controller-only"); err != nil {
		t.Fatal(err)
	}
	// A previous run's Git config and edits must never supply the authenticated remote.
	fixtureGit(t, local, "remote", "set-url", "origin", "/missing")
	fixtureGit(t, w.Path, "config", "-f", ".gitmodules", "submodule.dep.url", "/missing")
	fixtureGit(t, w.Path, "add", ".gitmodules")
	fixtureGit(t, local, "symbolic-ref", "refs/remotes/origin/obsolete", "refs/heads/main")
	fixtureGit(t, local, "symbolic-ref", "refs/remotes/origin/release", "refs/heads/main")
	if err := os.WriteFile(filepath.Join(local, "README"), []byte("pending"), 0600); err != nil {
		t.Fatal(err)
	}
	before, err := w.hookState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, module, "branch", "-D", "obsolete")
	for _, branch := range []string{"release", "main"} {
		fixtureGit(t, module, "checkout", branch)
		commitModule(t, module, "Advance "+branch)
		commitModule(t, nested, "Advance nested")
		if err := w.RefreshSubmoduleRefs(ctx, "controller-only"); err != nil {
			t.Fatal(err)
		}
		tip := fixtureGitOutput(t, module, "rev-parse", "HEAD")
		check(local, "origin/"+branch, tip)
		check(local, "origin/HEAD", tip)
		check(local, "main", pin)
		check(local, "HEAD", pin)
		check(filepath.Join(local, "dep"), "origin/main", fixtureGitOutput(t, nested, "rev-parse", "main"))
		if stale := fixtureGitOutput(t, local, "for-each-ref", "refs/remotes/origin/obsolete"); stale != "" {
			t.Fatalf("deleted remote branch remains: %s", stale)
		}
		if after, err := w.hookState(ctx); err != nil || after != before {
			t.Fatalf("refresh changed the checkout or index: %v", err)
		}
	}
	w.TokenSource = func(context.Context) (string, error) { return "", context.DeadlineExceeded }
	if err := w.RefreshSubmoduleRefs(ctx, "ignored"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("missing rotating credentials: %v", err)
	}
	w.Submodules = false
	if err := w.RefreshSubmoduleRefs(ctx, "ignored"); err != nil {
		t.Fatalf("disabled task attempted a refresh: %v", err)
	}
}

func TestIntegrationRefreshIncrementalPacks(t *testing.T) {
	w := publishedSubmoduleWorkspace(t)
	module := fixtureGitOutput(t, w.Remote, "config", "-f", ".gitmodules", "submodule.dep.url")
	local := filepath.Join(w.Path, "dep")
	packed := func() int {
		t.Helper()
		stats := fixtureGitOutput(t, local, "count-objects", "-v")
		_, rest, _ := strings.Cut(stats, "in-pack: ")
		count, _, _ := strings.Cut(rest, "\n")
		n, err := strconv.Atoi(count)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := packed()
	for i := 1; i <= 5; i++ {
		commitModule(t, module, "Advance branch")
		if err := w.RefreshSubmoduleRefs(t.Context(), ""); err != nil {
			t.Fatal(err)
		}
		if got := fixtureGitOutput(t, local, "rev-parse", "origin/main"); got != fixtureGitOutput(t, module, "rev-parse", "HEAD") {
			t.Fatalf("stale tip on refresh %d: %s", i, got)
		}
		if added := packed() - before; added > i {
			t.Fatalf("imported %d packed objects for %d empty commits", added, i)
		}
	}
}

func nestedSubmoduleWorkspace(t *testing.T) (Workspace, string, string) {
	t.Helper()
	root := t.TempDir()
	w := Workspace{
		Path:       filepath.Join(root, "checkout"),
		Repository: filepath.Join(root, "controller"),
		Remote:     buildWorkspaceWithNestedSubmoduleFixture(t),
		Branch:     "task",
		BaseBranch: "main",
		Submodules: true,
		GitCommand: []string{"/usr/bin/git"},
	}
	module := fixtureGitOutput(t, w.Remote, "config", "-f", ".gitmodules", "submodule.dep.url")
	nested := fixtureGitOutput(t, module, "config", "-f", ".gitmodules", "submodule.dep.url")
	head, err := w.Create(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	w.Expected = head
	return w, module, nested
}

func TestIntegrationAdvanceNestedSubmoduleOffline(t *testing.T) {
	ctx := t.Context()
	w, module, nested := nestedSubmoduleWorkspace(t)
	commitModule(t, nested, "New nested pin")
	fixtureGit(t, module, "submodule", "update", "--remote", "--checkout")
	commitModule(t, module, "Update nested pin")
	commitModule(t, nested, "Ahead of the pin")
	if err := w.RefreshSubmoduleRefs(ctx, ""); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, w.Path, "-c", "protocol.allow=never", "submodule", "update", "--remote", "--no-fetch", "--checkout")
	fixtureGit(t, w.Path, "-c", "protocol.allow=never", "submodule", "foreach", "git submodule update --recursive --no-fetch --checkout")
	candidate, changed, err := w.Candidate(ctx, "advance", "", nil)
	if err != nil || !changed {
		t.Fatalf("candidate: changed=%t, err=%v", changed, err)
	}
	w.Expected = candidate
	if _, err := w.ReuseHead(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationRefreshShallowSubmodule(t *testing.T) {
	allowLocalFileProtocol(t)
	parent, module := localRepositoryFixture(t), localRepositoryFixture(t)
	fixtureGit(t, module, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-m", "New pin")
	fixtureGit(t, parent, "submodule", "add", "file://"+module, "dep")
	fixtureGit(t, parent, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "Pin dependency")
	w := Workspace{
		Path:       t.TempDir(),
		Repository: t.TempDir(),
		Remote:     parent,
		Expected:   fixtureGitOutput(t, parent, "rev-parse", "HEAD"),
		Submodules: true,
		GitCommand: []string{"/usr/bin/git"},
	}
	fixtureGit(t, w.Repository, "clone", "--bare", parent, ".")
	fixtureGit(t, w.Path, "clone", "--recursive", "--shallow-submodules", parent, ".")
	fixtureGit(t, module, "branch", "release", "HEAD^")
	if err := w.RefreshSubmoduleRefs(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, w.Path, "-C", "dep", "cat-file", "-e", "origin/release^{commit}")
}
