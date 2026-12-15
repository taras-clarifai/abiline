package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/go-github/v93/github"
	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
	"gitlab.com/intmaker/abiline/pkg/runner"
)

var (
	errPublicationPending = errors.New("GitHub publication state has not settled")
	errPublicationInvalid = errors.New("publication identities no longer match")
	errDraftRejected      = errors.New("GitHub rejected draft creation")
)

const (
	maxPublicationAttempts = 5
	publicationPush        = "push"
	publicationDraft       = "draft"
)

type publicationResult struct {
	pullNumber int
	pullClosed bool
}

func (s *Service) stagePublication(ctx context.Context, execution db.GetExecutionByIDRow, workspace runner.Workspace, secrets []string, summary string) (bool, error) {
	candidate, treeChanged, err := workspace.Candidate(ctx, execution.ID, secrets)
	if err != nil {
		return false, safePhaseError(err, runner.ErrUnsafeChanges)
	}
	if candidate == workspace.Expected {
		return false, nil
	}
	if !treeChanged {
		if err := s.store.RecordWorkspaceHead(ctx, db.RecordWorkspaceHeadParams{
			ID:          execution.TaskID,
			ExpectedSha: candidate,
		}); err != nil {
			return false, errExecutionState
		}
		return false, nil
	}
	params := db.RecordPublicationIntentParams{
		ID:           execution.ID,
		CandidateSha: candidate,
	}
	if summary != "" {
		params.Result = s.cipher.Seal("executions", execution.ID, "result", withAgentReport("Prepared a repository change.", summary))
	}
	if err := checkExecutionUpdate(s.store.RecordPublicationIntent(ctx, params)); err != nil {
		return false, err
	}
	s.notify()
	return true, nil
}

func (s *Service) publishPending(ctx context.Context, now int64) error {
	executions, err := s.store.ListPendingPublications(ctx, now)
	if err != nil {
		return err
	}
	return runBatch(ctx, now, executions, s.publishAttempt)
}

func (s *Service) publishAttempt(ctx context.Context, execution db.ListPendingPublicationsRow, now int64) error {
	common.LogAttrs(ctx).ExecutionID = execution.ID
	setTaskLogAttrs(ctx, execution.TaskID, execution.OriginRepository, execution.OriginType, execution.OriginNumber,
		execution.SourceRepository, execution.PullNumber)
	if err := s.store.BeginPublicationAttempt(ctx, db.BeginPublicationAttemptParams{
		ID:                execution.ID,
		PublishBootID:     sql.NullString{String: s.bootID, Valid: true},
		SystemdInvocation: s.systemdInvocation,
	}); err != nil {
		return err
	}
	if execution.Status == "reconciling" {
		return s.reconcilePublicationAttempt(ctx, execution, now)
	}
	previousWrite := execution.PublicationWrite
	attempt, cancel := context.WithTimeout(ctx, 2*time.Minute)
	result, err := s.publish(attempt, &execution)
	cancel()
	switch {
	case err == nil:
		return s.recordPublicationResult(ctx, execution, result, now)
	case errors.Is(err, runner.ErrProcessActive):
		s.logger.ErrorContext(ctx, "publication requires reconciliation")
		return nil
	case ctx.Err() != nil:
		return s.retryPublication(ctx, execution, now)
	}

	_, stateErr := s.loadOpenTask(ctx, execution.TaskID)
	status := "failed"
	var detail string
	switch {
	case errors.Is(err, errConflict), errors.Is(stateErr, errConflict):
		if execution.PublicationWrite != "" {
			return s.startPublicationReconciliation(ctx, execution, now)
		}
		status, detail = "cancelled", "Target closed before publication."
	case stateErr != nil:
		return errors.Join(stateErr, s.retryPublication(ctx, execution, now))
	case errors.Is(err, errHeadNotWritable), errors.Is(err, runner.ErrPushRejected):
		detail = "GitHub refused the branch update. Changes were preserved."
	case errors.Is(err, errDraftRejected) && previousWrite != publicationDraft:
		detail = "GitHub refused draft creation. Changes were preserved."
	case execution.PublicationWrite == publicationDraft &&
		(errors.Is(err, errDraftRejected) || errors.Is(err, runner.ErrRemoteChanged)):
		return s.startPublicationReconciliation(ctx, execution, now)
	case errors.Is(err, errPublicationInvalid), errors.Is(err, errStaleReview), errors.Is(err, errNotAllowed),
		errors.Is(err, runner.ErrRemoteChanged),
		errors.Is(err, runner.ErrWorkspaceIdentity), errors.Is(err, errNotFound):
		detail = "Publication rejected. Changes were preserved."
	case !retryableGitHub(err), execution.PublishAttempts+1 >= maxPublicationAttempts:
		if execution.PublicationWrite != "" {
			return s.startPublicationReconciliation(ctx, execution, now)
		}
		detail = "Publication could not be confirmed after retries. Changes were preserved."
	default:
		s.logger.WarnContext(ctx, "will reconcile pending publication")
		return s.retryPublication(ctx, execution, now)
	}
	return s.finish(ctx, execution.ID, execution.TaskID, status, "", detail)
}

func (s *Service) startPublicationReconciliation(ctx context.Context, execution db.ListPendingPublicationsRow, now int64) error {
	record, cancel := recordContext(ctx)
	err := s.store.StartPublicationReconciliation(record, execution.ID)
	cancel()
	if err != nil {
		return errors.Join(err, s.retryPublication(ctx, execution, now))
	}
	s.notifyWorker()
	execution.PublishAttempts = 0
	return s.reconcilePublicationAttempt(ctx, execution, now)
}

func (s *Service) reconcilePublicationAttempt(ctx context.Context, execution db.ListPendingPublicationsRow, now int64) error {
	attempt, cancel := context.WithTimeout(ctx, requestTimeout)
	result, err := s.reconcilePublication(attempt, execution)
	cancel()
	switch {
	case err == nil:
		return s.recordPublicationResult(ctx, execution, result, now)
	case errors.Is(err, runner.ErrProcessActive):
		s.logger.ErrorContext(ctx, "publication requires reconciliation")
		return nil
	case ctx.Err() != nil:
		return s.retryPublication(ctx, execution, now)
	case errors.Is(err, errConflict):
		return s.finish(ctx, execution.ID, execution.TaskID, "cancelled", "", "Target closed before publication was confirmed.")
	case errors.Is(err, errPublicationInvalid), errors.Is(err, errPublicationPending) && execution.PublishAttempts+1 >= maxPublicationAttempts:
		return s.finish(ctx, execution.ID, execution.TaskID, "failed", "", "Publication could not be confirmed. Changes were preserved.")
	default:
		s.logger.WarnContext(ctx, "will retry publication reconciliation")
		return s.retryPublication(ctx, execution, now)
	}
}

func (s *Service) retryPublication(ctx context.Context, execution db.ListPendingPublicationsRow, now int64) error {
	record, cancel := recordContext(ctx)
	defer cancel()
	return s.store.RetryPublication(record, db.RetryPublicationParams{
		ID:           execution.ID,
		PublishAfter: max(now, time.Now().Unix()) + retrySeconds(execution.PublishAttempts),
	})
}

func (s *Service) publish(ctx context.Context, execution *db.ListPendingPublicationsRow) (publicationResult, error) {
	task, err := s.loadOpenTask(ctx, execution.TaskID)
	if err != nil {
		return publicationResult{}, err
	}
	if execution.PublishAttempts >= maxPublicationAttempts {
		return publicationResult{}, errPublicationPending
	}
	candidate := execution.CandidateSha
	if execution.PublicationWrite != "" {
		pushed, err := s.confirmPush(ctx, task, candidate)
		if err != nil {
			return publicationResult{}, err
		}
		if pushed {
			task.PublishedSha = candidate
		}
	}
	if err := s.verifyOriginIssue(ctx, task); err != nil {
		return publicationResult{}, err
	}
	pull, err := s.findPublicationPR(ctx, task)
	if err != nil {
		return publicationResult{}, err
	}
	err = s.verifyPublicationHead(ctx, task, pull, candidate)
	if errors.Is(err, errConflict) && task.PullNumber.Valid {
		if err := s.requestFinalization(ctx, task.ID, pullClosed, sql.NullInt64{}); err != nil {
			return publicationResult{}, errExecutionState
		}
	}
	if err != nil {
		return publicationResult{}, err
	}
	needsPush := task.PublishedSha != candidate
	if needsPush {
		if err := s.pushCandidate(ctx, task, execution); err != nil {
			return publicationResult{}, err
		}
	}
	owner, repo, _ := strings.Cut(task.SourceRepository, "/")
	if pull == nil {
		if err := s.authorizePublicationWrite(ctx, execution, publicationDraft); err != nil {
			return publicationResult{}, err
		}
		pull, err = s.createDraftPR(ctx, owner, repo, task)
	} else if needsPush && pull.GetHead().GetSHA() != candidate {
		pull, _, err = s.github.PullRequests.Get(ctx, owner, repo, pull.GetNumber())
	}
	if err != nil {
		return publicationResult{}, err
	}
	return confirmedPullResult(task, pull, candidate)
}

func (s *Service) pushCandidate(ctx context.Context, task db.Task, execution *db.ListPendingPublicationsRow) error {
	if err := s.verifyReview(ctx, execution.TargetRepository, int(execution.TargetNumber), common.TriggerEvent{
		Type:    execution.EventType,
		ID:      execution.EventID,
		HeadSHA: execution.ReviewedSha,
	}, task.PublishedSha); err != nil {
		return err
	}
	if err := s.authorizePublicationWrite(ctx, execution, publicationPush); err != nil {
		return err
	}
	if err := s.workspace(task).Push(ctx, s.cfg.GitHubPAT, execution.ID, execution.CandidateSha, task.PublishedSha); err != nil {
		return err
	}
	return s.recordPushedHead(ctx, task.ID, execution.CandidateSha)
}

func (s *Service) authorizePublicationWrite(ctx context.Context, execution *db.ListPendingPublicationsRow, write string) error {
	params := db.AuthorizePublicationWriteParams{
		ID:               execution.ID,
		PublicationWrite: write,
	}
	if err := checkExecutionUpdate(s.store.AuthorizePublicationWrite(ctx, params)); err != nil {
		return err
	}
	execution.PublicationWrite = write
	return nil
}

func (s *Service) reconcilePublication(ctx context.Context, execution db.ListPendingPublicationsRow) (publicationResult, error) {
	task, err := s.store.GetTaskByID(ctx, execution.TaskID)
	if err != nil {
		return publicationResult{}, err
	}
	candidate := execution.CandidateSha
	pushed, err := s.confirmPush(ctx, task, candidate)
	if err != nil {
		return publicationResult{}, err
	}
	if !pushed {
		if task.Lifecycle != lifecycleOpen {
			return publicationResult{}, errConflict
		}
		return publicationResult{}, errPublicationPending
	}
	if !task.PullNumber.Valid && execution.PublicationWrite != publicationDraft {
		return publicationResult{}, nil
	}
	pull, err := s.findPublicationPR(ctx, task)
	if err != nil {
		if task.PullNumber.Valid && !retryableGitHub(err) {
			return publicationResult{}, errPublicationInvalid
		}
		return publicationResult{}, err
	}
	return confirmedPullResult(task, pull, candidate)
}

func confirmedPullResult(task db.Task, pull *github.PullRequest, candidate string) (publicationResult, error) {
	if pull != nil && !matchesPullIdentity(task, pull) {
		return publicationResult{}, errPublicationInvalid
	}
	if pull == nil || pull.GetHead().GetSHA() != candidate {
		return publicationResult{}, errPublicationPending
	}
	return publicationResult{
		pullNumber: pull.GetNumber(),
		pullClosed: pull.GetState() == "closed",
	}, nil
}

func (s *Service) confirmPush(ctx context.Context, task db.Task, candidate string) (bool, error) {
	if task.PublishedSha == candidate {
		return true, nil
	}
	head, err := s.workspace(task).RemoteHead(ctx, s.cfg.GitHubPAT)
	if err != nil || head != candidate {
		return false, err
	}
	return true, s.recordPushedHead(ctx, task.ID, candidate)
}

func (s *Service) verifyPublicationHead(ctx context.Context, task db.Task, pull *github.PullRequest, candidate string) error {
	if pull == nil {
		if task.PublishedSha != candidate {
			return nil
		}
		// A draft retry still needs the branch to point at the confirmed push.
		head, err := s.workspace(task).RemoteHead(ctx, s.cfg.GitHubPAT)
		if err == nil && head != candidate {
			return runner.ErrRemoteChanged
		}
		return err
	}
	if !matchesPullIdentity(task, pull) {
		return errPublicationInvalid
	}
	if pull.GetState() == "closed" {
		return errConflict
	}
	if pull.GetState() != "open" {
		return errPublicationInvalid
	}
	head := pull.GetHead()
	if task.PublishedSha == candidate {
		return nil
	}
	if head.GetSHA() != task.PublishedSha && head.GetSHA() != candidate {
		return errPublicationInvalid
	}
	return s.verifyWritableHead(ctx, task.SourceRepository, head)
}

func (s *Service) recordPushedHead(ctx context.Context, taskID, head string) error {
	ctx, cancel := recordContext(ctx)
	defer cancel()
	if err := s.store.RecordPushedHead(ctx, db.RecordPushedHeadParams{
		ID:  taskID,
		Sha: head,
	}); err != nil {
		return errExecutionState
	}
	return nil
}

func (s *Service) createDraftPR(ctx context.Context, owner, repo string, task db.Task) (*github.PullRequest, error) {
	issue := fmt.Sprintf("%s#%d", task.OriginRepository, task.OriginNumber)
	pull, _, err := s.github.PullRequests.Create(ctx, owner, repo, github.CreatePullRequest{
		Title: github.Ptr("Implement " + issue),
		Body:  github.Ptr("Refs " + issue + "\n\n" + publicationMarker(task.ID)),
		Base:  task.BaseBranch,
		Head:  task.Branch,
		Draft: github.Ptr(true),
	})
	response, ok := errors.AsType[*github.ErrorResponse](err)
	if !ok || response.Response == nil || response.Response.StatusCode != http.StatusUnprocessableEntity {
		return pull, err
	}
	// A previous request may have created the pull before returning.
	pull, err = s.findPublicationPR(ctx, task)
	if err == nil && pull == nil {
		return nil, errDraftRejected
	}
	return pull, err
}

func (s *Service) findPublicationPR(ctx context.Context, task db.Task) (*github.PullRequest, error) {
	owner, repo, _ := strings.Cut(task.SourceRepository, "/")
	if task.PullNumber.Valid {
		pull, _, err := s.github.PullRequests.Get(ctx, owner, repo, int(task.PullNumber.Int64))
		return pull, err
	}
	options := &github.PullRequestListOptions{
		State: "all",
		Head:  owner + ":" + task.Branch,
	}
	var matched *github.PullRequest
	for pull, err := range s.github.PullRequests.ListIter(ctx, owner, repo, options) {
		if err != nil {
			return nil, err
		}
		if matched != nil || !strings.Contains(pull.GetBody(), publicationMarker(task.ID)) || !matchesPullIdentity(task, pull) {
			return nil, errPublicationInvalid
		}
		matched = pull
	}
	return matched, nil
}

func matchesPullIdentity(task db.Task, pull *github.PullRequest) bool {
	return pull.GetNumber() > 0 && (!task.PullNumber.Valid || int64(pull.GetNumber()) == task.PullNumber.Int64) &&
		pull.GetHead().GetRef() == task.Branch && pull.GetBase().GetRef() == task.BaseBranch &&
		strings.EqualFold(pull.GetHead().GetRepo().GetFullName(), task.SourceRepository) &&
		strings.EqualFold(pull.GetBase().GetRepo().GetFullName(), task.SourceRepository)
}

func publicationMarker(taskID string) string {
	return "<!-- abiline:task:" + taskID + " -->"
}

func (s *Service) recordPublicationResult(ctx context.Context, execution db.ListPendingPublicationsRow, result publicationResult, now int64) error {
	setGitHubTarget(common.LogAttrs(ctx), execution.SourceRepository, targetPull, int64(result.pullNumber))
	ctx, cancel := recordContext(ctx)
	defer cancel()
	outcome := db.FinishExecutionParams{
		ID:     execution.ID,
		Status: "succeeded",
	}
	err := s.store.Transaction(ctx, func(q *db.Queries) error {
		if result.pullNumber > 0 {
			if err := q.RecordAssociatedPull(ctx, db.RecordAssociatedPullParams{
				ID:         execution.TaskID,
				PullNumber: sql.NullInt64{Int64: int64(result.pullNumber), Valid: true},
			}); err != nil {
				return err
			}
		}
		if result.pullClosed {
			if err := markFinalizing(ctx, q, execution.TaskID, pullClosed, sql.NullInt64{}); err != nil {
				return err
			}
		}
		if result.pullNumber == 0 {
			outcome.Status = "failed"
			outcome.Error = s.cipher.Seal("executions", execution.ID, "error", "The branch was pushed; no pull request was confirmed.")
		}
		if execution.Result == nil {
			outcome.Result = s.cipher.Seal("executions", execution.ID, "result", "Published the validated commit.")
		}
		return s.recordOutcome(ctx, q, execution.TaskID, outcome)
	})
	if err != nil {
		return errors.Join(err, s.retryPublication(ctx, execution, now))
	}
	s.logger.InfoContext(ctx, "publication recorded", common.LogExecutionStatus, outcome.Status)
	s.notify()
	s.notifyWorker()
	return nil
}
