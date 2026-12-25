package runner

import (
	"errors"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

func TestParentDeathWatchdogKillsProcessGroup(t *testing.T) {
	cmd := exec.Command("sleep", "300")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:   true,
		Pdeathsig: syscall.SIGKILL,
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	cleanup := armParentDeathWatchdog(cmd)
	cleanup()

	if !waitForExit(cmd, 3*time.Second) {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		cmd.Wait()
		t.Fatalf("watchdog did not kill the child process group %d", cmd.Process.Pid)
	}
}

func TestParentDeathWatchdogKillsSpecificPID(t *testing.T) {
	cmd := exec.Command("sleep", "300")
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	cleanup := armParentDeathWatchdog(cmd)
	cleanup()

	if !waitForExit(cmd, 3*time.Second) {
		syscall.Kill(cmd.Process.Pid, syscall.SIGKILL)
		cmd.Wait()
		t.Fatalf("watchdog did not kill the child process %d", cmd.Process.Pid)
	}
}

func TestRunWithWatchdogNormalExit(t *testing.T) {
	cmd := exec.Command("/bin/true")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:   true,
		Pdeathsig: syscall.SIGKILL,
	}
	if err := RunWithWatchdog(cmd); err != nil {
		t.Fatalf("RunWithWatchdog failed: %v", err)
	}
}

func TestRunWithWatchdogStartFailure(t *testing.T) {
	cmd := exec.Command("/nonexistent/command")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:   true,
		Pdeathsig: syscall.SIGKILL,
	}
	if err := RunWithWatchdog(cmd); err == nil {
		t.Fatal("expected error for non-existent command")
	}
}

func TestRunWithWatchdogChildKilledOnParentDeath(t *testing.T) {
	cmd := exec.Command("sleep", "300")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:   true,
		Pdeathsig: syscall.SIGKILL,
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	cleanup := armParentDeathWatchdog(cmd)
	cleanup()

	if !waitForExit(cmd, 3*time.Second) {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		cmd.Wait()
		t.Fatalf("child survived parent death")
	}
}

func waitForExit(cmd *exec.Cmd, timeout time.Duration) bool {
	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()
	select {
	case err := <-done:
		var exitErr *exec.ExitError
		return errors.As(err, &exitErr) || err == nil
	case <-time.After(timeout):
		return false
	}
}
