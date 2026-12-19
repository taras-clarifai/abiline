package server

import (
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLoadConfig(t *testing.T) {
	dir := t.TempDir()
	opencode := filepath.Join(dir, "opencode")
	if err := os.Symlink("/bin/false", opencode); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/bin/false", filepath.Join(dir, "jai")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("STATE_DIRECTORY", filepath.Join(t.TempDir(), "state"))
	t.Setenv("ABI_AGENT_API_KEY", "dummy-api-key")
	t.Setenv("GITHUB_PAT", "dummy-github-pat")
	t.Setenv("TASK_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))

	configs, err := LoadConfigs(strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	cfg := configs[0]
	if cfg.Address() != "127.0.0.1:8765" || cfg.MaxConcurrent != 2 || cfg.Agent.TimeoutSeconds != 3600 {
		t.Fatalf("unexpected defaults: %s, %d, %d", cfg.Address(), cfg.MaxConcurrent, cfg.Agent.TimeoutSeconds)
	}
	if cfg.MaxQueued != 100 {
		t.Fatalf("default queue capacity = %d, want 100", cfg.MaxQueued)
	}
	if cfg.ControlBot != "abi" {
		t.Fatalf("default control bot: %q", cfg.ControlBot)
	}
	if err := cfg.authorize("alice"); err != nil {
		t.Fatalf("default GitHub author policy: %v", err)
	}
	if cfg.DatabasePath == "" || cfg.RepositoriesPath == "" || cfg.WorktreesPath == "" {
		t.Fatal("state paths were not derived")
	}
	if !slices.Equal(cfg.Agent.OpenCodeCommand, []string{opencode}) || !slices.Equal(cfg.Workspace.GitCommand, []string{"/usr/bin/git"}) ||
		!slices.Equal(cfg.Hooks.Command, []string{"/bin/sh", "-s"}) || len(cfg.TaskTags) != 0 {
		t.Fatal("expected direct OpenCode, Git and shell commands and no task tags")
	}
	if got := cfg.Agent.modelForEffort(""); got != "" {
		t.Fatalf("model without effort configuration = %q, want OpenCode's default", got)
	}
	if cfg.validSetupName("JAI_CONFIG_DIR") {
		t.Fatal("tag setup could redirect task homes away from workspace cleanup")
	}

	configs, err = LoadConfigs(strings.NewReader("agent: {effort_levels: {default: {model: provider/standard, reasoning_level: low}}}"))
	if err != nil {
		t.Fatal(err)
	}
	cfg = configs[0]
	for _, effort := range []string{"", "easy", "default", "hard"} {
		if got := cfg.Agent.modelForEffort(effort); got != "provider/standard#low" {
			t.Errorf("model for effort %q = %q, want provider/standard#low", effort, got)
		}
	}

	configs, err = LoadConfigs(strings.NewReader(`
network: {host: localhost, port: 9876}
max_concurrent: 3
max_queued: 12
github: {allowed_usernames: [Alice]}
control_bot: project-assistant
agent:
  opencode_command: [/bin/false, "one argument", --, opencode]
  effort_levels:
    default:
      model: provider/standard
      reasoning_level: low
    easy:
      model: provider/small
    hard:
      model: provider/large
      reasoning_level: high
workspace: {git_command: [/usr/bin/env, git]}
environment: {publishable_names: [CI_DATABASE_MODE, NODE_VERSION]}
hooks: {command: [/bin/bash, -s]}
task_tags:
  postgres: {repositories: [Owner/Backend], setup: [/bin/true], cleanup: [/bin/false]}
  cache-v2: {setup: [/bin/true, "one argument"]}
`))
	if err != nil {
		t.Fatal(err)
	}
	cfg = configs[0]
	if cfg.Address() != "127.0.0.1:9876" || cfg.MaxConcurrent != 3 {
		t.Fatalf("unexpected address or concurrency: %s, %d", cfg.Address(), cfg.MaxConcurrent)
	}
	if cfg.MaxQueued != 12 {
		t.Fatalf("configured queue capacity = %d, want 12", cfg.MaxQueued)
	}
	if cfg.authorize("alice") != nil || !errors.Is(cfg.authorize("bob"), errNotAllowed) {
		t.Fatal("GitHub allowlist was not enforced")
	}
	if cfg.ControlBot != "project-assistant" {
		t.Fatalf("configured control bot: %q", cfg.ControlBot)
	}
	if cfg.Agent.modelForEffort("") != "provider/standard#low" || cfg.Agent.modelForEffort("easy") != "provider/small" ||
		cfg.Agent.modelForEffort("hard") != "provider/large#high" {
		t.Fatal("expected only unconfigured levels to use the default model and reasoning level")
	}
	if !slices.Equal(cfg.Agent.OpenCodeCommand, []string{"/bin/false", "one argument", "--", "opencode"}) ||
		!slices.Equal(cfg.Workspace.GitCommand, []string{"/usr/bin/env", "git"}) ||
		!slices.Equal(cfg.Hooks.Command, []string{"/bin/bash", "-s"}) {
		t.Fatal("configured command arguments were changed")
	}
	if !slices.Equal(cfg.TaskTags["postgres"].Cleanup, []string{"/bin/false"}) ||
		!slices.Equal(cfg.TaskTags["cache-v2"].Setup, []string{"/bin/true", "one argument"}) {
		t.Fatal("tag commands did not preserve their arguments")
	}

	for _, input := range []string{
		"allowed_usernames: [alice]",
		"github: {allowed_usernames: [user.name]}",
		"server: {port: 8765}",
		"network: {host: 0.0.0.0}",
		"network: {unix_socket: relative.sock}",
		"network: {unix_socket: /}",
		"network: {unix_socket_allow_others: true}",
		"network: {max_queued: 12}",
		"control_bot: '@abi'",
		"agent: {issue_prompt: '{{'}",
		"agent: {command: [opencode]}",
		"agent: {opencode_command: []}",
		"agent: {opencode_command: [tools/opencode]}",
		"agent: {opencode_command: [missing]}",
		"agent: {opencode_command: [jai, -C, opencode, -mstrict, opencode]}",
		"agent: {opencode_command: [jai, -mstrict, -j, shared, -C, opencode, /opt/abiline/bin/opencode]}",
		"workspace: {git_command: [jai, -mstrict, -j, abiline-git, /usr/bin/git]}",
		"hooks: {command: [jai, -mstrict, -j, abiline-hooks, /bin/sh, -s]}",
		`agent: {opencode_command: [opencode, "{task_id}"]}`,
		"agent: {default_model: provider/standard}",
		"agent: {default_reasoning_level: low}",
		"agent: {effort_levels: {default: {model: provider/standard}, medium: {model: provider/other}}}",
		"agent: {effort_levels: {default: {model: provider/standard}, high: {model: provider/large}}}",
		"agent: {effort_levels: {easy: {model: provider/small}}}",
		"agent: {effort_levels: {default: {model: ''}}}",
		"agent: {effort_levels: {default: {reasoning_level: high}}}",
		"agent: {effort_levels: {default: {model: provider/small#low}}}",
		"agent: {effort_levels: {default: {model: provider/large, reasoning_level: 'high#low'}}}",
		"agent: {effort_levels: {default: {model: provider/large, reasoning_level: 'very high'}}}",
		`agent: {opencode_command: [opencode, "arg\0"]}`,
		"workspace: {git_command: []}",
		"workspace: {cleanup_command: []}",
		"workspace: {cleanup_command: [missing]}",
		`workspace: {cleanup_command: [/bin/true, "{task_id}"]}`,
		"hooks: {command: [missing]}",
		"cleanup: {command: [/bin/sh, -s]}",
		"task_tags: {bad/name: {setup: [/bin/true]}}",
		"task_tags: {postgres: {}}",
		"task_tags: {postgres: {setup: [missing]}}",
		"task_tags: {postgres: {setup: [/bin/true], cleanup: []}}",
		"task_tags: {postgres: {setup: [/bin/true], cleanup: [missing]}}",
		"task_tags: {postgres: {setup: [/bin/true], repositories: ['owner/*']}}",
		"task_tags: {postgres: {setup: [/bin/true], repositories: []}}",
		"environment: {reserved_prefixes: ['']}",
		"environment: {publishable_names: ['CI_*']}",
		"environment: {publishable_names: [GITHUB_PAT]}",
		"environment: {reserved_prefixes: [BOX_], publishable_names: [BOX_CONFIG]}",
		"environment: {publishable_names: [SERVICE_URL]}\nagent: {passthrough_environment: [SERVICE_URL]}",
		"environment: {reserved_prefixes: [BOX_]}\nagent: {passthrough_environment: [BOX_CONFIG]}",
		"agent: {passthrough_environment: [ABI_AGENT_API_KEY]}",
		"agent: {passthrough_environment: [JAI_CONFIG_DIR]}",
		"max_concurrent: 0",
		"max_queued: 0",
		"max_queued: -1",
		"unknown_field: true",
		"---\n{}\n---\n{}",
	} {
		if _, err := LoadConfigs(strings.NewReader(input)); err == nil {
			t.Errorf("accepted invalid config %q", input)
		}
	}

	t.Setenv("STATE_DIRECTORY", "")
	if _, err := LoadConfigs(nil); err == nil {
		t.Fatal("accepted missing persistent root")
	}
	publicRoot := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(publicRoot, 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("STATE_DIRECTORY", publicRoot)
	if _, err := LoadConfigs(nil); !errors.Is(err, errUnsafeRoot) {
		t.Fatalf("expected unsafe root error, got %v", err)
	}
	t.Setenv("STATE_DIRECTORY", filepath.Join(t.TempDir(), "state"))
	t.Setenv("TASK_ENCRYPTION_KEY", "dummy-invalid-encryption-key")
	if _, err := LoadConfigs(nil); err == nil || strings.Contains(err.Error(), "dummy-invalid-encryption-key") {
		t.Fatal("expected a redacted key validation error")
	}
}

func TestConfigYAMLDiagnostics(t *testing.T) {
	for input, want := range map[string]string{
		"network:\n  port: 80: 90":          "line 2: mapping values are not allowed",
		"agent:\n  command: [opencode]":     "line 2: field command not found",
		"network:\n  port: 80\n  port: 81":  `line 3: mapping key "port" already defined at line 2`,
		"network:\n  port: secret":          "line 2: cannot unmarshal !!str into int",
		"network:\n  port: !!int secret":    "cannot decode !!str as a !!int",
		"---\n{}\n---\n{}":                  "line 3: unexpected second YAML document",
		"{}\n---\nnetwork:\n  port: 80: 90": "line 4: mapping values are not allowed",
	} {
		_, err := LoadConfigs(strings.NewReader(input))
		if !errors.Is(err, errInvalidYAML) || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "secret") {
			t.Errorf("config %q: expected %q without scalar values, got %v", input, want, err)
		}
	}
}

func TestSeparateWorktrees(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "controller")
	worktrees := filepath.Join(dir, "worktrees")
	cfg := Config{
		RootDirectory: state,
		Workspace: WorkspaceConfig{
			WorktreesDirectory: worktrees,
		},
	}
	if err := cfg.prepareState(); !errors.Is(err, errWorktrees) {
		t.Fatalf("accepted missing workspace parent: %v", err)
	}
	if err := os.Mkdir(worktrees, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(worktrees, 0711); err != nil {
		t.Fatal(err)
	}
	if err := cfg.prepareState(); err != nil {
		t.Fatal(err)
	}
	if cfg.WorktreesPath != worktrees || cfg.DatabasePath != filepath.Join(state, "abiline.sqlite") ||
		cfg.RepositoriesPath != filepath.Join(state, "repositories") {
		t.Fatal("only task worktrees should be outside private state")
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(worktrees, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(cfg.RepositoriesPath, 0700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{state, cfg.RepositoriesPath, link, ".", "/"} {
		cfg.Workspace.WorktreesDirectory = path
		if err := cfg.prepareState(); !errors.Is(err, errWorktrees) {
			t.Errorf("accepted unsafe workspace parent %s: %v", path, err)
		}
	}
	cfg.Workspace.WorktreesDirectory = worktrees
	if err := os.Chmod(worktrees, 0755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.prepareState(); !errors.Is(err, errWorktrees) {
		t.Fatalf("accepted listable workspace parent: %v", err)
	}
}
