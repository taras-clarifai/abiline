package runner

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

var ErrProcessActive = errors.New("process tree inactivity could not be verified")

func Cleanup(ctx context.Context, prefix []string, script string, variables map[string]string) error {
	if script == "" {
		return nil
	}
	cmd, err := command(ctx, "/", variables, prefix)
	if err != nil {
		return err
	}
	cmd.Stdin = strings.NewReader(script)
	superviseProcess(cmd)
	err = cmd.Run()
	return errors.Join(err, verifyInactive(ctx, cmd))
}

func superviseProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:   true,
		Pdeathsig: syscall.SIGKILL,
	}
	cmd.WaitDelay = 2 * time.Second
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}

func verifyInactive(ctx context.Context, cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	// Even after a deadline kills the group, jai helpers can outlive the leader briefly.
	deadline := time.Now().Add(250 * time.Millisecond)
	for {
		if errors.Is(syscall.Kill(-cmd.Process.Pid, 0), syscall.ESRCH) {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.Join(ErrProcessActive, ctx.Err())
		}
		time.Sleep(10 * time.Millisecond)
	}
}
