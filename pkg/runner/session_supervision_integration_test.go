//go:build integration

package runner

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestIntegrationSessionParentDeath(t *testing.T) {
	runSessionParentDeathTest(t, false)
}

// Simulate the signal reset on setuid exec so only the watchdog can kill the TUI.
func TestIntegrationSetuidParentDeath(t *testing.T) {
	runSessionParentDeathTest(t, true)
}

func runSessionParentDeathTest(t *testing.T, clearSignal bool) {
	t.Helper()
	if pidFile := os.Getenv("ABILINE_SESSION_PID_FILE"); pidFile != "" {
		runSessionParentHelper(t, pidFile, clearSignal)
		return
	}

	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(dir, "child.pid")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	helper := exec.Command(executable, "-test.run=^"+t.Name()+"$", "-test.timeout=60s")
	helper.Env = append(os.Environ(), "ABILINE_SESSION_PID_FILE="+pidFile)
	helper.Stdout = os.Stderr
	helper.Stderr = os.Stderr
	if err := helper.Start(); err != nil {
		t.Fatal(err)
	}

	var childPID int
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(pidFile); err == nil && len(data) > 0 {
			text := strings.TrimSpace(string(data))
			if strings.HasPrefix(text, "error:") {
				helper.Process.Signal(syscall.SIGKILL)
				helper.Wait()
				t.Fatalf("helper failed: %s", text)
			}
			if pid, err := strconv.Atoi(text); err == nil {
				childPID = pid
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if childPID == 0 {
		helper.Process.Signal(syscall.SIGKILL)
		helper.Wait()
		t.Fatal("helper did not report the TUI child PID")
	}

	if err := helper.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	var exitErr *exec.ExitError
	if err := helper.Wait(); !errors.As(err, &exitErr) || exitErr.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("expected session parent to die from SIGKILL, got %v", err)
	}

	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if errors.Is(syscall.Kill(childPID, 0), syscall.ESRCH) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	syscall.Kill(childPID, syscall.SIGKILL)
	t.Fatalf("TUI child %d survived parent death; watchdog not effective", childPID)
}

func runSessionParentHelper(t *testing.T, pidFile string, clearSignal bool) {
	const script = `
if [ "$1" = api ]; then
    printf '{"data":{"id":"%s","location":{"directory":"%s"}}}\n' "${4##*/}" "$PWD"
    exit 0
fi
echo ready
exec sleep 300
`
	launcher := []string{"/bin/sh", "-c", script, "opencode"}
	if clearSignal {
		launcher = append([]string{"setpriv", "--pdeathsig", "clear"}, launcher...)
	}
	report := func(message string) {
		if err := os.WriteFile(pidFile, []byte(message), 0600); err != nil {
			t.Fatal(err)
		}
	}

	space := Workspace{Path: filepath.Dir(pidFile)}
	cmd, err := space.OpenCodeSession(t.Context(), launcher, "ses_test")
	if err != nil {
		report("error: OpenCodeSession: " + err.Error())
		return
	}
	cmd.Stderr = os.Stderr
	ready, err := cmd.StdoutPipe()
	if err != nil {
		report("error: " + err.Error())
		return
	}
	// Prepare the watchdog before Start so the watcher holds the death-pipe
	// read end for the child's entire post-exec lifetime, closing the race
	// window between Start and arming.
	arm, cleanup, err := prepareParentDeathWatchdog(cmd)
	if err != nil {
		report("error: prepare: " + err.Error())
		return
	}
	defer cleanup()
	if err := cmd.Start(); err != nil {
		report("error: cmd.Start: " + err.Error())
		return
	}
	arm()
	// The watchdog is armed before Start; the parent may be killed at any
	// time once the TUI has cleared Pdeathsig (simulating the setuid exec).
	var marker string
	if _, err := fmt.Fscanln(ready, &marker); err != nil || marker != "ready" {
		report(fmt.Sprintf("error: TUI startup: %q (%v)", marker, err))
		return
	}
	report(strconv.Itoa(cmd.Process.Pid))
	cmd.Wait()
}
