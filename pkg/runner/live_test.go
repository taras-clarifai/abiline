//go:build live

package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gitlab.com/intmaker/abiline/pkg/common"
	"go.yaml.in/yaml/v3"
)

type liveConfig struct {
	AgentLauncher     []string `yaml:"agent_launcher"`
	AgentBinary       string   `yaml:"agent_binary"`
	CleanupCommand    []string `yaml:"cleanup_command"`
	GitCommand        []string `yaml:"git_command"`
	HookCommand       []string `yaml:"hook_command"`
	TagLauncher       []string `yaml:"tag_launcher"`
	ModeVariable      string   `yaml:"mode_variable"`
	ConfigDirVariable string   `yaml:"config_dir_variable"`
}

func liveCommands(t *testing.T) liveConfig {
	t.Helper()
	path := os.Getenv("ABILINE_LIVE_CONFIG")
	if path == "" {
		path = "testdata/live.yaml"
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cfg liveConfig
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(cfg.AgentBinary) {
		t.Fatal("use an absolute agent_binary")
	}
	if !common.ValidateEnvironmentName(cfg.ModeVariable) || !common.ValidateEnvironmentName(cfg.ConfigDirVariable) {
		t.Fatal("invalid live mode_variable or config_dir_variable")
	}
	if os.Getenv(cfg.ModeVariable) != "" {
		t.Fatalf("run the live test from a host terminal outside the sandbox (%s is set)", cfg.ModeVariable)
	}
	return cfg
}

func (cfg liveConfig) resolve(t *testing.T, argv []string) []string {
	t.Helper()
	if !ResolveCommand(argv) {
		t.Fatal("invalid or unavailable live command")
	}
	configDir := os.Getenv(cfg.ConfigDirVariable)
	if configDir == "" {
		return argv
	}
	configDir = strings.TrimRight(configDir, "/")
	if !filepath.IsAbs(configDir) {
		t.Fatalf("use an absolute %s or unset it for the default", cfg.ConfigDirVariable)
	}
	return append([]string{"/usr/bin/env", cfg.ConfigDirVariable + "=" + configDir}, argv...)
}

type liveTask struct {
	Workspace
	storage   string
	sessionID string
	marker    string
}

func (task liveTask) jailPath(role string) string {
	return filepath.Join(task.storage, "abiline-"+role+"-"+task.TaskID)
}

func (task liveTask) checkHome(t *testing.T, role string) {
	t.Helper()
	base := task.jailPath(role)
	if info, err := os.Lstat(base + ".home"); err != nil || !info.IsDir() {
		t.Fatalf("missing %s jail home: %v", role, err)
	}
	if role == "agent" {
		if info, err := os.Lstat(base + ".ready"); err != nil || !info.Mode().IsRegular() {
			t.Fatalf("missing agent readiness marker: %v", err)
		}
	}
}

func (task liveTask) cleanup(t *testing.T, command []string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := Cleanup(ctx, command, task.TaskID, nil); err != nil {
		t.Error(err)
	}
	for _, role := range []string{"agent", "git", "hooks"} {
		base := task.jailPath(role)
		for _, suffix := range []string{".home", ".ready", ".jail"} {
			if _, err := os.Lstat(base + suffix); !os.IsNotExist(err) {
				t.Errorf("cleanup did not remove %s: %v", base+suffix, err)
			}
		}
	}
	if err := os.RemoveAll(task.Path); err != nil {
		t.Error(err)
	}
}

func (cfg liveConfig) newTasks(t *testing.T, ctx context.Context, root string) [2]liveTask {
	t.Helper()
	removeHomes := cfg.resolve(t, cfg.CleanupCommand)
	storage := os.Getenv(cfg.ConfigDirVariable)
	if storage == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		storage = filepath.Join(home, ".jai")
	}
	parent := os.Getenv("ABILINE_LIVE_WORKTREES")
	if parent == "" {
		parent = root
	} else if !filepath.IsAbs(parent) {
		t.Fatal("ABILINE_LIVE_WORKTREES must be an absolute path")
	}
	var tasks [2]liveTask
	for i := range tasks {
		path, err := os.MkdirTemp(parent, "abiline-live-")
		if err != nil {
			t.Fatal(err)
		}
		task := &tasks[i]
		task.Path = path
		task.TaskID = "task_" + uuid.NewString()
		task.storage = storage
		t.Cleanup(func() { task.cleanup(t, removeHomes) })
		if _, err := controllerGit(ctx, path, nil, "init", "--template="); err != nil {
			t.Fatal(err)
		}
		task.sessionID = "ses_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		task.marker = "abiline-live-" + uuid.NewString()
	}
	return tasks
}

func TestLiveOpenCode(t *testing.T) {
	cfg := liveCommands(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	root := t.TempDir()
	controllerFile := filepath.Join(root, "controller-only")
	if err := os.WriteFile(controllerFile, []byte("synthetic controller data"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ABI_AGENT_API_KEY", "synthetic-controller-key")
	t.Setenv("GITHUB_PAT", "synthetic-controller-pat")
	t.Setenv("TASK_ENCRYPTION_KEY", "synthetic-controller-key-for-state")
	environment := map[string]string{"ABILINE_LIVE_VALUE": "synthetic-task-value"}
	launcher := cfg.resolve(t, cfg.AgentLauncher)
	prefix := append(slices.Clone(launcher), cfg.AgentBinary)
	tasks := cfg.newTasks(t, ctx, root)
	probe := func(t *testing.T, task liveTask, args ...string) []byte {
		t.Helper()
		cmd, err := task.command(ctx, environment, launcher, args...)
		if err != nil {
			t.Fatal(err)
		}
		superviseProcess(cmd)
		output, err := cmd.Output()
		if err := errors.Join(err, verifyInactive(ctx, cmd)); err != nil {
			t.Fatalf("OpenCode preflight or export failed: %v", err)
		}
		return output
	}

	probe(t, tasks[0], "/bin/sh", "-ec", `
		test "$(printenv "$3")" = strict
		test -w .
		test ! -r "$1"
		test ! -r "$2"
		test "$(command -v opencode)" = "$4"
		test -x "$4"
		test ! -w "$4"
		test ! -w "$(dirname "$4")"
		test -d "$HOME/.config/opencode"
		test ! -w "$HOME/.config/opencode"
		test "$ABILINE_LIVE_VALUE" = synthetic-task-value
		test -z "${ABI_AGENT_API_KEY+x}${GITHUB_PAT+x}${TASK_ENCRYPTION_KEY+x}"
	`, "live-check", controllerFile, filepath.Join(tasks[1].Path, ".git", "HEAD"), cfg.ModeVariable, cfg.AgentBinary)
	sentinel := "." + tasks[0].marker
	probe(t, tasks[0], "/bin/sh", "-ec", `
		printf synthetic > "$HOME/$1"
		printf synthetic > "/tmp/$1"
	`, "live-check", sentinel)
	probe(t, tasks[1], "/bin/sh", "-ec", `
		test ! -e "$HOME/$1"
		test ! -e "/tmp/$1"
	`, "live-check", sentinel)
	probe(t, tasks[0], "/bin/sh", "-ec", `test "$(cat "$HOME/$1")" = synthetic`, "live-check", sentinel)
	for _, task := range tasks {
		task.checkHome(t, "agent")
	}
	version := strings.TrimSpace(string(probe(t, tasks[0], cfg.AgentBinary, "--version")))
	switch strings.TrimPrefix(strings.TrimPrefix(version, "opencode "), "v") {
	case "2.5.0", "2.5.1":
	default:
		t.Fatalf("expected OpenCode v2.5.0 or v2.5.1, got %q", version)
	}

	exportIsolated := func(t *testing.T, owner int, sid string) []byte {
		t.Helper()
		args := []string{cfg.AgentBinary, "session", "export", "--standalone", sid}
		output := probe(t, tasks[owner], args...)
		var session struct {
			Info struct{ ID string }
		}
		if err := json.Unmarshal(output, &session); err != nil || session.Info.ID != sid {
			t.Fatal("owner could not export the expected session")
		}
		cmd, err := tasks[1-owner].command(ctx, environment, launcher, args...)
		if err != nil {
			t.Fatal(err)
		}
		superviseProcess(cmd)
		other, err := cmd.Output()
		if inactiveErr := verifyInactive(ctx, cmd); inactiveErr != nil {
			t.Fatal(inactiveErr)
		}
		exit, ok := errors.AsType[*exec.ExitError](err)
		if !ok || exit.ExitCode() != 1 || len(other) != 0 || strings.TrimSpace(string(exit.Stderr)) != "Session not found: "+sid {
			t.Fatalf("sibling export did not report the expected missing session: %v", err)
		}
		return output
	}

	if !t.Run("Jails", func(t *testing.T) {
		var synthetic [2]string
		for i, task := range tasks {
			synthetic[i] = "ses_" + strings.ReplaceAll(uuid.NewString(), "-", "")
			probe(t, task, cfg.AgentBinary, "api", "--standalone", "post", "/api/session", "--data", `{"id":"`+synthetic[i]+`"}`)
		}
		for i, sid := range synthetic {
			exportIsolated(t, i, sid)
		}
		space := tasks[0]
		space.GitCommand = cfg.resolve(t, cfg.GitCommand)
		hookCommand := cfg.resolve(t, cfg.HookCommand)
		tagLauncher := cfg.resolve(t, cfg.TagLauncher)
		if _, err := controllerGit(ctx, space.Path, nil, "-c", "user.name=Abiline", "-c", "user.email=abiline@localhost",
			"commit", "--allow-empty", "-m", "Live test"); err != nil {
			t.Fatal(err)
		}
		if top, err := space.localGit(ctx, "rev-parse", "--show-toplevel"); err != nil || top != space.Path {
			t.Fatalf("workspace Git preflight failed: %q, %v", top, err)
		}
		sibling := filepath.Join(tasks[1].Path, ".git", "HEAD")
		// Run the probe through Git itself: a direct host Git also passes rev-parse.
		const gitProbe = `alias.abiline-check=!f() {
			test "$(printenv "$1")" = strict &&
			test ! -r "$HOME/$2" && test ! -r "$3" && test ! -r "$4" &&
			test -z "${ABI_AGENT_API_KEY+x}${GITHUB_PAT+x}${TASK_ENCRYPTION_KEY+x}${ABILINE_LIVE_VALUE+x}"
		}; f`
		if _, err := space.localGit(ctx, "-c", gitProbe, "abiline-check", cfg.ModeVariable, sentinel, controllerFile, sibling); err != nil {
			t.Fatalf("workspace Git isolation failed: %v", err)
		}
		check := fmt.Sprintf(`set -eu
			test "$(printenv %s)" = strict
			test "$ABILINE_LIVE_VALUE" = synthetic-task-value
			test -z "${ABI_AGENT_API_KEY+x}${GITHUB_PAT+x}${TASK_ENCRYPTION_KEY+x}"
			test ! -r "$HOME/%s"
			test ! -r "$LIVE_CONTROLLER"
			test ! -r "$LIVE_SIBLING"
		`, cfg.ModeVariable, sentinel)
		variables := map[string]string{
			"ABILINE_LIVE_VALUE": environment["ABILINE_LIVE_VALUE"],
			"LIVE_CONTROLLER":    controllerFile,
			"LIVE_SIBLING":       sibling,
			"LIVE_WORKSPACE":     space.Path,
		}
		hook := check + `
			test "$PWD" = "$LIVE_WORKSPACE"
			test -r .git/HEAD
			mkdir .abiline
			echo ok > .abiline/hook
		`
		script := filepath.Join(root, "hook.sh")
		if err := os.WriteFile(script, []byte(hook), 0600); err != nil {
			t.Fatal(err)
		}
		if err := space.Hook(ctx, hookCommand, script, variables); err != nil {
			t.Fatalf("hook preflight failed: %v", err)
		}
		space.checkHome(t, "git")
		space.checkHome(t, "hooks")
		if data, err := os.ReadFile(filepath.Join(space.Path, ".abiline", "hook")); err != nil || string(data) != "ok\n" {
			t.Fatalf("hook did not write the assigned workspace: %v", err)
		}
		setup := append(slices.Clone(tagLauncher), "/bin/sh", "-ec", `
			test "$PWD" = /
			test "$1" = task_live
			test -z "${ABI_AGENT_API_KEY+x}${GITHUB_PAT+x}${TASK_ENCRYPTION_KEY+x}"
			echo '{"ABILINE_LIVE_VALUE":"synthetic-task-value"}'`, "setup")
		output, err := TagSetup(ctx, setup, "task_live")
		if err != nil || output["ABILINE_LIVE_VALUE"] != variables["ABILINE_LIVE_VALUE"] {
			t.Fatalf("tag setup preflight failed: %v", err)
		}
		cleanup := append(tagLauncher, "/bin/sh", "-ec", check+`
			test "$PWD" = /
			test "$1" = task_live
			test ! -r "$LIVE_WORKSPACE/.abiline/hook"
		`, "cleanup")
		if err := Cleanup(ctx, cleanup, "task_live", variables); err != nil {
			t.Fatalf("cleanup preflight failed: %v", err)
		}
	}) {
		return
	}

	t.Run("Agent", func(t *testing.T) {
		model := os.Getenv("ABILINE_LIVE_MODEL")
		if model == "" {
			t.Fatal("set ABILINE_LIVE_MODEL=opencode/big-pickle")
		}
		t.Run("ConcurrentSessions", func(t *testing.T) {
			for _, task := range tasks {
				t.Run(task.sessionID, func(t *testing.T) {
					t.Parallel()
					prompt := "Reply with OK. Do not use any tools or change files. Remember this identifier: " + task.marker
					if report, err := task.RunOpenCode(ctx, prefix, model, task.sessionID, prompt, environment); err != nil {
						t.Fatal(err)
					} else if strings.TrimSpace(report) == "" {
						t.Fatal("no model response")
					}
				})
			}
		})
		if t.Failed() {
			return
		}
		const followup = "Reply with OK again. Do not use any tools or change files."
		if _, err := tasks[0].RunOpenCode(ctx, prefix, model, tasks[0].sessionID, followup, environment); err != nil {
			t.Fatal(err)
		}
		for i, task := range tasks {
			output := exportIsolated(t, i, task.sessionID)
			if !bytes.Contains(output, []byte(task.marker)) || bytes.Contains(output, []byte(tasks[1-i].marker)) ||
				bytes.Contains(output, []byte(followup)) != (i == 0) {
				t.Fatal("exported session did not contain the expected isolated conversation history")
			}
		}

		if _, err := tasks[1].RunOpenCode(ctx, prefix, "opencode/abiline-nonexistent", tasks[1].sessionID, "Reply with OK.", environment); !errors.Is(err, ErrAgentFailed) {
			t.Fatalf("invalid model did not report an agent failure: %v", err)
		}
		deadline, stop := context.WithTimeout(ctx, 5*time.Second)
		defer stop()
		waiting := append(slices.Clone(launcher), "/bin/sh", "-ec",
			`opencode --version >/dev/null; : > timeout-started; exec sleep 60`, "live-timeout")
		_, err := tasks[1].RunOpenCode(deadline, waiting, model, tasks[1].sessionID, "Reply with OK.", environment)
		if !errors.Is(deadline.Err(), context.DeadlineExceeded) || !errors.Is(err, ErrAgentFailed) {
			t.Fatalf("command did not stop on the agent deadline: context %v, run %v", deadline.Err(), err)
		}
		if _, err := os.Stat(filepath.Join(tasks[1].Path, "timeout-started")); err != nil {
			t.Fatalf("deadline expired before the command started: %v", err)
		}
	})
}
