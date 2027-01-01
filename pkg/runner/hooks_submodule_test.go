//go:build integration

package runner

import (
	"crypto/sha256"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestIntegrationHookSubmoduleState(t *testing.T) {
	ctx := t.Context()
	worktree := buildWorkspaceWithSubmoduleFixture(t)
	space := Workspace{
		Path:       worktree,
		Branch:     "main",
		Submodules: true,
		GitCommand: []string{"/usr/bin/git"},
	}
	noOpHook := writeHookScript(t, "exit 0\n")

	cleanHash, err := space.hookState(ctx)
	if err != nil {
		t.Fatalf("clean workspace hookState should succeed, got %v", err)
	}
	if cleanHash == ([sha256.Size]byte{}) {
		t.Fatal("clean workspace hookState returned a zero hash")
	}
	if err := space.Hook(ctx, []string{"/bin/sh", "-s"}, noOpHook, nil); err != nil {
		t.Fatalf("no-op hook on a clean submodule workspace should succeed, got %v", err)
	}

	// Reproduce the exact trigger from the bug report: legitimate agent work
	// inside the submodule (tracked modification plus untracked file). Before
	// the fix, `git status --untracked-files=all --ignored` reported a single
	// " M dep" entry, hashHookFile Lstat-ed the directory and returned
	// ErrHookChanges, so the before-snapshot failed and the task wedged.
	if err := os.WriteFile(filepath.Join(worktree, "dep", "README"), []byte("modified\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, "dep", "untracked"), []byte("local\n"), 0600); err != nil {
		t.Fatal(err)
	}

	dirtyHash, err := space.hookState(ctx)
	if err != nil {
		t.Fatalf("dirty submodule hookState should succeed instead of returning ErrHookChanges for the submodule directory, got %v", err)
	}
	if dirtyHash == cleanHash {
		t.Fatal("dirty submodule hookState hash should differ from the clean hash so pre-existing state is captured")
	}
	if err := space.Hook(ctx, []string{"/bin/sh", "-s"}, noOpHook, nil); err != nil {
		t.Fatalf("no-op hook on a workspace with agent-modified submodule content should not fail, got %v", err)
	}

	// Guard preservation: a hook that mutates the submodule working tree
	// (without moving the submodule HEAD) must still be detected as a hook
	// change so the runner can prove the hook did not modify the checkout.
	mutateSubmodule := writeHookScript(t, "printf hook-change > dep/injected\n")
	if err := space.Hook(ctx, []string{"/bin/sh", "-s"}, mutateSubmodule, nil); !errors.Is(err, ErrHookChanges) {
		t.Fatalf("hook modifying a submodule file should return ErrHookChanges, got %v", err)
	}
	if err := os.Remove(filepath.Join(worktree, "dep", "injected")); err != nil {
		t.Fatal(err)
	}
	if err := space.Hook(ctx, []string{"/bin/sh", "-s"}, noOpHook, nil); err != nil {
		t.Fatalf("no-op hook should succeed after removing the hook-caused submodule file, got %v", err)
	}

	// Regression test for the top-level regular-file hash path: hashing hooks
	// must keep detecting changes to ordinary (non-submodule) tracked files.
	mutateTopLevel := writeHookScript(t, "printf top-level-change > README\n")
	if err := space.Hook(ctx, []string{"/bin/sh", "-s"}, mutateTopLevel, nil); !errors.Is(err, ErrHookChanges) {
		t.Fatalf("hook modifying a top-level file should return ErrHookChanges, got %v", err)
	}
}

// TestIntegrationHookSubmoduleIgnoreAll pins the threat model that
// hashWorktree's doc comment already claims: a dirty submodule gitlink must
// still surface when submodule.<name>.ignore=all is configured (whether in the
// tracked .gitmodules or repo-local .git/config), so a hook that mutates or
// commits inside the submodule is caught by ErrHookChanges instead of silently
// leaving the before/after snapshots equal. Mirrors the publication-gate
// coverage in TestIntegrationCandidateBlocksModifiedSubmodule.
func TestIntegrationHookSubmoduleIgnoreAll(t *testing.T) {
	ctx := t.Context()
	worktree := buildWorkspaceWithSubmoduleFixture(t)
	space := Workspace{
		Path:       worktree,
		Branch:     "main",
		Submodules: true,
		GitCommand: []string{"/usr/bin/git"},
	}
	fixtureGit(t, worktree, "config", "submodule.dep.ignore", "all")
	noOpHook := writeHookScript(t, "exit 0\n")

	cleanHash, err := space.hookState(ctx)
	if err != nil {
		t.Fatalf("clean workspace hookState should succeed under ignore=all, got %v", err)
	}
	if cleanHash == ([sha256.Size]byte{}) {
		t.Fatal("clean workspace hookState returned a zero hash")
	}
	if err := space.Hook(ctx, []string{"/bin/sh", "-s"}, noOpHook, nil); err != nil {
		t.Fatalf("no-op hook on a clean submodule workspace with ignore=all should succeed, got %v", err)
	}

	// A hook that mutates a file inside the submodule working tree must trip
	// ErrHookChanges. Without --ignore-submodules=none the " M dep" gitlink
	// entry is suppressed by ignore=all, the recursion is skipped and the
	// before/after snapshots are equal, so this is the exact regression.
	mutateSubmodule := writeHookScript(t, "printf hook-change > dep/injected\n")
	if err := space.Hook(ctx, []string{"/bin/sh", "-s"}, mutateSubmodule, nil); !errors.Is(err, ErrHookChanges) {
		t.Fatalf("hook modifying a submodule file under ignore=all should return ErrHookChanges, got %v", err)
	}
	if err := os.Remove(filepath.Join(worktree, "dep", "injected")); err != nil {
		t.Fatal(err)
	}
	if err := space.Hook(ctx, []string{"/bin/sh", "-s"}, noOpHook, nil); err != nil {
		t.Fatalf("no-op hook should succeed after removing the hook-caused submodule file, got %v", err)
	}

	// A hook that advances the submodule HEAD (a committed pin change) moves
	// only the gitlink, which ignore=all hides from a plain `git status`; the
	// recursion restored by --ignore-submodules=none must still capture it.
	commitInsideSubmodule := writeHookScript(t, "git -C dep -c user.name=Hook -c user.email=hook@example.invalid commit --allow-empty -m 'Hook pin'\n")
	if err := space.Hook(ctx, []string{"/bin/sh", "-s"}, commitInsideSubmodule, nil); !errors.Is(err, ErrHookChanges) {
		t.Fatalf("hook committing inside a submodule under ignore=all should return ErrHookChanges, got %v", err)
	}
}

func TestIntegrationHookNestedSubmoduleState(t *testing.T) {
	ctx := t.Context()
	worktree := buildWorkspaceWithNestedSubmoduleFixture(t)
	space := Workspace{
		Path:       worktree,
		Branch:     "main",
		Submodules: true,
		GitCommand: []string{"/usr/bin/git"},
	}
	noOpHook := writeHookScript(t, "exit 0\n")

	if _, err := space.hookState(ctx); err != nil {
		t.Fatalf("clean nested submodule hookState should succeed, got %v", err)
	}
	if err := space.Hook(ctx, []string{"/bin/sh", "-s"}, noOpHook, nil); err != nil {
		t.Fatalf("no-op hook on a clean nested submodule workspace should succeed, got %v", err)
	}

	// Legitimate agent work inside the nested submodule (dep/dep). A
	// non-recursive fix would only see " M dep" at the top level and miss that
	// the nested submodule is dirty; the recursive hashWorktree descends into
	// dep and then into dep/dep so the snapshot captures this state.
	nestedDir := filepath.Join(worktree, "dep", "dep")
	if err := os.WriteFile(filepath.Join(nestedDir, "README"), []byte("modified\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nestedDir, "untracked"), []byte("local\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := space.hookState(ctx); err != nil {
		t.Fatalf("dirty nested submodule hookState should succeed, got %v", err)
	}
	if err := space.Hook(ctx, []string{"/bin/sh", "-s"}, noOpHook, nil); err != nil {
		t.Fatalf("no-op hook on a workspace with dirty nested submodule content should not fail, got %v", err)
	}

	mutateNested := writeHookScript(t, "printf hook-change > dep/dep/injected\n")
	if err := space.Hook(ctx, []string{"/bin/sh", "-s"}, mutateNested, nil); !errors.Is(err, ErrHookChanges) {
		t.Fatalf("hook modifying a nested submodule file should return ErrHookChanges, got %v", err)
	}
	if err := os.Remove(filepath.Join(nestedDir, "injected")); err != nil {
		t.Fatal(err)
	}
	if err := space.Hook(ctx, []string{"/bin/sh", "-s"}, noOpHook, nil); err != nil {
		t.Fatalf("no-op hook should succeed after removing the hook-caused nested submodule file, got %v", err)
	}
}

// buildWorkspaceWithSubmoduleFixture returns a worktree path containing a
// committed, checked-out submodule at `dep`. It mirrors the local-repository
// fixture style used by the pkg/server integration tests (localRepository,
// fixtureGit, allowFixtureSubmodules), re-implemented here because those
// helpers are unexported in package server and cannot be imported.
func buildWorkspaceWithSubmoduleFixture(t *testing.T) string {
	t.Helper()
	worktree := localRepositoryFixture(t)
	module := localRepositoryFixture(t)
	allowLocalFileProtocol(t)
	fixtureGit(t, worktree, "-c", "protocol.file.allow=always", "submodule", "add", module, "dep")
	fixtureGit(t, worktree, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "Pin dependency")
	fixtureGit(t, worktree, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "--recursive")
	return worktree
}

func buildWorkspaceWithNestedSubmoduleFixture(t *testing.T) string {
	t.Helper()
	worktree := localRepositoryFixture(t)
	module := localRepositoryFixture(t)
	nested := localRepositoryFixture(t)
	allowLocalFileProtocol(t)
	fixtureGit(t, module, "-c", "protocol.file.allow=always", "submodule", "add", nested, "dep")
	fixtureGit(t, module, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "Pin nested")
	fixtureGit(t, worktree, "-c", "protocol.file.allow=always", "submodule", "add", module, "dep")
	fixtureGit(t, worktree, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "Pin dependency")
	fixtureGit(t, worktree, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "--recursive")
	return worktree
}

func localRepositoryFixture(t *testing.T) string {
	t.Helper()
	repository := t.TempDir()
	fixtureGit(t, repository, "init", "--initial-branch=main")
	if err := os.WriteFile(filepath.Join(repository, "README"), []byte("base\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, repository, "add", "README")
	fixtureGit(t, repository, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "Base")
	return repository
}

func fixtureGit(t *testing.T, repository string, args ...string) {
	t.Helper()
	if output, err := exec.Command("git", append([]string{"-C", repository}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("git %v in %s: %s (%v)", args, repository, output, err)
	}
}

func allowLocalFileProtocol(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\nGIT_ALLOW_PROTOCOL=file exec /usr/bin/git \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

func writeHookScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hook.sh")
	if err := os.WriteFile(path, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}
