//go:build integration

package runner

import (
	"path/filepath"
	"testing"
)

// publishedWorkspaceFixture builds a controller bare repo and a linked checkout
// from a local remote, mirroring publishedSubmoduleWorkspace without submodules.
func publishedWorkspaceFixture(t *testing.T) Workspace {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	remote := localRepositoryFixture(t)
	w := Workspace{
		Path:       filepath.Join(root, "checkout"),
		Repository: filepath.Join(root, "controller"),
		Remote:     remote,
		GitBase:    "https://example.invalid",
		Branch:     "topic",
		BaseBranch: "main",
		GitCommand: []string{"/usr/bin/git"},
	}
	fixtureGit(t, remote, "branch", w.Branch)
	head, err := w.Create(t.Context(), "controller-only")
	if err != nil {
		t.Fatal(err)
	}
	w.Expected, w.Published = head, head
	return w
}

// importWorktreeHeadIntoController fetches the worktree's current branch tip into
// the controller bare repo as loose objects (then drops the temporary ref), so
// controller-only operations such as sameTree can resolve commits created in the
// worktree. This mirrors the import performed by stageHead/importHead in production.
func importWorktreeHeadIntoController(t *testing.T, w Workspace) {
	t.Helper()
	fixtureGit(t, w.Repository, "fetch", "--no-tags", w.Path,
		"refs/heads/"+w.Branch+":refs/abiline/import-test")
	fixtureGit(t, w.Repository, "update-ref", "-d", "refs/abiline/import-test")
}

// simulateInterruptedInstallHead reproduces the crash point of installHead after
// checkoutBranchAt: the worktree is checked out at target (clean) and the sync
// intent ref refs/abiline/sync points at target in the controller bare repo. Nothing
// deletes the ref on failure, so a crash here leaves the recoverable intent behind.
func simulateInterruptedInstallHead(t *testing.T, w Workspace, target string) {
	t.Helper()
	fixtureGit(t, w.Path, "checkout", "--no-overwrite-ignore", "--no-recurse-submodules",
		"-B", w.Branch, target, "--")
	fixtureGit(t, w.Repository, "update-ref", syncRef, target)
}

func commitInWorktree(t *testing.T, w Workspace, message string) string {
	t.Helper()
	fixtureGit(t, w.Path, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
		"add", "-A")
	fixtureGit(t, w.Path, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
		"commit", "-m", message)
	return fixtureGitOutput(t, w.Path, "rev-parse", "HEAD^{commit}")
}

func assertResumeRecovered(t *testing.T, state WorkspaceState, err error, target string) {
	t.Helper()
	if err != nil || state.Baseline != target || state.Unpublished() {
		t.Fatalf("Resume = (Baseline=%q, LocalCommits=%d, Changed=%d, Untracked=%d, Unpublished=%t, err=%v), want (Baseline=%q, clean, nil)",
			state.Baseline, state.LocalCommits, state.ChangedPaths, state.UntrackedPaths, state.Unpublished(), err, target)
	}
}

// TestIntegrationResumeRecoversInterruptedSyncOnDivergedRow verifies that Resume
// recovers an interrupted synchronization (recorded in refs/abiline/sync) when the
// workspace row is benignly diverged: expected_sha differs from published_sha but
// the trees are identical (e.g. a legacy empty commit left by the pre-f297ace
// publication bug).
//
// Before the fix, Resume's exact-equality guard (Published == "" || Expected == Published)
// skipped resumeSync for such a row and localCommitCount misclassified the fetched,
// controller-verified target as the agent's unpublished local commit (LocalCommits=1),
// so the stale sync intent was never cleared and the task wedged.
func TestIntegrationResumeRecoversInterruptedSyncOnDivergedRow(t *testing.T) {
	ctx := t.Context()
	w := publishedWorkspaceFixture(t)
	published := w.Published

	// Step 1: a tree-unchanged (empty) commit E on top of the published head, then
	// import it into the controller bare repo so sameTree can resolve it.
	fixtureGit(t, w.Path, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
		"commit", "--allow-empty", "-m", "diverged head")
	diverged := fixtureGitOutput(t, w.Path, "rev-parse", "HEAD^{commit}")
	if diverged == published {
		t.Fatal("empty commit did not advance the head")
	}
	importWorktreeHeadIntoController(t, w)

	// Step 2: advance to a real descendant commit T of E and import it.
	wsWrite(t, w.Path, "README", "followup\n")
	target := commitInWorktree(t, w, "target")
	importWorktreeHeadIntoController(t, w)

	// Rewire the row to the legacy benignly-diverged state and simulate the crash
	// point of installHead after checkoutBranchAt.
	w.Expected, w.Published = diverged, published
	simulateInterruptedInstallHead(t, w, target)

	// Must recover via resumeSync (Baseline=T, no unpublished work).
	state, err := w.Resume(ctx)
	assertResumeRecovered(t, state, err, target)

	// resumeSync returns Baseline=target without clearing the intent; the server's
	// completeSync records the new head and calls ClearSync. Verify that path clears
	// the stale intent so subsequent runs do not see it.
	if err := w.ClearSync(ctx, target); err != nil {
		t.Fatalf("ClearSync: %v", err)
	}
	if ref := fixtureGitOutput(t, w.Repository, "for-each-ref", "--format=%(objectname)", syncRef); ref != "" {
		t.Fatalf("sync intent not cleared after recovery: %q", ref)
	}
}

// TestIntegrationResumeRecoversInterruptedSyncOnDivergedRowNonFastForward verifies
// recovery when the interrupted sync's target does not descend from the diverged
// expected_sha (e.g. a PR branch force-push where FastForwardOnly=false permits a
// rewritten target). Before the fix, Resume returned ErrWorkspaceIdentity because
// localCommitCount's merge-base ancestry check failed against the non-descendant.
func TestIntegrationResumeRecoversInterruptedSyncOnDivergedRowNonFastForward(t *testing.T) {
	ctx := t.Context()
	w := publishedWorkspaceFixture(t)
	published := w.Published

	// Empty commit E on top of the published head (benign divergence).
	fixtureGit(t, w.Path, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
		"commit", "--allow-empty", "-m", "diverged head")
	diverged := fixtureGitOutput(t, w.Path, "rev-parse", "HEAD^{commit}")
	importWorktreeHeadIntoController(t, w)

	// Reset back to the published head and create a real target T' on top of it, so
	// T' does NOT descend from E (a rewritten, non-fast-forward target).
	fixtureGit(t, w.Path, "reset", "--hard", published)
	wsWrite(t, w.Path, "README", "rewritten\n")
	target := commitInWorktree(t, w, "rewritten target")
	importWorktreeHeadIntoController(t, w)

	// Benignly diverged row + interrupted sync at T'.
	w.Expected, w.Published = diverged, published
	simulateInterruptedInstallHead(t, w, target)

	// Must recover via resumeSync regardless of T's ancestry against E.
	state, err := w.Resume(ctx)
	assertResumeRecovered(t, state, err, target)
}

// TestIntegrationResumeRecoversInterruptedSyncOnAlignedRow is the control for the
// diverged-row cases: with expected_sha == published_sha, the same interrupted sync
// has always recovered via resumeSync. This guards against regressing the existing
// crash-recovery path when the benign-divergence tolerance is added to the guard.
func TestIntegrationResumeRecoversInterruptedSyncOnAlignedRow(t *testing.T) {
	ctx := t.Context()
	w := publishedWorkspaceFixture(t)

	// Advance the worktree to a real descendant commit T of the published head.
	wsWrite(t, w.Path, "README", "followup\n")
	target := commitInWorktree(t, w, "target")
	importWorktreeHeadIntoController(t, w)

	// Aligned row (Expected == Published) + interrupted sync at T.
	simulateInterruptedInstallHead(t, w, target)

	state, err := w.Resume(ctx)
	assertResumeRecovered(t, state, err, target)
}

// TestIntegrationResumeSkipsSyncIntentOnRealDivergence verifies that Resume does NOT
// consult the sync intent when expected_sha and published_sha differ in tree
// (genuinely unpublished work): the benign-divergence tolerance must not over-apply
// and mask real divergence as a recoverable sync.
func TestIntegrationResumeSkipsSyncIntentOnRealDivergence(t *testing.T) {
	ctx := t.Context()
	w := publishedWorkspaceFixture(t)
	published := w.Published

	// Real (tree-changing) commit E on top of the published head.
	wsWrite(t, w.Path, "README", "unpublished\n")
	diverged := commitInWorktree(t, w, "unpublished")
	if diverged == published {
		t.Fatal("real commit did not advance the head")
	}
	importWorktreeHeadIntoController(t, w)

	// Advance to a real descendant commit T of E.
	wsWrite(t, w.Path, "README", "followup\n")
	target := commitInWorktree(t, w, "target")
	importWorktreeHeadIntoController(t, w)

	// Real divergence (different trees) + a stale sync intent that must be ignored.
	w.Expected, w.Published = diverged, published
	simulateInterruptedInstallHead(t, w, target)

	state, err := w.Resume(ctx)
	if err != nil {
		t.Fatalf("Resume returned unexpected error: %v", err)
	}
	if state.Baseline != diverged {
		t.Fatalf("Baseline = %q, want %q (must not advance to the sync target on real divergence)",
			state.Baseline, diverged)
	}
	if !state.Unpublished() {
		t.Fatalf("Resume must report unpublished work on real divergence: LocalCommits=%d, Changed=%d, Untracked=%d",
			state.LocalCommits, state.ChangedPaths, state.UntrackedPaths)
	}
	if state.LocalCommits != 1 {
		t.Fatalf("LocalCommits = %d, want 1 (T is one commit ahead of E)", state.LocalCommits)
	}
	// The sync intent must remain uncleared because resumeSync was not invoked.
	if ref := fixtureGitOutput(t, w.Repository, "for-each-ref", "--format=%(objectname)", syncRef); ref != target {
		t.Fatalf("sync intent = %q, want %q (must not be cleared when divergence is real)", ref, target)
	}
}
