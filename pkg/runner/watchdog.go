package runner

import (
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

// watchdogScript is the watcher shell script. It reads from the pipe (fd 3):
// if it gets a sentinel byte (deliberate close by the cleanup function) and
// the arming process is still alive, it exits without killing. If it gets EOF
// (parent death — the kernel closed the pipe) or the arming process is gone,
// it SIGKILLs the target (the child's process group or the child itself).
//
// $1 is the kill target (PID or -PID for the process group); $2 is the arming
// process PID. The sentinel + PID double-check handles the narrow race where
// the arming process dies between writing the sentinel and closing the pipe.
// The arming process is treated as dead when /proc/$2/stat is missing or its
// state is Z (zombie) or X (dead): kill -0 alone succeeds for a zombie, which
// would let a dead-but-unreaped arming process escape the kill.
const watchdogScript = `IFS= read -r _ <&3 && s=$(cat /proc/$2/stat 2>/dev/null) && st=${s##*) } && [ "${st%% *}" != Z ] && [ "${st%% *}" != X ] && /bin/kill -0 -- "$2" 2>/dev/null && exit 0; /bin/kill -KILL -- "$1" 2>/dev/null || true`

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
// The returned cleanup function writes a sentinel byte before closing the
// pipe write end, so the watcher can distinguish a deliberate close (normal
// completion) from real parent death (kernel closes the pipe). On a
// deliberate close the watcher exits without killing, preserving the grace
// window provided by verifyInactive; on parent death the watcher kills the
// child's process group.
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
	watcher := exec.Command("/bin/sh", "-c", watchdogScript,
		"watchdog", target, strconv.Itoa(os.Getpid()))
	watcher.ExtraFiles = []*os.File{r}
	watcher.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := watcher.Start(); err != nil {
		r.Close()
		w.Close()
		return func() {}
	}
	r.Close()
	return func() {
		_, _ = w.Write([]byte{'\n'})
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
