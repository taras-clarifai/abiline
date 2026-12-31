//go:build integration

package runner

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

// advanceRemoteBase commits a change on the remote base branch and returns the new head.
func advanceRemoteBase(t *testing.T, w Workspace, name, content string) string {
	t.Helper()
	fixtureGit(t, w.Remote, "checkout", w.upstreamBranch())
	wsWrite(t, w.Remote, name, content)
	fixtureGit(t, w.Remote, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "add", "-A")
	fixtureGit(t, w.Remote, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-m", "Upstream "+name)
	head := fixtureGitOutput(t, w.Remote, "rev-parse", "HEAD^{commit}")
	fixtureGit(t, w.Remote, "checkout", w.Branch)
	return head
}

// deleteRemoteBase commits a deletion of name on the remote base branch.
func deleteRemoteBase(t *testing.T, w Workspace, name string) {
	t.Helper()
	fixtureGit(t, w.Remote, "checkout", w.upstreamBranch())
	fixtureGit(t, w.Remote, "rm", "-f", "--", name)
	fixtureGit(t, w.Remote, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
		"commit", "-m", "Upstream delete "+name)
	fixtureGit(t, w.Remote, "checkout", w.Branch)
}

// agentMergeBase simulates the agent fetching and merging the updated base branch.
func agentMergeBase(t *testing.T, w Workspace) {
	t.Helper()
	fixtureGit(t, w.Path, "fetch", w.Remote, w.upstreamBranch())
	fixtureGit(t, w.Path, "-c", "user.name=Dev", "-c", "user.email=d@example.invalid",
		"merge", "--no-edit", "FETCH_HEAD")
	if w.Submodules {
		fixtureGit(t, w.Path, "submodule", "update", "--init", "--recursive")
	}
}

// TestIntegrationAgentMergeRestrictedPath verifies that an agent-initiated merge of
// a newer base tip (containing a restricted path like .env) does not falsely block
// publication. Before the fix, the stale scan baseline caused the upstream .env to
// be attributed to the agent and errHistoryPath was returned.
func TestIntegrationAgentMergeRestrictedPath(t *testing.T) {
	t.Run("unpublished", func(t *testing.T) {
		ctx := t.Context()
		w := publishedWorkspaceFixture(t)
		w.Published = ""
		// Simulate an agent feature commit.
		wsWrite(t, w.Path, "feature", "local\n")
		commitInWorktree(t, w, "Feature")
		// Upstream adds a restricted path after the workspace was created.
		advanceRemoteBase(t, w, ".env", "upstream\n")
		// Agent merges the updated base branch on its own initiative.
		agentMergeBase(t, w)
		head, changed, err := w.Candidate(ctx, "agent-merge", "", nil)
		if err != nil || !changed {
			t.Fatalf("agent merge of restricted path: changed=%v, err=%v", changed, err)
		}
		if !strings.Contains(fixtureGitOutput(t, w.Repository, "diff", "--name-only", w.Expected+".."+head), "feature") {
			t.Fatalf("candidate does not contain the agent's feature")
		}
	})

	t.Run("published", func(t *testing.T) {
		ctx := t.Context()
		w := publishedWorkspaceFixture(t)
		w.UpstreamBranch = "main"
		// Simulate an agent feature commit on top of the published head.
		wsWrite(t, w.Path, "feature", "local\n")
		commitInWorktree(t, w, "Feature")
		// Upstream adds a restricted path after the workspace was created.
		advanceRemoteBase(t, w, ".env", "upstream\n")
		// Agent merges the updated base branch on its own initiative.
		agentMergeBase(t, w)
		head, changed, err := w.Candidate(ctx, "agent-merge-pr", "", nil)
		if err != nil || !changed {
			t.Fatalf("PR agent merge of restricted path: changed=%v, err=%v", changed, err)
		}
		if !strings.Contains(fixtureGitOutput(t, w.Repository, "diff", "--name-only", w.Published+".."+head), "feature") {
			t.Fatalf("candidate does not contain the agent's feature")
		}
	})

	t.Run("published_divergent", func(t *testing.T) {
		ctx := t.Context()
		w := publishedWorkspaceFixture(t)
		w.UpstreamBranch = "main"
		// Add a task-branch commit so Expected has commits absent from main,
		// matching a real published PR task (the published fixture initializes
		// Expected to main's initial commit, which would not exercise the
		// divergent-history ancestry check).
		wsWrite(t, w.Path, "task-file", "task\n")
		taskCommit := commitInWorktree(t, w, "Task branch commit")
		importWorktreeHeadIntoController(t, w)
		w.Expected, w.Published = taskCommit, taskCommit
		// Simulate an agent feature commit on top of the published head.
		wsWrite(t, w.Path, "feature", "local\n")
		commitInWorktree(t, w, "Feature")
		// Upstream adds a restricted path after the workspace was created.
		advanceRemoteBase(t, w, ".env", "upstream\n")
		// Agent merges the updated base branch on its own initiative.
		agentMergeBase(t, w)
		head, changed, err := w.Candidate(ctx, "agent-merge-divergent", "", nil)
		if err != nil || !changed {
			t.Fatalf("divergent PR agent merge of restricted path: changed=%v, err=%v", changed, err)
		}
		if !strings.Contains(fixtureGitOutput(t, w.Repository, "diff", "--name-only", w.Published+".."+head), "feature") {
			t.Fatalf("candidate does not contain the agent's feature")
		}
	})

	t.Run("published_divergent_restricted", func(t *testing.T) {
		ctx := t.Context()
		w := publishedWorkspaceFixture(t)
		w.UpstreamBranch = "main"
		// A published PR task can already contain a restricted path pushed by a
		// human. After the agent merges a newer upstream tip, that already-published
		// content must not be re-scanned and attributed to the agent.
		wsWrite(t, w.Path, "task-file", "task\n")
		wsWrite(t, w.Path, ".env", "TOKEN=task\n")
		taskCommit := commitInWorktree(t, w, "Task branch commit with restricted path")
		importWorktreeHeadIntoController(t, w)
		w.Expected, w.Published = taskCommit, taskCommit
		// Simulate an agent feature commit on top of the published head.
		wsWrite(t, w.Path, "feature", "local\n")
		commitInWorktree(t, w, "Feature")
		// Upstream advances with a non-restricted change (no conflict with .env).
		advanceRemoteBase(t, w, "upstream.txt", "upstream\n")
		// Agent merges the updated base branch on its own initiative.
		agentMergeBase(t, w)
		head, changed, err := w.Candidate(ctx, "agent-merge-divergent-restricted", "", nil)
		if err != nil || !changed {
			t.Fatalf("divergent PR agent merge with published restricted path: changed=%v, err=%v", changed, err)
		}
		if !strings.Contains(fixtureGitOutput(t, w.Repository, "diff", "--name-only", w.Published+".."+head), "feature") {
			t.Fatalf("candidate does not contain the agent's feature")
		}
	})

	// unpublished_ours_merge guards finding: when the recorded base is an
	// ancestor of the verified upstream tip, excluding both lets an "ours"
	// merge drop the upstream restricted path undetected (the merge tree matches
	// the feature parent, so a combined diff omits the removed path). The scan
	// must still catch the removal.
	t.Run("unpublished_ours_merge", func(t *testing.T) {
		ctx := t.Context()
		w := publishedWorkspaceFixture(t)
		w.Published = ""
		wsWrite(t, w.Path, "feature", "local\n")
		commitInWorktree(t, w, "Feature")
		advanceRemoteBase(t, w, ".env", "upstream\n")
		// Agent merges upstream with -s ours, retaining the feature tree and
		// dropping the upstream .env.
		fixtureGit(t, w.Path, "fetch", w.Remote, w.upstreamBranch())
		fixtureGit(t, w.Path, "-c", "user.name=Dev", "-c", "user.email=d@example.invalid",
			"merge", "--no-edit", "-s", "ours", "FETCH_HEAD")
		if _, _, err := w.Candidate(ctx, "agent-ours-merge", "", nil); !errors.Is(err, errHistoryPath) {
			t.Fatalf("ours merge dropping upstream .env: err=%v, want errHistoryPath", err)
		}
	})

	// unpublished_sequential_merges guards finding: after the agent merges U1
	// (adds .env) and then U2, the first merge's restricted path must stay
	// excluded from attribution. With the recorded base also excluded, U1's .env
	// was diffed against the feature parent and blamed on the agent.
	t.Run("unpublished_sequential_merges", func(t *testing.T) {
		ctx := t.Context()
		w := publishedWorkspaceFixture(t)
		w.Published = ""
		wsWrite(t, w.Path, "feature", "local\n")
		commitInWorktree(t, w, "Feature")
		advanceRemoteBase(t, w, ".env", "upstream\n")
		agentMergeBase(t, w)
		advanceRemoteBase(t, w, "upstream2.txt", "upstream2\n")
		agentMergeBase(t, w)
		head, changed, err := w.Candidate(ctx, "agent-merge-sequential", "", nil)
		if err != nil || !changed {
			t.Fatalf("sequential agent merges: changed=%v, err=%v", changed, err)
		}
		if !strings.Contains(fixtureGitOutput(t, w.Repository, "diff", "--name-only", w.Expected+".."+head), "feature") {
			t.Fatalf("candidate does not contain the agent's feature")
		}
	})

	// published_divergent_multilevel guards finding: a later merge of two
	// branches that both descend from the published tip must not lose the
	// upstream history an earlier merge absorbed. Single-tip inheritance made
	// both parents carry only the published tip, so the merge was diffed against
	// each parent with -m and the upstream .env (absent from one parent) was
	// blamed on the agent. Carrying the inherited set of verified bases makes
	// the merge use --cc, which omits paths matching any verified parent.
	t.Run("published_divergent_multilevel", func(t *testing.T) {
		ctx := t.Context()
		w := publishedWorkspaceFixture(t)
		w.UpstreamBranch = "main"
		wsWrite(t, w.Path, "task-file", "task\n")
		taskCommit := commitInWorktree(t, w, "Task branch commit")
		importWorktreeHeadIntoController(t, w)
		w.Expected, w.Published = taskCommit, taskCommit
		wsWrite(t, w.Path, "feature", "local\n")
		commitInWorktree(t, w, "Feature")
		advanceRemoteBase(t, w, ".env", "upstream\n")
		agentMergeBase(t, w)
		// A second branch off the published tip, merged back in. Its parent
		// carries only the published history.
		fixtureGit(t, w.Path, "branch", "side", taskCommit)
		fixtureGit(t, w.Path, "checkout", "side")
		wsWrite(t, w.Path, "side", "side\n")
		commitInWorktree(t, w, "Side")
		fixtureGit(t, w.Path, "checkout", w.Branch)
		fixtureGit(t, w.Path, "-c", "user.name=Dev", "-c", "user.email=d@example.invalid",
			"merge", "--no-edit", "side")
		head, changed, err := w.Candidate(ctx, "agent-merge-multilevel", "", nil)
		if err != nil || !changed {
			t.Fatalf("multilevel PR agent merge: changed=%v, err=%v", changed, err)
		}
		if !strings.Contains(fixtureGitOutput(t, w.Repository, "diff", "--name-only", w.Published+".."+head), "feature") {
			t.Fatalf("candidate does not contain the agent's feature")
		}
	})

	// published_divergent_merge_deletes_env guards finding: a merge combining the
	// published tip and the upstream base tip is diffed with --cc, which omits
	// paths matching any verified parent. A path the merge deleted from the
	// upstream side is hidden when the published parent never had it, so the scan
	// must also report deletions relative to each verified parent. The
	// published_divergent_multilevel case above is the retaining control.
	t.Run("published_divergent_merge_deletes_env", func(t *testing.T) {
		ctx := t.Context()
		w := publishedWorkspaceFixture(t)
		w.UpstreamBranch = "main"
		wsWrite(t, w.Path, "task-file", "task\n")
		taskCommit := commitInWorktree(t, w, "Task branch commit")
		importWorktreeHeadIntoController(t, w)
		w.Expected, w.Published = taskCommit, taskCommit
		wsWrite(t, w.Path, "feature", "local\n")
		commitInWorktree(t, w, "Feature")
		advanceRemoteBase(t, w, ".env", "upstream\n")
		agentMergeBase(t, w)
		// A second branch off the published tip, merged back in with .env deleted
		// during resolution. The deletion matches the side parent (no .env) and
		// would disappear from a --cc scan.
		fixtureGit(t, w.Path, "branch", "side", taskCommit)
		fixtureGit(t, w.Path, "checkout", "side")
		wsWrite(t, w.Path, "side", "side\n")
		commitInWorktree(t, w, "Side")
		fixtureGit(t, w.Path, "checkout", w.Branch)
		fixtureGit(t, w.Path, "-c", "user.name=Dev", "-c", "user.email=d@example.invalid",
			"merge", "--no-commit", "side")
		fixtureGit(t, w.Path, "rm", "-f", ".env")
		commitInWorktree(t, w, "Merge side dropping env")
		if _, _, err := w.Candidate(ctx, "agent-merge-deletes-env", "", nil); !errors.Is(err, errHistoryPath) {
			t.Fatalf("merge deleting upstream .env: err=%v, want errHistoryPath", err)
		}
	})

	// published_divergent_ours_merge guards finding: a direct "git merge -s ours"
	// of the upstream tip on a published task drops the upstream .env while the
	// merge is still diffed with --cc (verified published and upstream parents),
	// hiding the deletion against the published parent. The scan must reject it.
	t.Run("published_divergent_ours_merge", func(t *testing.T) {
		ctx := t.Context()
		w := publishedWorkspaceFixture(t)
		w.UpstreamBranch = "main"
		wsWrite(t, w.Path, "task-file", "task\n")
		taskCommit := commitInWorktree(t, w, "Task branch commit")
		importWorktreeHeadIntoController(t, w)
		w.Expected, w.Published = taskCommit, taskCommit
		wsWrite(t, w.Path, "feature", "local\n")
		commitInWorktree(t, w, "Feature")
		advanceRemoteBase(t, w, ".env", "upstream\n")
		fixtureGit(t, w.Path, "fetch", w.Remote, w.upstreamBranch())
		fixtureGit(t, w.Path, "-c", "user.name=Dev", "-c", "user.email=d@example.invalid",
			"merge", "--no-edit", "-s", "ours", "FETCH_HEAD")
		if _, _, err := w.Candidate(ctx, "agent-ours-merge-divergent", "", nil); !errors.Is(err, errHistoryPath) {
			t.Fatalf("ours merge dropping upstream .env: err=%v, want errHistoryPath", err)
		}
	})

	// published_divergent_upstream_deletes_env guards finding: when a restricted
	// path is part of the common history (both the published tip and the upstream
	// tip carry it) and upstream then deletes it, a normal merge correctly removes
	// it. The per-parent deletion scan nevertheless reported the path against the
	// published parent and blocked the clean merge. Comparing against the verified
	// parents' common ancestor excludes a deletion a verified parent also made.
	t.Run("published_divergent_upstream_deletes_env", func(t *testing.T) {
		ctx := t.Context()
		w := publishedWorkspaceFixture(t)
		w.UpstreamBranch = "main"
		// Put .env in the common history: upstream adds it and the agent merges it,
		// so the published tip and the upstream tip share it.
		advanceRemoteBase(t, w, ".env", "common\n")
		agentMergeBase(t, w)
		wsWrite(t, w.Path, "task-file", "task\n")
		taskCommit := commitInWorktree(t, w, "Task branch commit")
		importWorktreeHeadIntoController(t, w)
		w.Expected, w.Published = taskCommit, taskCommit
		wsWrite(t, w.Path, "feature", "local\n")
		commitInWorktree(t, w, "Feature")
		// Upstream deletes the shared .env.
		deleteRemoteBase(t, w, ".env")
		agentMergeBase(t, w)
		head, changed, err := w.Candidate(ctx, "agent-merge-upstream-deletes-env", "", nil)
		if err != nil || !changed {
			t.Fatalf("clean upstream .env deletion: changed=%v, err=%v", changed, err)
		}
		if !strings.Contains(fixtureGitOutput(t, w.Repository, "diff", "--name-only", w.Published+".."+head), "feature") {
			t.Fatalf("candidate does not contain the agent's feature")
		}
	})

	// published_divergent_ours_merge_modifies_env guards finding: when a restricted
	// path is in the common history and upstream advances it, an agent can merge
	// with -s ours and retain the older version. --cc omits the path (it matches the
	// published parent) and a deletion scan misses it (the path is modified, not
	// deleted). The scan must detect the stale -s ours rollback as a restricted-path
	// modification relative to the verified parents' common ancestor.
	t.Run("published_divergent_ours_merge_modifies_env", func(t *testing.T) {
		ctx := t.Context()
		w := publishedWorkspaceFixture(t)
		w.UpstreamBranch = "main"
		// Put .env v1 in the common history.
		advanceRemoteBase(t, w, ".env", "v1\n")
		agentMergeBase(t, w)
		wsWrite(t, w.Path, "task-file", "task\n")
		taskCommit := commitInWorktree(t, w, "Task branch commit")
		importWorktreeHeadIntoController(t, w)
		w.Expected, w.Published = taskCommit, taskCommit
		wsWrite(t, w.Path, "feature", "local\n")
		commitInWorktree(t, w, "Feature")
		// Upstream advances .env to v2.
		advanceRemoteBase(t, w, ".env", "v2\n")
		// Agent merges with -s ours, retaining the older .env v1.
		fixtureGit(t, w.Path, "fetch", w.Remote, w.upstreamBranch())
		fixtureGit(t, w.Path, "-c", "user.name=Dev", "-c", "user.email=d@example.invalid",
			"merge", "--no-edit", "-s", "ours", "FETCH_HEAD")
		if _, _, err := w.Candidate(ctx, "agent-ours-merge-modifies-env", "", nil); !errors.Is(err, errHistoryPath) {
			t.Fatalf("ours merge retaining stale .env: err=%v, want errHistoryPath", err)
		}
	})
}

// TestIntegrationAgentMergeFastForward verifies that an agent-initiated
// fast-forward to the upstream tip (no own commits) produces an empty outgoing
// range that Candidate accepts rather than failing with errObjectScan.
func TestIntegrationAgentMergeFastForward(t *testing.T) {
	ctx := t.Context()
	w := publishedWorkspaceFixture(t)
	w.Published = ""
	// Upstream advances with a non-restricted change.
	advanceRemoteBase(t, w, "upstream.txt", "upstream\n")
	// Agent fast-forwards to the upstream tip without own commits.
	agentMergeBase(t, w)
	if _, _, err := w.Candidate(ctx, "agent-ff", "", nil); err != nil {
		t.Fatalf("agent fast-forward to upstream tip: %v", err)
	}
}

// TestIntegrationAgentMergeLargeObject verifies that an agent-initiated merge of
// a newer base tip containing a large blob (> 1 MiB) does not falsely block
// publication with errObjectTooLarge.
func TestIntegrationAgentMergeLargeObject(t *testing.T) {
	ctx := t.Context()
	w := publishedWorkspaceFixture(t)
	w.Published = ""
	wsWrite(t, w.Path, "feature", "local\n")
	commitInWorktree(t, w, "Feature")
	large := strings.Repeat("x", 2<<20)
	advanceRemoteBase(t, w, "large.bin", large)
	agentMergeBase(t, w)
	if _, _, err := w.Candidate(ctx, "agent-merge-large", "", nil); err != nil {
		t.Fatalf("agent merge of large upstream object: %v", err)
	}
}

// TestIntegrationAgentMergeNoFalseNegative verifies that the fix does not suppress
// a genuine restricted-path change made by the agent itself. The agent's own .env
// must still be caught by the scan.
func TestIntegrationAgentMergeNoFalseNegative(t *testing.T) {
	ctx := t.Context()
	w := publishedWorkspaceFixture(t)
	w.Published = ""
	advanceRemoteBase(t, w, "upstream.txt", "upstream\n")
	agentMergeBase(t, w)
	// Agent adds its own restricted path.
	wsWrite(t, w.Path, ".env", "local\n")
	commitInWorktree(t, w, "Agent restricted")
	if _, _, err := w.Candidate(ctx, "agent-restricted", "", nil); !errors.Is(err, errHistoryPath) {
		t.Fatalf("agent's own restricted path not caught: %v", err)
	}
}

// TestIntegrationAgentMergeNoBaseAdvance verifies that the fix does not change
// behavior when the agent did not merge a newer base tip. The scan should use
// the recorded baseline as before.
func TestIntegrationAgentMergeNoBaseAdvance(t *testing.T) {
	ctx := t.Context()
	w := publishedWorkspaceFixture(t)
	w.Published = ""
	wsWrite(t, w.Path, "feature", "local\n")
	// Do NOT advance the remote base or merge it.
	head := commitInWorktree(t, w, "Feature")
	base, err := w.mergedBaseTip(ctx, head, "", w.Expected)
	if err != nil {
		t.Fatalf("mergedBaseTip: %v", err)
	}
	if base != w.Expected {
		t.Fatalf("mergedBaseTip advanced base without a merge: got %s, want %s", base, w.Expected)
	}
}

// TestIntegrationAgentMergeSubmodulePin verifies that an agent-initiated merge of
// a newer base tip that changes a submodule pin does not falsely trigger
// ErrPinConfig for the upstream pin change.
func TestIntegrationAgentMergeSubmodulePin(t *testing.T) {
	ctx := t.Context()
	w := publishedSubmoduleWorkspace(t)
	w.UpstreamBranch = "main"
	dep := filepath.Join(w.Remote, "dep")
	fixtureGit(t, dep, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
		"commit", "--allow-empty", "-m", "New upstream pin")
	pin := fixtureGitOutput(t, dep, "rev-parse", "HEAD")
	fixtureGit(t, dep, "push", "origin", "HEAD:refs/heads/update")
	fixtureGit(t, w.Remote, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
		"commit", "-am", "Update upstream pin")
	wsWrite(t, w.Path, "feature", "local\n")
	commitInWorktree(t, w, "Feature")
	agentMergeBase(t, w)
	head, _, err := w.Candidate(ctx, "agent-merge-pin", "controller-only", nil)
	if err != nil {
		t.Fatalf("agent merge of upstream pin change: %v", err)
	}
	if got := fixtureGitOutput(t, w.Repository, "rev-parse", head+":dep"); got != pin {
		t.Fatalf("candidate dep pin %s, want %s", got, pin)
	}
}
