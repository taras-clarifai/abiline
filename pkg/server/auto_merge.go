package server

import (
	"context"
	"database/sql"
	"errors"

	"gitlab.com/intmaker/abiline/pkg/db"
)

var (
	errAutoMergeTarget = errors.New("Could not verify the auto-merge target. Check the linked PR or MR, its base branch and its head commit before proceeding.")
	errAutoMergeRetry  = errors.New("provider temporarily rejected auto-merge")
)

const autoMergeUnconfirmed = "Published the changes but could not confirm auto-merge. Check the linked PR or MR, repository settings and merge permissions."

func (pull *pullRequest) readyForAutoMerge() bool {
	return pull.state == "open" && !pull.draft
}

func (pull *pullRequest) autoMergeConfirmed() bool {
	return pull.merged || pull.readyForAutoMerge() && pull.autoMerge
}

func (s *Service) requestAutoMerge(ctx context.Context, task db.Task, execution *db.ListPendingPublicationsRow, pull *pullRequest) (bool, error) {
	task.PullNumber = sql.NullInt64{
		Int64: int64(pull.number),
		Valid: true,
	}
	rows, err := s.store.LinkAutoMergePull(ctx, db.LinkAutoMergePullParams{
		TaskID:      task.ID,
		ExecutionID: execution.ID,
		PullNumber:  task.PullNumber,
	})
	if err := s.checkExecutionUpdate(ctx, "link auto-merge target", rows, err); err != nil {
		return false, err
	}
	// GitLab may return the MR number before its head SHA is available.
	if pull.sha == "" {
		return false, errPublicationPending
	}
	if pull.sha != execution.CandidateSha {
		return false, errAutoMergeTarget
	}
	if err := s.verifyOriginIssue(ctx, task); err != nil {
		return false, err
	}
	merged, err := s.enableAutoMerge(ctx, pull, func() error {
		return s.authorizeAutoMerge(ctx, task, execution, pull)
	})
	if !errors.Is(err, errAutoMergeRetry) {
		return merged, err
	}
	// Only a definite refusal permits another write. An inactive PR can mean a maintainer cancelled it.
	rows, err = s.store.AllowAutoMergeRetry(ctx, execution.ID)
	if err := s.checkExecutionUpdate(ctx, "allow auto-merge retry", rows, err); err != nil {
		return false, err
	}
	execution.AutoMergeAttempted = false
	return false, errAutoMergeRetry
}

// The provider calls this after its setup, immediately before sending the mutation.
func (s *Service) authorizeAutoMerge(ctx context.Context, task db.Task, execution *db.ListPendingPublicationsRow, expected *pullRequest) error {
	current, err := s.getTaskPull(ctx, task)
	if err != nil {
		return err
	}
	if !matchesPullIdentity(task, current) || current.nodeID != expected.nodeID || current.sha != expected.sha {
		return errAutoMergeTarget
	}
	if !current.readyForAutoMerge() || current.autoMerge {
		return errConflict
	}
	rows, err := s.store.BeginAutoMerge(ctx, db.BeginAutoMergeParams{
		ExecutionID: execution.ID,
		PullNumber:  task.PullNumber,
	})
	if err := s.checkExecutionUpdate(ctx, "authorize auto-merge", rows, err); err != nil {
		return err
	}
	execution.AutoMergeAttempted = true
	return nil
}
