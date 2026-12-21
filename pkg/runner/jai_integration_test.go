//go:build integration

package runner

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func jaiFixture(t *testing.T) (string, func(role, id, input string) *exec.Cmd) {
	t.Helper()
	dir := t.TempDir()
	state := filepath.Join(dir, ".jai")
	if err := os.Mkdir(state, 0700); err != nil {
		t.Fatal(err)
	}
	// Emulate named homes without requiring setuid jai or a provider account.
	const jai = `#!/bin/bash
set -eu
unset cwd
storage=$HOME/other
while (($#)); do
  case "$1" in
    -C) profile=$2; shift 2;;
    --storage=*) storage=${1#*=}; shift;;
    -mstrict) strict=yes; shift;;
    -j) jail=$2; shift 2;;
    -D) cwd=disabled; shift;;
    *) break;;
  esac
done
test "$strict" = yes
home=$storage/$jail.home
mkdir -p "$home"
touch "$storage/$jail.jail"
case "$*" in
  "/opt/abiline/bin/opencode auth export --standalone")
    test "$PWD:$cwd:$jail:${TASK_VALUE-unset}" = "/:disabled:abiline-login:unset"
    echo synthetic
    test ! -f "$HOME/fail-export";;
  "/opt/abiline/bin/opencode auth import --standalone")
    test "$PWD:$cwd:$profile:${TASK_VALUE-unset}" = "/:disabled:opencode:unset"
    test ! -f "$home/marker"
    cat > "$home/login"
    test ! -f "$HOME/fail-import"
    if test -f "$HOME/no-home"; then mv "$home" "$HOME/misplaced"; fi;;
  probe)
    test "$TASK_VALUE" = example
    if test "$profile" = opencode; then test "$(cat "$home/login")" = synthetic; else test ! -e "$home/login"; fi
    if test -f "$home/marker"; then cat "$home/marker"; fi
    cat > "$home/marker";;
  *) exit 1;;
esac`
	if err := os.WriteFile(filepath.Join(dir, "jai"), []byte(jai), 0700); err != nil {
		t.Fatal(err)
	}
	return dir, func(role, id, input string) *exec.Cmd {
		args := []string{"-p", "../../docs/abiline-jai", role, id}
		if role != "cleanup" {
			args = append(args, "probe")
		}
		cmd := exec.CommandContext(t.Context(), "/bin/bash", args...)
		cmd.Env = []string{"HOME=" + dir, "PATH=" + dir + ":/usr/bin:/bin", "TASK_VALUE=example"}
		cmd.Stdin = strings.NewReader(input)
		return cmd
	}
}

func TestIntegrationJaiLauncher(t *testing.T) {
	dir, command := jaiFixture(t)
	state := filepath.Join(dir, ".jai")
	run := func(role, id, input, want string) {
		t.Helper()
		if got, err := command(role, id, input).CombinedOutput(); err != nil || string(got) != want {
			t.Fatalf("%s: got %q, want %q (%v)", role, got, want, err)
		}
	}
	a, b := "task_"+uuid.NewString(), "task_"+uuid.NewString()
	resume := command("agent", a, "")
	resume.Env = append(resume.Env, "ABILINE_RESUME_ONLY=1")
	if err := resume.Run(); err == nil {
		t.Fatal("manual session initialized a new task home")
	}
	if entries, err := os.ReadDir(state); err != nil || len(entries) != 0 {
		t.Fatalf("manual session changed jail state: %v (%v)", entries, err)
	}
	run("agent", a, "A", "")
	run("agent", b, "B", "")
	run("git", a, "Git", "")
	run("hooks", a, "Hook", "")
	run("agent", a, "follow-up", "A")
	if _, err := os.Stat(filepath.Join(dir, "other")); !os.IsNotExist(err) {
		t.Fatalf("profile storage override was used: %v", err)
	}
	home := filepath.Join(state, "abiline-agent-"+a+".home")
	cache := filepath.Join(home, "cache")
	if err := os.Mkdir(cache, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(state, "abiline-agent-"+b+".home"), filepath.Join(cache, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(cache, 0555); err != nil {
		t.Fatal(err)
	}
	run("cleanup", a, "", "")
	run("cleanup", a, "", "")
	if leftovers, err := filepath.Glob(filepath.Join(state, "*"+a+".*")); err != nil || len(leftovers) != 0 {
		t.Fatalf("cleanup left task state: %v (%v)", leftovers, err)
	}
	run("agent", b, "follow-up", "B")
	for _, role := range []string{"agent", "git", "hooks"} {
		run(role, a, "new", "")
	}
}

func TestIntegrationJaiInitialization(t *testing.T) {
	for _, failure := range []string{"fail-export", "fail-import", "no-home"} {
		t.Run(failure, func(t *testing.T) {
			dir, command := jaiFixture(t)
			id := "task_" + uuid.NewString()
			jail := filepath.Join(dir, ".jai", "abiline-agent-"+id)
			flag := filepath.Join(dir, failure)
			if err := os.WriteFile(flag, nil, 0600); err != nil {
				t.Fatal(err)
			}
			if got, err := command("agent", id, "prompt").CombinedOutput(); err == nil || len(got) != 0 {
				t.Fatalf("expected silent initialization failure, got %q (%v)", got, err)
			}
			for _, path := range []string{jail + ".ready", filepath.Join(jail+".home", "marker")} {
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Fatalf("failed initialization created %s: %v", path, err)
				}
			}
			if err := os.Remove(flag); err != nil {
				t.Fatal(err)
			}
			if err := command("agent", id, "retry").Run(); err != nil {
				t.Fatalf("retry failed: %v", err)
			}
			if err := os.RemoveAll(jail + ".home"); err != nil {
				t.Fatal(err)
			}
			if err := command("agent", id, "follow-up").Run(); err == nil {
				t.Fatal("replaced a missing initialized home")
			}
		})
	}
}

func TestIntegrationJaiRejectsInvalidArguments(t *testing.T) {
	dir, command := jaiFixture(t)
	id := "task_" + uuid.NewString()
	for _, args := range [][2]string{{"unknown", id}, {"agent", "task_bad"}, {"git", id + "/.."}, {"cleanup", id + "*"}} {
		cmd := command(args[0], args[1], "")
		if err := cmd.Run(); err == nil || cmd.ProcessState.ExitCode() != 2 {
			t.Fatalf("expected invalid arguments %q to be rejected: %v", args, err)
		}
	}
	if entries, err := os.ReadDir(filepath.Join(dir, ".jai")); err != nil || len(entries) != 0 {
		t.Fatalf("invalid arguments changed jail state: %v (%v)", entries, err)
	}
}

func TestIntegrationJaiDeepCacheCleanup(t *testing.T) {
	dir, command := jaiFixture(t)
	id := "task_" + uuid.NewString()
	if err := command("agent", id, "prompt").Run(); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(dir, ".jai", "abiline-agent-"+id+".home")
	// Traverse component by component so the full pathname can exceed PATH_MAX.
	root, err := os.OpenRoot(home)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	component := strings.Repeat("x", 220)
	name := strings.Repeat(component+"/", 20) + "cache"
	if err := root.MkdirAll(name, 0700); err != nil {
		t.Fatal(err)
	}
	if err := root.WriteFile(name+"/entry", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := root.Chmod(name, 0555); err != nil {
		t.Fatal(err)
	}
	if err := root.Chmod(component, 0); err != nil {
		t.Fatal(err)
	}
	if err := command("cleanup", id, "").Run(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(home); !os.IsNotExist(err) {
		t.Fatalf("home still present after cleanup: %v", err)
	}
}
