//go:build integration

package runner

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestIntegrationSessionParentDeath verifies that the interactive OpenCode TUI
// spawned by OpenCodeSession is killed when the CLI process dies (SIGKILL),
// so the per-task flock release and the TUI's death coincide. The watchdog
// complements Pdeathsig, which Linux clears on setuid exec.
func TestIntegrationSessionParentDeath(t *testing.T) {
	if pidFile := os.Getenv("ABILINE_SESSION_PID_FILE"); pidFile != "" {
		launcher := os.Getenv("ABILINE_SESSION_LAUNCHER")
		runSessionParentHelper(pidFile, launcher)
		return
	}

	runSessionParentDeathTest(t, "")
}

// TestIntegrationSetuidParentDeath verifies the watchdog kills the child
// through a setuid exec, which clears PR_SET_PDEATHSIG. This reproduces
// the production shape: abiline-jai (bash) -> exec jai (setuid) -> payload.
func TestIntegrationSetuidParentDeath(t *testing.T) {
	if pidFile := os.Getenv("ABILINE_SETUID_PID_FILE"); pidFile != "" {
		launcher := os.Getenv("ABILINE_SESSION_LAUNCHER")
		runSessionParentHelper(pidFile, launcher)
		return
	}

	setuidHelper := buildSetuidHelper(t)
	defer os.Remove(setuidHelper)

	launcher := filepath.Join(t.TempDir(), "opencode")
	script := `#!/bin/sh
if [ "$1" = api ]; then
    printf '{"data":{"id":"%s","location":{"directory":"%s"}}}\n' "${4##*/}" "$PWD"
    exit 0
fi
exec SETUID_HELPER sleep 300
`
	script = strings.ReplaceAll(script, "SETUID_HELPER", setuidHelper)
	if err := os.WriteFile(launcher, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}

	runSetuidParentDeathTest(t, launcher)
}

func buildSetuidHelper(t *testing.T) string {
	t.Helper()
	src := `#include <unistd.h>
int main(int argc, char *argv[]) {
    if (argc < 2) return 2;
    execvp(argv[1], &argv[1]);
    return 1;
}
`
	srcPath := filepath.Join(t.TempDir(), "setuid_exec.c")
	if err := os.WriteFile(srcPath, []byte(src), 0644); err != nil {
		t.Fatal(err)
	}
	binPath := filepath.Join(t.TempDir(), "setuid_exec")
	if err := exec.Command("cc", "-o", binPath, srcPath).Run(); err != nil {
		t.Fatalf("cannot compile setuid helper (cc required): %v", err)
	}
	if err := os.Chown(binPath, 65534, 65534); err != nil {
		t.Fatalf("cannot chown setuid helper: %v", err)
	}
	if err := os.Chmod(binPath, 04755); err != nil {
		t.Fatalf("cannot chmod setuid helper: %v", err)
	}
	return binPath
}

func runSessionParentDeathTest(t *testing.T, launcher string) {
	t.Helper()
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	helper := exec.Command(executable,
		"-test.run=^TestIntegrationSessionParentDeath$",
		"-test.timeout=60s")
	helper.Env = append(os.Environ(), "ABILINE_SESSION_PID_FILE="+pidFile)
	if launcher != "" {
		helper.Env = append(helper.Env, "ABILINE_SESSION_LAUNCHER="+launcher)
	}
	runParentDeathHelper(t, helper, pidFile)
}

func runSetuidParentDeathTest(t *testing.T, launcher string) {
	t.Helper()
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	helper := exec.Command(executable,
		"-test.run=^TestIntegrationSetuidParentDeath$",
		"-test.timeout=60s")
	helper.Env = append(os.Environ(),
		"ABILINE_SETUID_PID_FILE="+pidFile,
		"ABILINE_SESSION_LAUNCHER="+launcher)
	runParentDeathHelper(t, helper, pidFile)
}

func runParentDeathHelper(t *testing.T, helper *exec.Cmd, pidFile string) {
	t.Helper()
	helper.Stdout = io.Discard
	helper.Stderr = io.Discard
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
	helper.Wait()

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

func runSessionParentHelper(pidFile string, launcherPath string) {
	report := func(message string) {
		os.WriteFile(pidFile, []byte(message), 0600)
	}

	tempDir, err := os.MkdirTemp("", "abiline-session-*")
	if err != nil {
		report("error: " + err.Error())
		return
	}
	dir, err := filepath.EvalSymlinks(tempDir)
	if err != nil {
		report("error: " + err.Error())
		return
	}

	launcher := launcherPath
	if launcher == "" {
		launcherDir, err := os.MkdirTemp("", "abiline-launcher-*")
		if err != nil {
			report("error: " + err.Error())
			return
		}
		launcher = filepath.Join(launcherDir, "opencode")
		const script = `#!/bin/sh
if [ "$1" = api ]; then
    printf '{"data":{"id":"%s","location":{"directory":"%s"}}}\n' "${4##*/}" "$PWD"
    exit 0
fi
exec sleep 300
`
		if err := os.WriteFile(launcher, []byte(script), 0700); err != nil {
			report("error: " + err.Error())
			return
		}
	}

	space := Workspace{Path: dir}
	cmd, err := space.OpenCodeSession(context.Background(), []string{launcher}, "ses_test")
	if err != nil {
		report("error: OpenCodeSession: " + err.Error())
		return
	}
	if err := cmd.Start(); err != nil {
		report("error: cmd.Start: " + err.Error())
		return
	}
	defer armParentDeathWatchdog(cmd)()
	os.WriteFile(pidFile, []byte(strconv.Itoa(cmd.Process.Pid)), 0600)
	cmd.Wait()
}
