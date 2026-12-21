//go:build integration

package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitlab.com/intmaker/abiline/pkg/db"
)

func TestIntegrationInteractiveSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	s, draft := publishedDraftFixture(t, controlComment("103", "@abi task-restart Use pagination"))
	if err := os.Chmod(s.cfg.RootDirectory, 0700); err != nil {
		t.Fatal(err)
	}
	id := draft.Load().ID
	file := filepath.Join(s.workspace(*draft.Load()).Path, "manual")
	launcher := filepath.Join(t.TempDir(), "interactive")
	const script = `#!/bin/sh
set -eu
if [ "$1" = api ]; then
    printf '{"data":{"id":"%s","location":{"directory":"%s"}}}\n' "${4##*/}" "$PWD"
    exit
fi
echo edit > manual
echo active
read line
`
	if err := os.WriteFile(launcher, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf("root_directory: %s\nagent: {opencode_command: [%s]}\n", s.cfg.RootDirectory, launcher)
	in, send, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	defer send.Close()
	out, stdout := io.Pipe()
	defer out.Close()
	done := make(chan error, 1)
	go func() {
		err := RunSession(ctx, strings.NewReader(config), id, in, stdout)
		stdout.CloseWithError(err)
		done <- err
	}()
	var ready string
	if _, err := fmt.Fscanln(out, &ready); err != nil || ready != "active" {
		t.Fatalf("session startup: %q, %v", ready, err)
	}
	reopenFixture(t, s)
	if err := s.store.RenewExpiry(ctx, db.RenewExpiryParams{
		ID: id,
		ExpiresAt: sql.NullInt64{
			Int64: time.Now().Unix() - 1,
			Valid: true,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	cleanTasks(t, s)
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("expiry removed an active session's work: %v", err)
	}
	if task, err := s.store.GetTaskByID(ctx, id); err != nil || task.Lifecycle != lifecycleOpen || pastExpiry(task) {
		t.Fatalf("active session expired: %q %v", task.Lifecycle, err)
	}
	if err := RunSession(ctx, strings.NewReader(config), id, nil, io.Discard); !errors.Is(err, errSessionBusy) {
		t.Fatalf("second session: %v", err)
	}
	if _, err := s.queueManualPublish(ctx, id); !errors.Is(err, errSessionBusy) {
		t.Fatalf("publish during session: %v", err)
	}
	body := fmt.Sprintf(`{"task_id":%q,"target":{"repository":"owner/tracker","type":"issue","number":42},
		"event":{"type":"issue_comment","id":"104"},"message":"Follow up"}`, id)
	for endpoint, request := range map[string]string{"/tasks": body, "/tasks/control": restartRequest} {
		if got := post(s.routes(), endpoint, "key", request); got.Code != http.StatusConflict || !strings.Contains(got.Body.String(), "busy") {
			t.Fatalf("%s during session: %d %s", endpoint, got.Code, got.Body)
		}
	}
	if err := s.requestFinalization(ctx, id, issueClosed, sql.NullInt64{}); err != nil {
		t.Fatal(err)
	}
	cleanTasks(t, s)
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("closure removed an active session's work: %v", err)
	}
	if _, err := fmt.Fprintln(send, "exit"); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	cleanTasks(t, s)
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("cleanup did not resume after session exit: %v", err)
	}
}
