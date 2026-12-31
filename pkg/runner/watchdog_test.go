package runner

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// TestParentDeathWatchdogDoesNotKillOnCleanup verifies that calling the
// cleanup function on normal completion does NOT kill the child's process
// group. The cleanup writes a sentinel byte so the watcher can distinguish
// a deliberate close from real parent death, preserving the verifyInactive
// grace window.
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

// TestWatcherKillsOnParentDeath verifies that the watcher kills the child's
// process group when the pipe is closed without a sentinel byte (simulating
// real parent death — the kernel closes the pipe when the process dies).
func TestWatcherKillsOnParentDeath(t *testing.T) {
	cmd := exec.Command("sleep", "300")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer killProcessGroup(cmd.Process.Pid)

	w, watcher := startTestWatcher(t, "-"+strconv.Itoa(cmd.Process.Pid), os.Getpid())
	// Close without writing the sentinel — simulates parent death.
	w.Close()

	waitForWatcher(t, watcher, 3*time.Second)

	if !waitForExit(cmd, 3*time.Second) {
		t.Fatalf("watcher did not kill child process group %d on parent death", cmd.Process.Pid)
	}
}

// TestWatcherDoesNotKillOnSentinel verifies that the watcher does NOT kill
// the child when a sentinel byte is written before closing the pipe
// (simulating the deliberate close performed by the cleanup function).
func TestWatcherDoesNotKillOnSentinel(t *testing.T) {
	cmd := exec.Command("sleep", "300")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer killProcessGroup(cmd.Process.Pid)

	w, watcher := startTestWatcher(t, "-"+strconv.Itoa(cmd.Process.Pid), os.Getpid())
	// Write the sentinel then close — simulates the cleanup function.
	if _, err := w.Write([]byte{'\n'}); err != nil {
		t.Fatal(err)
	}
	w.Close()

	waitForWatcher(t, watcher, 3*time.Second)

	if waitForExit(cmd, 200*time.Millisecond) {
		t.Fatal("watcher killed child process group despite sentinel")
	}
}

// TestWatcherKillsSpecificPIDOnParentDeath verifies the non-Setpgid path:
// the watcher kills the specific child PID when the pipe is closed without
// a sentinel.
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
// succeeds for a zombie, so the watcher inspects /proc/$2/stat and treats state
// Z (or X) as dead. The sentinel is written (deliberate close), but the
// arming process is a zombie, so the watcher must still kill.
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

// startTestWatcher creates a pipe and starts a watcher process using the same
// watchdogScript as armParentDeathWatchdog. The returned write end can be
// used to simulate deliberate close (write a sentinel then close) or parent
// death (close without writing).
func startTestWatcher(t *testing.T, target string, armingPID int) (*os.File, *exec.Cmd) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	watcher := exec.Command("/bin/sh", "-c", watchdogScript,
		"watchdog", target, strconv.Itoa(armingPID))
	watcher.ExtraFiles = []*os.File{r}
	watcher.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := watcher.Start(); err != nil {
		r.Close()
		w.Close()
		t.Fatal(err)
	}
	r.Close()
	return w, watcher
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
