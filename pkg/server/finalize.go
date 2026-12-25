package server

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
	"gitlab.com/intmaker/abiline/pkg/runner"
)

const (
	lifecycleOpen       = "open"
	lifecycleFinalizing = "finalizing"
	lifecycleFinalized  = "finalized"
	issueClosed         = "issue_closed"
	pullClosed          = "pr_closed"
	expired             = "expired"
	legacyWorkspace     = "legacy_workspace"
)

func (s *Service) finalizeTask(w http.ResponseWriter, r *http.Request) {
	var request common.FinalizeRequest
	if err := decodeRequest(w, r, &request); err != nil {
		s.respondError(w, r, err)
		return
	}
	s.finalize(w, r, request)
}

func (s *Service) finalize(w http.ResponseWriter, r *http.Request, request common.FinalizeRequest) {
	ctx := r.Context()
	t := request.Target
	if err := s.validateRequestTarget(ctx, &t); err != nil {
		s.respondError(w, r, err)
		return
	}
	if t.Type == targetIssue && request.Reason != issueClosed || t.Type == targetPull && request.Reason != pullClosed {
		s.respondError(w, r, reject(errInvalidRequest, "closure reason does not match the target type"))
		return
	}
	task, err := s.admittedTask(ctx, t)
	if errors.Is(err, sql.ErrNoRows) {
		s.logger.InfoContext(ctx, "no task to finalize", common.LogStatus, http.StatusNoContent)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err != nil {
		s.respondError(w, r, err)
		return
	}
	s.setStoredTaskLogAttrs(ctx, task)
	linked := task.OriginType != t.Type
	if linked && !task.KeepOpen {
		s.logger.InfoContext(ctx, "ignoring linked pull request closure", common.LogStatus, http.StatusNoContent)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	s.logger.DebugContext(ctx, "checking task for finalization", "reason", request.Reason, "lifecycle", task.Lifecycle)
	verify := task.Lifecycle == lifecycleOpen
	if !linked && task.Lifecycle == lifecycleFinalizing {
		verify, err = s.store.TaskHasQueuedExecution(ctx, task.ID)
		if err != nil {
			s.respondError(w, r, err)
			return
		}
	}
	if verify {
		if err := s.verifyClosed(ctx, t); err != nil {
			s.respondError(w, r, err)
			return
		}
		if linked {
			err = s.store.Transaction(ctx, func(q *db.Queries) error {
				return requestLinkedPullCleanup(ctx, q, task)
			})
			s.notify()
		} else {
			err = s.requestFinalization(ctx, task.ID, request.Reason, sql.NullInt64{})
		}
		if err != nil {
			s.respondError(w, r, err)
			return
		}
	}
	s.logger.InfoContext(ctx, "task finalization accepted", common.LogStatus, http.StatusAccepted)
	w.WriteHeader(http.StatusAccepted)
}

func requestLinkedPullCleanup(ctx context.Context, q *db.Queries, task db.Task) error {
	if err := q.MarkLinkedPullClosed(ctx, db.MarkLinkedPullClosedParams{
		ID:               task.ID,
		SourceRepository: task.SourceRepository,
		PullNumber:       task.PullNumber,
	}); err != nil {
		return err
	}
	return q.FinalizeClosedPullIfIdle(ctx, task.ID)
}

func (s *Service) admittedTask(ctx context.Context, target common.Target) (db.Task, error) {
	lock := s.admissionLock(target)
	lock.Lock()
	defer lock.Unlock()
	return taskForTarget(ctx, s.store.Queries, target)
}

func (s *Service) verifyClosed(ctx context.Context, t common.Target) error {
	if t.Type == targetIssue {
		return s.verifyIssueState(ctx, t.Repository, t.Number, "closed")
	}
	pull, err := s.getPull(ctx, t.Repository, t.Number)
	if err != nil {
		return err
	}
	s.logger.DebugContext(ctx, "checking pull request state", "expected_state", "closed", "actual_state", pull.state)
	if pull.state != "closed" {
		return reject(errConflict, "pull request must be closed to finalize the task")
	}
	return nil
}

func (s *Service) requestFinalization(ctx context.Context, id, reason string, before sql.NullInt64) error {
	s.logger.DebugContext(ctx, "requesting task finalization", "reason", reason)
	err := s.store.Transaction(ctx, func(q *db.Queries) error {
		_, err := markFinalizing(ctx, q, id, reason, before)
		return err
	})
	if err == nil {
		s.notify()
	}
	return err
}

func markFinalizing(ctx context.Context, q *db.Queries, id, reason string, before sql.NullInt64) (bool, error) {
	rows, err := q.RequestFinalization(ctx, db.RequestFinalizationParams{
		ID:            id,
		Reason:        sql.NullString{String: reason, Valid: true},
		ExpiredBefore: before,
	})
	if err != nil || rows == 0 {
		return false, err
	}
	if err := q.CancelQueuedExecutions(ctx, id); err != nil {
		return false, err
	}
	return true, q.FinalizeIdleTask(ctx, id)
}

func (s *Service) expiry() sql.NullInt64 {
	return sql.NullInt64{
		Int64: time.Now().Unix() + s.cfg.Environment.TTLSeconds,
		Valid: true,
	}
}

func pastExpiry(task db.Task) bool {
	return task.Lifecycle == lifecycleOpen && task.ExpiresAt.Valid && task.ExpiresAt.Int64 <= time.Now().Unix()
}

// Older controllers could leave a partial checkout before recording a session.
func (s *Service) hasLegacyWorkspace(task db.Task) (bool, error) {
	if task.SessionID != "" {
		return true, nil
	}
	for _, root := range []string{s.cfg.WorktreesPath, s.cfg.RepositoriesPath} {
		if root == "" {
			continue
		}
		_, err := os.Lstat(filepath.Join(root, task.ID))
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	return false, nil
}

func (s *Service) expireTasks(ctx context.Context, now int64) error {
	deadline := sql.NullInt64{
		Int64: now,
		Valid: true,
	}
	tasks, err := s.store.ListExpiredTasks(ctx, deadline)
	if err != nil {
		return err
	}
	return runBatch(ctx, now, tasks, func(ctx context.Context, task db.ListExpiredTasksRow, _ int64) error {
		s.setTaskLogAttrs(ctx, task.ID, task.OriginRepository, task.OriginType, task.OriginNumber, task.SourceRepository, task.PullNumber)
		lock, err := s.cfg.lockTask(task.ID, syscall.LOCK_SH)
		if errors.Is(err, errSessionBusy) {
			return s.store.RenewExpiry(ctx, db.RenewExpiryParams{
				ID:        task.ID,
				ExpiresAt: s.expiry(),
			})
		}
		if err != nil {
			return err
		}
		defer lock.Close()
		if err := s.requestFinalization(ctx, task.ID, expired, deadline); err != nil {
			return err
		}
		s.logger.InfoContext(ctx, "idle task finalization requested")
		return nil
	})
}

type maintenanceJob struct {
	name    string
	run     func(context.Context, int64) error
	timeout time.Duration
	wake    chan struct{}
}

func newMaintenanceJob(name string, run func(context.Context, int64) error, timeout time.Duration) maintenanceJob {
	return maintenanceJob{
		name:    name,
		run:     run,
		timeout: timeout,
		wake:    make(chan struct{}, 1),
	}
}

func (s *Service) Maintain(ctx context.Context) {
	var workers sync.WaitGroup
	for _, job := range s.maintenance {
		workers.Go(func() { s.maintain(ctx, job) })
	}
	workers.Wait()
}

func (s *Service) maintain(ctx context.Context, job maintenanceJob) {
	ctx = common.WithLogScope(ctx)
	common.LogAttrs(ctx).Operation = job.name
	s.logger.DebugContext(ctx, "starting maintenance worker")
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		attempt, cancel := ctx, func() {}
		if job.timeout > 0 {
			attempt, cancel = context.WithTimeout(ctx, job.timeout)
		}
		err := job.run(attempt, time.Now().Unix())
		cancel()
		if err != nil && ctx.Err() == nil {
			s.logError(batchLogContext(ctx, err), "maintenance operation failed", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-job.wake:
		}
	}
}

type batchItemError struct {
	ctx context.Context
	err error
}

func (e *batchItemError) Error() string { return e.err.Error() }

func (e *batchItemError) Unwrap() error { return e.err }

func batchLogContext(ctx context.Context, err error) context.Context {
	if itemErr, ok := errors.AsType[*batchItemError](err); ok {
		return itemErr.ctx
	}
	return ctx
}

func runBatch[T any](ctx context.Context, now int64, pending []T, run func(context.Context, T, int64) error) error {
	for _, item := range pending {
		if err := ctx.Err(); err != nil {
			return err
		}
		itemCtx := common.WithLogScope(ctx)
		if err := run(itemCtx, item, now); err != nil {
			return &batchItemError{
				ctx: itemCtx,
				err: err,
			}
		}
	}
	return nil
}

func (s *Service) cleanFinalizedTasks(ctx context.Context, now int64) error {
	pending, err := s.store.ListPendingCleanup(ctx, now)
	if err != nil {
		return err
	}
	return runBatch(ctx, now, pending, s.cleanupAttempt)
}

func (s *Service) cleanupAttempt(ctx context.Context, task db.ListPendingCleanupRow, now int64) error {
	s.setTaskLogAttrs(ctx, task.ID, task.OriginRepository, task.OriginType, task.OriginNumber, task.SourceRepository, task.PullNumber)
	lock, err := s.cfg.lockTask(task.ID, syscall.LOCK_SH)
	if errors.Is(err, errSessionBusy) {
		return nil
	}
	if err != nil {
		return err
	}
	defer lock.Close()
	rows, err := s.store.BeginCleanup(ctx, db.BeginCleanupParams{
		ID:           task.ID,
		CleanupAfter: now + retrySeconds(task.CleanupAttempts),
		CleanupBootID: sql.NullString{
			String: s.bootID,
			Valid:  true,
		},
		CleanupSystemdInvocation: s.systemdInvocation,
	})
	if err != nil || rows == 0 {
		return err
	}
	s.logger.DebugContext(ctx, "starting task cleanup", "attempt", task.CleanupAttempts+1, "tag", task.Tag)
	err = s.cleanup(ctx, task)
	record, cancel := recordContext(ctx)
	defer cancel()
	if errors.Is(err, runner.ErrProcessActive) {
		s.logError(ctx, "cleanup requires operator reconciliation", err)
		return err
	}
	if err != nil {
		if ctx.Err() == nil {
			s.logError(ctx, "will retry task cleanup", err, "attempt", task.CleanupAttempts+1)
		}
		return s.store.RetryCleanup(record, task.ID)
	}

	err = s.store.Transaction(record, func(q *db.Queries) error {
		if err := q.CompleteCleanup(record, task.ID); err != nil {
			return err
		}
		_, err := resumeAfterCleanup(record, q, db.ResumeQueuedTaskParams{
			ID:        task.ID,
			ExpiresAt: s.expiry(),
		})
		return err
	})
	if err != nil {
		if ctx.Err() == nil {
			s.logError(ctx, "will retry task cleanup", err, "attempt", task.CleanupAttempts+1)
		}
		if retryErr := s.store.RetryCleanup(context.WithoutCancel(ctx), task.ID); retryErr != nil {
			return errors.Join(err, retryErr)
		}
		return err
	}
	s.logger.InfoContext(ctx, "task cleanup completed")
	s.notifyWorker()
	return nil
}

func (s *Service) cleanup(ctx context.Context, task db.ListPendingCleanupRow) error {
	if !common.ValidateTaskID(task.ID) {
		return runner.ErrWorkspaceIdentity
	}
	if task.FinalizationReason.String != legacyWorkspace {
		if err := s.cleanupCommands(ctx, task); err != nil {
			return err
		}
	}
	for _, root := range []string{s.cfg.WorktreesPath, s.cfg.RepositoriesPath} {
		if root == "" {
			continue
		}
		if err := removeTaskDirectory(root, task.ID); err != nil {
			return err
		}
	}
	return nil
}

func removeTaskDirectory(parent, id string) error {
	path := filepath.Join(parent, id)
	if err := os.RemoveAll(path); !errors.Is(err, os.ErrPermission) {
		return err
	}
	// Build caches may contain read-only directories. WalkDir skips symlinks.
	root, err := os.OpenRoot(parent)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := fs.WalkDir(root.FS(), id, func(name string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.IsDir() {
			return err
		}
		return root.Chmod(name, 0700)
	}); err != nil {
		return err
	}
	return root.RemoveAll(id)
}

func (s *Service) cleanupCommands(ctx context.Context, task db.ListPendingCleanupRow) error {
	var workspaceErr error
	if task.WorkspaceCleanup {
		workspaceErr = s.runCleanup(ctx, s.cfg.Workspace.CleanupCommand, task.ID, nil)
		if errors.Is(workspaceErr, runner.ErrProcessActive) {
			return workspaceErr
		}
	}
	setupNotStarted := task.TagSetup && task.AfterCreateState == "pending"
	if !task.TagCleanup || setupNotStarted {
		return workspaceErr
	}
	return errors.Join(workspaceErr, s.cleanupTag(ctx, task))
}

func (s *Service) cleanupTag(ctx context.Context, task db.ListPendingCleanupRow) error {
	tag, err := s.cfg.taskTag(task.Tag, task.SourceRepository)
	if err != nil {
		return err
	}
	if len(tag.Cleanup) == 0 {
		return errTagUnavailable
	}
	environment, err := s.loadTaskEnvironment(task.ID, task.SetupEnvironment)
	if err != nil {
		return err
	}
	return s.runCleanup(ctx, tag.Cleanup, task.ID, environment)
}

func (s *Service) runCleanup(ctx context.Context, command []string, taskID string, environment map[string]string) error {
	if len(command) == 0 {
		return errCleanupCommand
	}
	cleanup, cancel := context.WithTimeout(ctx, time.Duration(s.cfg.Hooks.TimeoutSeconds)*time.Second)
	defer cancel()
	return runner.Cleanup(cleanup, command, taskID, environment)
}

func (s *Service) loadTaskEnvironment(taskID string, encrypted []byte) (map[string]string, error) {
	if encrypted == nil {
		return nil, nil
	}
	text, err := s.cipher.Open("tasks", taskID, "environment", encrypted)
	if err != nil {
		return nil, err
	}
	environment, err := runner.DecodeEnvironment(text)
	if err != nil {
		return nil, err
	}
	if err := s.cfg.validateSetupEnvironment(environment); err != nil {
		return nil, err
	}
	return environment, nil
}

func (s *Service) notify() {
	for _, job := range s.maintenance {
		select {
		case job.wake <- struct{}{}:
		default:
		}
	}
}
