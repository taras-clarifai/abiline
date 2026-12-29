package runner

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path"
	"strings"
	"time"
)

var (
	ErrIgnoredFiles   = errors.New("Branch repair could overwrite or expose ignored files. Ask the server operator to move the affected files outside the checkout before retrying.")
	ErrRepairConflict = errors.New("Unresolved Git conflicts block branch repair. Ask the server operator to preserve local work, resolve the conflicts and finish the Git operation before retrying.")
	ErrCheckpointSize = errors.New("New checkpoint files are limited to 1 MiB each and 64 MiB total. Ask the server operator to set aside large files before retrying.")
)

type ignoredPaths struct {
	entries     map[string]bool
	dirs        map[string]bool
	added       []string
	removedFrom map[string]bool
}

func ignoredPathsFromStatus(status []string) ignoredPaths {
	ignored := ignoredPaths{
		entries:     make(map[string]bool),
		dirs:        make(map[string]bool),
		removedFrom: make(map[string]bool),
	}
	for _, line := range status {
		name, ok := strings.CutPrefix(line, "!! ")
		if !ok {
			continue
		}
		name = strings.TrimSuffix(name, "/")
		ignored.entries[name] = true
		if scratchPath(name) {
			continue
		}
		for dir := path.Dir(name); !ignored.dirs[dir]; dir = path.Dir(dir) {
			ignored.dirs[dir] = true
		}
	}
	return ignored
}

func (p ignoredPaths) overlaps(name string) bool {
	if p.entries[name] || p.dirs[name] || path.Base(name) == ".gitignore" && p.dirs[path.Dir(name)] {
		return true
	}
	for i, c := range name {
		if c == '/' && p.entries[name[:i]] {
			return true
		}
	}
	return false
}

func (p ignoredPaths) checkNames(names string, err error) error {
	if err != nil {
		return err
	}
	for name := range strings.SplitSeq(names, "\x00") {
		if p.overlaps(name) {
			return ErrIgnoredFiles
		}
	}
	return nil
}

// Status can hide both a tracked file's deletion and its ignored replacement.
// Ask Git which paths would be removed to restore the index, including entire directories.
func (w Workspace) checkIgnoredObstructions(ctx context.Context) error {
	obstructions, err := w.localGit(ctx, "ls-files", "--killed", "--directory", "-z")
	if err != nil || obstructions == "" {
		return err
	}
	paths := strings.Split(strings.TrimSuffix(obstructions, "\x00"), "\x00")
	args := []string{"ls-files", "--others", "--ignored", "--exclude-standard", "-z", "--"}
	files, err := w.localGit(ctx, append(args, paths...)...)
	if err != nil {
		return err
	}
	if files != "" {
		return ErrIgnoredFiles
	}
	return nil
}

// Check the paths that differ from the recorded checkout before either repair or rollback.
func (w Workspace) checkIgnoredDiff(ctx context.Context, head string) (ignoredPaths, error) {
	// Expand untracked directories so nested .gitignore files are visible.
	status, err := w.status(ctx, "--ignored=matching", "--untracked-files=all")
	if err != nil {
		return ignoredPaths{}, err
	}
	ignored := ignoredPathsFromStatus(status)
	if err := w.checkIgnoredObstructions(ctx); err != nil || len(ignored.entries) == 0 {
		return ignored, err
	}
	// A custom excludes file can itself be changed or removed during repair.
	excludes, err := w.localGit(ctx, "config", "--default=", "--get", "core.excludesFile")
	if err != nil {
		return ignored, err
	}
	if excludes != "" && len(ignored.dirs) != 0 {
		return ignored, ErrIgnoredFiles
	}
	if err := ignored.checkPending(status); err != nil {
		return ignored, err
	}
	// ls-files -v marks ordinary entries H. Stash can drop edits hidden by assume-unchanged or skip-worktree.
	rules, err := w.localGit(ctx, "--no-literal-pathspecs", "ls-files", "-v", "-z", "--", ":(glob)**/.gitignore")
	if err != nil {
		return ignored, err
	}
	for rule := range strings.SplitSeq(rules, "\x00") {
		if len(rule) > 2 && rule[0] != 'H' && ignored.overlaps(rule[2:]) {
			return ignored, ErrIgnoredFiles
		}
	}
	return ignored, ignored.checkNames(w.bareGit(ctx, "diff", "--no-renames", "--name-only", "-z", w.Expected, head, "--"))
}

func (p *ignoredPaths) recordChange(status, name string) {
	if strings.ContainsAny(status, "A?") {
		p.added = append(p.added, name)
	}
	if dir, _, nested := strings.Cut(name, "/"); nested && strings.Contains(status, "D") {
		p.removedFrom[dir] = true
	}
}

// Stashing can remove pending ignore rules or restore staged and unstaged deletions.
func (p *ignoredPaths) checkPending(status []string) error {
	for _, line := range status {
		if len(line) < 4 || line[2] != ' ' {
			return errCandidateStatus
		}
		code, name := line[:2], line[3:]
		if code == "!!" {
			continue
		}
		if p.overlaps(name) {
			return ErrIgnoredFiles
		}
		p.recordChange(code, name)
	}
	return nil
}

func (p *ignoredPaths) checkNameStatus(output string, err error) error {
	if err != nil {
		return err
	}
	var overlap error
	for output != "" {
		status, rest, _ := strings.Cut(output, "\x00")
		name, rest, ok := strings.Cut(rest, "\x00")
		if !ok || len(status) != 1 || name == "" {
			return errCandidateStatus
		}
		if p.overlaps(name) {
			overlap = ErrIgnoredFiles
		}
		p.recordChange(status, name)
		output = rest
	}
	return overlap
}

// A delete/add pair can signal a directory rename. Git may relocate another addition from the
// source directory even on a conflicted merge. Check any suffix below the same top-level directory.
func (p ignoredPaths) mayRelocate() bool {
	if len(p.added) < 2 || len(p.removedFrom) == 0 {
		return false
	}
	protected := map[string]bool{".gitignore": len(p.dirs) > 0}
	for name := range p.entries {
		for part := range strings.SplitSeq(name, "/") {
			protected[part] = true
		}
	}
	for _, name := range p.added {
		dir, suffix, ok := strings.Cut(name, "/")
		if !ok || !p.removedFrom[dir] {
			continue
		}
		for part := range strings.SplitSeq(suffix, "/") {
			if protected[part] {
				return true
			}
		}
	}
	return false
}

func (w Workspace) checkIgnoredFiles(ctx context.Context, head string) error {
	ignored, err := w.checkIgnoredDiff(ctx, head)
	if err != nil || len(ignored.entries) == 0 {
		return err
	}
	// A failed repair may have merged an intermediate tip whose changes were since reverted upstream.
	if err := ignored.checkNameStatus(w.localGit(ctx, "diff", "--merge-base", "--no-ext-diff", "--no-renames",
		"--ignore-submodules=none", "--name-status", "-z", "HEAD", head, "--")); err != nil {
		return err
	}
	// Rebase can replay intermediate additions across a directory rename inherited in an earlier merge.
	// Keep every parent's rename evidence, but confirm direct overlaps against the upstream version.
	err = ignored.checkNameStatus(w.localGit(ctx, "log", "--format=", "--name-status", "-z", "--no-renames", "--no-ext-diff",
		"--root", "--diff-merges=separate", "--ignore-submodules=none", head+"..HEAD", "--"))
	if err == ErrIgnoredFiles {
		err = ignored.checkNames(w.localHistoryPaths(ctx, head))
	}
	if err != nil {
		return err
	}
	if ignored.mayRelocate() {
		return ErrIgnoredFiles
	}
	return nil
}

func (w Workspace) localHistoryPaths(ctx context.Context, base string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	input, err := historyDiffInput(ctx, w.localGit, base+"..HEAD", base)
	if err != nil {
		return "", err
	}
	cmd, err := w.localCommand(ctx, historyDiffArgs()...)
	if err != nil {
		return "", err
	}
	cmd.Stdin = strings.NewReader(input)
	return gitOutput(ctx, cmd, "diff-tree")
}

type RepairCheckpoint struct {
	Ref string
	SHA string
}

// Keep the temporary index inside the Git jail. The first parent preserves local commits,
// the second preserves the staged tree, and the checkpoint itself includes untracked files.
const repairSnapshot = `alias.abiline-snapshot=!f() {
	set -eu
	staged=$(git write-tree)
	export GIT_INDEX_FILE="$1/index"
	shift
	if [ "$#" -gt 0 ]; then
		git read-tree "$staged"
		git "$@"
		return
	fi
	test "$(git write-tree)" = "$staged"
	index=$(git commit-tree "$staged" -p HEAD -m "Index before branch repair")
	git --no-literal-pathspecs add -A -- . ':(exclude).abiline'
	tree=$(git write-tree)
	git commit-tree "$tree" -p HEAD -p "$index" -m "Workspace before branch repair"
}; f`

func (w Workspace) checkRepairFiles(ctx context.Context, root *os.Root, dir string) error {
	// Rebuild once to clear assume-unchanged and skip-worktree. Staging reuses the stat cache populated by status.
	status, err := w.candidateStatus(ctx, "-c", repairSnapshot, "abiline-snapshot", dir)
	if err != nil || status == "" {
		return err
	}
	remaining := int64(maxTotalSize)
	for line := range strings.SplitSeq(strings.TrimSuffix(status, "\x00"), "\x00") {
		if err := ctx.Err(); err != nil {
			return err
		}
		name, stage, pin, err := candidatePath(line)
		// The separate index parent preserves staged edits even when the working file differs.
		if err != nil && (pin || err != ErrConflictingIndex) {
			return err
		}
		// In porcelain v2 "1 XY ...", a worktree deletion (Y = D) has no blob to stage.
		deleted := line[0] == '1' && line[3] == 'D'
		if !stage || pin || deleted || scratchPath(name) {
			continue
		}
		if strings.HasSuffix(name, "/") {
			return ErrUnexpectedDirectory
		}
		info, err := root.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return errCandidateFile
		}
		if info.Size() > maxObjectSize || info.Size() > remaining {
			return ErrCheckpointSize
		}
		remaining -= info.Size()
	}
	return nil
}

func (w Workspace) snapshotRepair(ctx context.Context) (sha string, err error) {
	if err := w.checkUnmerged(ctx); err != nil {
		return "", err
	}
	root, err := os.OpenRoot(w.Path)
	if err != nil {
		return "", ErrWorkspaceIdentity
	}
	defer root.Close()
	dir := ".git/abiline-snapshot." + rand.Text()
	if err := root.Mkdir(dir, 0700); err != nil {
		return "", err
	}
	defer func() {
		if cleanupErr := root.RemoveAll(dir); cleanupErr != nil {
			err = errors.Join(err, cleanupErr)
		}
	}()
	if err := w.checkRepairFiles(ctx, root, dir); err != nil {
		return "", err
	}
	sha, err = w.localGit(ctx, "-c", "user.name=Abiline", "-c", "user.email=abiline@localhost",
		"-c", repairSnapshot, "abiline-snapshot", dir)
	if err != nil || !shaPattern.MatchString(sha) {
		return "", errors.Join(ErrWorkspaceIdentity, err)
	}
	return sha, nil
}

func (w Workspace) CheckpointRepair(ctx context.Context, execution string) (RepairCheckpoint, error) {
	sha, err := w.snapshotRepair(ctx)
	if err != nil {
		return RepairCheckpoint{}, err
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
	// A previous repair may have merged a newer base before it failed.
	base, err := w.localGit(ctx, "merge-base", "--all", checkpoint+"^1", w.Expected)
	if err != nil || !shaPattern.MatchString(base) {
		return errors.Join(ErrWorkspaceIdentity, err)
	}
	if base != baseline {
		if _, err := w.localGit(ctx, "merge-base", "--is-ancestor", baseline, base); err != nil {
			return err
		}
	}
	if err := w.verifyRepairTree(ctx, base, checkpoint); err != nil {
		return err
	}
	return w.verifyRepairTree(ctx, base, checkpoint+"^2")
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
