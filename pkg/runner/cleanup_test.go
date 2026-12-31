package runner

import (
	"context"
	"errors"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

func TestVerifyInactiveAllowsProcessGroupToFinish(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "/bin/cat")
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	superviseProcess(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := verifyInactive(ctx, cmd); !errors.Is(err, context.Canceled) || !errors.Is(err, ErrProcessActive) {
		t.Errorf("cancelled check must preserve the active process state, got %v", err)
	}

	finished := make(chan error, 1)
	time.AfterFunc(50*time.Millisecond, func() {
		finished <- errors.Join(input.Close(), cmd.Wait())
	})
	inactiveErr := verifyInactive(ctx, cmd)
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if inactiveErr != nil {
		t.Fatal(inactiveErr)
	}
}

// TestRunSupervisedReturnsProcessActiveForStraggler is the end-to-end
// regression test for the watchdog bug. A leader script that exits
// successfully but backgrounds a long-lived helper must cause runSupervised
// to return ErrProcessActive: the watchdog must NOT SIGKILL the helper on
// normal completion, and verifyInactive must get its 250 ms grace window to
// confirm the helper is still alive.
func TestRunSupervisedReturnsProcessActiveForStraggler(t *testing.T) {
	cmd := exec.CommandContext(context.Background(), "/bin/sh", "-c", "sleep 30 & exit 0")
	defer func() {
		if cmd.Process != nil {
			syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
	}()
	err := runSupervised(context.Background(), cmd)
	if !errors.Is(err, ErrProcessActive) {
		t.Fatalf("expected ErrProcessActive for a lingering straggler, got %v", err)
	}
}

// TestRunSupervisedAllowsStragglerToFinishInGraceWindow verifies that a
// straggler that exits within the 250 ms verifyInactive grace window results
// in a nil error from runSupervised (the helper's work is not interrupted).
func TestRunSupervisedAllowsStragglerToFinishInGraceWindow(t *testing.T) {
	cmd := exec.CommandContext(context.Background(), "/bin/sh", "-c", "sleep 0.1 & exit 0")
	defer func() {
		if cmd.Process != nil {
			syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
	}()
	err := runSupervised(context.Background(), cmd)
	if err != nil {
		t.Fatalf("expected nil error for a straggler that finishes in the grace window, got %v", err)
	}
}
