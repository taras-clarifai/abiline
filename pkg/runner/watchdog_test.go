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

// TestParentDeathWatchdogDoesNotKillOnCleanup verifies that calling the
// cleanup function on normal completion does NOT kill the child's process
// group. The cleanup writes a sentinel byte so the watcher can distinguish a
// deliberate close from real parent death, preserving the verifyInactive
// grace window for background helpers.
func TestParentDeathWatchdogDoesNotKillOnCleanup(t *testing.T) {
	cmd := exec.Command("sleep", "300")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:   true,
		Pdeathsig: syscall.SIGKILL,
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer killProcessGroup(cmd.Process.Pid)

	cleanup := armParentDeathWatchdog(cmd)
	cleanup()

	// If the watchdog killed the child, cmd.Wait() returns within the
	// timeout (the process exited or became a zombie). If the child is
	// still alive, the timeout fires and we know it was not killed.
	if waitForExit(cmd, 200*time.Millisecond) {
		t.Fatal("watchdog killed child process group on deliberate close")
	}
}

// TestParentDeathWatchdogDoesNotKillSpecificPIDOnCleanup is the same as above
// but for a child without Setpgid (the watcher targets a specific PID, not a
// process group).
func TestParentDeathWatchdogDoesNotKillSpecificPIDOnCleanup(t *testing.T) {
	cmd := exec.Command("sleep", "300")
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer killProcess(cmd.Process.Pid)

	cleanup := armParentDeathWatchdog(cmd)
	cleanup()

	if waitForExit(cmd, 200*time.Millisecond) {
		t.Fatal("watchdog killed child process on deliberate close")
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

// TestWatcherKillsOnParentDeath verifies that the watcher kills the child's
// process group when the death pipe is closed without a sentinel byte
// (simulating real parent death: the kernel closes the pipe when the process
// dies).
func TestWatcherKillsOnParentDeath(t *testing.T) {
	cmd := exec.Command("sleep", "300")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer killProcessGroup(cmd.Process.Pid)

	w, watcher := startTestWatcher(t, "-"+strconv.Itoa(cmd.Process.Pid), os.Getpid())
	// Close without writing the sentinel: simulates parent death.
	w.Close()
	waitForWatcher(t, watcher, 3*time.Second)

	if !waitForExit(cmd, 3*time.Second) {
		t.Fatalf("watcher did not kill child process group %d on parent death", cmd.Process.Pid)
	}
}

// TestWatcherDoesNotKillOnSentinel verifies that the watcher does NOT kill the
// child when a sentinel byte is written before closing the death pipe
// (simulating the deliberate close performed by the cleanup function).
func TestWatcherDoesNotKillOnSentinel(t *testing.T) {
	cmd := exec.Command("sleep", "300")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer killProcessGroup(cmd.Process.Pid)

	w, watcher := startTestWatcher(t, "-"+strconv.Itoa(cmd.Process.Pid), os.Getpid())
	// Write the sentinel then close: simulates the cleanup function.
	if _, err := w.Write([]byte{'\n'}); err != nil {
		t.Fatal(err)
	}
	w.Close()
	waitForWatcher(t, watcher, 3*time.Second)

	if waitForExit(cmd, 200*time.Millisecond) {
		t.Fatal("watcher killed child process group despite sentinel")
	}
}

// TestWatcherKillsSpecificPIDOnParentDeath verifies the non-Setpgid path: the
// watcher kills the specific child PID when the death pipe is closed without a
// sentinel.
func TestWatcherKillsSpecificPIDOnParentDeath(t *testing.T) {
	cmd := exec.Command("sleep", "300")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer killProcess(cmd.Process.Pid)

	w, watcher := startTestWatcher(t, strconv.Itoa(cmd.Process.Pid), os.Getpid())
	w.Close()
	waitForWatcher(t, watcher, 3*time.Second)

	if !waitForExit(cmd, 3*time.Second) {
		t.Fatalf("watcher did not kill child process %d on parent death", cmd.Process.Pid)
	}
}

// TestWatcherKillsOnZombieArmingProcess verifies that the watcher kills the
// target when the arming process is a zombie (dead but unreaped). kill -0
// succeeds for a zombie, so the watcher inspects /proc/$1/stat and treats state
// Z (or X) as dead. The sentinel is written (deliberate close), but the arming
// process is a zombie, so the watcher must still kill.
func TestWatcherKillsOnZombieArmingProcess(t *testing.T) {
	zombie := exec.Command("sleep", "300")
	if err := zombie.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = zombie.Wait() })
	if err := zombie.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitForZombie(t, zombie.Process.Pid)

	cmd := exec.Command("sleep", "300")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer killProcessGroup(cmd.Process.Pid)

	w, watcher := startTestWatcher(t, "-"+strconv.Itoa(cmd.Process.Pid), zombie.Process.Pid)
	if _, err := w.Write([]byte{'\n'}); err != nil {
		t.Fatal(err)
	}
	w.Close()
	waitForWatcher(t, watcher, 3*time.Second)

	if !waitForExit(cmd, 3*time.Second) {
		t.Fatalf("watcher did not kill child process group despite zombie arming process")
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

// TestWatcherKillsProcessGroupWithDescendant spawns a leader that forks a
// long-lived descendant in the same process group, then simulates parent death.
// Killing only the leader PID would leave the descendant alive, so asserting
// the descendant exits distinguishes process-group killing from PID-only
// killing (the watchdog must honor Setpgid).
func TestWatcherKillsProcessGroupWithDescendant(t *testing.T) {
	cmd := exec.Command("sh", "-c", "sleep 300 & wait")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer killProcessGroup(cmd.Process.Pid)

	descendant := waitForDescendant(t, cmd.Process.Pid, 3*time.Second)
	w, watcher := startTestWatcher(t, "-"+strconv.Itoa(cmd.Process.Pid), os.Getpid())
	// Close without the sentinel: simulates parent death.
	w.Close()
	waitForWatcher(t, watcher, 3*time.Second)

	if !waitForExit(cmd, 3*time.Second) {
		t.Fatalf("watcher did not kill child process group %d", cmd.Process.Pid)
	}
	if !processExited(descendant, 3*time.Second) {
		syscall.Kill(descendant, syscall.SIGKILL)
		t.Fatalf("watcher killed leader %d but left descendant %d alive; process group was not killed", cmd.Process.Pid, descendant)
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

// startTestWatcher creates the two pipes used by prepareParentDeathWatchdog
// (death pipe on fd 3, pid pipe on fd 4) and starts a watcher process using the
// same watchdogScript. It delivers the target (simulating arm) and returns the
// death-pipe write end, which a test can close without a sentinel to simulate
// parent death, or write a sentinel to before closing to simulate a deliberate
// close.
func startTestWatcher(t *testing.T, target string, armingPID int) (*os.File, *exec.Cmd) {
	t.Helper()
	deathRead, deathWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	pidRead, pidWrite, err := os.Pipe()
	if err != nil {
		deathRead.Close()
		deathWrite.Close()
		t.Fatal(err)
	}
	watcher := exec.Command("/bin/sh", "-c", watchdogScript,
		"watchdog", strconv.Itoa(armingPID))
	watcher.ExtraFiles = []*os.File{deathRead, pidRead}
	watcher.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := watcher.Start(); err != nil {
		deathRead.Close()
		deathWrite.Close()
		pidRead.Close()
		pidWrite.Close()
		t.Fatal(err)
	}
	deathRead.Close()
	pidRead.Close()
	if _, err := pidWrite.WriteString(target + "\n"); err != nil {
		deathWrite.Close()
		pidWrite.Close()
		t.Fatal(err)
	}
	pidWrite.Close()
	return deathWrite, watcher
}

func waitForWatcher(t *testing.T, watcher *exec.Cmd, timeout time.Duration) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- watcher.Wait() }()
	select {
	case <-done:
	case <-time.After(timeout):
		t.Fatalf("watcher did not exit within %v", timeout)
	}
}

func waitForZombie(t *testing.T, pid int) {
	t.Helper()
	path := "/proc/" + strconv.Itoa(pid) + "/stat"
	for i := 0; i < 500; i++ {
		data, err := os.ReadFile(path)
		if err == nil {
			for j := len(data) - 1; j >= 0; j-- {
				if data[j] == ')' {
					if j+2 < len(data) && data[j+2] == 'Z' {
						return
					}
					break
				}
			}
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("process %d did not become a zombie", pid)
}

func killProcessGroup(pid int) {
	syscall.Kill(-pid, syscall.SIGKILL)
}

func killProcess(pid int) {
	syscall.Kill(pid, syscall.SIGKILL)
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
