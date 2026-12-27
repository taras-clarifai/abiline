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

var errControlMismatch = reject(errInvalidRequest, "control command or message does not match the triggering event")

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
	if err := s.validateTrigger(ctx, &request.Target, request.Event); err != nil {
		return err
	}
	if err := validateControl(request); err != nil {
		return err
	}
	if request.Command == common.ControlSkipped {
		detail := runnerSkipDetails[request.SkipReason]
		if request.SkipReason == "" {
			detail = s.missingCommand()
		}
		return s.skippedMention(ctx, request.Target, request.Event, verifiedControl{}, detail)
	}
	task, pinned, err := s.controlTarget(ctx, request)
	if err != nil {
		return err
	}
	verified, err := s.verifyControl(ctx, request)
	if err != nil {
		if s.cfg.GitLab == nil && (errors.Is(err, errStaleReview) || verified != (verifiedControl{})) {
			s.acknowledgeRejection(ctx, request.Target, request.Event, verified, err)
		}
		return err
	}
	var status string
	var interruption interruptResult
	if request.Command == common.ControlStatus {
		status, err = s.taskStatus(ctx, request.Target)
	} else {
		// GitHub timestamps have second precision. A stale event (one whose timestamp predates the
		// pinned run) is consumed without targeting a new run, even if that run ends during remote
		// verification: clearing the pin alone would make a stale restart indistinguishable from a
		// legitimate idle-task restart and re-run the just-finished execution.
		stale := pinned != nil && verified.at.Unix() < pinned.started.Unix()
		if stale {
			pinned = nil
		}
		interruption, err = s.interrupt(ctx, task, pinned, stale, request, verified)
	}
	if err != nil {
		if s.cfg.GitLab == nil {
			s.acknowledgeRejection(ctx, request.Target, request.Event, verified, err)
		}
		return err
	}
	if interruption.duplicate {
		s.replayFeedback(ctx, request.Target, request.Event)
		return nil
	}
	if !interruption.applied && request.Command != common.ControlStatus {
		status = interruption.ignoredReason(request.Command, task)
	}
	s.acknowledgeControl(ctx, request, verified, status, interruption.applied)
	return nil
}

func (result interruptResult) ignoredReason(command string, task db.Task) string {
	if result.detached {
		return "This PR or MR is no longer linked to the task. Post the command on the original issue."
	}
	switch command {
	case common.ControlStop:
		if result.superseded {
			return "I didn't stop OpenCode because a newer run is active. Post a new `task-stop` to stop it."
		}
		return "There is no active OpenCode run to stop."
	case common.ControlFinish:
		if task.ID == "" {
			return "There is no task to finish."
		}
		return "Cleanup is already in progress or complete."
	default:
		if result.superseded {
			return "No restart was queued because a newer OpenCode run is active. Post a new `task-restart` to restart it."
		}
		return "No restart was queued. There is no previous request for this task. Post a new work comment to start work."
	}
}

func (s *Service) controlTarget(ctx context.Context, request common.ControlRequest) (db.Task, *activeRun, error) {
	// Status reads the task and execution together after remote verification.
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
	s.setStoredTaskLogAttrs(ctx, task)
	if request.Command == common.ControlFinish {
		return task, nil, nil
	}
	// Pin the run before remote verification so a slow request cannot stop its successor.
	return task, s.currentRun(task.ID), nil
}

func validateControl(request common.ControlRequest) error {
	if request.SkipReason != "" && (request.Command != common.ControlSkipped || runnerSkipDetails[request.SkipReason] == "") {
		return reject(errInvalidRequest, "invalid skip reason")
	}
	if request.Event.Type == common.EventIssueOpened && request.Command != common.ControlSkipped {
		return reject(errInvalidRequest, "issue opening events cannot control a task")
	}
	switch request.Command {
	case common.ControlStatus, common.ControlStop, common.ControlFinish, common.ControlSkipped:
		if request.Message != "" || request.Context != "" {
			return reject(errInvalidRequest, "only restart accepts a message or context")
		}
	case common.ControlRestart:
		if strings.TrimSpace(request.Message) == "" && (request.Message != "" || request.Context != "") {
			return reject(errInvalidRequest, "omit both message and context to reuse the previous request")
		}
		if len(request.Message) > common.MaxMessageBytes || len(request.Context) > common.MaxContextBytes {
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
	detached   bool
}

// The worker may have replaced the linked review during remote verification.
func controlDetached(ctx context.Context, q *db.Queries, task db.Task, target common.Target) (bool, error) {
	if target.Type != targetPull || task.OriginType != targetIssue {
		return false, nil
	}
	current, err := taskForTarget(ctx, q, target)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	return current.ID != task.ID, nil
}

func (s *Service) interrupt(ctx context.Context, task db.Task, pinned *activeRun, stale bool, request common.ControlRequest, verified verifiedControl) (interruptResult, error) {
	var result interruptResult
	var targetErr error
	canRestart := task.InitializedAt.Valid
	if canRestart && request.Command == common.ControlRestart {
		targetErr = s.verifyRestartTarget(ctx, task, request, &verified.restartSource)
	}
	// Serialize control changes with OpenCode startup and the handoff to publication.
	s.runsMu.Lock()
	defer s.runsMu.Unlock()
	run := s.runs[task.ID]
	var replacement common.ExecutionReceipt
	err := s.taskQueueTransaction(ctx, task.ID, func(q *db.Queries) error {
		key := eventKey(request.Target, request.Event)
		rows, err := q.RecordControlEvent(ctx, db.RecordControlEventParams(key))
		result.duplicate = rows == 0
		if err != nil || result.duplicate || task.ID == "" {
			return err
		}
		result.detached, err = controlDetached(ctx, q, task, request.Target)
		if err != nil || result.detached {
			return err
		}
		// Finish applies to the whole task, including a run started during verification.
		if request.Command == common.ControlFinish {
			result.applied, err = markFinalizing(ctx, q, task.ID, common.ControlFinish, sql.NullInt64{})
			return err
		}
		if run != nil && run != pinned {
			result.superseded = true
			return nil
		}
		switch request.Command {
		case common.ControlStop:
			result.applied = run != nil && run.ctx.Err() == nil
		case common.ControlRestart:
			// A stale event predates the run captured before verification and must never re-trigger
			// work, regardless of whether that run is still active, has ended, or was replaced.
			if stale {
				result.superseded = true
				return nil
			}
			if pinned == nil && canRestart {
				if latest, qerr := q.GetTaskExecutionStatus(ctx, db.GetTaskExecutionStatusParams{
					TaskID:       task.ID,
					ExcludeEvent: eventManualPublish,
				}); qerr == nil && verified.at.Unix() < latest.CreatedAt {
					result.superseded = true
					return nil
				} else if qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
					return qerr
				}
			}
			if !canRestart {
				return nil
			}
			if targetErr != nil {
				return targetErr
			}
			replacement, result.applied, err = s.enqueueRestart(ctx, q, task.ID, pinned, request, verified)
		default:
			return reject(errInvalidRequest, "unsupported task interruption command")
		}
		if err != nil || !result.applied || run == nil {
			return err
		}
		// Commit the hold with the control event, before cancellation can interrupt shelving.
		return q.SetRequireCleanCheckout(ctx, db.SetRequireCleanCheckoutParams{
			ID:                   task.ID,
			RequireCleanCheckout: true,
		})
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
	if request.Command == common.ControlRestart {
		s.notifyWorker()
		s.notify()
	} else if request.Command == common.ControlFinish {
		s.notify()
	}
	return result, nil
}

func (s *Service) verifyRestartTarget(ctx context.Context, task db.Task, request common.ControlRequest, source *common.IssueSource) error {
	if err := s.verifyOriginIssue(ctx, task); err != nil {
		return err
	}
	if source.Repository != "" {
		if _, err := s.cfg.taskTag(task.Tag, source.Repository); err != nil {
			return err
		}
		// An earlier queued restart can switch away before this one runs.
		if err := s.verifySource(ctx, source); err != nil {
			return err
		}
		if source.Repository != task.SourceRepository {
			return nil
		}
	}
	head, err := s.verifyTaskPull(ctx, task)
	if err != nil {
		return reviewAdmissionError(task, request.Target.Type, err)
	}
	if request.Event.Type == eventPullReview && request.Event.HeadSHA != head {
		return errReviewHead
	}
	return nil
}

func (s *Service) enqueueRestart(ctx context.Context, q *db.Queries, taskID string, pinned *activeRun, request common.ControlRequest, verified verifiedControl) (common.ExecutionReceipt, bool, error) {
	submission := common.SubmitRequest{
		TaskID:  taskID,
		Target:  request.Target,
		Event:   request.Event,
		Message: request.Message,
		Context: request.Context,
	}
	if submission.Message == "" {
		var err error
		submission.Message, submission.Context, err = s.restartInput(ctx, q, taskID, pinned)
		if err != nil {
			return common.ExecutionReceipt{}, false, err
		}
	}
	digest, err := s.submissionDigest(submission)
	if err != nil {
		return common.ExecutionReceipt{}, false, err
	}
	return s.enqueue(ctx, q, submission, digest, verified)
}

func (s *Service) restartInput(ctx context.Context, q *db.Queries, taskID string, pinned *activeRun) (string, string, error) {
	var executionID string
	if pinned != nil {
		executionID = pinned.executionID
	} else {
		latest, err := q.GetTaskExecutionStatus(ctx, db.GetTaskExecutionStatusParams{
			TaskID:       taskID,
			ExcludeEvent: eventManualPublish,
		})
		if err != nil {
			return "", "", err
		}
		executionID = latest.ID
	}
	previous, err := q.GetExecutionByID(ctx, executionID)
	if err != nil {
		return "", "", err
	}
	return s.executionInput(previous)
}

type verifiedControl struct {
	body             string
	at               time.Time
	reviewID         string
	restartSource    common.IssueSource
	mergeBase        bool
	autoMerge        bool
	enableSubmodules bool
	initial          bool
}

func (v *verifiedControl) applyExecutionDirectives(directives mention.Directives) error {
	merge, err := directives.MergeBase()
	if err != nil {
		return reject(errInvalidRequest, err.Error())
	}
	v.mergeBase = merge
	return nil
}

func (s *Service) verifyControl(ctx context.Context, request common.ControlRequest) (verifiedControl, error) {
	target, event := request.Target, request.Event
	var head string
	if event.Type == eventPullReview {
		pull, err := s.getPull(ctx, target.Repository, target.Number)
		if err != nil {
			return verifiedControl{}, err
		}
		head = pull.sha
	}
	verified, err := s.verifyTrigger(ctx, target, event, head)
	if err != nil {
		return verified, err
	}
	command, message, directives := mention.Parse(verified.body, s.cfg.ControlBot, target.Type == targetIssue)
	if command != request.Command || message != request.Message {
		return verified, errControlMismatch
	}
	if command != common.ControlRestart {
		return verified, nil
	}
	if err := verified.applyExecutionDirectives(directives); err != nil || target.Type != targetIssue {
		return verified, err
	}
	repo, err := directives.Repository(s.cfg.validRepository)
	if err != nil {
		return verified, reject(errInvalidRequest, err.Error())
	}
	verified.restartSource.Repository = strings.ToLower(repo)
	return verified, nil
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
		execution, err = q.GetTaskExecutionStatus(ctx, db.GetTaskExecutionStatusParams{
			TaskID: task.ID,
		})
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
	s.setStoredTaskLogAttrs(ctx, task)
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
