package server

import (
	"context"
	"database/sql"
	"errors"

	"gitlab.com/intmaker/abiline/pkg/db"
	"gitlab.com/intmaker/abiline/pkg/runner"
)

var (
	errBranchCheck      = errors.New("Could not verify the issue branch. Retry after checking repository access.")
	errBranchGone       = errors.New("The published branch is missing. Ask a maintainer to restore it before retrying.")
	errBranchOwner      = errors.New("A pull request already exists for the issue branch but could not be verified. Ask a maintainer to check branch ownership before retrying.")
	errSyncUnpublished  = errors.New("The remote branch changed and the workspace has unpublished changes. Ask the server operator to preserve the local work and restore the recorded checkout, then retry.")
	errRepairCheckpoint = errors.New("Could not save local work before branch repair. Check the workspace for unresolved conflicts and retry.")
	errRepairIncomplete = errors.New("OpenCode did not finish reconciling the remote branch. Ask OpenCode to check the local changes and include the incoming tip.")
	errRepairEmpty      = errors.New("Branch repair left no changes to publish, but the remote branch could not be verified to contain the original edits. Ask OpenCode to inspect the saved checkpoint.")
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
	pull, err := s.findPublicationPR(ctx, task)
	if err != nil {
		s.logError(ctx, "cannot verify issue branch ownership", err, "branch", task.Branch)
		if errors.Is(err, errPublicationInvalid) {
			return "", errBranchOwner
		}
		return "", errBranchCheck
	}
	if pull != nil {
		if pull.state != "open" {
			// The branch may be gone precisely because the publication PR merged
			// (e.g. GitHub's "delete head branches on merge"); adopt the closed
			// marker PR so FinalizeClosedPullIfIdle can finalize the task instead
			// of wedging it behind errBranchGone, which 69ee880 intended but made
			// unreachable by placing adoption after the head-existence bail-out.
			if err := s.adoptClosedPublicationPR(ctx, task, pull); err != nil {
				s.logError(ctx, "cannot adopt closed publication pull request", err, "branch", task.Branch)
				return "", errBranchCheck
			}
			return "", errLinkedPullClosed
		}
		if head == "" {
			// An open PR exists for this branch but the remote head could not be
			// read; treat it as a missing branch rather than risking a stale SHA.
			return "", errBranchGone
		}
		if pull.sha != head {
			return "", errBranchOwner
		}
	}
	if head == "" {
		return "", errBranchGone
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

func canRepairBranch(task db.Task, eventType string, mergeBase bool) bool {
	return task.PullNumber.Valid && eventType == eventIssueComment && !mergeBase
}

func (s *Service) syncWorkspace(ctx context.Context, task *db.Task, head string, state *runner.WorkspaceState, canRepair bool) error {
	if state.Created && hasUnlinkedBranch(*task) {
		return nil
	}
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
	if !state.Unpublished() {
		target := syncTarget(*task, head)
		s.logger.InfoContext(ctx, "synchronizing updated branch", "branch", target.Branch,
			"published_sha", task.PublishedSha, "actual_sha", head)
		if err := s.workspace(*task).SyncHead(ctx, s.cfg.GitToken, target); err != nil {
			s.logError(ctx, "branch synchronization failed", err, "expected_sha", head)
			return safePhaseError(err, errSyncHead)
		}
		return s.completeSync(ctx, task, head)
	}

	if !canRepair {
		return errSyncUnpublished
	}
	s.logger.InfoContext(ctx, "offering branch update for repair", "branch", fetchBranch(*task),
		"expected_sha", task.ExpectedSha, "actual_sha", head)
	if err := s.workspace(*task).OfferHead(ctx, s.cfg.GitToken, head); err != nil {
		s.logError(ctx, "cannot import branch update for repair", err, "expected_sha", head)
		if task.PublishedSha != "" && errors.Is(err, runner.ErrBranchReplaced) && !errors.Is(err, runner.ErrProcessActive) {
			return errSyncUnpublished
		}
		return safePhaseError(err, errSyncHead)
	}
	state.Incoming = head
	return nil
}

// A missed update still goes through guarded publication and saved-ref recovery.
func (s *Service) prepareConcurrentRepair(ctx context.Context, task db.Task, run *activeRun,
	state *runner.WorkspaceState) (runner.RepairCheckpoint, error) {
	space := s.workspace(task)
	head, err := s.concurrentPush(run.ctx, task, space)
	var checkpoint runner.RepairCheckpoint
	if head != "" {
		checkpoint, err = space.CheckpointRepair(run.ctx, run.executionID)
	}
	switch {
	case errors.Is(err, runner.ErrProcessActive), errors.Is(err, runner.ErrIgnoredFiles), errors.Is(err, runner.ErrCheckpointSize):
		return checkpoint, err
	case errors.Is(run.ctx.Err(), context.Canceled):
		return checkpoint, run.ctx.Err()
	case errors.Is(run.ctx.Err(), context.DeadlineExceeded):
		s.logger.DebugContext(ctx, "skipping branch repair after probe deadline")
	case err != nil:
		s.logError(ctx, "could not check for a concurrent push before publication", err)
	case head != "":
		// A clean sync before this turn may already have advanced the original baseline.
		state.Baseline, state.Incoming = space.Expected, head
	}
	return checkpoint, nil
}

func (s *Service) concurrentPush(ctx context.Context, task db.Task, space runner.Workspace) (string, error) {
	changed, err := space.HasChanges(ctx)
	if err != nil || !changed {
		return "", err
	}
	head, err := space.RemoteHead(ctx, s.cfg.GitToken)
	if err != nil || head == task.PublishedSha || head == "" {
		return "", err
	}
	confirmed, err := s.verifyTaskTarget(ctx, task)
	if err != nil || confirmed != head {
		return "", err
	}
	if err := space.OfferHead(ctx, s.cfg.GitToken, head); err != nil {
		return "", err
	}
	return head, nil
}

func (s *Service) completeBranchRepair(ctx context.Context, space *runner.Workspace, incoming string) error {
	// Trust only the controller-verified SHA, never the ref in the writable checkout.
	space.Expected = incoming
	if err := space.VerifyRepair(ctx); err != nil {
		s.logError(ctx, "branch repair incomplete", err, "incoming_sha", incoming)
		return safePhaseError(err, errRepairIncomplete)
	}
	if space.Published != "" {
		space.Published = incoming
		return s.recordPublishedHead(ctx, space.TaskID, incoming)
	}
	if err := s.recordWorkspaceHead(ctx, space.TaskID, incoming); err != nil {
		return err
	}
	if err := space.RecordBase(ctx); err != nil {
		s.logError(ctx, "cannot record repaired workspace base", err, "base_sha", incoming)
		return safePhaseError(err, errSyncHead)
	}
	return nil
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

// adoptClosedPublicationPR links a closed/merged publication PR that findPublicationPR
// identified as the task's own (via identity + marker) so that the existing
// MarkLinkedPullClosed/FinalizeClosedPullIfIdle recovery machinery can finalize or
// re-branch the task instead of wedging it behind errBranchOwner.
func (s *Service) adoptClosedPublicationPR(ctx context.Context, task db.Task, pull *pullRequest) error {
	record, cancel := recordContext(ctx)
	defer cancel()
	return s.store.Transaction(record, func(q *db.Queries) error {
		if err := q.RecordAssociatedPull(record, db.RecordAssociatedPullParams{
			ID:         task.ID,
			PullNumber: sql.NullInt64{Int64: int64(pull.number), Valid: true},
		}); err != nil {
			return err
		}
		if task.OriginType == targetIssue {
			return q.MarkLinkedPullClosed(record, db.MarkLinkedPullClosedParams{
				ID:               task.ID,
				SourceRepository: task.SourceRepository,
				PullNumber:       sql.NullInt64{Int64: int64(pull.number), Valid: true},
			})
		}
		return nil
	})
}
