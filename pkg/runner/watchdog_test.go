package runner

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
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

func TestPrepareWatchdogDoesNotStartCommand(t *testing.T) {
	cmd := exec.Command("sleep", "300")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:   true,
		Pdeathsig: syscall.SIGKILL,
	}
	arm, cleanup, err := prepareParentDeathWatchdog(cmd)
	if err != nil {
		t.Fatal(err)
	}
	if cmd.Process != nil {
		cleanup()
		t.Fatalf("prepareParentDeathWatchdog must not start the command")
	}
	_ = arm
	done := make(chan struct{})
	go func() {
		cleanup()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("watcher did not exit after cleanup; it was not forked before Start")
	}
}

func TestPrepareWatchdogForksWatcherBeforeStart(t *testing.T) {
	cmd := exec.Command("sleep", "300")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:   true,
		Pdeathsig: syscall.SIGKILL,
	}
	before := directChildCount(t)
	_, cleanup, err := prepareParentDeathWatchdog(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	// The watcher must be forked inside prepare, before cmd.Start. A deferred
	// implementation that forks only inside arm leaves the child count
	// unchanged here, so the existing termination tests (which call arm first)
	// cannot distinguish the two orderings on their own.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if directChildCount(t) > before {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("watcher was not forked before cmd.Start; prepare must fork the watcher")
}

func directChildCount(t *testing.T) int {
	t.Helper()
	data, err := os.ReadFile(fmt.Sprintf("/proc/self/task/%d/children", syscall.Gettid()))
	if err != nil {
		t.Skipf("cannot read /proc children on this platform: %v", err)
	}
	return len(strings.Fields(string(data)))
}

func TestPrepareWatchdogKillsProcessGroup(t *testing.T) {
	cmd := exec.Command("sleep", "300")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:   true,
		Pdeathsig: syscall.SIGKILL,
	}
	arm, cleanup, err := prepareParentDeathWatchdog(cmd)
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		cleanup()
		t.Fatal(err)
	}
	arm()
	cleanup()
	if !waitForExit(cmd, 3*time.Second) {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		cmd.Wait()
		t.Fatalf("watchdog did not kill the child process group %d", cmd.Process.Pid)
	}
}

func TestPrepareWatchdogKillsSpecificPID(t *testing.T) {
	cmd := exec.Command("sleep", "300")
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	arm, cleanup, err := prepareParentDeathWatchdog(cmd)
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		cleanup()
		t.Fatal(err)
	}
	arm()
	cleanup()
	if !waitForExit(cmd, 3*time.Second) {
		syscall.Kill(cmd.Process.Pid, syscall.SIGKILL)
		cmd.Wait()
		t.Fatalf("watchdog did not kill the child process %d", cmd.Process.Pid)
	}
}

func TestPrepareWatchdogCleanupWithoutStart(t *testing.T) {
	cmd := exec.Command("sleep", "300")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:   true,
		Pdeathsig: syscall.SIGKILL,
	}
	_, cleanup, err := prepareParentDeathWatchdog(cmd)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		cleanup()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("cleanup hung when Start was not called; watcher should exit on pid-pipe EOF")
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
