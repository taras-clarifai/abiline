//go:build integration

package runner

import (
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// buildWorkspaceWithNestedInitFixture returns a worktree containing an untracked
// nested repository created by a bare `git init` with no commits, mirroring the
// agent action that scaffolds a new project inside the workspace. The nested
// repository has an unborn HEAD, the state `rev-parse HEAD` exits 128 on.
func buildWorkspaceWithNestedInitFixture(t *testing.T) string {
	t.Helper()
	worktree := localRepositoryFixture(t)
	nested := filepath.Join(worktree, "nested")
	if err := os.MkdirAll(nested, 0700); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, nested, "init", "--initial-branch=main")
	return worktree
}

func nestedInitWorkspace(t *testing.T) Workspace {
	t.Helper()
	return Workspace{
		Path:       buildWorkspaceWithNestedInitFixture(t),
		Branch:     "main",
		Submodules: true,
		GitCommand: []string{"/usr/bin/git"},
	}
}

// TestIntegrationHookNestedInitWithoutCommits reproduces the bug from the
// report: an agent runs a bare `git init` inside the workspace, leaving a
// nested repository with an unborn HEAD (no commits). Before the fix,
// hashWorktree ran `git -C nested rev-parse HEAD`, which exits 128 for an
// unborn HEAD, so hookState returned an error and every hook phase failed
// permanently with ErrHookSnapshot ("Check for unresolved Git conflicts and
// retry."). After the fix, the unborn HEAD is a stable, hashable state and a
// no-op hook succeeds.
func TestIntegrationHookNestedInitWithoutCommits(t *testing.T) {
	ctx := t.Context()
	space := nestedInitWorkspace(t)
	noOpHook := writeHookScript(t, "exit 0\n")

	hash, err := space.hookState(ctx)
	if err != nil {
		t.Fatalf("hookState returned an error for a nested fresh-init repository: %v", err)
	}
	if hash == ([sha256.Size]byte{}) {
		t.Fatal("hookState returned a zero hash for a nested fresh-init repository")
	}
	if err := space.Hook(ctx, []string{"/bin/sh", "-s"}, noOpHook, nil); err != nil {
		t.Fatalf("no-op hook on a workspace with a nested fresh-init repository should succeed, got %v", err)
	}
}

// TestIntegrationHookNestedInitDeterministic confirms the snapshot of a nested
// unborn repository is stable across calls, so the before/after comparison in
// Workspace.Hook does not produce false positives for an unchanged workspace.
func TestIntegrationHookNestedInitDeterministic(t *testing.T) {
	ctx := t.Context()
	space := nestedInitWorkspace(t)

	first, err := space.hookState(ctx)
	if err != nil {
		t.Fatalf("first hookState: %v", err)
	}
	second, err := space.hookState(ctx)
	if err != nil {
		t.Fatalf("second hookState: %v", err)
	}
	if first != second {
		t.Fatal("hookState of an unchanged unborn nested repository must be deterministic")
	}
}

// TestIntegrationHookNestedInitWithCommit is the control case: a nested
// embedded repository that contains a commit is already snapshotted
// successfully because its HEAD is born. This guards against a regression that
// would mishandle the born case while tolerating the unborn one.
func TestIntegrationHookNestedInitWithCommit(t *testing.T) {
	ctx := t.Context()
	worktree := localRepositoryFixture(t)
	nested := filepath.Join(worktree, "nested")
	if err := os.MkdirAll(nested, 0700); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, nested, "init", "--initial-branch=main")
	if err := os.WriteFile(filepath.Join(nested, "README"), []byte("nested\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, nested, "add", "README")
	fixtureGit(t, nested, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "Nested base")
	space := Workspace{
		Path:       worktree,
		Branch:     "main",
		Submodules: true,
		GitCommand: []string{"/usr/bin/git"},
	}
	if _, err := space.hookState(ctx); err != nil {
		t.Fatalf("hookState of a nested repository with a commit should succeed, got %v", err)
	}
}

// TestIntegrationHookNestedInitDetectsCommit confirms that a commit appearing
// in the previously-unborn nested repository changes the snapshot, so the
// runner still detects the mutation once the agent commits inside the scaffold.
func TestIntegrationHookNestedInitDetectsCommit(t *testing.T) {
	ctx := t.Context()
	space := nestedInitWorkspace(t)

	before, err := space.hookState(ctx)
	if err != nil {
		t.Fatalf("before hookState: %v", err)
	}
	nested := filepath.Join(space.Path, "nested")
	if err := os.WriteFile(filepath.Join(nested, "file.txt"), []byte("content\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, nested, "add", "file.txt")
	fixtureGit(t, nested, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "First commit")

	after, err := space.hookState(ctx)
	if err != nil {
		t.Fatalf("after hookState: %v", err)
	}
	if before == after {
		t.Fatal("committing inside the nested repository must change the hook state")
	}
}

// TestIntegrationHookNestedInitDetectsFileChange confirms that an untracked
// file added inside the unborn nested repository changes the snapshot via the
// recursive status walk, so the runner still detects working-tree mutations
// even when the nested repo has no commits.
func TestIntegrationHookNestedInitDetectsFileChange(t *testing.T) {
	ctx := t.Context()
	space := nestedInitWorkspace(t)

	before, err := space.hookState(ctx)
	if err != nil {
		t.Fatalf("before hookState: %v", err)
	}
	if err := os.WriteFile(filepath.Join(space.Path, "nested", "untracked"), []byte("local\n"), 0600); err != nil {
		t.Fatal(err)
	}

	after, err := space.hookState(ctx)
	if err != nil {
		t.Fatalf("after hookState: %v", err)
	}
	if before == after {
		t.Fatal("adding an untracked file inside the nested repository must change the hook state")
	}
}

// TestIntegrationHookNestedInitHookChange confirms the mutation guard is
// preserved: a hook that writes inside the unborn nested repository must still
// return ErrHookChanges so the runner can prove the hook did not modify the
// checkout. This mirrors the submodule guard in
// TestIntegrationHookSubmoduleState.
func TestIntegrationHookNestedInitHookChange(t *testing.T) {
	ctx := t.Context()
	space := nestedInitWorkspace(t)
	noOpHook := writeHookScript(t, "exit 0\n")

	if err := space.Hook(ctx, []string{"/bin/sh", "-s"}, noOpHook, nil); err != nil {
		t.Fatalf("no-op hook on a nested fresh-init workspace should succeed, got %v", err)
	}
	mutateNested := writeHookScript(t, "printf hook-change > nested/injected\n")
	if err := space.Hook(ctx, []string{"/bin/sh", "-s"}, mutateNested, nil); !errors.Is(err, ErrHookChanges) {
		t.Fatalf("hook modifying a file inside the nested repository should return ErrHookChanges, got %v", err)
	}
}
