package server

import (
	"context"

	"gitlab.com/intmaker/abiline/pkg/db"
)

func (s *Service) syncWorkspace(ctx context.Context, task *db.Task, head string) error {
	if head == "" || head == task.PublishedSha {
		return nil
	}
	if task.ExpectedSha != task.PublishedSha {
		return errUnpublishedWorkspace
	}
	s.logger.InfoContext(ctx, "synchronizing updated pull request", "branch", task.Branch,
		"published_sha", task.PublishedSha, "actual_sha", head)
	if err := s.workspace(*task).SyncHead(ctx, s.cfg.GitHubPAT, head); err != nil {
		s.logError(ctx, "pull request synchronization failed", err, "expected_sha", head)
		return safePhaseError(err, errSyncHead)
	}
	return s.completeSync(ctx, task, head)
}

func (s *Service) completeSync(ctx context.Context, task *db.Task, head string) error {
	if err := s.recordPublishedHead(ctx, task.ID, head); err != nil {
		return err
	}
	task.ExpectedSha, task.PublishedSha = head, head
	if err := s.workspace(*task).ClearSync(ctx, head); err != nil {
		s.logError(ctx, "cannot clear workspace synchronization intent", err)
		return safePhaseError(err, errSyncHead)
	}
	return nil
}
