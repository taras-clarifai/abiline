//go:build integration

package runner

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func fixtureGit(t *testing.T, repository string, args ...string) {
	t.Helper()
	output, err := exec.Command("git", append([]string{"-C", repository}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git -C %s %v: %s (%v)", repository, args, output, err)
	}
}

func submoduleWorkspace(t *testing.T) Workspace {
	t.Helper()
	root := t.TempDir()
	super := filepath.Join(root, "super")
	module := filepath.Join(root, "module")
	for _, repo := range []string{super, module} {
		if err := os.MkdirAll(repo, 0700); err != nil {
			t.Fatal(err)
		}
		fixtureGit(t, repo, "init", "--initial-branch=main")
		if err := os.WriteFile(filepath.Join(repo, "README"), []byte("base\n"), 0600); err != nil {
			t.Fatal(err)
		}
		fixtureGit(t, repo, "add", "README")
		fixtureGit(t, repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "Base")
	}
	fixtureGit(t, super, "-c", "protocol.file.allow=always", "submodule", "add", module, "dep")
	fixtureGit(t, super, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "Pin dependency")
	return Workspace{
		Path:       super,
		Branch:     "main",
		Submodules: true,
		GitCommand: []string{"/usr/bin/git"},
	}
}

func fixtureGitOutput(t *testing.T, repository string, args ...string) string {
	t.Helper()
	output, err := exec.Command("git", append([]string{"-C", repository}, args...)...).Output()
	if err != nil {
		t.Fatalf("git -C %s %v: %s (%v)", repository, args, output, err)
	}
	return strings.TrimSuffix(string(output), "\n")
}

// A deleted submodule (gitlink removal) must be refused by the candidate path, not auto-staged and published.
func TestIntegrationCandidateBlocksDeletedSubmodule(t *testing.T) {
	ctx := t.Context()
	space := submoduleWorkspace(t)
	if err := os.RemoveAll(filepath.Join(space.Path, "dep")); err != nil {
		t.Fatal(err)
	}
	if err := space.commitChanges(ctx, nil); !errors.Is(err, ErrUnsafeChanges) {
		t.Fatalf("deleted submodule: want %v, got %v", ErrUnsafeChanges, err)
	}
	// The gitlink deletion must not have been staged or published: it stays in the index and HEAD.
	if staged := fixtureGitOutput(t, space.Path, "diff", "--cached", "--name-only", "-z"); staged != "" {
		t.Fatalf("deleted submodule was staged: %q", staged)
	}
	if entry := fixtureGitOutput(t, space.Path, "ls-files", "-s", "--", "dep"); !strings.HasPrefix(entry, "160000 ") {
		t.Fatalf("gitlink missing from index after blocked commit: %q", entry)
	}
	if entry := fixtureGitOutput(t, space.Path, "ls-tree", "HEAD", "--", "dep"); !strings.HasPrefix(entry, "160000 ") {
		t.Fatalf("gitlink missing from HEAD after blocked commit: %q", entry)
	}
	if modules := fixtureGitOutput(t, space.Path, "ls-tree", "HEAD", "--", ".gitmodules"); modules == "" {
		t.Fatalf(".gitmodules was removed from HEAD")
	}
}

// A modified submodule is refused for symmetry: a directory is never a regular file.
func TestIntegrationCandidateBlocksModifiedSubmodule(t *testing.T) {
	ctx := t.Context()
	space := submoduleWorkspace(t)
	if err := os.WriteFile(filepath.Join(space.Path, "dep", "dirty"), []byte("local"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := space.commitChanges(ctx, nil); !errors.Is(err, ErrUnsafeChanges) {
		t.Fatalf("modified submodule: want %v, got %v", ErrUnsafeChanges, err)
	}
	if staged := fixtureGitOutput(t, space.Path, "diff", "--cached", "--name-only", "-z"); staged != "" {
		t.Fatalf("modified submodule was staged: %q", staged)
	}
}

// A regular tracked file deletion is still auto-staged and committed (no regression in the safety gate).
func TestIntegrationCandidateCommitsRegularFileDeletion(t *testing.T) {
	ctx := t.Context()
	space := submoduleWorkspace(t)
	notes := filepath.Join(space.Path, "notes.txt")
	if err := os.WriteFile(notes, []byte("draft\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, space.Path, "add", "notes.txt")
	fixtureGit(t, space.Path, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "Notes")
	if err := os.Remove(notes); err != nil {
		t.Fatal(err)
	}
	if err := space.commitChanges(ctx, nil); err != nil {
		t.Fatalf("regular file deletion: %v", err)
	}
	if entry := fixtureGitOutput(t, space.Path, "ls-tree", "HEAD", "--", "notes.txt"); entry != "" {
		t.Fatalf("notes.txt still in HEAD: %q", entry)
	}
	if entry := fixtureGitOutput(t, space.Path, "ls-tree", "HEAD", "--", "dep"); !strings.HasPrefix(entry, "160000 ") {
		t.Fatalf("submodule gitlink disturbed by regular file deletion: %q", entry)
	}
	if status := fixtureGitOutput(t, space.Path, "status", "--porcelain=v1", "-z"); status != "" {
		t.Fatalf("workspace not clean after regular file deletion: %q", status)
	}
}
