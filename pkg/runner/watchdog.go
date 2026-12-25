package runner

import (
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

// armParentDeathWatchdog launches a small watcher process that kills the
// child when the calling process dies. This complements Pdeathsig, which
// Linux clears when the child execs a set-user-ID binary (such as the jai
// launcher), so the dies-with-parent link survives the setuid exec.
//
// The watchdog creates a pipe: the write end is held by the calling process
// (and closed by the kernel when it dies), and the read end is held by a
// small /bin/sh watcher. When the calling process dies, the watcher reads
// EOF and kills the child's process group (or the child itself if Setpgid
// was not set).
//
// armParentDeathWatchdog must be called after cmd.Start(). The returned
// function closes the pipe and reaps the watcher; call it after cmd.Wait().
func armParentDeathWatchdog(cmd *exec.Cmd) func() {
	if cmd.Process == nil {
		return func() {}
	}
	r, w, err := os.Pipe()
	if err != nil {
		return func() {}
	}
	target := strconv.Itoa(cmd.Process.Pid)
	if cmd.SysProcAttr != nil && cmd.SysProcAttr.Setpgid {
		target = "-" + target
	}
	watcher := exec.Command("/bin/sh", "-c",
		"read -r _ <&3 || true; /bin/kill -KILL -- \"$1\" 2>/dev/null || true",
		"watchdog", target)
	watcher.ExtraFiles = []*os.File{r}
	watcher.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := watcher.Start(); err != nil {
		r.Close()
		w.Close()
		return func() {}
	}
	r.Close()
	return func() {
		w.Close()
		timer := time.AfterFunc(2*time.Second, func() {
			watcher.Process.Kill()
		})
		watcher.Wait()
		timer.Stop()
	}
}

// RunWithWatchdog starts the command, arms a parent-death watchdog, waits
// for it to exit, and cleans up. Use this instead of cmd.Run() for any
// command that arms Pdeathsig and may exec through a setuid binary.
func RunWithWatchdog(cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	cleanup := armParentDeathWatchdog(cmd)
	err := cmd.Wait()
	cleanup()
	return err
}
