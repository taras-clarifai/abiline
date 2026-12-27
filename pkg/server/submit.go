package server

import (
	"context"
	"crypto/hmac"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"syscall"

	"github.com/google/uuid"
	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
)

func (s *Service) submitTask(w http.ResponseWriter, r *http.Request) {
	var request common.SubmitRequest
	if err := decodeRequest(w, r, &request); err != nil {
		s.respondError(w, r, err)
		return
	}
	var verified verifiedControl
	receipt, err := s.submit(r.Context(), request, &verified)
	if err != nil {
		s.rejectTask(w, r, request.Target, request.Event, sql.NullString{
			String: request.TaskID,
			Valid:  true,
		}, verified, err)
		return
	}
	common.LogAttrs(r.Context()).ExecutionID = receipt.ExecutionID
	s.logger.InfoContext(r.Context(), "execution submission accepted", common.LogStatus, http.StatusAccepted)
	common.WriteJSON(w, http.StatusAccepted, receipt)
}

func (s *Service) submit(ctx context.Context, request common.SubmitRequest, verified *verifiedControl) (common.ExecutionReceipt, error) {
	if common.ValidateTaskID(request.TaskID) {
		common.LogAttrs(ctx).TaskID = request.TaskID
	}
	if err := s.validateTrigger(ctx, &request.Target, request.Event); err != nil {
		return common.ExecutionReceipt{}, err
	}
	if strings.TrimSpace(request.TaskID) == "" || strings.TrimSpace(request.Message) == "" {
		return common.ExecutionReceipt{}, reject(errInvalidRequest, "submission requires a task ID and nonempty message")
	}
	if len(request.Message) > common.MaxMessageBytes || len(request.Context) > common.MaxContextBytes {
		return common.ExecutionReceipt{}, reject(errInvalidRequest, "submission message or context exceeds the size limit")
	}
	s.logger.DebugContext(ctx, "checking submission receipt", "event_type", request.Event.Type, "event_id", request.Event.ID)
	digest, err := s.submissionDigest(request)
	if err != nil {
		return common.ExecutionReceipt{}, err
	}
	var reply common.ExecutionReceipt
	var task db.Task
	err = s.store.Transaction(ctx, func(q *db.Queries) error {
		var err error
		reply, err = s.findReceipt(ctx, q, request, digest)
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		task, err = s.acceptingTask(ctx, q, request)
		return err
	})
	if err != nil {
		return reply, err
	}
	if reply.ExecutionID != "" {
		s.logger.DebugContext(ctx, "reusing execution receipt")
		s.replayFeedback(ctx, request.Target, request.Event)
		return reply, nil
	}
	validationErr := s.verifySubmission(ctx, task, request, verified)
	if validationErr != nil {
		reply, err = s.findReceipt(ctx, s.store.Queries, request, digest)
		if errors.Is(err, sql.ErrNoRows) {
			return common.ExecutionReceipt{}, validationErr
		}
		return reply, err
	}
	return s.queueVerified(ctx, request, digest, *verified)
}

func (s *Service) queueVerified(ctx context.Context, request common.SubmitRequest, digest []byte, verified verifiedControl) (common.ExecutionReceipt, error) {
	var reply common.ExecutionReceipt
	var queued bool
	err := s.taskQueueTransaction(ctx, request.TaskID, func(q *db.Queries) error {
		var err error
		reply, queued, err = s.enqueue(ctx, q, request, digest, verified)
		return err
	})
	if err == nil && queued {
		common.LogAttrs(ctx).ExecutionID = reply.ExecutionID
		s.logger.DebugContext(ctx, "execution queued")
		s.notifyWorker()
		s.notify()
		s.acknowledgeSubmission(ctx, request.Target, request.Event, verified)
	}
	return reply, err
}

func (s *Service) verifySubmission(ctx context.Context, task db.Task, request common.SubmitRequest, verified *verifiedControl) error {
	if request.Target.Type == targetIssue {
		if err := s.verifyIssueTrigger(ctx, request.Target, request.Event, request.Message, verified); err != nil {
			return err
		}
		verified.initial = !task.InitializedAt.Valid
		_, err := s.verifyTaskPull(ctx, task)
		return reviewAdmissionError(task, request.Target.Type, err)
	}
	head, err := s.verifyTaskTarget(ctx, task)
	if err != nil {
		return err
	}
	*verified, err = s.verifyWorkTrigger(ctx, request.Target, request.Event, head)
	return err
}

func (s *Service) submissionDigest(request common.SubmitRequest) ([]byte, error) {
	payload, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	return s.cipher.Receipt(payload), nil
}

// Expire idle work before inserting the new request so cleanup cannot cancel it.
func (s *Service) taskForEnqueue(ctx context.Context, q *db.Queries, request common.SubmitRequest) (db.Task, error) {
	task, err := s.acceptingTask(ctx, q, request)
	if err != nil || !pastExpiry(task) {
		return task, err
	}
	if request.Event.Type == eventManualPublish {
		return task, errSessionClosed
	}
	applied, err := markFinalizing(ctx, q, task.ID, expired, task.ExpiresAt)
	if err != nil || !applied {
		return task, err
	}
	return q.GetTaskByID(ctx, task.ID)
}

func (s *Service) enqueue(ctx context.Context, q *db.Queries, request common.SubmitRequest, digest []byte, verified verifiedControl) (common.ExecutionReceipt, bool, error) {
	reply, err := s.findReceipt(ctx, q, request, digest)
	if !errors.Is(err, sql.ErrNoRows) {
		return reply, false, err
	}
	task, err := s.taskForEnqueue(ctx, q, request)
	if err != nil {
		return reply, false, err
	}
	if err := s.requireQueueSpace(ctx, q); err != nil {
		return reply, false, err
	}
	if !task.InitializedAt.Valid {
		if err := q.CompleteInitialization(ctx, db.CompleteInitializationParams{
			ID:               task.ID,
			InitialEventType: request.Event.Type,
			InitialEventID:   request.Event.ID,
		}); err != nil {
			return reply, false, err
		}
	}
	id := "exec_" + uuid.NewString()
	execution := db.EnqueueExecutionParams{
		ID:                id,
		TaskID:            request.TaskID,
		TargetRepository:  request.Target.Repository,
		TargetType:        request.Target.Type,
		TargetNumber:      int64(request.Target.Number),
		EventType:         request.Event.Type,
		EventID:           request.Event.ID,
		ReviewedSha:       request.Event.HeadSHA,
		Receipt:           digest,
		Message:           s.cipher.Seal("executions", id, "message", request.Message),
		Context:           s.cipher.Seal("executions", id, "context", request.Context),
		RestartRepository: verified.restartSource.Repository,
		RestartBaseBranch: verified.restartSource.BaseBranch,
		MergeBase:         verified.mergeBase,
		AutoMerge:         verified.autoMerge,
		EnableSubmodules:  verified.enableSubmodules,
	}
	if err := q.EnqueueExecution(ctx, execution); err != nil {
		return reply, false, err
	}
	if err := s.activateQueuedTask(ctx, q, task); err != nil {
		return reply, false, err
	}
	return queuedReceipt(task.ID, id), true, nil
}

func (s *Service) activateQueuedTask(ctx context.Context, q *db.Queries, task db.Task) error {
	switch task.Lifecycle {
	case lifecycleOpen:
		return s.advanceOpenTask(ctx, q, task.ID)
	case lifecycleFinalizing:
		// Cleanup will activate the queued work after releasing the old workspace.
		return nil
	case lifecycleFinalized:
		return s.resumeQueuedTask(ctx, q, task)
	default:
		return errExecutionState
	}
}

func (s *Service) advanceOpenTask(ctx context.Context, q *db.Queries, id string) error {
	_, err := q.GetNextSourceChange(ctx, id)
	if err == nil {
		return q.RequestRestartCleanup(ctx, id)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return q.RenewExpiry(ctx, db.RenewExpiryParams{
		ID:        id,
		ExpiresAt: s.expiry(),
	})
}

func (s *Service) resumeQueuedTask(ctx context.Context, q *db.Queries, task db.Task) error {
	expiresAt := s.expiry()
	legacy, err := s.hasLegacyWorkspace(task)
	if err != nil {
		return err
	}
	rows, err := resumeAfterCleanup(ctx, q, db.ResumeQueuedTaskParams{
		ID:        task.ID,
		ExpiresAt: expiresAt,
		FinalizationReason: sql.NullString{
			String: legacyWorkspace,
			Valid:  legacy,
		},
	})
	if err == nil && rows == 0 {
		return reject(errConflict, "branch is already reserved by another task")
	}
	return err
}

func resumeAfterCleanup(ctx context.Context, q *db.Queries, params db.ResumeQueuedTaskParams) (int64, error) {
	source, err := q.GetNextSourceChange(ctx, params.ID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if err == nil && !params.FinalizationReason.Valid {
		if err := q.ApplyRestartSource(ctx, db.ApplyRestartSourceParams{
			ID:               params.ID,
			SourceRepository: source.RestartRepository,
			BaseBranch:       source.RestartBaseBranch,
			Branch:           newIssueBranch(params.ID),
		}); err != nil {
			return 0, err
		}
	}
	return q.ResumeQueuedTask(ctx, params)
}

// Hold the shared lock through commit so a session cannot start before the queue entry is visible.
func (s *Service) taskQueueTransaction(ctx context.Context, taskID string, apply func(*db.Queries) error) error {
	if taskID != "" {
		lock, err := s.cfg.lockTask(taskID, syscall.LOCK_SH)
		if err != nil {
			return err
		}
		defer lock.Close()
	}
	return s.queueTransaction(ctx, apply)
}

// Serialize admission across databases before taking either store's single connection.
func (s *Service) queueTransaction(ctx context.Context, apply func(*db.Queries) error) error {
	s.controller.queueMu.Lock()
	defer s.controller.queueMu.Unlock()
	return s.store.Transaction(ctx, apply)
}

func (s *Service) requireQueueSpace(ctx context.Context, q *db.Queries) error {
	limit := s.cfg.MaxQueued
	if limit == 0 {
		limit = defaultMaxQueued
	}
	for _, service := range s.controller.services {
		queries := service.store.Queries
		if service == s {
			queries = q
		}
		queued, err := queries.CountQueuedExecutions(ctx)
		if err != nil {
			return err
		}
		limit -= int(queued)
		if limit <= 0 {
			return errQueueFull
		}
	}
	return nil
}

func (s *Service) acceptingTask(ctx context.Context, q *db.Queries, request common.SubmitRequest) (db.Task, error) {
	task, err := q.GetTaskByID(ctx, request.TaskID)
	if errors.Is(err, sql.ErrNoRows) {
		return task, reject(errNotFound, "no task found for the submitted task ID")
	}
	if err != nil {
		return task, err
	}
	t := request.Target
	matches := task.OriginRepository == t.Repository && task.OriginType == t.Type && task.OriginNumber == int64(t.Number)
	linked := t.Type == targetPull && task.SourceRepository == t.Repository && task.PullNumber.Valid &&
		task.PullNumber.Int64 == int64(t.Number)
	if !matches && !linked {
		return task, reject(errNotFound, "submitted target does not belong to this task")
	}
	s.setStoredTaskLogAttrs(ctx, task)
	if _, err := s.cfg.taskTag(task.Tag, task.SourceRepository); err != nil {
		return task, err
	}
	return task, checkTaskEvent(task, request.Event)
}

func eventKey(target common.Target, event common.TriggerEvent) db.GetExecutionByEventParams {
	return db.GetExecutionByEventParams{
		TargetRepository: target.Repository,
		EventType:        event.Type,
		EventID:          event.ID,
	}
}

func (s *Service) findReceipt(ctx context.Context, q *db.Queries, request common.SubmitRequest, digest []byte) (common.ExecutionReceipt, error) {
	execution, err := q.GetExecutionByEvent(ctx, eventKey(request.Target, request.Event))
	if err != nil {
		return common.ExecutionReceipt{}, err
	}
	if !hmac.Equal(execution.Receipt, digest) {
		return common.ExecutionReceipt{}, reject(errConflict, "this event was already submitted with a different payload")
	}
	s.setTaskLogAttrs(ctx, execution.TaskID, execution.OriginRepository, execution.OriginType, execution.OriginNumber,
		execution.SourceRepository, execution.PullNumber)
	common.LogAttrs(ctx).ExecutionID = execution.ID
	return queuedReceipt(execution.TaskID, execution.ID), nil
}

func queuedReceipt(taskID, executionID string) common.ExecutionReceipt {
	return common.ExecutionReceipt{
		TaskID:      taskID,
		ExecutionID: executionID,
		Status:      "queued",
	}
}
