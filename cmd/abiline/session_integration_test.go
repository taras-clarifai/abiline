//go:build integration

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gitlab.com/intmaker/abiline/pkg/db"
	"gitlab.com/intmaker/abiline/pkg/server"
)

func TestIntegrationSession(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	worktrees := filepath.Join(root, "task checkouts")
	id := "task_" + uuid.NewString()
	sid := "ses_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	checkout := filepath.Join(worktrees, id)
	if err := os.MkdirAll(checkout, 0700); err != nil {
		t.Fatal(err)
	}
	launcher := filepath.Join(root, "launcher")
	const script = `#!/bin/sh
set -eu
test -z "${ABI_AGENT_API_KEY+x}${GITHUB_PAT+x}${TASK_ENCRYPTION_KEY+x}${JAI_CONFIG_DIR+x}"
test "$ABILINE_RESUME_ONLY" = 1
if [ "$2" = api ]; then
    test -f session
    test "$*" = "$1 api --standalone get /api/session/$(cat session)"
    cat response
else
    printf '%s\n' "$PWD" "$TERM" "$*"
fi
`
	if err := os.WriteFile(launcher, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	settings := `github: {}
gitlab: {allowed_usernames: [alice], allowed_groups: [owner]}
agent: {opencode_command: [` + launcher + `, "{task_id}"]}
workspace:
  worktrees_directory: ` + worktrees + `
  cleanup_command: [/bin/true]
`
	config := filepath.Join(root, "abiline.yaml")
	if err := os.WriteFile(config, []byte(settings), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("STATE_DIRECTORY", filepath.Join(root, "state"))
	t.Setenv("ABI_AGENT_API_KEY", "dummy-api-key")
	t.Setenv("GITHUB_PAT", "dummy-github-pat")
	t.Setenv("GITLAB_TOKEN", "dummy-gitlab-token")
	t.Setenv("TASK_ENCRYPTION_KEY", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
	configs, err := server.LoadConfigs(strings.NewReader(settings))
	if err != nil {
		t.Fatal(err)
	}
	// Hold the same lock as the running server, with the task in its second database.
	gh, err := db.Open(ctx, configs[0].DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer gh.Close()
	gl, err := gh.OpenSibling(ctx, configs[1].DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer gl.Close()
	t.Setenv("TASK_ENCRYPTION_KEY", "")
	t.Setenv("JAI_CONFIG_DIR", "/wrong")
	t.Setenv("TERM", "xterm-256color")
	check := func(task, wantError string) {
		t.Helper()
		var output strings.Builder
		err := runLocal(ctx, "session", []string{"-config", config, task}, &output)
		if wantError != "" {
			if err == nil || !strings.Contains(err.Error(), wantError) || output.Len() != 0 {
				t.Fatalf("want %q without launching the TUI, got %q (%v)", wantError, &output, err)
			}
			return
		}
		want := checkout + "\nxterm-256color\n" + id + " --standalone --session " + sid + "\n"
		if err != nil || output.String() != want {
			t.Fatalf("session: got %q (%v), want %q", &output, err, want)
		}
	}
	check("../"+id, "usage")
	check(id, "task not found")
	if _, err := gl.ReserveTask(ctx, db.ReserveTaskParams{
		ID:           id,
		OriginType:   "issue",
		OriginNumber: 1,
	}); err != nil {
		t.Fatal(err)
	}
	check(id, "no OpenCode session")
	if err := gl.RecordWorkspace(ctx, db.RecordWorkspaceParams{
		ID:        id,
		SessionID: sid,
	}); err != nil {
		t.Fatal(err)
	}
	check(id, "verify OpenCode session")
	if err := os.WriteFile(filepath.Join(checkout, "session"), []byte(sid), 0600); err != nil {
		t.Fatal(err)
	}
	response := func(session, directory string) string {
		return `{"data":{"id":"` + session + `","location":{"directory":"` + directory + `"}}}`
	}
	for _, invalid := range []string{
		`{}`,
		response(sid, root),
		response("ses_wrong", checkout),
		response(sid, checkout) + strings.Repeat(" ", 1<<20),
	} {
		if err := os.WriteFile(filepath.Join(checkout, "response"), []byte(invalid), 0600); err != nil {
			t.Fatal(err)
		}
		check(id, "verify OpenCode session")
	}
	if err := os.WriteFile(filepath.Join(checkout, "response"), []byte(response(sid, checkout)), 0600); err != nil {
		t.Fatal(err)
	}
	check(id, "")
	if err := gl.EnqueueExecution(ctx, db.EnqueueExecutionParams{
		TaskID:  id,
		Receipt: []byte("receipt"),
		Message: []byte("prompt"),
		Context: []byte("context"),
	}); err != nil {
		t.Fatal(err)
	}
	check(id, "busy")
	if _, err := gl.ClaimExecution(ctx, db.ClaimExecutionParams{
		MaxConcurrent: 1,
	}); err != nil {
		t.Fatal(err)
	}
	check(id, "busy")
	if _, err := gl.RequestFinalization(ctx, db.RequestFinalizationParams{
		ID: id,
	}); err != nil {
		t.Fatal(err)
	}
	check(id, "no longer open")
}
