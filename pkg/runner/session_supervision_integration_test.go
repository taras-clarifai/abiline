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
// spawned by OpenCodeSession is killed by the kernel when the CLI process dies
// (SIGKILL), so the per-task flock release and the TUI's death coincide.
func TestIntegrationSessionParentDeath(t *testing.T) {
	if pidFile := os.Getenv("ABILINE_SESSION_PID_FILE"); pidFile != "" {
		runSessionParentHelper(pidFile)
		return
	}

	pidFile := filepath.Join(t.TempDir(), "child.pid")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	helper := exec.Command(executable,
		"-test.run=^TestIntegrationSessionParentDeath$",
		"-test.timeout=60s")
	helper.Env = append(os.Environ(), "ABILINE_SESSION_PID_FILE="+pidFile)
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

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if errors.Is(syscall.Kill(childPID, 0), syscall.ESRCH) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	syscall.Kill(childPID, syscall.SIGKILL)
	t.Fatalf("TUI child %d survived parent death; Pdeathsig not effective", childPID)
}

func runSessionParentHelper(pidFile string) {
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
	launcherDir, err := os.MkdirTemp("", "abiline-launcher-*")
	if err != nil {
		report("error: " + err.Error())
		return
	}
	launcher := filepath.Join(launcherDir, "opencode")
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
	os.WriteFile(pidFile, []byte(strconv.Itoa(cmd.Process.Pid)), 0600)
	cmd.Wait()
}
