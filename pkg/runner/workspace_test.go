package runner

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRepairCheckpointPreservesWorkspace(t *testing.T) {
	w := shelveFixture(t)
	wsWrite(t, w.Path, "README", "committed\n")
	wsGit(t, w.Path, "-c", "user.name=Dev", "-c", "user.email=dev@example.invalid", "commit", "-am", "Local")
	head := wsGitOut(t, w.Path, "rev-parse", "HEAD")
	wsWrite(t, w.Path, "README", "staged\n")
	wsGit(t, w.Path, "add", "README")
	wsWrite(t, w.Path, "README", "unstaged\n")
	wsWrite(t, w.Path, "new file", "untracked\n")
	wsWrite(t, w.Path, ".gitignore", "ignored\n")
	wsWrite(t, w.Path, "ignored", "do not save\n")
	if err := os.Mkdir(filepath.Join(w.Path, ".abiline"), 0700); err != nil {
		t.Fatal(err)
	}
	wsWrite(t, w.Path, ".abiline/cache", "scratch\n")
	before := wsGitOut(t, w.Path, "status", "--porcelain")
	checkpoint, err := w.CheckpointRepair(t.Context(), "exec")
	if err != nil {
		t.Fatal(err)
	}
	if wsGitOut(t, w.Path, "rev-parse", "HEAD") != head || wsGitOut(t, w.Path, "status", "--porcelain") != before ||
		wsGitOut(t, w.Path, "show", ":README") != "staged\n" || wsGitOut(t, w.Path, "stash", "list") != "" {
		t.Fatal("checkpoint disturbed the checkout, index or stash")
	}
	ref := "refs/abiline/pre-repair/exec"
	if wsGitOut(t, w.Path, "rev-parse", ref+"^1") != head || wsGitOut(t, w.Path, "rev-parse", ref) != checkpoint.SHA+"\n" ||
		wsGitOut(t, w.Path, "show", ref+"^2:README") != "staged\n" || wsGitOut(t, w.Path, "show", ref+":README") != "unstaged\n" ||
		wsGitOut(t, w.Path, "show", ref+":new file") != "untracked\n" ||
		wsGitOut(t, w.Path, "ls-tree", "-r", ref, "--", ".abiline", "ignored") != "" {
		t.Fatal("incorrect repair checkpoint")
	}
	if _, err := w.CheckpointRepair(t.Context(), "exec"); err == nil {
		t.Fatal("overwrote an existing recovery ref")
	}
	wsGit(t, w.Path, "reset", "--hard", "HEAD")
	wsGit(t, w.Path, "clean", "-f", "--", "new file", ".gitignore")
	wsGit(t, w.Path, "stash", "apply", "--index", ref)
	if after := wsGitOut(t, w.Path, "status", "--porcelain"); after != before {
		t.Fatalf("restored status: %q, want %q", after, before)
	}
}

// git rm --cached on an unmodified file leaves the file on disk as untracked; the
// index reports a staged deletion while the worktree reports an untracked file with
// identical content. git stash push --include-untracked creates the stash and cleans
// the worktree but exits 1 ("No valid patches in input"). ShelveChanges must treat
// that exit as spurious and complete the shelve.
func TestShelveChangesStagedCachedDeletion(t *testing.T) {
	w := shelveFixture(t)
	wsGit(t, w.Path, "rm", "--cached", "README")

	if err := w.ShelveChanges(t.Context(), "exec"); err != nil {
		t.Fatalf("ShelveChanges returned error: %v", err)
	}
	if head := strings.TrimSpace(wsGitOut(t, w.Path, "rev-parse", "HEAD")); head != w.Expected {
		t.Errorf("HEAD = %s, want %s", head, w.Expected)
	}
	if status := wsGitOut(t, w.Path, "status", "--porcelain"); status != "" {
		t.Errorf("workspace not clean after shelve: %q", status)
	}
	if _, err := exec.Command("git", "-C", w.Path, "rev-parse", "--verify", "refs/stash").CombinedOutput(); err != nil {
		t.Errorf("expected a stash to be recorded: %v", err)
	}
}

// When the agent committed ahead of Expected and then staged a cached deletion of an
// unmodified file before being interrupted, ShelveChanges must reset HEAD back to
// Expected, preserve the agent commit in refs/abiline/cancelled/<id>, and leave the
// workspace reusable by the next execution (no ErrUnpublishedWorkspace).
func TestShelveChangesStagedCachedDeletionWithUnpublishedHead(t *testing.T) {
	w := shelveFixture(t)
	wsWrite(t, w.Path, "README", "agent\n")
	wsGit(t, w.Path, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "add", "README")
	wsGit(t, w.Path, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "Agent")
	agentSha := strings.TrimSpace(wsGitOut(t, w.Path, "rev-parse", "HEAD"))
	wsGit(t, w.Path, "rm", "--cached", "README")

	if err := w.ShelveChanges(t.Context(), "exec-unpublished"); err != nil {
		t.Fatalf("ShelveChanges returned error: %v", err)
	}
	if head := strings.TrimSpace(wsGitOut(t, w.Path, "rev-parse", "HEAD")); head != w.Expected {
		t.Errorf("HEAD = %s, want %s", head, w.Expected)
	}
	if status := wsGitOut(t, w.Path, "status", "--porcelain"); status != "" {
		t.Errorf("workspace not clean after shelve: %q", status)
	}
	if cancelled := strings.TrimSpace(wsGitOut(t, w.Path, "rev-parse", "refs/abiline/cancelled/exec-unpublished")); cancelled != agentSha {
		t.Errorf("cancelled ref = %s, want agent commit %s", cancelled, agentSha)
	}
	if _, err := exec.Command("git", "-C", w.Path, "rev-parse", "--verify", "refs/stash").CombinedOutput(); err != nil {
		t.Errorf("expected a stash to be recorded: %v", err)
	}
	changed, err := w.HasChanges(t.Context())
	if err != nil || changed {
		t.Errorf("HasChanges after shelve = (%t, %v), want (false, <nil>)", changed, err)
	}
}

// A genuinely failing stash (worktree stays dirty) must surface as an error and must
// not be swallowed by the spurious-exit recovery path.
func TestShelveChangesPropagatesGenuineStashFailure(t *testing.T) {
	w := shelveFixture(t)
	wsWrite(t, w.Path, "README", "dirty\n")
	// Lock the index so the stash cannot write. The worktree stays dirty, so the
	// non-zero exit must surface as a real failure rather than a spurious success.
	lockPath := filepath.Join(w.Path, ".git", "index.lock")
	lock, err := os.Create(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	lock.Close()
	t.Cleanup(func() { _ = os.Remove(lockPath) })

	err = w.ShelveChanges(t.Context(), "exec-locked")
	if !errors.Is(err, errGitCommand) {
		t.Fatalf("expected a git command failure, got %v", err)
	}
	if status := wsGitOut(t, w.Path, "status", "--porcelain"); !strings.Contains(status, "README") {
		t.Errorf("expected the dirty change to survive the failed stash, got %q", status)
	}
	if head := strings.TrimSpace(wsGitOut(t, w.Path, "rev-parse", "HEAD")); head != w.Expected {
		t.Errorf("HEAD moved to %s, want %s", head, w.Expected)
	}
}

// An intent-to-add entry under .abiline/ (e.g. from `git add -N .`) combined with a
// modified tracked file must not wedge ShelveChanges. stageIntentToAdd stages the
// scratch ITA entry so git stash push can write its tree; the stash pathspec
// :(exclude).abiline keeps the scratch file on disk and reset --keep clears the
// staged entry from the index, leaving the workspace reusable.
func TestShelveChangesIntentToAddScratch(t *testing.T) {
	w := shelveFixture(t)
	if err := os.Mkdir(filepath.Join(w.Path, ".abiline"), 0700); err != nil {
		t.Fatal(err)
	}
	wsWrite(t, w.Path, ".abiline/cache", "scratch\n")
	wsWrite(t, w.Path, "README", "modified\n")
	wsGit(t, w.Path, "add", "-N", ".")
	before := wsGitOut(t, w.Path, "status", "--porcelain")
	if !strings.Contains(before, " A .abiline/cache") || !strings.Contains(before, " M README") {
		t.Fatalf("setup status %q does not contain both an ITA scratch entry and a modified README", before)
	}

	if err := w.ShelveChanges(t.Context(), "exec-ita"); err != nil {
		t.Fatalf("ShelveChanges returned error: %v", err)
	}
	if head := strings.TrimSpace(wsGitOut(t, w.Path, "rev-parse", "HEAD")); head != w.Expected {
		t.Errorf("HEAD = %s, want %s", head, w.Expected)
	}
	if _, err := exec.Command("git", "-C", w.Path, "rev-parse", "--verify", "refs/stash").CombinedOutput(); err != nil {
		t.Errorf("expected a stash to be recorded: %v", err)
	}
	// The README change must be preserved in the stash for recovery.
	stashTree := wsGitOut(t, w.Path, "stash", "show", "--name-only")
	if !strings.Contains(stashTree, "README") {
		t.Errorf("stash did not preserve the README change: %q", stashTree)
	}
	// The scratch file must remain on disk (not cleaned up by the stash).
	if _, err := os.Stat(filepath.Join(w.Path, ".abiline", "cache")); err != nil {
		t.Errorf("scratch file removed after shelve: %v", err)
	}
	changed, err := w.HasChanges(t.Context())
	if err != nil || changed {
		t.Errorf("HasChanges after shelve = (%t, %v), want (false, <nil>)", changed, err)
	}
}

// An intent-to-add entry outside .abiline/ combined with a modified tracked file must
// still be staged and shelved correctly (regression guard for non-scratch ITA entries).
func TestShelveChangesIntentToAddOutsideScratch(t *testing.T) {
	w := shelveFixture(t)
	wsWrite(t, w.Path, "newfile.txt", "new\n")
	wsWrite(t, w.Path, "README", "modified\n")
	wsGit(t, w.Path, "add", "-N", "newfile.txt")
	before := wsGitOut(t, w.Path, "status", "--porcelain")
	if !strings.Contains(before, " A newfile.txt") || !strings.Contains(before, " M README") {
		t.Fatalf("setup status %q does not contain both an ITA entry and a modified README", before)
	}

	if err := w.ShelveChanges(t.Context(), "exec-ita-outside"); err != nil {
		t.Fatalf("ShelveChanges returned error: %v", err)
	}
	if head := strings.TrimSpace(wsGitOut(t, w.Path, "rev-parse", "HEAD")); head != w.Expected {
		t.Errorf("HEAD = %s, want %s", head, w.Expected)
	}
	if _, err := exec.Command("git", "-C", w.Path, "rev-parse", "--verify", "refs/stash").CombinedOutput(); err != nil {
		t.Errorf("expected a stash to be recorded: %v", err)
	}
	changed, err := w.HasChanges(t.Context())
	if err != nil || changed {
		t.Errorf("HasChanges after shelve = (%t, %v), want (false, <nil>)", changed, err)
	}
}

func shelveFixture(t *testing.T) Workspace {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const remote = "https://example.invalid/owner/tracker.git"
	wsGit(t, dir, "init", "--initial-branch=main", "--template=")
	wsWrite(t, dir, "README", "base\n")
	wsGit(t, dir, "add", "README")
	wsGit(t, dir, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "Base")
	wsGit(t, dir, "remote", "add", "origin", remote)
	sha := strings.TrimSpace(wsGitOut(t, dir, "rev-parse", "HEAD"))
	return Workspace{
		Path:       dir,
		Remote:     remote,
		Branch:     "main",
		BaseBranch: "main",
		Expected:   sha,
		GitCommand: []string{"/usr/bin/git"},
	}
}

func wsGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("git %v in %s: %s (%v)", args, dir, out, err)
	}
}

func wsGitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
	if err != nil {
		t.Fatalf("git %v in %s: %s (%v)", args, dir, out, err)
	}
	return string(out)
}

func wsWrite(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}
