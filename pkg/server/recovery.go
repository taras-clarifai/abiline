package server

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
)

func currentSystemdInvocation() string {
	pid := strconv.Itoa(os.Getpid())
	id := os.Getenv("INVOCATION_ID")
	if os.Getenv("SYSTEMD_EXEC_PID") != pid || len(id) != 32 {
		return ""
	}
	if _, err := hex.DecodeString(id); err != nil {
		return ""
	}
	membership, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return ""
	}
	return systemdInvocationInCgroup(os.DirFS("/sys/fs/cgroup"), string(membership), pid, id)
}

func systemdInvocationInCgroup(groups fs.FS, membership, pid, id string) string {
	for line := range strings.SplitSeq(membership, "\n") {
		group, ok := strings.CutPrefix(line, "0::/")
		if !ok || !fs.ValidPath(group) || path.Base(group) != "abiline.service" {
			continue
		}
		entries, err := fs.ReadDir(groups, group)
		if err != nil {
			return ""
		}
		for _, entry := range entries {
			if entry.IsDir() {
				return ""
			}
		}
		// A new invocation ID alone does not prove that the old processes stopped.
		processes, err := fs.ReadFile(groups, path.Join(group, "cgroup.procs"))
		if err == nil && strings.TrimSpace(string(processes)) == pid {
			return "/" + group + "\n" + id
		}
	}
	return ""
}

func (s *Service) canRecover(bootID, invocation string) bool {
	if bootID == "" || s.bootID == "" {
		return false
	}
	if bootID != s.bootID {
		return true
	}
	group, id, valid := strings.Cut(invocation, "\n")
	currentGroup, currentID, verified := strings.Cut(s.systemdInvocation, "\n")
	return valid && verified && group == currentGroup && len(id) == 32 && id != currentID
}

func (s *Service) Recover(ctx context.Context) error {
	ctx = common.WithLogScope(ctx)
	common.LogAttrs(ctx).Operation = "startup recovery"
	s.logger.DebugContext(ctx, "starting task recovery")
	err := s.recoverTasks(ctx)
	if err != nil {
		s.logError(batchLogContext(ctx, err), "startup recovery failed for task", err)
	} else {
		s.logger.DebugContext(ctx, "task recovery completed")
	}
	return err
}

func (s *Service) recoverTasks(ctx context.Context) error {
	reservations, err := s.store.ListUnresolvedReservations(ctx)
	if err != nil {
		return err
	}
	for _, task := range reservations {
		reservation := common.WithLogScope(ctx)
		s.setTaskLogAttrs(reservation, task.ID, task.OriginRepository, task.OriginType, task.OriginNumber, task.SourceRepository, task.PullNumber)
		s.logger.WarnContext(reservation, "initialization unresolved")
	}
	if err := s.checkEncryptionKey(ctx); err != nil {
		return err
	}
	if err := s.store.ResetLabelsForAgent(ctx, s.cfg.Agent.Name+":"); err != nil {
		return err
	}
	active, err := s.store.ListInterruptedExecutions(ctx)
	if err != nil {
		return err
	}
	s.logger.DebugContext(ctx, "checking interrupted executions", "count", len(active))
	now := time.Now().Unix()
	if err := runBatch(ctx, now, active, s.recoverExecution); err != nil {
		return err
	}
	cleanups, err := s.store.ListInterruptedCleanups(ctx)
	if err != nil {
		return err
	}
	s.logger.DebugContext(ctx, "checking interrupted cleanups", "count", len(cleanups))
	if err := runBatch(ctx, now, cleanups, s.recoverCleanup); err != nil {
		return err
	}
	return s.expireTasks(ctx, time.Now().Unix())
}

func (s *Service) checkEncryptionKey(ctx context.Context) error {
	sample, err := s.store.GetLatestEncryptedMessage(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := s.cipher.Open("executions", sample.ID, "message", sample.Message); err == nil {
		return nil
	}
	common.LogAttrs(ctx).ExecutionID = sample.ID
	s.setTaskLogAttrs(ctx, sample.TaskID, sample.OriginRepository, sample.OriginType, sample.OriginNumber,
		sample.SourceRepository, sample.PullNumber)
	return &batchItemError{
		ctx: ctx,
		err: errTaskData,
	}
}

func (s *Service) recoverCleanup(ctx context.Context, task db.ListInterruptedCleanupsRow, _ int64) error {
	s.setTaskLogAttrs(ctx, task.ID, task.OriginRepository, task.OriginType, task.OriginNumber, task.SourceRepository, task.PullNumber)
	if !s.canRecover(task.CleanupBootID.String, task.CleanupSystemdInvocation) {
		s.logger.WarnContext(ctx, "cleanup requires operator reconciliation")
		return nil
	}
	s.logger.DebugContext(ctx, "resuming interrupted cleanup")
	return s.store.RetryCleanup(ctx, task.ID)
}

func (s *Service) recoverExecution(ctx context.Context, execution db.ListInterruptedExecutionsRow, _ int64) error {
	common.LogAttrs(ctx).ExecutionID = execution.ID
	s.setTaskLogAttrs(ctx, execution.TaskID, execution.OriginRepository, execution.OriginType, execution.OriginNumber,
		execution.SourceRepository, execution.PullNumber)
	s.logger.DebugContext(ctx, "checking interrupted execution", common.LogExecutionStatus, execution.Status)
	if execution.Status == "publishing" || execution.Status == "reconciling" {
		if !execution.PublishBootID.Valid {
			return nil
		}
		if !s.canRecover(execution.PublishBootID.String, execution.SystemdInvocation) {
			s.logger.WarnContext(ctx, "interrupted publication is on hold")
			return nil
		}
		s.logger.DebugContext(ctx, "resuming interrupted publication")
		return s.store.RetryPublication(ctx, db.RetryPublicationParams{
			ID:           execution.ID,
			PublishAfter: execution.PublishAfter,
		})
	}
	if !s.canRecover(execution.BootID, execution.SystemdInvocation) {
		s.logger.WarnContext(ctx, "interrupted execution is on hold")
		return nil
	}
	return s.finish(ctx, execution.ID, execution.TaskID, "failed", "", "Interrupted by controller restart.", false)
}
