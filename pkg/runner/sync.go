package runner

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const (
	syncRef     = "refs/abiline/sync"
	IncomingRef = "refs/abiline/incoming"
)

var (
	ErrBranchTaken    = errors.New("The issue branch already exists without a confirmed push from this task. Ask a maintainer to check branch ownership before retrying.")
	ErrBranchReplaced = errors.New("The remote history has diverged from the saved commit. Ask a maintainer to reconcile the branch before retrying.")
)

// PendingBaseUpdate checks the base and the intended destination in one remote snapshot.
func (w Workspace) PendingBaseUpdate(ctx context.Context, pat string) (string, error) {
	base, branch := "refs/heads/"+w.BaseBranch, "refs/heads/"+w.Branch
	refs, err := w.remoteGit(ctx, w.Repository, pat, "ls-remote", "--refs", w.Remote, base, branch)
	if err != nil {
		return "", err
	}
	var head string
	for line := range strings.SplitSeq(refs, "\n") {
		sha, ref, _ := strings.Cut(line, "\t")
		if ref == branch {
			return "", ErrBranchTaken
		}
		if ref != base || !shaPattern.MatchString(sha) || head != "" {
			return "", ErrRemoteChanged
		}
		head = sha
	}
	if head == "" {
		return "", ErrRemoteChanged
	}
	previous, err := w.resumeBase(ctx)
	if err != nil || head == w.Expected || previous == head {
		return "", err
	}
	if previous != w.Expected {
		return "", ErrUnpublishedWorkspace
	}
	return head, nil
}

// A repair can stop after SQLite records the new base but before the scan ref advances.
func (w Workspace) resumeBase(ctx context.Context) (string, error) {
	previous, err := w.baseCommit(ctx)
	if err != nil || previous == w.Expected {
		return previous, err
	}
	incoming, err := w.bareGit(ctx, "for-each-ref", "--format=%(objectname)", IncomingRef)
	if err != nil || incoming != w.Expected {
		return previous, err
	}
	return w.Expected, w.RecordBase(ctx)
}

type WorkspaceState struct {
	Created         bool
	Baseline        string
	SubmoduleRefsAt string
	Incoming        string
	LocalCommits    int
	ChangedPaths    int
	UntrackedPaths  int
}

func (state WorkspaceState) Unpublished() bool {
	return state.LocalCommits != 0 || state.ChangedPaths != 0 || state.UntrackedPaths != 0
}

// ReuseHead accepts only the recorded checkout or a clean checkout pinned by controller Git before a sync.
func (w Workspace) ReuseHead(ctx context.Context) (string, error) {
	state, err := w.Resume(ctx)
	if err != nil {
		return "", err
	}
	if state.Unpublished() {
		return "", ErrUnpublishedWorkspace
	}
	return state.Baseline, nil
}

// Resume never advances the baseline to an unpublished local commit.
func (w Workspace) Resume(ctx context.Context) (WorkspaceState, error) {
	state := WorkspaceState{Baseline: w.Expected}
	benign := w.Published == "" || w.Expected == w.Published
	if !benign {
		same, err := w.sameTree(ctx, w.Expected, w.Published)
		if err != nil {
			return state, err
		}
		benign = same
	}
	if benign {
		target, err := w.bareGit(ctx, "for-each-ref", "--format=%(objectname)", syncRef)
		if err != nil {
			return state, err
		}
		if target != "" {
			return w.resumeSync(ctx, target)
		}
	}

	var err error
	state.LocalCommits, err = w.localCommitCount(ctx)
	if err != nil {
		return state, err
	}
	state.ChangedPaths, state.UntrackedPaths, err = w.fileChanges(ctx)
	if err != nil {
		return state, err
	}
	return state, w.verifySubmodules(ctx)
}

func (w Workspace) localCommitCount(ctx context.Context) (int, error) {
	head, err := w.verifiedHead(ctx)
	if err != nil || head == w.Expected {
		return 0, err
	}
	output, err := w.localGit(ctx, "rev-list", "--count", w.Expected+".."+head)
	if err != nil {
		return 0, err
	}
	count, err := strconv.Atoi(output)
	if err != nil || count < 1 {
		return count, ErrWorkspaceIdentity
	}
	return count, nil
}

// Only a clean checkout can complete an interrupted synchronization, including a rebase.
func (w Workspace) resumeSync(ctx context.Context, target string) (WorkspaceState, error) {
	state := WorkspaceState{Baseline: w.Expected}
	head, err := w.identityHead(ctx)
	if err != nil {
		return state, err
	}
	if head != w.Expected && head != target {
		return state, ErrUnpublishedWorkspace
	}
	changed, err := w.hasFileChanges(ctx)
	if err != nil {
		return state, err
	}
	if changed {
		return state, ErrUnpublishedWorkspace
	}
	if err := w.verifySubmodules(ctx); err != nil {
		return state, err
	}
	// A crash before checkout or after the SQLite update only leaves a stale intent.
	if head == w.Expected {
		return state, w.ClearSync(ctx, target)
	}
	state.Baseline = head
	return state, nil
}

// RecordBase advances the outgoing scan baseline after SQLite records the verified base.
func (w Workspace) RecordBase(ctx context.Context) error {
	_, err := w.bareGit(ctx, "update-ref", "refs/abiline/base", w.Expected)
	return err
}

func (w Workspace) ClearSync(ctx context.Context, target string) error {
	if w.Published == "" && w.Expected == target {
		if err := w.RecordBase(ctx); err != nil {
			return err
		}
	}
	_, err := w.bareGit(ctx, "update-ref", "-d", syncRef, target)
	return err
}

// An empty commit can advance the recorded checkout without changing the published tree.
func (w Workspace) verifyPublishedTree(ctx context.Context) error {
	if w.Published == "" || w.Expected == w.Published {
		return nil
	}
	same, err := w.sameTree(ctx, w.Expected, w.Published)
	if err != nil {
		return err
	}
	if !same {
		return ErrUnpublishedWorkspace
	}
	return nil
}

func (w Workspace) sameTree(ctx context.Context, a, b string) (bool, error) {
	treeA, err := w.bareGit(ctx, "rev-parse", a+"^{tree}")
	if err != nil {
		return false, err
	}
	treeB, err := w.bareGit(ctx, "rev-parse", b+"^{tree}")
	if err != nil {
		return false, err
	}
	return treeA == treeB, nil
}

type SyncTarget struct {
	Branch          string
	SHA             string
	FastForwardOnly bool
}

// OfferHead imports a verified advance without moving HEAD, changing the index or recording a checkout intent.
func (w Workspace) OfferHead(ctx context.Context, pat, head string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	branch := w.Branch
	if w.Published == "" {
		branch = w.BaseBranch
	}
	if err := w.VerifySyncTarget(ctx, pat, SyncTarget{
		Branch:          branch,
		SHA:             head,
		FastForwardOnly: true,
	}); err != nil {
		return err
	}
	if w.Submodules {
		changed, _, err := w.submoduleChanges(ctx, w.Expected, head, false)
		if err != nil || changed {
			return errors.Join(ErrSubmodules, err)
		}
	}
	if err := w.importHead(ctx, w.Repository, ".", head+"\n^"+w.Expected); err != nil {
		return err
	}
	if err := w.checkIgnoredFiles(ctx, head); err != nil {
		return err
	}
	_, err := w.localGit(ctx, "update-ref", "--no-deref", IncomingRef, head)
	return err
}

func (w Workspace) VerifyRepair(ctx context.Context) error {
	head, err := w.identityHead(ctx)
	if err != nil {
		return err
	}
	if err := w.checkUnmerged(ctx); err != nil {
		return err
	}
	return w.verifyAncestry(ctx, head)
}

func (w Workspace) checkUnmerged(ctx context.Context) error {
	unmerged, err := w.localGit(ctx, "ls-files", "--unmerged", "-z")
	if err != nil {
		return err
	}
	if unmerged != "" {
		return ErrRepairConflict
	}
	return nil
}

// SyncHead imports a verified branch tip without giving workspace Git credentials or access to controller Git.
func (w Workspace) SyncHead(ctx context.Context, pat string, target SyncTarget) (result error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := w.VerifySyncTarget(ctx, pat, target); err != nil {
		return err
	}
	var update submoduleUpdate
	defer func() { result = update.cleanup(result) }()
	if err := w.stageHead(ctx, pat, target.SHA, &update); err != nil {
		return err
	}
	return w.installHead(ctx, target.SHA, update)
}

func (w Workspace) stageHead(ctx context.Context, pat, head string, update *submoduleUpdate) error {
	if err := w.importHead(ctx, w.Repository, ".", head+"\n^"+w.Expected); err != nil {
		return err
	}
	if err := w.stageSubmodules(ctx, pat, head, update); err != nil {
		return err
	}
	return w.requireCleanCheckout(ctx)
}

func (w Workspace) installHead(ctx context.Context, head string, update submoduleUpdate) error {
	if _, err := w.bareGit(ctx, "update-ref", syncRef, head); err != nil {
		return err
	}
	if err := w.checkoutBranchAt(ctx, head); err != nil {
		return err
	}
	if err := w.installSubmodules(ctx, update); err != nil {
		return errors.Join(ErrSubmodules, err)
	}
	if err := w.verifySubmodules(ctx); err != nil {
		return err
	}
	w.Expected = head
	if err := w.requireCleanCheckout(ctx); err != nil {
		return err
	}
	return w.cacheSubmoduleRefs(update.stage)
}

// VerifySyncTarget fetches and checks the remote history in controller Git without touching the checkout.
func (w Workspace) VerifySyncTarget(ctx context.Context, pat string, target SyncTarget) error {
	if target.Branch == "" || !shaPattern.MatchString(target.SHA) || !shaPattern.MatchString(w.Expected) {
		return ErrWorkspaceIdentity
	}
	if err := w.verifyPublishedTree(ctx); err != nil {
		return err
	}
	if _, err := w.fetchHead(ctx, pat, target.Branch, target.SHA); err != nil {
		return err
	}
	if target.FastForwardOnly {
		if _, err := w.bareGit(ctx, "merge-base", "--is-ancestor", w.Expected, target.SHA); err != nil {
			return errors.Join(ErrBranchReplaced, err)
		}
	}
	return nil
}

func (w Workspace) fetchHead(ctx context.Context, pat, branch, expected string) (string, error) {
	if _, err := w.remoteGit(ctx, w.Repository, pat, "fetch", "--no-tags", "--no-recurse-submodules",
		w.Remote, "+refs/heads/"+branch+":"+IncomingRef); err != nil {
		return "", errors.Join(ErrRemoteChanged, err)
	}
	head, err := w.bareGit(ctx, "rev-parse", "--verify", IncomingRef+"^{commit}")
	if err != nil || !shaPattern.MatchString(head) || expected != "" && head != expected {
		return "", errors.Join(ErrRemoteChanged, err)
	}
	return head, nil
}

func (w Workspace) requireCleanCheckout(ctx context.Context) error {
	changed, err := w.HasChanges(ctx)
	if err != nil || changed {
		return errors.Join(ErrWorkspaceIdentity, err)
	}
	return nil
}

func (w Workspace) importHead(ctx context.Context, source, destination, revisions string) error {
	importer, err := w.localCommand(ctx, "-C", destination, "index-pack", "--stdin")
	if err != nil {
		return err
	}
	export := controllerCommand(ctx, source, nil, "pack-objects", "--stdout", "--revs")
	export.Stdin = strings.NewReader(revisions + "\n")
	return transferPack(ctx, export, importer)
}

func transferPack(ctx context.Context, export, importer *exec.Cmd) error {
	reader, writer, err := os.Pipe()
	if err != nil {
		return err
	}
	export.Stdout = writer
	importer.Stdin = reader
	done := make(chan error, 1)
	go func() {
		done <- errors.Join(runSupervised(ctx, export), writer.Close())
	}()
	err = runSupervised(ctx, importer)
	return errors.Join(err, reader.Close(), <-done)
}
