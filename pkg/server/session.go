package server

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"gitlab.com/intmaker/abiline/pkg/db"
	"gitlab.com/intmaker/abiline/pkg/runner"
)

var (
	errSessionNotFound = errors.New("task not found")
	errSessionClosed   = errors.New("task is expired or no longer open")
	errSessionBusy     = errors.New("task is busy; wait for queued and active work to finish")
	errSessionMissing  = errors.New("task has no OpenCode session")
)

// SessionCommand looks up an idle task without loading controller credentials.
func SessionCommand(ctx context.Context, input io.Reader, taskID string) (*exec.Cmd, error) {
	cfg, err := decodeConfig(input)
	if err != nil {
		return nil, err
	}
	if cfg.RootDirectory == "" && os.Getenv("STATE_DIRECTORY") == "" {
		cfg.RootDirectory = "/var/lib/abiline"
	}
	if err := cfg.prepareShared(); err != nil {
		return nil, err
	}
	for _, provider := range cfg.providers() {
		if err := provider.resolveState(); err != nil {
			return nil, err
		}
		task, err := db.RetrieveTaskSession(ctx, provider.DatabasePath, taskID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if task.Lifecycle != lifecycleOpen || task.ExpiresAt.Valid && task.ExpiresAt.Int64 <= time.Now().Unix() {
			return nil, errSessionClosed
		}
		if task.Busy {
			return nil, errSessionBusy
		}
		if task.SessionID == "" {
			return nil, errSessionMissing
		}
		space := runner.Workspace{
			TaskID: taskID,
			Path:   filepath.Join(provider.WorktreesPath, taskID),
		}
		return space.OpenCodeSession(ctx, provider.Agent.OpenCodeCommand, task.SessionID)
	}
	return nil, errSessionNotFound
}
