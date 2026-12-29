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

func TestIntegrationUnpublishedMergePaths(t *testing.T) {
	t.Run("committed", func(t *testing.T) { checkUnpublishedMerges(t, true) })
	t.Run("untracked", func(t *testing.T) { checkUnpublishedMerges(t, false) })
}

func TestIntegrationIndirectMergePaths(t *testing.T) {
	const workflow = ".github/workflows/ci.yml"
	for _, mode := range []string{"syncedFirst", "sideFirst", "octopus", "octopusTwoSynced", "octopusDropEnv", "editWorkflow", "dropEnv"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			w := publishedWorkspaceFixture(t)
			w.Published = ""
			merge := func(branches ...string) {
				t.Helper()
				args := []string{"-c", "user.name=Dev", "-c", "user.email=d@example.invalid", "merge", "--no-commit"}
				fixtureGit(t, w.Path, append(args, branches...)...)
			}
			fixtureGit(t, w.Path, "checkout", "-b", "upstream")
			if err := os.MkdirAll(filepath.Dir(filepath.Join(w.Path, workflow)), 0700); err != nil {
				t.Fatal(err)
			}
			wsWrite(t, w.Path, workflow, "name: CI\n")
			wsWrite(t, w.Path, ".env", "upstream\n")
			w.Expected = commitInWorktree(t, w, "Upstream settings")
			fixtureGit(t, w.Repository, "fetch", w.Path, "upstream:refs/abiline/base")

			// The side branch stays on the old base.
			fixtureGit(t, w.Path, "checkout", "-b", "synced", w.Branch)
			wsWrite(t, w.Path, "feature", "local\n")
			commitInWorktree(t, w, "Feature")
			fixtureGit(t, w.Path, "checkout", "-b", "side")
			wsWrite(t, w.Path, "side.txt", "side\n")
			commitInWorktree(t, w, "Side change")
			fixtureGit(t, w.Path, "checkout", "synced")
			merge("upstream")
			commitInWorktree(t, w, "Merge upstream")

			first, second := "synced", "side"
			if mode == "sideFirst" {
				first, second = second, first
			}
			fixtureGit(t, w.Path, "checkout", "-B", w.Branch, first)
			if strings.HasPrefix(mode, "octopus") {
				start := "side^"
				if mode == "octopusTwoSynced" {
					start = "upstream"
				}
				fixtureGit(t, w.Path, "checkout", "-b", "extra", start)
				wsWrite(t, w.Path, "extra.txt", "extra\n")
				commitInWorktree(t, w, "Extra change")
				fixtureGit(t, w.Path, "checkout", w.Branch)
				merge(second, "extra")
			} else {
				merge(second)
			}
			switch mode {
			case "editWorkflow":
				wsWrite(t, w.Path, workflow, "name: Local CI\n")
			case "dropEnv", "octopusDropEnv":
				fixtureGit(t, w.Path, "rm", ".env")
				commitInWorktree(t, w, "Drop settings during merge")
				if _, _, err := w.Candidate(ctx, "dropped", "", nil); !errors.Is(err, errHistoryPath) {
					t.Fatalf("merge removed upstream settings: %v", err)
				}
				return
			}
			commitInWorktree(t, w, "Merge branches")
			head, changed, err := w.Candidate(ctx, "inherited", "", nil)
			if err != nil || !changed {
				t.Fatalf("indirect merge: changed=%v, %v", changed, err)
			}
			paths, err := w.outgoingPaths(ctx, w.Expected+".."+head, w.Expected)
			if err != nil || strings.Contains(paths, workflow) != (mode == "editWorkflow") || !strings.Contains(paths, "side.txt") {
				t.Errorf("outgoing paths: %q, %v", paths, err)
			}

			fixtureGit(t, w.Path, "checkout", "upstream")
			wsWrite(t, w.Path, "README", "newer\n")
			w.Expected = commitInWorktree(t, w, "Update README")
			fixtureGit(t, w.Repository, "fetch", w.Path, "upstream:refs/abiline/base")
			fixtureGit(t, w.Path, "checkout", w.Branch)
			merge("upstream")
			commitInWorktree(t, w, "Merge newer upstream")
			if _, changed, err := w.Candidate(ctx, "again", "", nil); err != nil || !changed {
				t.Errorf("after base advance: changed=%v, %v", changed, err)
			}
		})
	}
}

func TestIntegrationHistoricalMergeLimit(t *testing.T) {
	w := publishedWorkspaceFixture(t)
	w.Published = ""
	commit := func(args ...string) string {
		cmd := []string{"-c", "user.name=Dev", "-c", "user.email=d@example.invalid", "commit-tree", w.Expected + "^{tree}"}
		return fixtureGitOutput(t, w.Repository, append(cmd, args...)...)
	}
	base := w.Expected
	local := commit("-p", base, "-m", "Feature")
	merge := func() {
		base = commit("-p", base, "-m", "Advance base")
		local = commit("-p", local, "-p", base, "-m", "Merge base")
	}
	// The current tip is a direct parent and needs no historical lookup.
	for range maxHistoricalMergeChecks + 1 {
		merge()
	}
	if _, err := w.outgoingPaths(t.Context(), base+".."+local, base); err != nil {
		t.Fatalf("historical merges at the limit plus the current tip: %v", err)
	}
	merge()
	if _, err := w.outgoingPaths(t.Context(), base+".."+local, base); !errors.Is(err, errMergeLimit) {
		t.Fatalf("expected the historical merge limit, got %v", err)
	}
}

func checkUnpublishedMerges(t *testing.T, committed bool) {
	t.Helper()
	ctx := t.Context()
	w := publishedWorkspaceFixture(t)
	w.Published = ""
	fixtureGit(t, w.Path, "checkout", "-b", "upstream")
	wsWrite(t, w.Path, ".env", "upstream\n")
	w.Expected = commitInWorktree(t, w, "Upstream settings")
	fixtureGit(t, w.Repository, "fetch", w.Path, "upstream:refs/abiline/base")
	fixtureGit(t, w.Path, "checkout", w.Branch)
	wsWrite(t, w.Path, "feature", "local\n")
	if committed {
		commitInWorktree(t, w, "Feature")
	}
	fixtureGit(t, w.Path, "-c", "user.name=Dev", "-c", "user.email=d@example.invalid", "merge", "--no-ff", "--no-edit", "upstream")

	if _, changed, err := w.Candidate(ctx, "inherited", "", nil); err != nil || !changed {
		t.Fatalf("merge with unchanged upstream settings: changed=%v, %v", changed, err)
	}
	// Merging an obsolete tree after the verified tip must not hide a local deletion.
	stale := fixtureGitOutput(t, w.Path, "-c", "user.name=Dev", "-c", "user.email=d@example.invalid",
		"commit-tree", "upstream~1^{tree}", "-p", "HEAD", "-p", "upstream~1", "-m", "Restore old tree")
	fixtureGit(t, w.Path, "reset", "--hard", stale)
	if _, _, err := w.Candidate(ctx, "stale", "", nil); !errors.Is(err, errHistoryPath) {
		t.Fatalf("stale merge removed upstream settings: %v", err)
	}
	fixtureGit(t, w.Path, "reset", "--hard", "HEAD^")

	// The first candidate was rejected and upstream advanced again before the next repair.
	fixtureGit(t, w.Path, "checkout", "upstream")
	wsWrite(t, w.Path, "README", "newer\n")
	w.Expected = commitInWorktree(t, w, "Update README")
	fixtureGit(t, w.Repository, "fetch", w.Path, "upstream:refs/abiline/base")
	fixtureGit(t, w.Path, "checkout", w.Branch)
	fixtureGit(t, w.Path, "-c", "user.name=Dev", "-c", "user.email=d@example.invalid", "merge", "--no-edit", "upstream")
	if _, changed, err := w.Candidate(ctx, "again", "", nil); err != nil || !changed {
		t.Fatalf("second merge with unchanged upstream settings: changed=%v, %v", changed, err)
	}
	linked := w
	linked.Published = w.Expected
	if _, changed, err := linked.Candidate(ctx, "linked", "", nil); err != nil || !changed {
		t.Fatalf("second merge on a linked branch: changed=%v, %v", changed, err)
	}

	// A later base advance and restoration must not make the same deletion publishable.
	restored := fixtureGitOutput(t, w.Path, "-c", "user.name=Dev", "-c", "user.email=d@example.invalid",
		"commit-tree", "HEAD^{tree}", "-p", stale, "-p", "upstream", "-m", "Restore upstream settings")
	fixtureGit(t, w.Path, "reset", "--hard", restored)
	if _, _, err := w.Candidate(ctx, "restored", "", nil); !errors.Is(err, errHistoryPath) {
		t.Fatalf("missed earlier stale merge: %v", err)
	}
	fixtureGit(t, w.Path, "reset", "--hard", "ORIG_HEAD")
	wsWrite(t, w.Path, ".env", "local\n")
	commitInWorktree(t, w, "Local settings")
	fixtureGit(t, w.Path, "restore", "--source=upstream", ".env")
	commitInWorktree(t, w, "Revert local settings")
	if _, _, err := w.Candidate(ctx, "reverted", "", nil); !errors.Is(err, errHistoryPath) {
		t.Fatalf("reverted local edit: %v", err)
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
