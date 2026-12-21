package server

import (
	"context"
	"errors"

	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
)

var progressStates = []string{"assigned", "in progress", "finished", "failed"}

func (s *Service) reconcileLabels(ctx context.Context, now int64) error {
	pending, err := s.store.ListPendingLabels(ctx, db.ListPendingLabelsParams{
		AgentName: s.cfg.Agent.Name,
		Now:       now,
	})
	if err != nil {
		return err
	}
	return runBatch(ctx, now, pending, s.reconcileLabel)
}

func (s *Service) reconcileLabel(ctx context.Context, task db.ListPendingLabelsRow, now int64) error {
	s.setTaskLogAttrs(ctx, task.ID, task.OriginRepository, task.OriginType, task.OriginNumber, task.SourceRepository, task.PullNumber)
	delivery := db.RecordLabelDeliveryParams{
		ID:             task.ID,
		LabelDelivered: task.Fingerprint,
		LabelRevision:  task.LabelRevision,
	}
	if task.Fingerprint == task.LabelDelivered {
		s.logger.DebugContext(ctx, "progress labels already current", "progress", task.Progress)
		return s.store.RecordLabelDelivery(ctx, delivery)
	}
	attempt := task.LabelAttempts
	if task.Fingerprint != task.LabelAttempted {
		attempt = 0
	}
	rows, err := s.store.RecordLabelAttempt(ctx, db.RecordLabelAttemptParams{
		ID:             task.ID,
		LabelAttempted: task.Fingerprint,
		LabelAttempts:  attempt + 1,
		LabelAfter:     now + retrySeconds(attempt),
		LabelRevision:  task.LabelRevision,
	})
	if err != nil || rows == 0 {
		return err
	}
	s.logger.DebugContext(ctx, "applying progress labels", "progress", task.Progress, "attempt", attempt+1)
	if err := s.labelTask(ctx, task); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.logError(ctx, "will retry progress labels", err, "progress", task.Progress, "attempt", attempt+1)
		return nil
	}
	s.logger.DebugContext(ctx, "progress labels applied", "progress", task.Progress)
	return s.store.RecordLabelDelivery(ctx, delivery)
}

func (s *Service) labelTask(ctx context.Context, task db.ListPendingLabelsRow) error {
	label := s.cfg.Agent.Name + ": " + task.Progress
	var issueErr error
	if task.OriginType == targetIssue {
		issueErr = s.applyLabel(ctx, common.Target{
			Repository: task.OriginRepository,
			Number:     int(task.OriginNumber),
			Type:       targetIssue,
		}, label)
	}
	if task.PullNumber.Valid && !task.SwitchingRepository {
		return errors.Join(issueErr, s.applyLabel(ctx, common.Target{
			Repository: task.SourceRepository,
			Number:     int(task.PullNumber.Int64),
			Type:       targetPull,
		}, label))
	}
	return issueErr
}
