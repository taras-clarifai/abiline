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

func submoduleWorkspace(t *testing.T) Workspace {
	t.Helper()
	return Workspace{
		Path:       buildWorkspaceWithSubmoduleFixture(t),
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

func TestIntegrationCandidateQuarantine(t *testing.T) {
	for _, tc := range []struct {
		name    string
		size    int
		blocked bool
	}{
		{name: "PromotesValidatedCommit", size: 128},
		{name: "DiscardsOversizedCommit", size: (1 << 20) + 1, blocked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := shelveFixture(t)
			w.Repository = filepath.Join(t.TempDir(), "controller:repo")
			if err := os.Mkdir(w.Repository, 0700); err != nil {
				t.Fatal(err)
			}
			fixtureGit(t, w.Repository, "init", "--bare", "--template=")
			fixtureGit(t, w.Repository, "fetch", w.Path, "main:refs/abiline/base")
			content := strings.Repeat("x", tc.size)
			wsWrite(t, w.Path, "README", content)
			fixtureGit(t, w.Path, "add", "README")
			fixtureGit(t, w.Path, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "Update README")
			want := fixtureGitOutput(t, w.Path, "rev-parse", "HEAD")

			const ref = "refs/abiline/candidates/exec-quarantine"
			head, changed, err := w.Candidate(t.Context(), "exec-quarantine", nil)
			if tc.blocked {
				if !errors.Is(err, ErrUnsafeChanges) {
					t.Fatalf("oversized committed file: want %v, got %v", ErrUnsafeChanges, err)
				}
				for _, object := range []string{ref, want, fixtureGitOutput(t, w.Path, "rev-parse", "HEAD:README")} {
					if _, err := w.bareGit(t.Context(), "cat-file", "-e", object); !errors.Is(err, errGitCommand) {
						t.Fatalf("rejected candidate left %s in the controller repository: %v", object, err)
					}
				}
			} else {
				if err != nil || head != want || !changed {
					t.Fatalf("candidate: got (%q, %v, %v), want (%q, true, nil)", head, changed, err, want)
				}
				if pinned := fixtureGitOutput(t, w.Repository, "rev-parse", ref); pinned != want {
					t.Fatalf("pinned candidate: got %s, want %s", pinned, want)
				}
				if got := fixtureGitOutput(t, w.Repository, "show", ref+":README"); got != content {
					t.Fatalf("promoted file: got %q, want %q", got, content)
				}
			}
			if paths, err := filepath.Glob(filepath.Join(w.Repository, "candidate-*")); err != nil || len(paths) != 0 {
				t.Fatalf("candidate left temporary files: %v (%v)", paths, err)
			}
		})
	}
}
