package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/google/uuid"
	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
)

const eventManualPublish = "manual_publish"

// PublishWorkspace is only for the private operator socket. An empty SHA means no changes.
func (c *Controller) PublishWorkspace(ctx context.Context, taskID string) (string, error) {
	if !common.ValidateTaskID(taskID) {
		return "", errInvalidRequest
	}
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
	session, err := s.store.GetTaskSession(ctx, taskID)
	if err != nil {
		return "", err
	}
	if err := checkIdleSession(session); err != nil {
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
	if !changed {
		return "", nil
	}
	request := common.SubmitRequest{
		TaskID: taskID,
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
	digest, err := s.submissionDigest(request)
	if err != nil {
		return "", err
	}
	var receipt common.ExecutionReceipt
	err = s.queueTransaction(ctx, func(q *db.Queries) error {
		// Git ran outside the transaction. Reject intervening executions or cleanup.
		current, err := q.GetTaskSession(ctx, taskID)
		if err != nil {
			return err
		}
		if err := checkIdleSession(current); err != nil {
			return err
		}
		if current != session {
			return errConflict
		}
		receipt, _, err = s.enqueue(ctx, q, request, digest, common.IssueSource{})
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

func (s *Service) executeManualPublish(ctx context.Context, execution db.GetExecutionByIDRow) (bool, error) {
	task, err := s.loadWorkspaceTask(ctx, execution.TaskID)
	if err != nil {
		return false, err
	}
	if task.SessionID == "" || task.AfterCreateState != "done" {
		return false, errInitializationUnresolved
	}
	// Never sync or replace a checkout containing the operator's work.
	head, err := s.verifyTaskTarget(ctx, task)
	if err != nil {
		return false, err
	}
	if !task.PullNumber.Valid {
		head, err = s.issueBranchHead(ctx, task)
		if err != nil {
			return false, err
		}
	}
	if task.PublishedSha != "" && head != task.PublishedSha {
		return false, errBranchMoved
	}
	space := s.workspace(task)
	environment, err := s.prepareTaskEnvironment(ctx, space, task)
	if err != nil {
		return false, err
	}
	agentEnvironment := s.passthroughEnvironment()
	maps.Copy(agentEnvironment, environment)
	rows, err := s.store.StartExecution(ctx, execution.ID)
	if err := s.checkExecutionUpdate(ctx, "start manual publication", rows, err); err != nil {
		return false, err
	}
	return s.preparePublication(ctx, execution, space, environment, agentEnvironment, "")
}

func (s *Service) waitPublication(ctx context.Context, id string) (string, error) {
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		result, err := s.store.GetPublicationResult(ctx, id)
		if err != nil {
			return "", err
		}
		switch result.Status {
		case "succeeded":
			return result.CandidateSha, nil
		case "failed", "cancelled":
			if result.Error == nil {
				return "", fmt.Errorf("publication %s (%s)", result.Status, id)
			}
			detail, err := s.cipher.Open("executions", id, "error", result.Error)
			if err != nil {
				return "", errTaskData
			}
			return "", fmt.Errorf("publication %s (%s): %s", result.Status, id, s.redact(detail))
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-tick.C:
		}
	}
}
