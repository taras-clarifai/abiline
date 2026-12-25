package runner

import (
	"context"
	"errors"
	"strings"
)

type RepairCheckpoint struct {
	Ref string
	SHA string
}

// Keep the temporary index inside the Git jail. The first parent preserves local commits,
// the second preserves the staged tree, and the checkpoint itself includes untracked files.
const repairSnapshot = `alias.abiline-snapshot=!f() {
	set -eu
	staged=$(git write-tree)
	index=$(git commit-tree "$staged" -p HEAD -m "Index before branch repair")
	dir=$(mktemp -d .git/abiline-snapshot.XXXXXXXX)
	trap 'rm -f "$dir/index" "$dir/index.lock"; rmdir "$dir"' EXIT
	export GIT_INDEX_FILE="$dir/index"
	git read-tree "$staged"
	git --no-literal-pathspecs add -A -- . ':(exclude).abiline'
	tree=$(git write-tree)
	git commit-tree "$tree" -p HEAD -p "$index" -m "Workspace before branch repair"
}; f`

func (w Workspace) CheckpointRepair(ctx context.Context, execution string) (RepairCheckpoint, error) {
	// A superproject tree cannot capture edits inside another repository.
	status, err := w.candidateStatus(ctx)
	if err != nil {
		return RepairCheckpoint{}, err
	}
	for line := range strings.SplitSeq(status, "\x00") {
		if name, untracked := strings.CutPrefix(line, "? "); untracked && strings.HasSuffix(name, "/") && !scratchPath(name) {
			return RepairCheckpoint{}, ErrUnexpectedDirectory
		}
		if _, _, pin, err := candidatePath(line); pin && err != nil {
			return RepairCheckpoint{}, err
		}
	}
	sha, err := w.localGit(ctx, "-c", "user.name=Abiline", "-c", "user.email=abiline@localhost",
		"-c", repairSnapshot, "abiline-snapshot")
	if err != nil || !shaPattern.MatchString(sha) {
		return RepairCheckpoint{}, errors.Join(ErrWorkspaceIdentity, err)
	}
	ref := "refs/abiline/pre-repair/" + execution
	if _, err := w.localGit(ctx, "update-ref", "--no-deref", ref, sha, strings.Repeat("0", 40)); err != nil {
		return RepairCheckpoint{}, err
	}
	return RepairCheckpoint{
		Ref: ref,
		SHA: sha,
	}, nil
}

// An empty repair is safe when the incoming tip already has the local versions of all changed paths.
// The checkpoint's main tree captures the worktree snapshot, and its second parent (checkpoint^2)
// preserves the staged index tree. Both are verified because staged-only edits are invisible in the
// worktree snapshot but survive in checkpoint^2: an empty repair can discard index-only content even
// when the worktree matches the baseline.
func (w Workspace) VerifyEmptyRepair(ctx context.Context, baseline, checkpoint string) error {
	if err := w.verifyRepairTree(ctx, baseline, checkpoint); err != nil {
		return err
	}
	return w.verifyRepairTree(ctx, baseline, checkpoint+"^2")
}

func (w Workspace) verifyRepairTree(ctx context.Context, baseline, tree string) error {
	paths, err := w.localGit(ctx, "diff", "--no-ext-diff", "--no-renames", "--ignore-submodules=none",
		"--name-only", "-z", baseline, tree, "--")
	if err != nil || paths == "" {
		return err
	}
	changedPaths := strings.Split(strings.TrimSuffix(paths, "\x00"), "\x00")
	args := []string{"diff", "--quiet", "--no-ext-diff", "--ignore-submodules=none", w.Expected, tree, "--"}
	_, err = w.localGit(ctx, append(args, changedPaths...)...)
	return err
}
