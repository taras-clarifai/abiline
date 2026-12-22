package runner

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"
)

const syncRef = "refs/abiline/sync"

var (
	ErrBranchTaken    = errors.New("The issue branch already exists without a confirmed push from this task. Ask a maintainer to check branch ownership before retrying.")
	ErrBranchReplaced = errors.New("The remote history has diverged from the saved commit. Ask a maintainer to reconcile the branch before retrying.")
)

// PendingBaseUpdate checks the base and the intended destination in one remote snapshot.
func (w Workspace) PendingBaseUpdate(ctx context.Context, pat string) (string, error) {
	base, branch := "refs/heads/"+w.BaseBranch, "refs/heads/"+w.Branch
	refs, err := controllerGit(ctx, w.Repository, w.auth(pat), "ls-remote", "--refs", w.Remote, base, branch)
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
	if head == w.Expected {
		return "", nil
	}
	previous, err := w.bareGit(ctx, "rev-parse", "--verify", "refs/abiline/base^{commit}")
	if err != nil || previous == head {
		return "", err
	}
	if previous != w.Expected {
		return "", ErrUnpublishedWorkspace
	}
	return head, nil
}

// ReuseHead accepts only the recorded checkout or a clean checkout pinned by controller Git before a sync.
func (w Workspace) ReuseHead(ctx context.Context) (string, error) {
	head, err := w.identityHead(ctx)
	if err != nil {
		return "", err
	}
	var target string
	if w.Published == "" || w.Expected == w.Published {
		target, err = w.bareGit(ctx, "for-each-ref", "--format=%(objectname)", syncRef)
		if err != nil {
			return "", err
		}
	}
	if head != w.Expected && head != target {
		return "", ErrUnpublishedWorkspace
	}
	changed, err := w.hasFileChanges(ctx)
	if err != nil {
		return "", err
	}
	if changed {
		return "", ErrUnpublishedWorkspace
	}
	if err := w.verifySubmodules(ctx); err != nil {
		return "", err
	}
	// A crash before checkout or after the SQLite update only leaves a stale intent.
	if target != "" && head == w.Expected {
		return head, w.ClearSync(ctx, target)
	}
	return head, nil
}

func (w Workspace) ClearSync(ctx context.Context, target string) error {
	// Advance the outgoing change scan's baseline only after SQLite records the new checkout.
	if w.Published == "" && w.Expected == target {
		if _, err := w.bareGit(ctx, "update-ref", "refs/abiline/base", target); err != nil {
			return err
		}
	}
	_, err := w.bareGit(ctx, "update-ref", "-d", syncRef, target)
	return err
}

// sameTree reports whether two commits produce identical file trees, which means the
// only difference between them is metadata such as an empty commit. A tree-unchanged
// expected_sha that diverges from published_sha carries no unpublished content, so
// synchronization can safely proceed past such a benign divergence and let the next
// recorded head re-anchor both columns.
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

// SyncHead imports a verified branch tip without giving workspace Git the PAT or access to controller Git.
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
	return w.requireCleanCheckout(ctx)
}

// VerifySyncTarget fetches and checks the remote history in controller Git without touching the checkout.
func (w Workspace) VerifySyncTarget(ctx context.Context, pat string, target SyncTarget) error {
	if target.Branch == "" || !shaPattern.MatchString(target.SHA) || !shaPattern.MatchString(w.Expected) {
		return ErrWorkspaceIdentity
	}
	if w.Published != "" && w.Published != w.Expected {
		same, err := w.sameTree(ctx, w.Expected, w.Published)
		if err != nil {
			return err
		}
		if !same {
			return ErrUnpublishedWorkspace
		}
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
	const incoming = "refs/abiline/incoming"
	if _, err := controllerGit(ctx, w.Repository, w.auth(pat), "fetch", "--no-tags", "--no-recurse-submodules",
		w.Remote, "+refs/heads/"+branch+":"+incoming); err != nil {
		return "", errors.Join(ErrRemoteChanged, err)
	}
	head, err := w.bareGit(ctx, "rev-parse", "--verify", incoming+"^{commit}")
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
	reader, writer, err := os.Pipe()
	if err != nil {
		return err
	}
	export := controllerCommand(ctx, source, nil, "pack-objects", "--stdout", "--revs")
	export.Stdin = strings.NewReader(revisions + "\n")
	export.Stdout = writer
	importer.Stdin = reader
	done := make(chan error, 1)
	go func() {
		done <- errors.Join(runSupervised(ctx, export), writer.Close())
	}()
	err = runSupervised(ctx, importer)
	return errors.Join(err, reader.Close(), <-done)
}
