package runner

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
)

var (
	ErrHookFailed  = errors.New("workspace hook failed")
	ErrHookChanges = errors.New("hook changed repository files or the workspace could not be verified")
)

func (w Workspace) Hook(ctx context.Context, prefix []string, path string, variables map[string]string) error {
	script, err := os.Open(path)
	if err != nil {
		return ErrHookFailed
	}
	defer script.Close()
	before, err := w.hookState(ctx)
	if err != nil {
		return errors.Join(ErrHookChanges, err)
	}
	cmd, err := command(ctx, w.Path, variables, prefix)
	if err != nil {
		return ErrHookFailed
	}
	cmd.Stdin = script
	superviseProcess(cmd)
	runErr := cmd.Run()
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
	for _, args := range [][]string{{"rev-parse", "HEAD"}, {"write-tree"}, {"symbolic-ref", "HEAD"}} {
		value, err := w.localGit(ctx, args...)
		if err != nil {
			return state, err
		}
		io.WriteString(hash, value+"\x00")
	}
	files, err := w.status(ctx, "--untracked-files=all", "--ignored")
	if err != nil {
		return state, err
	}
	root, err := os.OpenRoot(w.Path)
	if err != nil {
		return state, err
	}
	defer root.Close()
	remaining := int64(64 << 20)
	for _, line := range files {
		if err := ctx.Err(); err != nil {
			return state, err
		}
		if line == "" || untrackedScratch(line) {
			continue
		}
		if len(line) < 4 || line[2] != ' ' {
			return state, ErrHookChanges
		}
		io.WriteString(hash, line+"\x00")
		name := line[3:]
		if err := hashHookFile(root, name, hash, &remaining); err != nil {
			return state, err
		}
	}
	copy(state[:], hash.Sum(nil))
	return state, nil
}

func hashHookFile(root *os.Root, name string, hash io.Writer, remaining *int64) error {
	info, err := root.Lstat(name)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return err
	case info.Mode()&os.ModeSymlink != 0:
		target, err := root.Readlink(name)
		io.WriteString(hash, target+"\x00")
		return err
	case !info.Mode().IsRegular():
		return ErrHookChanges
	}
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
