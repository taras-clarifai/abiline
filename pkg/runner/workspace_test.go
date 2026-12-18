package runner

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckoutTreeBudget(t *testing.T) {
	dir := t.TempDir()
	wsGit(t, dir, "init", "--template=")
	for _, name := range []string{"one", "two"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0700); err != nil {
			t.Fatal(err)
		}
		wsWrite(t, filepath.Join(dir, name), "file", "data")
	}
	wsGit(t, dir, "add", ".")
	wsGit(t, dir, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "Base")
	sha := strings.TrimSpace(wsGitOut(t, dir, "rev-parse", "HEAD"))
	w := Workspace{Repository: dir}
	for _, tc := range []struct {
		name    string
		entries int
		bytes   uint64
		want    error
	}{
		{name: "exact limit", entries: 4, bytes: 8},
		{name: "too many entries", entries: 3, bytes: 8, want: ErrCheckoutLimit},
		{name: "too many bytes", entries: 4, bytes: 7, want: ErrCheckoutLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := w.checkCheckoutTree(t.Context(), sha, tc.entries, tc.bytes); !errors.Is(err, tc.want) {
				t.Errorf("checkCheckoutTree returned %v, want %v", err, tc.want)
			}
		})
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
