package server

import (
	"context"
	"errors"

	"gitlab.com/intmaker/abiline/pkg/db"
	"gitlab.com/intmaker/abiline/pkg/runner"
)

var (
	errBranchCheck = errors.New("Could not verify the issue branch. Retry after checking repository access.")
	errBranchGone  = errors.New("The published branch is missing. Ask a maintainer to restore it before retrying.")
	errBranchOwner = errors.New("A pull request already exists for the issue branch but could not be verified. Ask a maintainer to check branch ownership before retrying.")
)

func hasUnlinkedBranch(task db.Task) bool {
	return task.PublishedSha != "" && !task.PullNumber.Valid
}

func (s *Service) issueBranchHead(ctx context.Context, task db.Task) (string, error) {
	if task.PublishedSha == "" {
		base, err := s.workspace(task).PendingBaseUpdate(ctx, s.cfg.GitToken)
		if err != nil {
			s.logError(ctx, "cannot verify unpublished issue branch", err, "branch", task.Branch)
			return "", safePhaseError(err, errBranchCheck)
		}
		_, err = s.verifiedWorkspaceHead(ctx, task.SourceRepository, task.BaseBranch, base)
		return base, err
	}
	head, err := s.workspace(task).RemoteHead(ctx, s.cfg.GitToken)
	if err != nil {
		s.logError(ctx, "cannot inspect issue branch", err, "branch", task.Branch)
		return "", safePhaseError(err, errBranchCheck)
	}
	if head == "" {
		return "", errBranchGone
	}
	pull, err := s.findPublicationPR(ctx, task)
	if err != nil {
		s.logError(ctx, "cannot verify issue branch ownership", err, "branch", task.Branch)
		if errors.Is(err, errPublicationInvalid) {
			return "", errBranchOwner
		}
		return "", errBranchCheck
	}
	if pull != nil && (pull.state != "open" || pull.sha != head) {
		return "", errBranchOwner
	}
	return head, s.verifyWritableHead(ctx, task.SourceRepository, task.Branch, head)
}

func fetchBranch(task db.Task) string {
	if task.PublishedSha == "" {
		return task.BaseBranch
	}
	return task.Branch
}

func syncTarget(task db.Task, head string) runner.SyncTarget {
	return runner.SyncTarget{
		Branch:          fetchBranch(task),
		SHA:             head,
		FastForwardOnly: !task.PullNumber.Valid,
	}
}

func (s *Service) syncWorkspace(ctx context.Context, task *db.Task, head string) error {
	if !task.PullNumber.Valid {
		var err error
		head, err = s.issueBranchHead(ctx, *task)
		if err != nil {
			return err
		}
	}
	if head == task.PublishedSha {
		return nil
	}
	target := syncTarget(*task, head)
	s.logger.InfoContext(ctx, "synchronizing updated branch", "branch", target.Branch,
		"published_sha", task.PublishedSha, "actual_sha", head)
	if err := s.workspace(*task).SyncHead(ctx, s.cfg.GitToken, target); err != nil {
		s.logError(ctx, "branch synchronization failed", err, "expected_sha", head)
		return safePhaseError(err, errSyncHead)
	}
	return s.completeSync(ctx, task, head)
}

func (s *Service) completeSync(ctx context.Context, task *db.Task, head string) error {
	if task.PublishedSha == "" {
		if err := s.recordWorkspaceHead(ctx, task.ID, head); err != nil {
			return err
		}
	} else {
		if err := s.recordPublishedHead(ctx, task.ID, head); err != nil {
			return err
		}
		task.PublishedSha = head
	}
	task.ExpectedSha = head
	if err := s.workspace(*task).ClearSync(ctx, head); err != nil {
		s.logError(ctx, "cannot clear workspace synchronization intent", err)
		return safePhaseError(err, errSyncHead)
	}
	return nil
}
