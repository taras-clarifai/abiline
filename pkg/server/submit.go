package server

import (
	"context"
	"crypto/hmac"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
	"gitlab.com/intmaker/abiline/pkg/runner"
)

func (s *Service) submitTask(w http.ResponseWriter, r *http.Request) {
	var request common.SubmitRequest
	if err := decodeRequest(w, r, &request); err != nil {
		s.respondError(w, r, err)
		return
	}
	receipt, err := s.submit(r.Context(), request)
	if err != nil {
		s.respondError(w, r, err)
		return
	}
	common.LogAttrs(r.Context()).ExecutionID = receipt.ExecutionID
	s.logger.InfoContext(r.Context(), "execution submission accepted", common.LogStatus, http.StatusAccepted)
	s.notifyWorker()
	s.notify()
	common.WriteJSON(w, http.StatusAccepted, receipt)
}

func (s *Service) submit(ctx context.Context, request common.SubmitRequest) (common.ExecutionReceipt, error) {
	if id, ok := strings.CutPrefix(request.TaskID, "task_"); ok && len(id) == 36 && uuid.Validate(id) == nil {
		common.LogAttrs(ctx).TaskID = request.TaskID
	}
	if !validateRequestTarget(ctx, &request.Target) || strings.TrimSpace(request.TaskID) == "" ||
		!validTriggerEvent(request.Event, request.Target) || strings.TrimSpace(request.Message) == "" {
		return common.ExecutionReceipt{}, errInvalidRequest
	}
	if request.Setup != nil && len(request.Setup.Environment) == 0 && request.Setup.Cleanup == "" {
		request.Setup = nil
	}
	s.logger.DebugContext(ctx, "checking submission receipt", "event_type", request.Event.Type, "event_id", request.Event.ID, "has_setup", request.Setup != nil)
	payload, err := json.Marshal(request)
	if err != nil {
		return common.ExecutionReceipt{}, err
	}
	digest := s.cipher.Receipt(payload)
	var reply common.ExecutionReceipt
	var task db.Task
	err = s.store.Transaction(ctx, func(q *db.Queries) error {
		var err error
		reply, err = findReceipt(ctx, q, request, digest)
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if request.Setup != nil && !s.validSetup(request.Setup) {
			return errInvalidRequest
		}
		task, err = acceptingTask(ctx, q, request)
		return err
	})
	if err != nil {
		return reply, err
	}
	if reply.ExecutionID != "" {
		s.logger.DebugContext(ctx, "reusing execution receipt")
		return reply, nil
	}
	validationErr := s.verifyTaskTarget(ctx, task)
	if validationErr == nil {
		validationErr = s.verifyTrigger(ctx, request.Target, request.Event, task.PublishedSha)
	}
	if validationErr != nil {
		reply, err = findReceipt(ctx, s.store.Queries, request, digest)
		if errors.Is(err, sql.ErrNoRows) {
			return common.ExecutionReceipt{}, validationErr
		}
		return reply, err
	}
	return s.enqueue(ctx, request, digest)
}

func (s *Service) enqueue(ctx context.Context, request common.SubmitRequest, digest []byte) (common.ExecutionReceipt, error) {
	id := "exec_" + uuid.NewString()
	execution := db.EnqueueExecutionParams{
		ID:               id,
		TaskID:           request.TaskID,
		TargetRepository: request.Target.Repository,
		TargetType:       request.Target.Type,
		TargetNumber:     int64(request.Target.Number),
		EventType:        request.Event.Type,
		EventID:          request.Event.ID,
		ReviewedSha:      request.Event.HeadSHA,
		Receipt:          digest,
		Message:          s.cipher.Seal("executions", id, "message", request.Message),
		Context:          s.cipher.Seal("executions", id, "context", request.Context),
	}
	if instruction := strings.TrimSpace(request.ProjectInstruction); instruction != "" {
		execution.ProjectInstruction = s.cipher.Seal("executions", id, "project_instruction", instruction)
	}
	var reply common.ExecutionReceipt
	err := s.store.Transaction(ctx, func(q *db.Queries) error {
		var err error
		reply, err = findReceipt(ctx, q, request, digest)
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		task, err := acceptingTask(ctx, q, request)
		if err != nil {
			return err
		}
		if err := s.initializeTask(ctx, q, task, request.Setup); err != nil {
			return err
		}
		if err := q.EnqueueExecution(ctx, execution); err != nil {
			return err
		}
		reply = queuedReceipt(task.ID, id)
		return nil
	})
	if err == nil && reply.ExecutionID == id {
		common.LogAttrs(ctx).ExecutionID = id
		s.logger.DebugContext(ctx, "execution queued")
		s.acknowledgeSubmission(ctx, request.Target, request.Event)
	}
	return reply, err
}

func (s *Service) initializeTask(ctx context.Context, q *db.Queries, task db.Task, setup *common.TaskSetup) error {
	if task.InitializedAt.Valid {
		return nil
	}
	s.logger.DebugContext(ctx, "initializing task", "has_setup", setup != nil)
	params := db.CompleteInitializationParams{
		ID:        task.ID,
		ExpiresAt: s.expiry(),
	}
	if setup != nil && len(setup.Environment) > 0 {
		environment := runner.EncodeEnvironment(setup.Environment)
		params.SetupEnvironment = s.cipher.Seal("tasks", task.ID, "environment", environment)
	}
	if setup != nil && setup.Cleanup != "" {
		params.Cleanup = s.cipher.Seal("tasks", task.ID, "cleanup", setup.Cleanup)
	}
	return q.CompleteInitialization(ctx, params)
}

func acceptingTask(ctx context.Context, q *db.Queries, request common.SubmitRequest) (db.Task, error) {
	task, err := q.GetTaskByID(ctx, request.TaskID)
	if err != nil {
		return task, err
	}
	t := request.Target
	matches := task.OriginRepository == t.Repository && task.OriginType == t.Type && task.OriginNumber == int64(t.Number)
	linked := t.Type == targetPull && task.SourceRepository == t.Repository && task.PullNumber.Valid &&
		task.PullNumber.Int64 == int64(t.Number)
	if !matches && !linked {
		return task, errNotFound
	}
	setStoredTaskLogAttrs(ctx, task)
	if err := checkTaskAdmission(ctx, q, task); err != nil {
		return task, err
	}
	if !task.InitializedAt.Valid && (task.InitialEventType != request.Event.Type || task.InitialEventID != request.Event.ID) {
		return task, errConflict
	}
	if task.InitializedAt.Valid && request.Setup != nil {
		return task, errConflict
	}
	return task, nil
}

func (s *Service) validSetup(setup *common.TaskSetup) bool {
	if strings.ContainsRune(setup.Cleanup, 0) || setup.Cleanup != "" && len(s.cfg.Cleanup.Command) == 0 {
		return false
	}
	for name, value := range setup.Environment {
		if !s.cfg.validSetupName(name) || len(value) > 32<<10 || strings.ContainsRune(value, 0) {
			return false
		}
	}
	return true
}

func findReceipt(ctx context.Context, q *db.Queries, request common.SubmitRequest, digest []byte) (common.ExecutionReceipt, error) {
	execution, err := q.GetExecutionByEvent(ctx, db.GetExecutionByEventParams{
		TargetRepository: request.Target.Repository,
		EventType:        request.Event.Type,
		EventID:          request.Event.ID,
	})
	if err != nil {
		return common.ExecutionReceipt{}, err
	}
	if !hmac.Equal(execution.Receipt, digest) {
		return common.ExecutionReceipt{}, errConflict
	}
	setTaskLogAttrs(ctx, execution.TaskID, execution.OriginRepository, execution.OriginType, execution.OriginNumber,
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
