package runner

import (
	"context"
	"errors"
	"os/exec"
	"time"
)

var ErrMergeConflict = errors.New("The base branch has merge conflicts. Resolve them on the remote branch before retrying.")

// MergeBase returns the confirmed push even if synchronizing the checkout subsequently fails.
func (w Workspace) MergeBase(ctx context.Context, pat, branch, expectedBase string, authorize func(context.Context, string) error) (published string, result error) {
	if w.Expected != w.Published || !shaPattern.MatchString(w.Expected) {
		return "", ErrUnpublishedWorkspace
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	base, err := w.fetchHead(ctx, pat, branch, expectedBase)
	if err != nil {
		return "", err
	}
	head, err := w.buildBaseMerge(ctx, branch, base)
	if err != nil || head == "" {
		return "", err
	}
	var update submoduleUpdate
	defer func() { result = update.cleanup(result) }()
	if err := w.stageHead(ctx, pat, head, &update); err != nil {
		return "", err
	}
	if err := authorize(ctx, head); err != nil {
		return "", err
	}
	if err := w.push(ctx, pat, head, w.Published); err != nil {
		return "", err
	}
	return head, w.installHead(ctx, head, update)
}

func (w Workspace) buildBaseMerge(ctx context.Context, branch, base string) (string, error) {
	common, err := w.bareGit(ctx, "merge-base", w.Expected, base)
	if err != nil {
		return "", err
	}
	if common == base {
		w.debug(ctx, "base branch already merged", "base_sha", base)
		return "", nil
	}
	tree, err := w.bareGit(ctx, "merge-tree", "--write-tree", "--no-messages", w.Expected, base)
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return "", ErrMergeConflict
		}
		return "", err
	}
	if !shaPattern.MatchString(tree) {
		return "", ErrWorkspaceIdentity
	}
	head, err := w.bareGit(ctx, "-c", "user.name=Abiline", "-c", "user.email=abiline@localhost",
		"commit-tree", tree, "-p", w.Expected, "-p", base, "-m", "Merge "+branch+" into "+w.Branch)
	if err != nil || !shaPattern.MatchString(head) {
		return "", errors.Join(ErrWorkspaceIdentity, err)
	}
	return head, nil
}
