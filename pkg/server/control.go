package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
	"gitlab.com/intmaker/abiline/pkg/mention"
)

func (s *Service) controlTask(w http.ResponseWriter, r *http.Request) {
	var request common.ControlRequest
	if err := decodeRequest(w, r, &request); err != nil {
		s.respondError(w, r, err)
		return
	}
	if err := s.applyControl(r.Context(), request); err != nil {
		s.respondError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) applyControl(ctx context.Context, request common.ControlRequest) error {
	if err := validateTrigger(ctx, &request.Target, request.Event); err != nil {
		return err
	}
	if err := validateControl(request); err != nil {
		return err
	}
	task, pinned, err := s.controlTarget(ctx, request)
	if err != nil {
		return err
	}
	verified, err := s.verifyControl(ctx, request.Target, request.Event)
	if err != nil {
		return err
	}
	command, message, _ := mention.Parse(verified.body, s.cfg.ControlBot, request.Target.Type == targetIssue)
	if command != request.Command || message != request.Message {
		return reject(errInvalidRequest, "control command or message does not match the GitHub event")
	}
	var status string
	var interruption interruptResult
	if request.Command == common.ControlStatus {
		status, err = s.taskStatus(ctx, request.Target)
	} else {
		// GitHub timestamps have second precision. Consume stale events without targeting a new run.
		if pinned != nil && verified.at.Unix() < pinned.started.Unix() {
			pinned = nil
		}
		interruption, err = s.interrupt(ctx, task, pinned, request)
	}
	if err != nil || interruption.duplicate {
		return err
	}
	if request.Command == common.ControlRestart && !interruption.applied {
		switch {
		case task.ID != "" && task.Lifecycle != lifecycleOpen:
			status = "No restart was queued. This task is finishing or already finished and cannot be restarted."
		case interruption.superseded:
			status = "No restart was queued because a newer OpenCode run is active. Post a new `task-restart` with instructions to replace it."
		default:
			status = "No restart was queued. `task-restart` only replaces a running OpenCode request. Post a new work comment to queue work."
		}
	}
	s.acknowledgeControl(ctx, request, verified.reviewID, status, interruption.applied)
	return nil
}

func (s *Service) controlTarget(ctx context.Context, request common.ControlRequest) (db.Task, *activeRun, error) {
	// Status reads the task and execution together after GitHub verification.
	if request.Command == common.ControlStatus {
		return db.Task{}, nil, nil
	}
	task, err := s.admittedTask(ctx, request.Target)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return db.Task{}, nil, err
	}
	if task.ID == "" {
		return task, nil, nil
	}
	setStoredTaskLogAttrs(ctx, task)
	if request.Command == common.ControlFinish {
		return task, nil, nil
	}
	// Pin the run before GitHub verification so a slow request cannot stop its successor.
	return task, s.currentRun(task.ID), nil
}

func validateControl(request common.ControlRequest) error {
	if request.Event.Type == common.EventIssueOpened {
		return reject(errInvalidRequest, "issue opening events cannot control a task")
	}
	switch request.Command {
	case common.ControlStatus, common.ControlStop, common.ControlFinish:
		if request.Message != "" || request.Context != "" {
			return reject(errInvalidRequest, "only restart accepts a message or context")
		}
	case common.ControlRestart:
		if strings.TrimSpace(request.Message) == "" {
			return reject(errInvalidRequest, "restart requires a nonempty message")
		}
		if len(request.Message) > common.MaxGitHubMessageBytes || len(request.Context) > common.MaxGitHubContextBytes {
			return reject(errInvalidRequest, "restart message or context exceeds the size limit")
		}
	default:
		return reject(errInvalidRequest, "unknown task control command")
	}
	return nil
}

func (s *Service) currentRun(taskID string) *activeRun {
	s.runsMu.Lock()
	defer s.runsMu.Unlock()
	return s.runs[taskID]
}

type interruptResult struct {
	applied    bool
	duplicate  bool
	superseded bool
}

func (s *Service) interrupt(ctx context.Context, task db.Task, pinned *activeRun, request common.ControlRequest) (interruptResult, error) {
	var result interruptResult
	if pinned != nil && request.Command == common.ControlRestart {
		head, err := s.verifyTaskTarget(ctx, task)
		if err == nil && request.Event.Type == eventPullReview && request.Event.HeadSHA != head {
			err = errReviewHead
		}
		if err != nil && s.currentRun(task.ID) == pinned {
			return result, err
		}
	}
	// Serialize control changes with OpenCode startup and the handoff to publication.
	s.runsMu.Lock()
	defer s.runsMu.Unlock()
	run := s.runs[task.ID]
	var replacement common.ExecutionReceipt
	err := s.store.Transaction(ctx, func(q *db.Queries) error {
		rows, err := q.RecordControlEvent(ctx, db.RecordControlEventParams{
			TargetRepository: request.Target.Repository,
			EventType:        request.Event.Type,
			EventID:          request.Event.ID,
		})
		result.duplicate = rows == 0
		if err != nil || result.duplicate || task.ID == "" {
			return err
		}
		// Finish applies to the whole task, including a run started during verification.
		if request.Command == common.ControlFinish {
			result.applied = true
			return markFinalizing(ctx, q, task.ID, common.ControlFinish, sql.NullInt64{})
		}
		if run == nil || run.ctx.Err() != nil {
			return nil
		}
		if run != pinned {
			result.superseded = true
			return nil
		}
		switch request.Command {
		case common.ControlStop:
			result.applied = true
			return nil
		case common.ControlRestart:
			replacement, result.applied, err = s.enqueueRestart(ctx, q, task.ID, request)
			return err
		default:
			return reject(errInvalidRequest, "unsupported task interruption command")
		}
	})
	if err != nil {
		return result, err
	}
	if !result.applied {
		s.logger.InfoContext(ctx, "task control ignored", "command", request.Command, "duplicate", result.duplicate, "event_id", request.Event.ID)
		return result, nil
	}
	if run != nil {
		common.LogAttrs(ctx).ExecutionID = run.executionID
		s.logger.InfoContext(ctx, "stopping OpenCode", "command", request.Command, "replacement_id", replacement.ExecutionID)
		run.replacementID = replacement.ExecutionID
		run.cancel()
		delete(s.runs, task.ID)
	}
	if request.Command == common.ControlFinish {
		s.notify()
	}
	return result, nil
}

func (s *Service) enqueueRestart(ctx context.Context, q *db.Queries, taskID string, request common.ControlRequest) (common.ExecutionReceipt, bool, error) {
	submission := common.SubmitRequest{
		TaskID:  taskID,
		Target:  request.Target,
		Event:   request.Event,
		Message: request.Message,
		Context: request.Context,
	}
	digest, err := s.submissionDigest(submission)
	if err != nil {
		return common.ExecutionReceipt{}, false, err
	}
	return s.enqueue(ctx, q, submission, digest)
}

type verifiedControl struct {
	body     string
	at       time.Time
	reviewID string
}

func (s *Service) verifyControl(ctx context.Context, target common.Target, event common.TriggerEvent) (verifiedControl, error) {
	if event.Type == eventIssueComment {
		comment, err := s.verifiedComment(ctx, target, event)
		return verifiedControl{
			body: comment.GetBody(),
			at:   comment.GetCreatedAt().Time,
		}, err
	}
	pull, err := s.getPull(ctx, target.Repository, target.Number)
	if err != nil {
		return verifiedControl{}, err
	}
	review, err := s.verifiedReview(ctx, target.Repository, target.Number, event, pull.GetHead().GetSHA())
	return verifiedControl{
		body:     review.GetBody(),
		at:       review.GetSubmittedAt().Time,
		reviewID: review.GetNodeID(),
	}, err
}

func (s *Service) taskStatus(ctx context.Context, target common.Target) (string, error) {
	var task db.Task
	var execution db.GetTaskExecutionStatusRow
	s.runsMu.Lock()
	err := s.store.Transaction(ctx, func(q *db.Queries) error {
		var err error
		task, err = taskForTarget(ctx, q, target)
		if err != nil {
			return err
		}
		execution, err = q.GetTaskExecutionStatus(ctx, task.ID)
		return err
	})
	run := s.runs[task.ID]
	s.runsMu.Unlock()
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if task.ID == "" {
		return "No task is tracked for this issue or pull request.", nil
	}
	setStoredTaskLogAttrs(ctx, task)
	text := fmt.Sprintf("Task `%s` | Lifecycle: %s | Age: %s", task.ID, task.Lifecycle,
		time.Since(time.Unix(task.CreatedAt, 0)).Truncate(time.Second))
	if task.Effort == "" {
		text += " | Effort: " + common.DefaultEffort
	}
	if execution.ID == "" {
		return text + "\n\nAwaiting submission. OpenCode: inactive.", nil
	}
	end := time.Now().Unix()
	if execution.FinishedAt.Valid {
		end = execution.FinishedAt.Int64
	}
	elapsed := time.Duration(end-execution.CreatedAt) * time.Second
	agent := "inactive"
	if run != nil && run.executionID == execution.ID {
		agent = fmt.Sprintf("running for %s", time.Since(run.started).Truncate(time.Second))
	}
	return fmt.Sprintf("%s\n\nExecution `%s`: %s | Elapsed since submission: %s | OpenCode: %s.",
		text, execution.ID, execution.Status, elapsed, agent), nil
}
