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
	refs, err := controllerGit(ctx, w.Repository, pat, "ls-remote", "--refs", w.Remote, base, branch)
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
	if head == w.Expected {
		return "", nil
	}
	previous, err := controllerGit(ctx, w.Repository, "", "rev-parse", "--verify", "refs/abiline/base^{commit}")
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
		target, err = controllerGit(ctx, w.Repository, "", "for-each-ref", "--format=%(objectname)", syncRef)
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
	if w.Submodules {
		if err := w.verifySubmodules(ctx); err != nil {
			return "", err
		}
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
		if _, err := controllerGit(ctx, w.Repository, "", "update-ref", "refs/abiline/base", target); err != nil {
			return err
		}
	}
	_, err := controllerGit(ctx, w.Repository, "", "update-ref", "-d", syncRef, target)
	return err
}

type SyncTarget struct {
	Branch          string
	SHA             string
	FastForwardOnly bool
}

// SyncHead imports a verified branch tip without giving workspace Git the PAT or access to controller Git.
func (w Workspace) SyncHead(ctx context.Context, pat string, target SyncTarget) (returnErr error) {
	head := target.SHA
	if target.Branch == "" || !shaPattern.MatchString(head) || !shaPattern.MatchString(w.Expected) {
		return ErrWorkspaceIdentity
	}
	if w.Published != "" && w.Published != w.Expected {
		return ErrUnpublishedWorkspace
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	const incoming = "refs/abiline/incoming"
	if _, err := controllerGit(ctx, w.Repository, pat, "fetch", "--no-tags", "--no-recurse-submodules",
		w.Remote, "+refs/heads/"+target.Branch+":"+incoming); err != nil {
		return err
	}
	actual, err := controllerGit(ctx, w.Repository, "", "rev-parse", "--verify", incoming+"^{commit}")
	if err != nil || actual != head {
		return errors.Join(ErrRemoteChanged, err)
	}
	if target.FastForwardOnly {
		if _, err := controllerGit(ctx, w.Repository, "", "merge-base", "--is-ancestor", w.Expected, head); err != nil {
			return errors.Join(ErrBranchReplaced, err)
		}
	}
	if err := w.importHead(ctx, w.Repository, ".", head+"\n^"+w.Expected); err != nil {
		return err
	}
	var update submoduleUpdate
	defer func() {
		if update.stage != "" && !errors.Is(returnErr, ErrProcessActive) {
			returnErr = errors.Join(returnErr, os.RemoveAll(update.stage))
		}
	}()
	if err := w.stageSubmodules(ctx, pat, head, &update); err != nil {
		return err
	}
	changed, err := w.HasChanges(ctx)
	if err != nil || changed {
		return errors.Join(ErrWorkspaceIdentity, err)
	}
	if _, err := controllerGit(ctx, w.Repository, "", "update-ref", syncRef, head); err != nil {
		return err
	}
	if _, err := w.localGit(ctx, "checkout", "--no-overwrite-ignore", "--no-recurse-submodules", "-B", w.Branch, head, "--"); err != nil {
		return err
	}
	if len(update.pins) != 0 {
		if err := w.installSubmodules(ctx, update); err != nil {
			return errors.Join(ErrSubmodules, err)
		}
	}
	if w.Submodules {
		if err := w.verifySubmodules(ctx); err != nil {
			return err
		}
	}
	w.Expected = head
	changed, err = w.HasChanges(ctx)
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
	export := controllerCommand(ctx, source, "", "pack-objects", "--stdout", "--revs")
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
