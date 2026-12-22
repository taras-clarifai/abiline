//go:build integration

package runner

import (
	"bufio"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestIntegrationOutgoingObjectBudget(t *testing.T) {
	sha := strings.Repeat("a", 40)
	record := sha + " blob 1048576\n" + strings.Repeat("x", 1<<20) + "\n"
	var objects []string
	var records []io.Reader
	for range 64 {
		objects = append(objects, sha)
		records = append(records, strings.NewReader(record))
	}
	records = append(records, strings.NewReader(sha+" blob 1\nx\n"))
	stream := bufio.NewReader(io.MultiReader(records...))
	err := scanGitObjects(stream, append(objects, sha), nil)
	if !errors.Is(err, ErrUnsafeChanges) || !strings.Contains(err.Error(), "outgoing Git objects exceed 64 MiB") {
		t.Fatalf("unexpected object budget error: %v", err)
	}
	if rest, err := io.ReadAll(stream); err != nil || string(rest) != "x\n" {
		t.Fatalf("expected to stop before the first byte over budget: %d bytes left (%v)", len(rest), err)
	}
}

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
	if err := space.commitChanges(ctx, nil); !errors.Is(err, ErrSubmoduleRemoval) {
		t.Fatalf("deleted submodule: want %v, got %v", ErrSubmoduleRemoval, err)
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

func TestIntegrationCandidateVerifiesPin(t *testing.T) {
	for _, mode := range []string{"unstaged", "staged", "committed"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			w := publishedSubmoduleWorkspace(t)
			dep := filepath.Join(w.Path, "dep")
			fixtureGit(t, dep, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-m", "New pin")
			pin := fixtureGitOutput(t, dep, "rev-parse", "HEAD")
			switch mode {
			case "staged":
				fixtureGit(t, w.Path, "add", "dep")
			case "committed":
				fixtureGit(t, w.Path, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-am", "New pin")
			}
			if _, _, err := w.Candidate(ctx, "missing", "controller-only", nil); !errors.Is(err, ErrPinUnavailable) {
				t.Fatalf("local-only submodule commit: %v", err)
			}
			if got := fixtureGitOutput(t, w.Repository, "for-each-ref", "refs/abiline/candidates"); got != "" {
				t.Fatalf("authorized missing pin: %s", got)
			}
			fixtureGit(t, dep, "push", "origin", "HEAD:refs/heads/published")
			sha, changed, err := w.Candidate(ctx, "valid", "controller-only", nil)
			if err != nil || !changed {
				t.Fatalf("remote pin: changed=%v, %v", changed, err)
			}
			if got := fixtureGitOutput(t, w.Repository, "rev-parse", sha+":dep"); got != pin {
				t.Fatalf("candidate pin %s, want %s", got, pin)
			}
			if err := w.Push(ctx, "controller-only", "valid", sha, w.Published); err != nil {
				t.Fatal(err)
			}
			fresh := t.TempDir()
			fixtureGit(t, fresh, "clone", "--recurse-submodules", "--branch", w.Branch, w.Remote, ".")
			if got := fixtureGitOutput(t, filepath.Join(fresh, "dep"), "rev-parse", "HEAD"); got != pin {
				t.Fatalf("fresh checkout pin %s, want %s", got, pin)
			}
		})
	}
}

func TestIntegrationCandidateBlocksModifiedSubmodule(t *testing.T) {
	ctx := t.Context()
	space := submoduleWorkspace(t)
	fixtureGit(t, space.Path, "config", "submodule.dep.ignore", "all")
	if err := os.WriteFile(filepath.Join(space.Path, "dep", "dirty"), []byte("local"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := space.commitChanges(ctx, nil); !errors.Is(err, ErrDirtySubmodule) {
		t.Fatalf("modified submodule: want %v, got %v", ErrDirtySubmodule, err)
	}
	fixtureGit(t, filepath.Join(space.Path, "dep"), "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-m", "New pin")
	if err := space.commitChanges(ctx, nil); !errors.Is(err, ErrDirtySubmodule) {
		t.Fatalf("pin with untracked changes: %v", err)
	}
	if staged := fixtureGitOutput(t, space.Path, "diff", "--cached", "--name-only", "-z"); staged != "" {
		t.Fatalf("modified submodule was staged: %q", staged)
	}
}

func TestIntegrationCandidateBlocksEmbeddedRepository(t *testing.T) {
	space := submoduleWorkspace(t)
	fixtureGit(t, space.Path, "init", "embedded")
	if err := space.commitChanges(t.Context(), nil); !errors.Is(err, ErrUnexpectedDirectory) {
		t.Fatalf("embedded repository: %v", err)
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
