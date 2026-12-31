package runner

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"

	"gitlab.com/intmaker/abiline/pkg/common"
)

var ErrProcessActive = errors.New("process tree inactivity could not be verified")

func Cleanup(ctx context.Context, argv []string, taskID string, variables map[string]string) error {
	cmd, err := command(ctx, "/", variables, argv, taskID)
	if err != nil {
		return err
	}
	return runSupervised(ctx, cmd)
}

func TagSetup(ctx context.Context, argv []string, taskID string) (map[string]string, error) {
	cmd, err := command(ctx, "/", nil, argv, taskID)
	if err != nil {
		return nil, err
	}
	output := boundedOutput{limit: 256 << 10}
	cmd.Stdout = &output
	if err := runSupervised(ctx, cmd); err != nil {
		return nil, err
	}
	if output.truncated {
		return nil, ErrInvalidEnvironment
	}
	if len(output.data) == 0 {
		return nil, nil
	}
	return common.ParseSetupEnvironment(output.data)
}

func runSupervised(ctx context.Context, cmd *exec.Cmd) error {
	superviseProcess(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	cleanup := armParentDeathWatchdog(cmd)
	err := cmd.Wait()
	// verifyInactive runs before cleanup disarms the watcher, so a supervisor
	// crash during the grace window still kills remaining group members.
	inactiveErr := verifyInactive(ctx, cmd)
	cleanup()
	return errors.Join(err, inactiveErr)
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
