package runner

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
)

var (
	ErrHookFailed   = errors.New("workspace hook failed")
	ErrHookSnapshot = errors.New("Could not verify the workspace before running the hook. Check for unresolved Git conflicts and retry.")
	ErrHookChanges  = errors.New("hook changed repository files or the workspace could not be verified")
)

func (w Workspace) Hook(ctx context.Context, prefix []string, path string, variables map[string]string) error {
	script, err := os.Open(path)
	if err != nil {
		return ErrHookFailed
	}
	defer script.Close()
	before, err := w.hookState(ctx)
	if err != nil {
		return errors.Join(ErrHookSnapshot, err)
	}
	cmd, err := w.command(ctx, variables, prefix)
	if err != nil {
		return ErrHookFailed
	}
	cmd.Stdin = script
	superviseProcess(cmd)
	runErr := RunWithWatchdog(cmd)
	w.debug(ctx, "workspace hook process exited", "exit_code", cmd.ProcessState.ExitCode())
	if err := verifyInactive(ctx, cmd); err != nil {
		return err
	}
	after, err := w.hookState(ctx)
	if err != nil || before != after {
		return errors.Join(ErrHookChanges, err)
	}
	if runErr != nil {
		return ErrHookFailed
	}
	return nil
}

func (w Workspace) hookState(ctx context.Context) ([sha256.Size]byte, error) {
	var state [sha256.Size]byte
	hash := sha256.New()
	root, err := os.OpenRoot(w.Path)
	if err != nil {
		return state, err
	}
	defer root.Close()
	remaining := int64(64 << 20)
	if err := w.hashWorktree(ctx, "", root, hash, &remaining); err != nil {
		return state, err
	}
	copy(state[:], hash.Sum(nil))
	return state, nil
}

// hashWorktree writes a deterministic hash of the git worktree at rel (relative
// to w.Path; empty for the workspace root) into hash. It captures rev-parse
// HEAD, write-tree and the symbolic full name of HEAD, then walks
// `git status --untracked-files=all --ignored --no-renames` and hashes each
// reported entry: file content for regular files, the link target for
// symlinks, and a recursive snapshot for submodule directories.
//
// A directory entry only appears under `--untracked-files=all --ignored` for a
// dirty submodule gitlink; ordinary ignored or untracked directories are
// expanded into individual file entries. Previously such a directory reached
// hashHookFile's non-regular branch and returned ErrHookChanges, which failed
// the before-snapshot whenever the agent legitimately worked inside a
// submodule, wedging the task on every subsequent prepare. Recursing into the
// submodule worktree captures the agent's pre-existing submodule work in the
// snapshot while still detecting hook-caused mutations (committed or
// working-tree) inside the submodule, mirroring the --ignore-submodules=none
// semantics used by hasFileChanges and stageSubmodules.
func (w Workspace) hashWorktree(ctx context.Context, rel string, root *os.Root, hash io.Writer, remaining *int64) error {
	gitArgs := func(args ...string) []string {
		if rel == "" {
			return args
		}
		return append([]string{"-C", rel}, args...)
	}
	// rev-parse HEAD captures the current commit, write-tree the staged index,
	// and the symbolic full name of HEAD either records the branch (for the
	// workspace, always on w.Branch) or "HEAD" for a submodule in detached
	// HEAD mode (the normal state produced by `git submodule update --init`).
	// Using --symbolic-full-name instead of `symbolic-ref HEAD` keeps the
	// snapshot deterministic for detached submodules without changing the
	// workspace hash: both forms print "refs/heads/<branch>" for the branched
	// top-level workspace.
	for _, args := range [][]string{
		{"rev-parse", "HEAD"},
		{"write-tree"},
		{"rev-parse", "--symbolic-full-name", "HEAD"},
	} {
		value, err := w.localGit(ctx, gitArgs(args...)...)
		if err != nil {
			return err
		}
		io.WriteString(hash, value+"\x00")
	}
	status, err := w.localGit(ctx, gitArgs("status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignored", "--no-renames")...)
	if err != nil {
		return err
	}
	for _, line := range strings.Split(strings.TrimSuffix(status, "\x00"), "\x00") {
		if err := ctx.Err(); err != nil {
			return err
		}
		if line == "" || untrackedScratch(line) {
			continue
		}
		if len(line) < 4 || line[2] != ' ' {
			return ErrHookChanges
		}
		io.WriteString(hash, line+"\x00")
		entry := line[3:]
		if rel != "" {
			entry = rel + "/" + entry
		}
		info, err := root.Lstat(entry)
		switch {
		case errors.Is(err, os.ErrNotExist):
			continue
		case err != nil:
			return err
		case info.Mode()&os.ModeSymlink != 0:
			target, err := root.Readlink(entry)
			io.WriteString(hash, target+"\x00")
			if err != nil {
				return err
			}
		case info.IsDir() && isSubmoduleWorktree(root, entry):
			if err := w.hashWorktree(ctx, entry, root, hash, remaining); err != nil {
				return err
			}
		case info.Mode().IsRegular():
			if err := hashHookFile(root, entry, info, hash, remaining); err != nil {
				return err
			}
		default:
			return ErrHookChanges
		}
	}
	return nil
}

// isSubmoduleWorktree reports whether entry (relative to root) is a checked-out
// git submodule worktree, recognized by the presence of a .git marker (a
// "gitfile" for modern submodules, or a directory for legacy ones). Empty
// submodules never appear as directory entries under the status flags used
// above, so this only gates whether to recurse into a checked-out one.
func isSubmoduleWorktree(root *os.Root, entry string) bool {
	info, err := root.Lstat(entry + "/.git")
	return err == nil && (info.Mode().IsRegular() || info.IsDir())
}

func hashHookFile(root *os.Root, name string, info os.FileInfo, hash io.Writer, remaining *int64) error {
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	fmt.Fprintf(hash, "%v %d\x00", info.Mode(), info.Size())
	bytes, err := io.Copy(hash, io.LimitReader(file, *remaining+1))
	*remaining -= bytes
	if *remaining < 0 || bytes != info.Size() {
		return ErrHookChanges
	}
	io.WriteString(hash, "\x00")
	return err
}
