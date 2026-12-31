package runner

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

var errWatchdog = errors.New("parent-death watchdog could not be armed")

// prepareParentDeathWatchdog creates a pipe and forks a /bin/sh watcher that
// kills the child when the calling process dies. This complements Pdeathsig,
// which Linux clears when the child execs a set-user-ID binary (such as the jai
// launcher), so the dies-with-parent link survives the setuid exec.
//
// The watcher holds the read end of a death pipe; the write end is held by the
// caller and closed by the kernel when the caller dies. On EOF the watcher
// kills the child's process group (or the child itself if Setpgid was not set).
//
// prepareParentDeathWatchdog must be called BEFORE cmd.Start() so the watcher
// holds the death-pipe read end for the child's entire post-exec lifetime.
// Arming after cmd.Start() leaves a window between the child's first exec and
// the watcher's fork in which a setuid exec can clear Pdeathsig before any
// watcher exists, orphaning the child if the caller dies. The returned arm
// function delivers the child's pid to the watcher through a second pipe and
// must be called immediately after cmd.Start() succeeds; the only post-Start
// action before the child can reach a setuid exec is a single pid write
// (microseconds), still covered by Pdeathsig on the non-setuid wrapper. The
// returned cleanup function closes the pipes and reaps the watcher; call it
// after cmd.Wait() (or immediately if cmd.Start() fails). On error all
// resources have been released and the watchdog is disabled.
func prepareParentDeathWatchdog(cmd *exec.Cmd) (arm func(), cleanup func(), err error) {
	deathRead, deathWrite, err := os.Pipe()
	if err != nil {
		return nil, nil, errors.Join(errWatchdog, err)
	}
	pidRead, pidWrite, err := os.Pipe()
	if err != nil {
		deathRead.Close()
		deathWrite.Close()
		return nil, nil, errors.Join(errWatchdog, err)
	}
	// The watcher reads the kill target from fd 4, then blocks on the death
	// pipe (fd 3). On caller death the kernel closes deathWrite; the read
	// returns EOF and the watcher kills the target. If the caller dies
	// before delivering the target (arm not called), the pid read returns
	// EOF and the watcher exits without killing; Pdeathsig still covers the
	// non-setuid child in that window.
	watcher := exec.Command("/bin/sh", "-c",
		"IFS= read -r target <&4 || exit 0; read -r _ <&3 || true; /bin/kill -KILL -- \"$target\" 2>/dev/null || true",
		"watchdog")
	watcher.ExtraFiles = []*os.File{deathRead, pidRead}
	watcher.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := watcher.Start(); err != nil {
		deathRead.Close()
		deathWrite.Close()
		pidRead.Close()
		pidWrite.Close()
		return nil, nil, errors.Join(errWatchdog, err)
	}
	deathRead.Close()
	pidRead.Close()
	arm = func() {
		if cmd.Process == nil {
			return
		}
		target := strconv.Itoa(cmd.Process.Pid)
		if cmd.SysProcAttr != nil && cmd.SysProcAttr.Setpgid {
			target = "-" + target
		}
		_, _ = pidWrite.WriteString(target + "\n")
	}
	cleanup = func() {
		pidWrite.Close()
		deathWrite.Close()
		timer := time.AfterFunc(2*time.Second, func() {
			if watcher.Process != nil {
				watcher.Process.Kill()
			}
		})
		watcher.Wait()
		timer.Stop()
	}
	return arm, cleanup, nil
}

// armParentDeathWatchdog prepares and arms the watchdog after cmd.Start(). It
// preserves the historical race window (the watcher is forked after Start) and
// silent error swallowing, and must only be used for commands that do not exec
// through a setuid binary, where Pdeathsig covers the window. Callers that may
// exec through a setuid binary must use prepareParentDeathWatchdog before
// cmd.Start() (or RunWithWatchdog) instead. The returned function closes the
// pipes and reaps the watcher; call it after cmd.Wait().
func armParentDeathWatchdog(cmd *exec.Cmd) func() {
	arm, cleanup, err := prepareParentDeathWatchdog(cmd)
	if err != nil {
		return func() {}
	}
	arm()
	return cleanup
}

// RunWithWatchdog starts the command, arms a parent-death watchdog, waits
// for it to exit, and cleans up. Use this instead of cmd.Run() for any
// command that arms Pdeathsig and may exec through a setuid binary. The
// watchdog is prepared before cmd.Start() so the watcher holds the
// death-pipe read end for the child's entire post-exec lifetime.
func RunWithWatchdog(cmd *exec.Cmd) error {
	arm, cleanup, err := prepareParentDeathWatchdog(cmd)
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		cleanup()
		return err
	}
	arm()
	err = cmd.Wait()
	cleanup()
	return err
}
