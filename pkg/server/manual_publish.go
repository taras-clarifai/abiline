package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"syscall"
	"time"

	"github.com/google/uuid"
	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
	"gitlab.com/intmaker/abiline/pkg/runner"
)

const (
	eventManualPublish   = "manual_publish"
	ManualPublishTimeout = 5 * time.Minute
)

var ErrPublishPending = errors.New("publication pending")

// PublishWorkspace is only for the private operator socket. An empty SHA means no changes.
func (c *Controller) PublishWorkspace(ctx context.Context, taskID string) (string, error) {
	if !common.ValidateTaskID(taskID) {
		return "", errInvalidRequest
	}
	ctx, cancel := context.WithTimeout(ctx, ManualPublishTimeout)
	defer cancel()
	ctx = common.WithLogScope(ctx)
	common.LogAttrs(ctx).Operation = "publish manual changes"
	for _, s := range c.services {
		id, err := s.queueManualPublish(ctx, taskID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil || id == "" {
			return "", err
		}
		return s.waitPublication(ctx, id)
	}
	return "", errSessionNotFound
}

func (s *Service) queueManualPublish(ctx context.Context, taskID string) (string, error) {
	// Exclude sessions and other admissions while Git inspects the checkout outside SQLite.
	lock, err := s.cfg.lockTask(taskID, syscall.LOCK_EX)
	if err != nil {
		return "", err
	}
	defer lock.Close()
	if _, err := idleSessionID(s.store.GetTaskSession(ctx, taskID)); err != nil {
		return "", err
	}
	task, err := s.loadOpenTask(ctx, taskID)
	if err != nil {
		return "", err
	}
	s.setStoredTaskLogAttrs(ctx, task)
	// A clean checkout must not enqueue work, change progress labels or renew the TTL.
	changed, err := s.workspace(task).HasChanges(ctx)
	if err != nil {
		s.logError(ctx, "cannot inspect workspace for manual publication", err)
		return "", safePhaseError(err, errWorkspace)
	}
	if err := s.checkCheckoutHold(ctx, &task, changed); err != nil || !changed {
		return "", err
	}
	request := manualPublishRequest(task)
	digest, err := s.submissionDigest(request)
	if err != nil {
		return "", err
	}
	var receipt common.ExecutionReceipt
	err = s.queueTransaction(ctx, func(q *db.Queries) error {
		// The task may have expired or closed while Git ran.
		if _, err := idleSessionID(q.GetTaskSession(ctx, taskID)); err != nil {
			return err
		}
		var err error
		receipt, _, err = s.enqueue(ctx, q, request, digest, verifiedControl{})
		return err
	})
	if err != nil {
		return "", err
	}
	common.LogAttrs(ctx).ExecutionID = receipt.ExecutionID
	s.logger.InfoContext(ctx, "manual publication queued")
	s.notifyWorker()
	s.notify()
	return receipt.ExecutionID, nil
}

func manualPublishRequest(task db.Task) common.SubmitRequest {
	return common.SubmitRequest{
		TaskID: task.ID,
		Target: common.Target{
			Repository: task.OriginRepository,
			Type:       task.OriginType,
			Number:     int(task.OriginNumber),
		},
		Event: common.TriggerEvent{
			Type: eventManualPublish,
			ID:   uuid.NewString(),
		},
	}
}

func (s *Service) executeManualPublish(ctx context.Context, execution db.GetExecutionByIDRow) (bool, error) {
	task, err := s.loadWorkspaceTask(ctx, execution.TaskID)
	if err != nil {
		return false, err
	}
	if task.SessionID == "" || task.AfterCreateState != "done" {
		return false, errInitializationUnresolved
	}
	if task.RequireCleanCheckout {
		return false, errCheckoutHold
	}
	space, err := s.manualPublishWorkspace(ctx, task)
	if err != nil {
		return false, err
	}
	env, err := s.prepareExecutionEnvironment(ctx, space, task)
	if err != nil {
		return false, err
	}
	rows, err := s.store.StartExecution(ctx, execution.ID)
	if err := s.checkExecutionUpdate(ctx, "start manual publication", rows, err); err != nil {
		return false, err
	}
	return s.preparePublication(ctx, execution, space, runner.WorkspaceState{}, env, agentOutcome{})
}

// Verify the remote without syncing or replacing a checkout containing the operator's work.
func (s *Service) manualPublishWorkspace(ctx context.Context, task db.Task) (runner.Workspace, error) {
	head, err := s.verifyTaskTarget(ctx, task)
	if err != nil {
		return runner.Workspace{}, err
	}
	if !task.PullNumber.Valid {
		head, err = s.issueBranchHead(ctx, task)
		if err != nil {
			return runner.Workspace{}, err
		}
	}
	space := s.workspace(task)
	if head == task.PublishedSha {
		return space, nil
	}
	if task.PublishedSha != "" {
		return runner.Workspace{}, errBranchMoved
	}
	if err := space.VerifySyncTarget(ctx, s.cfg.GitToken, syncTarget(task, head)); err != nil {
		s.logError(ctx, "cannot verify issue base history", err, "base_sha", head)
		return runner.Workspace{}, safePhaseError(err, errBranchCheck)
	}
	return space, nil
}

func (s *Service) waitPublication(ctx context.Context, id string) (string, error) {
	for delay := 250 * time.Millisecond; ctx.Err() == nil; delay = min(delay*2, 5*time.Second) {
		result, err := s.store.GetPublicationResult(ctx, id)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			return "", err
		}
		switch result.Status {
		case "succeeded":
			return result.CandidateSha, nil
		case "failed", "cancelled":
			return "", s.publicationFailure(id, result)
		}
		select {
		case <-ctx.Done():
		case <-time.After(delay):
		}
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "", fmt.Errorf("%w (%s); check task status or the controller journal before retrying", ErrPublishPending, id)
	}
	return "", ctx.Err()
}

func (s *Service) publicationFailure(id string, result db.GetPublicationResultRow) error {
	if result.Error == nil {
		return fmt.Errorf("publication %s (%s)", result.Status, id)
	}
	detail, err := s.cipher.Open("executions", id, "error", result.Error)
	if err != nil {
		return errTaskData
	}
	return fmt.Errorf("publication %s (%s): %s", result.Status, id, s.redact(detail))
}
