package runner

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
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
	// /proc/self/task/<tid>/children lists only the children of the current
	// OS thread. Pin this goroutine so the baseline count and the polling
	// loop below read the same thread's children and cannot miss the watcher
	// if the runtime moves the goroutine between threads.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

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
	// Spawn a leader that forks a long-lived descendant. Killing only the
	// leader PID would leave the descendant alive, so asserting the
	// descendant exits distinguishes process-group killing from PID-only
	// killing (the watchdog must honor Setpgid).
	cmd := exec.Command("sh", "-c", "sleep 300 & wait")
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
	// If waitForDescendant skips (e.g. /proc unavailable), still terminate the
	// process group and reap the watcher so nothing leaks. Disarmed on the
	// successful path once cleanup runs.
	skipReap := true
	defer func() {
		if skipReap {
			syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			cmd.Wait()
			cleanup()
		}
	}()
	descendant := waitForDescendant(t, cmd.Process.Pid, 3*time.Second)
	arm()
	cleanup()
	skipReap = false
	if !waitForExit(cmd, 3*time.Second) {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		cmd.Wait()
		t.Fatalf("watchdog did not kill the child process group %d", cmd.Process.Pid)
	}
	if !processExited(descendant, 3*time.Second) {
		syscall.Kill(descendant, syscall.SIGKILL)
		t.Fatalf("watchdog killed leader %d but left descendant %d alive; process group was not killed", cmd.Process.Pid, descendant)
	}
}

// waitForDescendant polls the leader's child list and returns the first
// descendant PID. It skips the test where /proc is unavailable.
func waitForDescendant(t *testing.T, pid int, timeout time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(fmt.Sprintf("/proc/%d/task/%d/children", pid, pid))
		if err == nil {
			if fields := strings.Fields(string(data)); len(fields) > 0 {
				if d, err := strconv.Atoi(fields[0]); err == nil {
					return d
				}
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Skipf("cannot read descendant of process %d on this platform", pid)
	return 0
}

// processExited reports whether pid is no longer running. It polls because the
// descendant may be reparented and reaped asynchronously after the group kill.
// kill(pid, 0) succeeds for an unreaped zombie, so /proc/<pid>/stat is read
// and a 'Z' state is treated as terminated.
func processExited(pid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if processGone(pid) {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

// processGone reports whether pid is absent or a zombie. It reads
// /proc/<pid>/stat, whose comm field may contain spaces and parens, so the
// state is parsed after the last ')'. If /proc is unavailable, it falls back
// to kill(pid, 0).
func processGone(pid int) bool {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return syscall.Kill(pid, 0) != nil
	}
	s := string(data)
	if idx := strings.LastIndexByte(s, ')'); idx >= 0 && idx+1 < len(s) {
		s = s[idx+1:]
	}
	s = strings.TrimSpace(s)
	return len(s) > 0 && s[0] == 'Z'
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
