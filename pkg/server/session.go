package server

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
	"gitlab.com/intmaker/abiline/pkg/runner"
)

var (
	errSessionNotFound = errors.New("task not found")
	errSessionClosed   = errors.New("task is expired or no longer open")
	errSessionBusy     = reject(errConflict, "task is busy; wait for manual sessions, queued and active work to finish")
	errSessionMissing  = errors.New("task has no OpenCode session")
)

func localConfig(input io.Reader) (*Config, error) {
	cfg, err := decodeConfig(input)
	if err != nil {
		return nil, err
	}
	if cfg.RootDirectory == "" && os.Getenv("STATE_DIRECTORY") == "" {
		cfg.RootDirectory = "/var/lib/abiline"
	}
	return cfg, nil
}

// LocalStateDirectory locates the private controller socket without loading credentials.
func LocalStateDirectory(input io.Reader) (string, error) {
	cfg, err := localConfig(input)
	if err != nil {
		return "", err
	}
	if err := cfg.prepareRoot(); err != nil {
		return "", err
	}
	if err := cfg.resolveRoot(); err != nil {
		return "", err
	}
	return cfg.RootDirectory, nil
}

// Keep a stable inode outside the checkout across cleanup and controller restarts.
func (cfg *Config) lockTask(taskID string, mode int) (*os.File, error) {
	if !common.ValidateTaskID(taskID) {
		return nil, errInvalidRequest
	}
	dir := filepath.Join(cfg.RootDirectory, "locks")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(filepath.Join(dir, taskID), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), mode|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			err = errSessionBusy
		}
		return nil, errors.Join(err, file.Close())
	}
	return file, nil
}

// RunSession holds the task lock from before the idle check until OpenCode exits.
func RunSession(ctx context.Context, input io.Reader, taskID string, stdin io.Reader, stdout io.Writer) error {
	cfg, err := localConfig(input)
	if err != nil {
		return err
	}
	if err := cfg.prepareShared(); err != nil {
		return err
	}
	if err := cfg.resolveRoot(); err != nil {
		return err
	}
	lock, err := cfg.lockTask(taskID, syscall.LOCK_EX)
	if err != nil {
		return err
	}
	defer lock.Close()
	for _, provider := range cfg.providers() {
		if err := provider.resolveState(); err != nil {
			return err
		}
		sessionID, err := idleSessionID(db.RetrieveTaskSession(ctx, provider.DatabasePath, taskID))
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		space := runner.Workspace{
			TaskID: taskID,
			Path:   filepath.Join(provider.WorktreesPath, taskID),
		}
		cmd, err := space.OpenCodeSession(ctx, provider.Agent.OpenCodeCommand, sessionID)
		if err != nil {
			return err
		}
		cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, os.Stderr
		return runner.RunWithWatchdog(cmd)
	}
	return errSessionNotFound
}

func idleSessionID(task db.GetTaskSessionRow, err error) (string, error) {
	if err != nil {
		return "", err
	}
	if task.Lifecycle != lifecycleOpen || task.ExpiresAt.Valid && task.ExpiresAt.Int64 <= time.Now().Unix() {
		return "", errSessionClosed
	}
	if task.Busy {
		return "", errSessionBusy
	}
	if task.SessionID == "" {
		return "", errSessionMissing
	}
	return task.SessionID, nil
}
