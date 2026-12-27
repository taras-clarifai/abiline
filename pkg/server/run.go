package server

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"syscall"

	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
	"gitlab.com/intmaker/abiline/pkg/mention"
)

const eventIssueRun = "issue_run"

var (
	errRunReviewOpen  = errors.New("Skipped this run because the linked PR or MR is open.")
	errRunUnpublished = errors.New("Skipped this run because the workspace has unpublished changes. Finish or set aside that work before retrying.")
)

func (c *Controller) runIssue(w http.ResponseWriter, r *http.Request) {
	var request common.RunRequest
	if err := decodeRequest(w, r, &request); err != nil {
		c.services[0].respondError(w, r, err)
		return
	}
	hasProjectID := request.ProjectID > 0
	hasRepository := request.Repository != ""
	if request.Issue <= 0 || request.RunID <= 0 || request.ProjectID < 0 || hasProjectID == hasRepository {
		c.services[0].respondError(w, r, reject(errInvalidRequest, "provide a repository or GitLab project ID, issue number and CI run ID"))
		return
	}
	for _, s := range c.services {
		isGitLab := s.cfg.GitLab != nil
		if isGitLab != hasProjectID {
			continue
		}
		ctx := r.Context()
		receipt, err := s.runIssue(ctx, request)
		switch {
		case errors.Is(err, errSessionBusy), errors.Is(err, errRunReviewOpen), err == nil && receipt.ExecutionID == "":
			w.WriteHeader(http.StatusNoContent)
		case err != nil:
			s.respondError(w, r, err)
		default:
			fields := common.LogAttrs(ctx)
			fields.TaskID = receipt.TaskID
			fields.ExecutionID = receipt.ExecutionID
			s.logger.InfoContext(ctx, "issue run accepted", "run_id", request.RunID)
			common.WriteJSON(w, http.StatusAccepted, receipt)
		}
		return
	}
	c.services[0].respondError(w, r, reject(errInvalidRequest, "requested provider is not configured"))
}

func (s *Service) runIssue(ctx context.Context, run common.RunRequest) (common.ExecutionReceipt, error) {
	var empty common.ExecutionReceipt
	target := common.Target{
		Repository: run.Repository,
		Type:       targetIssue,
		Number:     run.Issue,
	}
	if g, ok := s.provider.(*gitLabHost); ok {
		var err error
		ctx, target.Repository, err = g.eventRepository(ctx, run.ProjectID)
		if err != nil {
			return empty, err
		}
	}
	if err := s.validateRequestTarget(ctx, &target); err != nil {
		return empty, err
	}
	event := common.TriggerEvent{
		Type: eventIssueRun,
		ID:   fmt.Sprintf("%d:%d", run.Issue, run.RunID),
	}
	lock := s.admissionLock(target)
	lock.Lock()
	defer lock.Unlock()

	// A CI job retry refers to the accepted request even if the description has changed.
	prior, err := s.store.GetExecutionByEvent(ctx, eventKey(target, event))
	if err == nil {
		if prior.AutoMerge != run.AutoMerge {
			return empty, reject(errConflict, "this CI run was already accepted with a different auto-merge setting")
		}
		return queuedReceipt(prior.TaskID, prior.ID), nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return empty, err
	}
	task, err := taskForTarget(ctx, s.store.Queries, target)
	if err == nil {
		if err := checkRunIdle(ctx, s.store.Queries, task); err != nil {
			return empty, err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return empty, err
	}
	issue, err := s.issue(ctx, target.Repository, target.Number)
	if err != nil || issue.state == "closed" {
		return empty, err
	}
	if err := s.authorizeIssueDescription(ctx, issue); err != nil {
		return empty, err
	}
	if run.AutoMerge && hasUnlinkedBranch(task) {
		return empty, reject(errConflict, "a previous run pushed a branch without a linked PR or MR; review that work before using auto-merge")
	}
	message, directives, _ := mention.ParseIssueBody(issue.body, s.cfg.ControlBot)
	keepOpen, err := directives.KeepOpen()
	if err != nil || !keepOpen || message == "" {
		return empty, reject(errInvalidRequest, "issue description must contain a request and one abi-keep-open: true line")
	}
	if len(message) > common.MaxMessageBytes {
		return empty, reject(errInvalidRequest, "request exceeds the 8 KiB message limit")
	}
	return s.queueIssueRun(ctx, task, common.SubmitRequest{
		Target:  target,
		Event:   event,
		Message: message,
	}, directives, run)
}

// Only a new task needs a reservation.
func (s *Service) runReservation(ctx context.Context, task db.Task, reservation common.InitRequest, directives mention.Directives) (db.ReserveTaskParams, error) {
	var empty db.ReserveTaskParams
	if s.cfg.GitLab != nil {
		reservation.Submodules = s.cfg.GitLab.Submodules
	}
	if err := directives.Apply(&reservation, common.IssueSource{}, s.cfg.validRepository); err != nil {
		return empty, reject(errInvalidRequest, err.Error())
	}
	if task.ID != "" {
		if err := s.checkRunPull(ctx, task); err != nil {
			return empty, err
		}
		if len(directives.Repos) != 0 && !strings.EqualFold(directives.Repos[0], task.SourceRepository) {
			return empty, reject(errConflict, "abi-repo differs from the existing task; switch repositories with task-restart")
		}
		return empty, nil
	}
	if _, ok := s.cfg.TaskTags[reservation.Tag]; reservation.Tag != "" && !ok {
		return empty, reject(errInvalidRequest, "unknown task tag")
	}
	if err := s.verifyNewIssueSource(ctx, reservation); err != nil {
		return empty, err
	}
	return s.reservationParams(reservation, nil, true)
}

func (s *Service) queueIssueRun(ctx context.Context, task db.Task, request common.SubmitRequest, directives mention.Directives, run common.RunRequest) (common.ExecutionReceipt, error) {
	var empty common.ExecutionReceipt
	verified := verifiedControl{
		autoMerge:        run.AutoMerge,
		enableSubmodules: s.cfg.GitLab == nil && run.Submodules && task.ID != "" && !task.Submodules,
	}
	if err := verified.applyExecutionDirectives(directives); err != nil {
		return empty, err
	}
	params, err := s.runReservation(ctx, task, common.InitRequest{
		Target:     request.Target,
		Event:      request.Event,
		Submodules: run.Submodules,
	}, directives)
	if err != nil {
		return empty, err
	}
	request.TaskID = cmp.Or(task.ID, params.ID)
	digest, err := s.submissionDigest(request)
	if err != nil {
		return empty, err
	}
	var receipt common.ExecutionReceipt
	err = s.issueRunTransaction(ctx, task, func(q *db.Queries, cleanup bool) error {
		if params.ID != "" {
			rows, err := q.ReserveTask(ctx, params)
			if err != nil {
				return err
			}
			if rows != 1 {
				return errConflict
			}
		} else if err := prepareIssueRun(ctx, q, task, cleanup); err != nil {
			return err
		}
		var err error
		receipt, _, err = s.enqueue(ctx, q, request, digest, verified)
		return err
	})
	if err == nil {
		s.notifyWorker()
		s.notify()
	}
	return receipt, err
}

func (s *Service) issueRunTransaction(ctx context.Context, task db.Task, apply func(q *db.Queries, cleanup bool) error) error {
	hasCheckout := task.ID != "" && task.Lifecycle == lifecycleOpen && task.SessionID != ""
	if !task.PullNumber.Valid || !hasCheckout {
		return s.taskQueueTransaction(ctx, task.ID, func(q *db.Queries) error {
			return apply(q, false)
		})
	}

	// A missed close webhook left a checkout. Exclude other admissions while Git checks it outside SQLite.
	lock, err := s.cfg.lockTask(task.ID, syscall.LOCK_EX)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := checkRunIdle(ctx, s.store.Queries, task); err != nil {
		return err
	}
	changed, err := s.workspace(task).HasChanges(ctx)
	if err != nil {
		s.logError(ctx, "cannot inspect closed review workspace", err)
		return safePhaseError(err, errWorkspace)
	}
	return s.queueTransaction(ctx, func(q *db.Queries) error {
		return apply(q, !changed)
	})
}

func (s *Service) checkRunPull(ctx context.Context, task db.Task) error {
	if !task.PullNumber.Valid {
		return nil
	}
	pull, err := s.getTaskPull(ctx, task)
	if err != nil {
		return err
	}
	if pull.state == "open" {
		s.clearLinkedPullClosed(ctx, task)
		return errRunReviewOpen
	}
	if pull.state != "closed" {
		return errConflict
	}
	return nil
}

func (s *Service) clearLinkedPullClosed(ctx context.Context, task db.Task) {
	if err := s.store.ClearLinkedPullClosed(ctx, db.ClearLinkedPullClosedParams{
		ID:               task.ID,
		SourceRepository: task.SourceRepository,
		PullNumber:       task.PullNumber,
	}); err != nil {
		s.logError(ctx, "cannot clear linked pull closure marker", err)
	}
}

func (s *Service) prepareRunBranch(ctx context.Context, task db.Task) error {
	// The review may have reopened while the run waited for cleanup.
	if err := s.checkRunPull(ctx, task); err != nil {
		return err
	}
	// Admission only retained the closed review's checkout if it contained local work.
	if task.SessionID != "" {
		return errRunUnpublished
	}
	return s.replaceClosedIssueBranch(ctx, task)
}

func checkRunIdle(ctx context.Context, q *db.Queries, task db.Task) error {
	if awaitingInitialSubmission(task) {
		return errSessionBusy
	}
	session, err := q.GetTaskSession(ctx, task.ID)
	if err != nil {
		return err
	}
	if session.Busy {
		return errSessionBusy
	}
	return nil
}

func prepareIssueRun(ctx context.Context, q *db.Queries, task db.Task, cleanup bool) error {
	current, err := q.GetTaskByID(ctx, task.ID)
	if err != nil {
		return err
	}
	if current.PullNumber != task.PullNumber || current.SourceRepository != task.SourceRepository ||
		current.SessionID != task.SessionID || current.ExpectedSha != task.ExpectedSha {
		return errSessionBusy
	}
	if err := checkRunIdle(ctx, q, current); err != nil {
		return err
	}
	if !current.KeepOpen {
		if err := q.EnableKeepOpen(ctx, task.ID); err != nil {
			return err
		}
	}
	// Recover a missed close webhook before replacing the branch in the worker.
	if cleanup {
		return requestLinkedPullCleanup(ctx, q, current)
	}
	return nil
}
