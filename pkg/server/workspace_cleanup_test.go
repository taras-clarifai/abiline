//go:build integration

package server

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gitlab.com/intmaker/abiline/pkg/db"
)

func expireForCleanup(t *testing.T, s *Service) int64 {
	t.Helper()
	now := time.Now().Unix() + s.cfg.Environment.TTLSeconds + 1
	if err := s.expireTasks(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	return now
}

func cleanTasks(t *testing.T, s *Service) {
	t.Helper()
	if err := s.cleanFinalizedTasks(t.Context(), time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationResumeExpiredWorkspace(t *testing.T) {
	s := workerFixture(t)
	setAgentScript(t, s, ":")
	first := executeIssueFixture(t, s)
	ctx := t.Context()
	task, err := s.store.GetTaskByID(ctx, first.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	space := s.workspace(task)
	expireForCleanup(t, s)
	cleanTasks(t, s)
	for _, path := range []string{space.Path, space.Repository} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be removed: %v", path, err)
		}
	}
	fixtureGit(t, space.Remote, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-m", "New base")
	reopenFixture(t, s)
	queueFollowup(t, s, task.ID, "103")
	setAgentScript(t, s, `test "$(git log -1 --format=%s)" = "New base"`)
	executeNext(t, s, "succeeded")
	resumed, err := s.store.GetTaskByID(ctx, task.ID)
	if err != nil || resumed.SessionID == "" || resumed.SessionID == task.SessionID || resumed.Branch != task.Branch {
		t.Fatalf("resumed session %s branch %s (%v)", resumed.SessionID, resumed.Branch, err)
	}
}

func TestIntegrationCleanupReadOnlyWorkspace(t *testing.T) {
	s := workerFixture(t)
	setAgentScript(t, s, ":")
	first := executeIssueFixture(t, s)
	cache := filepath.Join(s.cfg.WorktreesPath, first.TaskID, "cache")
	outside := t.TempDir()
	if err := os.Mkdir(cache, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cache, "artifact"), nil, 0400); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(cache, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(outside, 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(cache, 0555); err != nil {
		t.Fatal(err)
	}
	expireForCleanup(t, s)
	queueFollowup(t, s, first.TaskID, "103")
	cleanTasks(t, s)
	if info, err := os.Stat(outside); err != nil || info.Mode().Perm() != 0750 {
		t.Fatalf("cleanup followed workspace symlink: %v, %v", info, err)
	}
	executeNext(t, s, "succeeded")
}

func TestIntegrationWorkDuringCleanupRetry(t *testing.T) {
	s := workerFixture(t)
	s.cfg.Workspace.CleanupCommand = []string{"/bin/false"}
	setAgentScript(t, s, ":")
	first := executeIssueFixture(t, s)
	ctx := t.Context()
	if err := s.store.RenewExpiry(ctx, db.RenewExpiryParams{
		ID: first.TaskID,
		ExpiresAt: sql.NullInt64{
			Int64: time.Now().Unix() - 1,
			Valid: true,
		},
	}); err != nil {
		t.Fatal(err)
	}
	queueFollowup(t, s, first.TaskID, "103")
	cleanTasks(t, s)
	queueFollowup(t, s, first.TaskID, "104")
	reopenFixture(t, s)
	if _, err := s.claim(ctx); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("claim during cleanup retry: %v", err)
	}
	s.cfg.Workspace.CleanupCommand = []string{"/bin/true"}
	if err := s.cleanFinalizedTasks(ctx, time.Now().Unix()+600); err != nil {
		t.Fatal(err)
	}
	for _, event := range []string{"103", "104"} {
		if got := executeNext(t, s, "succeeded"); got.EventID != event {
			t.Fatalf("expected event %s, got %s", event, got.EventID)
		}
	}
	expireForCleanup(t, s)
	cleanTasks(t, s)
	task, err := s.store.GetTaskByID(ctx, first.TaskID)
	if err != nil || task.Lifecycle != "finalized" || task.SessionID != "" || task.CleanupAttempts != 1 {
		t.Fatalf("second cleanup: %s, session %s, attempts %d (%v)", task.Lifecycle, task.SessionID, task.CleanupAttempts, err)
	}
}

func TestIntegrationResumeLegacyWorkspace(t *testing.T) {
	s := workerFixture(t)
	ctx := t.Context()
	id := queueIssueExecution(t, s)
	expireForCleanup(t, s)
	// Older finalized tasks kept their session and checkout even after launcher cleanup.
	if err := s.store.RecordWorkspace(ctx, db.RecordWorkspaceParams{
		ID:        id,
		Branch:    "agent/" + id,
		SessionID: "ses_old",
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(s.cfg.WorktreesPath, id), 0700); err != nil {
		t.Fatal(err)
	}
	queueFollowup(t, s, id, "103")
	cleanTasks(t, s)
	setAgentScript(t, s, `test "$4" != ses_old`)
	executeNext(t, s, "succeeded")
}

func TestIntegrationResumeLegacyPartialCheckout(t *testing.T) {
	s := workerFixture(t)
	id := queueIssueExecution(t, s)
	expireForCleanup(t, s)
	// Older controllers could finalize after installing just the private repository.
	if err := os.MkdirAll(filepath.Join(s.cfg.RepositoriesPath, id), 0700); err != nil {
		t.Fatal(err)
	}
	queueFollowup(t, s, id, "103")
	cleanTasks(t, s)
	setAgentScript(t, s, ":")
	executeNext(t, s, "succeeded")
}

func TestIntegrationCleanupUnrecordedCheckout(t *testing.T) {
	s := workerFixture(t)
	id := queueIssueExecution(t, s)
	ctx := t.Context()
	claim, err := s.claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The controller can stop between installing the checkout and recording the session.
	path := filepath.Join(s.cfg.WorktreesPath, id)
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := s.finish(ctx, claim.ID, id, "failed", "", "Interrupted", false); err != nil {
		t.Fatal(err)
	}
	expireForCleanup(t, s)
	cleanTasks(t, s)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("unrecorded checkout not removed: %v", err)
	}
}

func TestIntegrationTaskLaunchersAndCleanup(t *testing.T) {
	s := workerFixture(t)
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("ABI_AGENT_API_KEY", "controller-secret")
	s.cfg.Hooks.TimeoutSeconds = 3
	s.cfg.Hooks.BeforeRun = filepath.Join(dir, "hook")
	if err := os.WriteFile(s.cfg.Hooks.BeforeRun, []byte(`echo "$1" >> "$HOME/hooks"`), 0600); err != nil {
		t.Fatal(err)
	}
	s.cfg.Hooks.Command = []string{"/bin/sh", "-s", "--", "{task_id}"}
	s.cfg.Workspace.GitCommand = []string{"/bin/sh", "-euc", `
		test "$1" = "${PWD##*/}"
		shift
		exec /usr/bin/git "$@"`, "git", "{task_id}"}
	s.cfg.Agent.OpenCodeCommand = []string{"/bin/sh", "-euc", `
		test "$1" = "${PWD##*/}"
		if [ -f "$HOME/$1" ]; then test "$(cat "$HOME/$1")" = "$5"; fi
		echo "$5" > "$HOME/$1"
		printf '{"type":"step_finish","sessionID":"%s"}\n' "$5"`, "agent", "{task_id}"}
	cleanup := []string{"/bin/sh", "-euc", `
		test "$PWD" = /
		test -z "${ABI_AGENT_API_KEY+x}${TASK_VALUE+x}"
		if [ ! -e "$HOME/retry" ]; then touch "$HOME/retry"; exit 1; fi
		rm "$HOME/$1"`, "cleanup"}
	s.cfg.Workspace.CleanupCommand = cleanup
	id := reserveTagged(t, s, "")
	runTaggedExecution(t, s, id, "100", "succeeded")
	reopenFixture(t, s)
	runTaggedExecution(t, s, id, "103", "succeeded")
	if got, err := os.ReadFile(filepath.Join(dir, "hooks")); err != nil || string(got) != id+"\n"+id+"\n" {
		t.Fatalf("hook task IDs: %q, %v", got, err)
	}
	ctx := t.Context()
	now := expireForCleanup(t, s)
	s.cfg.Workspace.CleanupCommand = nil
	store := reopenFixture(t, s)
	for i, want := range []string{"finalizing", "finalizing", "finalized"} {
		if err := s.cleanFinalizedTasks(ctx, now+int64(i)*600); err != nil {
			t.Fatal(err)
		}
		task, err := store.GetTaskByID(ctx, id)
		if err != nil || task.Lifecycle != want {
			t.Fatalf("cleanup attempt %d: lifecycle %s, want %s (%v)", i, task.Lifecycle, want, err)
		}
		_, err = os.Stat(filepath.Join(dir, id))
		if want == "finalizing" && err != nil {
			t.Fatalf("cleanup attempt %d lost the task home: %v", i, err)
		}
		if want == "finalized" && !os.IsNotExist(err) {
			t.Fatalf("expected task home to be removed: %v", err)
		}
		s.cfg.Workspace.CleanupCommand = cleanup
	}
}

func TestIntegrationCleanupAfterFailedPreparation(t *testing.T) {
	for _, test := range []struct {
		name      string
		workspace bool
		setup     bool
		want      string
	}{
		{"unstarted setup", false, true, ""},
		{"cleanup only", false, false, "tag\n"},
		{"workspace and unstarted setup", true, true, "workspace\n"},
		{"workspace and cleanup only", true, false, "workspace\ntag\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := workerFixture(t)
			dir := t.TempDir()
			t.Setenv("HOME", dir)
			s.remoteURL = func(string) string { return filepath.Join(dir, "missing") }
			if test.workspace {
				s.cfg.Workspace.CleanupCommand = []string{"/bin/sh", "-ec", `echo workspace >> "$HOME/cleaned"`}
			}
			tag := TaskTagConfig{
				Cleanup: []string{"/bin/sh", "-ec", `echo tag >> "$HOME/cleaned"`},
			}
			if test.setup {
				tag.Setup = []string{"/bin/false"}
			}
			s.cfg.TaskTags = map[string]TaskTagConfig{"db": tag}
			id := reserveTagged(t, s, "db")
			runTaggedExecution(t, s, id, "100", "failed")
			ctx := t.Context()
			store := reopenFixture(t, s)
			now := expireForCleanup(t, s)
			task, err := store.GetTaskByID(ctx, id)
			if err != nil || task.AfterCreateState != "pending" || task.Lifecycle != "finalizing" {
				t.Fatalf("failed checkout: lifecycle=%s setup=%s (%v)", task.Lifecycle, task.AfterCreateState, err)
			}
			if err := s.cleanFinalizedTasks(ctx, now); err != nil {
				t.Fatal(err)
			}
			task, err = store.GetTaskByID(ctx, id)
			if err != nil || task.Lifecycle != "finalized" {
				t.Fatalf("cleanup: lifecycle=%s (%v)", task.Lifecycle, err)
			}
			data, err := os.ReadFile(filepath.Join(dir, "cleaned"))
			if err != nil && !os.IsNotExist(err) || string(data) != test.want {
				t.Fatalf("cleanup: got %q, want %q (%v)", data, test.want, err)
			}
		})
	}
}

func TestIntegrationTagCleanupDespiteWorkspaceFailure(t *testing.T) {
	s := workerFixture(t)
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	s.cfg.Workspace.CleanupCommand = []string{"/bin/false"}
	s.cfg.TaskTags = map[string]TaskTagConfig{
		"db": {
			Setup:   environmentCommand(t, map[string]string{"DB_NAME": "fixture"}),
			Cleanup: []string{"/bin/sh", "-euc", `echo "$DB_NAME $1" > "$HOME/cleaned"`, "cleanup"},
		},
	}
	setAgentScript(t, s, ":")
	id := reserveTagged(t, s, "db")
	runTaggedExecution(t, s, id, "100", "succeeded")
	ctx := t.Context()
	now := expireForCleanup(t, s)
	if err := s.cleanFinalizedTasks(ctx, now); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "cleaned")); err != nil || string(got) != "fixture "+id+"\n" {
		t.Fatalf("tag cleanup after workspace failure: %q, %v", got, err)
	}
	store := reopenFixture(t, s)
	task, err := store.GetTaskByID(ctx, id)
	if err != nil || task.Lifecycle != "finalizing" || len(task.SetupEnvironment) == 0 {
		t.Fatalf("lost pending cleanup: %s (%v)", task.Lifecycle, err)
	}
	s.cfg.Workspace.CleanupCommand = []string{"/bin/true"}
	if err := s.cleanFinalizedTasks(ctx, now+600); err != nil {
		t.Fatal(err)
	}
	task, err = store.GetTaskByID(ctx, id)
	if err != nil || task.Lifecycle != "finalized" || task.SetupEnvironment != nil {
		t.Fatalf("cleanup retry: %s (%v)", task.Lifecycle, err)
	}
}
