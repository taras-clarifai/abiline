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
	s.logger.DebugContext(ctx, "preparing and validating publication candidate", "expected_sha", workspace.Expected)
	candidate, treeChanged, err := workspace.Candidate(ctx, execution.ID, secrets)
	if err != nil {
		s.logError(ctx, "candidate preparation failed", err)
		return false, safePhaseError(err, runner.ErrUnsafeChanges)
	}
	s.logger.DebugContext(ctx, "publication candidate checked", "candidate_sha", candidate, "tree_changed", treeChanged)
	if candidate == workspace.Expected {
		return false, nil
	}
	if !treeChanged {
		return false, s.recordWorkspaceHead(ctx, execution.TaskID, candidate)
	}
	params := db.RecordPublicationIntentParams{
		ID:           execution.ID,
		CandidateSha: candidate,
	}
	if summary != "" {
		params.Result = s.cipher.Seal("executions", execution.ID, "result", withAgentReport("Prepared a repository change.", summary))
	}
	rows, err := s.store.RecordPublicationIntent(ctx, params)
	if err := s.checkExecutionUpdate(ctx, "record publication intent", rows, err); err != nil {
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
	s.logger.DebugContext(ctx, "starting publication attempt", "attempt", execution.PublishAttempts+1,
		common.LogExecutionStatus, execution.Status, "publication_write", execution.PublicationWrite, "candidate_sha", execution.CandidateSha)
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
	if err != nil {
		return s.handlePublicationFailure(ctx, execution, now, previousWrite, err)
	}
	return s.recordPublicationResult(ctx, execution, result, now)
}

func (s *Service) handlePublicationFailure(ctx context.Context, execution db.ListPendingPublicationsRow, now int64, previousWrite string, err error) error {
	s.logPublicationError(ctx, "publication attempt failed", execution, err)
	if errors.Is(err, runner.ErrProcessActive) {
		return nil
	}
	branchConflict := errors.Is(err, runner.ErrRemoteChanged) || errors.Is(err, errBranchMoved) ||
		errors.Is(err, errBranchOwner) || errors.Is(err, errBranchGone)
	if ctx.Err() != nil && !branchConflict {
		return s.retryPublication(ctx, execution, now)
	}

	record, cancel := recordContext(ctx)
	task, stateErr := s.loadOpenTask(record, execution.TaskID)
	cancel()
	var detail string
	switch {
	case errors.Is(err, errConflict), errors.Is(stateErr, errConflict):
		if execution.PublicationWrite != "" {
			return s.startPublicationReconciliation(ctx, execution, now)
		}
		return s.finish(ctx, execution.ID, execution.TaskID, "cancelled", "", "Execution stopped before publication.")
	case stateErr != nil:
		return errors.Join(stateErr, s.retryPublication(ctx, execution, now))
	case errors.Is(err, errHeadNotWritable), errors.Is(err, runner.ErrPushRejected):
		detail = err.Error() + ". Changes were preserved."
	case errors.Is(err, errDraftRejected) && previousWrite != publicationDraft:
		detail = "GitHub refused draft creation. Changes were preserved."
	case execution.PublicationWrite == publicationDraft &&
		(errors.Is(err, errDraftRejected) || errors.Is(err, runner.ErrRemoteChanged)):
		return s.startPublicationReconciliation(ctx, execution, now)
	case branchConflict && task.PublishedSha == execution.CandidateSha:
		detail = "The branch changed after the push succeeded. The draft could not be confirmed."
	case branchConflict:
		execution.Error = s.cipher.Seal("executions", execution.ID, "error", branchConflictMessage(task, err))
		return s.startPublicationReconciliation(ctx, execution, now)
	case errors.Is(err, errPublicationInvalid), errors.Is(err, errStaleReview), errors.Is(err, errNotAllowed),
		errors.Is(err, runner.ErrWorkspaceIdentity), errors.Is(err, errNotFound):
		detail = "Publication rejected. Changes were preserved."
	case !retryableGitHub(err), execution.PublishAttempts+1 >= maxPublicationAttempts:
		if execution.PublicationWrite != "" {
			return s.startPublicationReconciliation(ctx, execution, now)
		}
		detail = "Publication could not be confirmed after retries. Changes were preserved."
	default:
		return s.retryPublication(ctx, execution, now)
	}
	return s.finish(ctx, execution.ID, execution.TaskID, "failed", "", detail)
}

func branchConflictMessage(task db.Task, cause error) string {
	switch {
	case errors.Is(cause, errBranchOwner):
		return errBranchOwner.Error()
	case errors.Is(cause, errBranchGone):
		return errBranchGone.Error()
	case task.PublishedSha == "":
		return runner.ErrBranchTaken.Error()
	default:
		return "The remote branch changed during publication."
	}
}

func (s *Service) finishBranchConflict(ctx context.Context, execution db.ListPendingPublicationsRow, now int64) error {
	if ctx.Err() != nil {
		return s.retryPublication(ctx, execution, now)
	}
	task, err := s.store.GetTaskByID(ctx, execution.TaskID)
	if err != nil {
		return errors.Join(err, s.retryPublication(ctx, execution, now))
	}
	detail, err := s.cipher.Open("executions", execution.ID, "error", execution.Error)
	if err != nil {
		return s.finish(ctx, execution.ID, task.ID, "failed", "", errTaskData.Error())
	}
	restore, cancel := context.WithTimeout(ctx, 2*time.Minute)
	ref, err := s.workspace(task).SaveConflict(restore, execution.ID, execution.CandidateSha)
	cancel()
	if err != nil {
		s.logError(ctx, "cannot restore workspace after branch conflict", err, "candidate_sha", execution.CandidateSha)
		if errors.Is(err, runner.ErrProcessActive) {
			return nil
		}
		if ctx.Err() != nil {
			return s.retryPublication(ctx, execution, now)
		}
		detail += " The controller preserved the commit for execution `" + execution.ID + "`. The workspace requires manual reconciliation."
	} else {
		detail += " Saved the prepared commit as `" + ref + "` in the task workspace."
		if task.Lifecycle == lifecycleOpen {
			detail += " When the branch is ready, post a new work comment to retry. Mention the saved ref to reapply those changes."
		}
	}
	return s.finish(ctx, execution.ID, task.ID, "failed", "", detail)
}

func (s *Service) startPublicationReconciliation(ctx context.Context, execution db.ListPendingPublicationsRow, now int64) error {
	s.logger.DebugContext(ctx, "switching to read-only publication reconciliation", "publication_write", execution.PublicationWrite)
	record, cancel := recordContext(ctx)
	rows, err := s.store.StartPublicationReconciliation(record, db.StartPublicationReconciliationParams{
		ID:    execution.ID,
		Error: execution.Error,
	})
	cancel()
	if err := s.checkExecutionUpdate(ctx, "start publication reconciliation", rows, err); err != nil {
		if execution.Error != nil {
			return errors.Join(err, s.finish(ctx, execution.ID, execution.TaskID, "failed", "",
				"Could not record the branch conflict. The workspace requires manual reconciliation."))
		}
		return errors.Join(err, s.retryPublication(ctx, execution, now))
	}
	s.notifyWorker()
	execution.PublishAttempts = 0
	return s.reconcilePublicationAttempt(ctx, execution, now)
}

func (s *Service) reconcilePublicationAttempt(ctx context.Context, execution db.ListPendingPublicationsRow, now int64) error {
	// A persisted conflict is terminal for remote writes, even if the remote moves back during recovery.
	if execution.Error != nil {
		return s.finishBranchConflict(ctx, execution, now)
	}
	attempt, cancel := context.WithTimeout(ctx, requestTimeout)
	result, err := s.reconcilePublication(attempt, execution)
	cancel()
	if err == nil {
		return s.recordPublicationResult(ctx, execution, result, now)
	}
	s.logPublicationError(ctx, "publication reconciliation failed", execution, err)
	switch {
	case errors.Is(err, runner.ErrProcessActive):
		return nil
	case ctx.Err() != nil:
		return s.retryPublication(ctx, execution, now)
	case errors.Is(err, errConflict):
		return s.finish(ctx, execution.ID, execution.TaskID, "cancelled", "", "Execution stopped before publication was confirmed.")
	case errors.Is(err, errPublicationInvalid), errors.Is(err, errPublicationPending) && execution.PublishAttempts+1 >= maxPublicationAttempts:
		return s.finish(ctx, execution.ID, execution.TaskID, "failed", "", "Publication could not be confirmed. Changes were preserved.")
	default:
		return s.retryPublication(ctx, execution, now)
	}
}

func (s *Service) logPublicationError(ctx context.Context, message string, execution db.ListPendingPublicationsRow, err error) {
	attrs := []any{"attempt", execution.PublishAttempts + 1, "publication_write", execution.PublicationWrite, "candidate_sha", execution.CandidateSha}
	switch {
	case errors.Is(err, errConflict):
		s.logger.DebugContext(ctx, "publication stopped", attrs...)
	case errors.Is(err, errPublicationPending):
		s.logger.DebugContext(ctx, "awaiting publication confirmation", attrs...)
	default:
		s.logError(ctx, message, err, attrs...)
	}
}

func (s *Service) retryPublication(ctx context.Context, execution db.ListPendingPublicationsRow, now int64) error {
	record, cancel := recordContext(ctx)
	defer cancel()
	after := max(now, time.Now().Unix()) + retrySeconds(execution.PublishAttempts)
	s.logger.DebugContext(ctx, "scheduling publication retry", "retry_at", time.Unix(after, 0), "publication_write", execution.PublicationWrite)
	return s.store.RetryPublication(record, db.RetryPublicationParams{
		ID:           execution.ID,
		PublishAfter: after,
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
	s.logger.DebugContext(ctx, "checking publication target", "branch", task.Branch, "published_sha", task.PublishedSha, "candidate_sha", candidate)
	if execution.PublicationWrite != "" {
		pushed, err := s.confirmPush(ctx, task, candidate)
		if err != nil {
			return publicationResult{}, err
		}
		if pushed {
			task.PublishedSha = candidate
		}
	}
	pull, err := s.verifiedPublicationTarget(ctx, task, candidate)
	if err != nil {
		return publicationResult{}, err
	}
	needsPush := task.PublishedSha != candidate
	s.logger.DebugContext(ctx, "publication target verified", "needs_push", needsPush, "needs_draft", pull == nil)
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
		s.logger.DebugContext(ctx, "refreshing pull request after push")
		pull, _, err = s.github.PullRequests.Get(ctx, owner, repo, pull.GetNumber())
	}
	if err != nil {
		return publicationResult{}, err
	}
	return confirmedPullResult(task, pull, candidate)
}

func (s *Service) verifiedPublicationTarget(ctx context.Context, task db.Task, candidate string) (*github.PullRequest, error) {
	if err := s.verifyOriginIssue(ctx, task); err != nil {
		return nil, err
	}
	pull, err := s.findPublicationPR(ctx, task)
	if err != nil {
		if !task.PullNumber.Valid && task.PublishedSha != candidate && errors.Is(err, errPublicationInvalid) {
			return nil, errBranchOwner
		}
		return nil, err
	}
	err = s.verifyPublicationHead(ctx, task, pull, candidate)
	if err == nil {
		return pull, nil
	}
	if errors.Is(err, errBranchNotFound) {
		// GitHub also returns 404 for insufficient access. Confirm deletion independently.
		head, gitErr := s.workspace(task).RemoteHead(ctx, s.cfg.GitHubPAT)
		if gitErr != nil {
			return nil, gitErr
		}
		if head == "" {
			return nil, errBranchGone
		}
	}
	if errors.Is(err, errConflict) && task.PullNumber.Valid {
		if err := s.requestFinalization(ctx, task.ID, pullClosed, sql.NullInt64{}); err != nil {
			s.logError(ctx, "cannot finalize closed pull request", err)
			return nil, errExecutionState
		}
	}
	return nil, err
}

func (s *Service) pushCandidate(ctx context.Context, task db.Task, execution *db.ListPendingPublicationsRow) error {
	if _, err := s.verifiedReview(ctx, execution.TargetRepository, int(execution.TargetNumber), common.TriggerEvent{
		Type:    execution.EventType,
		ID:      execution.EventID,
		HeadSHA: execution.ReviewedSha,
	}, task.PublishedSha); err != nil {
		return err
	}
	if err := s.authorizePublicationWrite(ctx, execution, publicationPush); err != nil {
		return err
	}
	s.logger.DebugContext(ctx, "pushing validated commit", "branch", task.Branch,
		"expected_sha", task.PublishedSha, "candidate_sha", execution.CandidateSha)
	if err := s.workspace(task).Push(ctx, s.cfg.GitHubPAT, execution.ID, execution.CandidateSha, task.PublishedSha); err != nil {
		return err
	}
	return s.recordPublishedHead(ctx, task.ID, execution.CandidateSha)
}

func (s *Service) authorizePublicationWrite(ctx context.Context, execution *db.ListPendingPublicationsRow, write string) error {
	params := db.AuthorizePublicationWriteParams{
		ID:               execution.ID,
		PublicationWrite: write,
	}
	rows, err := s.store.AuthorizePublicationWrite(ctx, params)
	if err := s.checkExecutionUpdate(ctx, "authorize publication write", rows, err); err != nil {
		return err
	}
	execution.PublicationWrite = write
	s.logger.DebugContext(ctx, "publication write authorized", "publication_write", write, "candidate_sha", execution.CandidateSha)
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
			s.logError(ctx, "cannot confirm linked pull request", err)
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
		s.logger.DebugContext(ctx, "push already recorded", "published_sha", task.PublishedSha)
		return true, nil
	}
	s.logger.DebugContext(ctx, "checking remote for previous push", "branch", task.Branch, "candidate_sha", candidate)
	head, err := s.workspace(task).RemoteHead(ctx, s.cfg.GitHubPAT)
	if err != nil || head != candidate {
		return false, err
	}
	return true, s.recordPublishedHead(ctx, task.ID, candidate)
}

func (s *Service) verifyPublicationHead(ctx context.Context, task db.Task, pull *github.PullRequest, candidate string) error {
	if pull == nil {
		if task.PublishedSha == "" {
			return nil
		}
		if task.PublishedSha != candidate {
			return s.verifyWritableHead(ctx, task.SourceRepository, task.Branch, task.PublishedSha)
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
		if !commitSHA.MatchString(head.GetSHA()) {
			return errPublicationInvalid
		}
		return errBranchMoved
	}
	return s.verifyWritableHead(ctx, task.SourceRepository, head.GetRef(), head.GetSHA())
}

func (s *Service) recordWorkspaceHead(ctx context.Context, taskID, head string) error {
	if err := s.store.RecordWorkspaceHead(ctx, db.RecordWorkspaceHeadParams{
		ID:          taskID,
		ExpectedSha: head,
	}); err != nil {
		s.logError(ctx, "cannot record workspace head", err)
		return errExecutionState
	}
	return nil
}

func (s *Service) recordPublishedHead(ctx context.Context, taskID, head string) error {
	ctx, cancel := recordContext(ctx)
	defer cancel()
	if err := s.store.RecordPushedHead(ctx, db.RecordPushedHeadParams{
		ID:  taskID,
		Sha: head,
	}); err != nil {
		s.logError(ctx, "cannot record published head", err, "published_sha", head)
		return errExecutionState
	}
	s.logger.DebugContext(ctx, "published head recorded", "published_sha", head)
	return nil
}

func (s *Service) createDraftPR(ctx context.Context, owner, repo string, task db.Task) (*github.PullRequest, error) {
	issue := fmt.Sprintf("%s#%d", task.OriginRepository, task.OriginNumber)
	s.logger.DebugContext(ctx, "creating draft pull request", "branch", task.Branch, "base_branch", task.BaseBranch)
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
	s.logError(ctx, "draft creation rejected, checking for existing pull request", err)
	pull, err = s.findPublicationPR(ctx, task)
	if err == nil && pull == nil {
		return nil, errDraftRejected
	}
	return pull, err
}

func (s *Service) findPublicationPR(ctx context.Context, task db.Task) (*github.PullRequest, error) {
	owner, repo, _ := strings.Cut(task.SourceRepository, "/")
	s.logger.DebugContext(ctx, "looking up publication pull request", "branch", task.Branch, "linked", task.PullNumber.Valid)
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
	if outcome.Status == "failed" {
		s.logger.ErrorContext(ctx, "publication recorded", common.LogExecutionStatus, outcome.Status,
			"error", "branch pushed but no pull request confirmed", "candidate_sha", execution.CandidateSha)
	} else {
		s.logger.InfoContext(ctx, "publication recorded", common.LogExecutionStatus, outcome.Status, "candidate_sha", execution.CandidateSha)
	}
	s.notify()
	s.notifyWorker()
	return nil
}
