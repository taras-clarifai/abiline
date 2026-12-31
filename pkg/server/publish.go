package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
	"gitlab.com/intmaker/abiline/pkg/runner"
)

var (
	errCandidate          = errors.New("Could not prepare or verify the changes for publication. Check the workspace and server logs before retrying.")
	errPublicationPending = errors.New("publication state has not settled")
	errPublicationInvalid = errors.New("publication identities no longer match")
	errPullRejected       = errors.New("provider rejected PR or MR creation")
)

const (
	maxPublicationAttempts = 5
	publicationPush        = "push"
	publicationPull        = "draft" // Persisted name for PR/MR creation, including ready requests.
	linkedPullClosedReason = "linked_pull_closed"
	branchMovedReason      = "The remote branch changed during publication."
)

type publicationResult struct {
	pullNumber         int
	pullClosed         bool
	autoMergeConfirmed bool
}

func (result publicationResult) failureReason(autoMerge bool) string {
	if result.pullNumber == 0 {
		return "The branch was pushed; no pull request was confirmed."
	}
	if autoMerge && !result.autoMergeConfirmed {
		return autoMergeUnconfirmed
	}
	return ""
}

func (s *Service) prepareCandidate(ctx context.Context, executionID string, workspace runner.Workspace,
	env executionEnvironment) (string, bool, error) {
	changed, err := workspace.HasChanges(ctx)
	if err != nil {
		s.logError(ctx, "workspace verification failed", err)
		return "", false, safePhaseError(err, errWorkspace)
	}
	s.logger.DebugContext(ctx, "workspace checked for changes", "changed", changed)
	if !changed {
		return workspace.Expected, false, nil
	}
	if err := s.hook(ctx, workspace, "before_publish", s.cfg.Hooks.BeforePublish, env.hooks); err != nil {
		return "", false, err
	}
	s.logger.DebugContext(ctx, "preparing and validating publication candidate", "expected_sha", workspace.Expected)
	secrets := s.secretValues(env.secrets, env.hooks, s.cfg.Environment.PublishableNames...)
	candidate, treeChanged, err := workspace.Candidate(ctx, executionID, s.cfg.GitToken, secrets)
	if err != nil {
		s.logError(ctx, "candidate preparation failed", err)
		return "", false, safePhaseError(err, errCandidate)
	}
	s.logger.DebugContext(ctx, "publication candidate checked", "candidate_sha", candidate, "tree_changed", treeChanged)
	return candidate, treeChanged, nil
}

func (s *Service) preparePublication(ctx context.Context, execution db.GetExecutionByIDRow, workspace runner.Workspace,
	state runner.WorkspaceState, env executionEnvironment, outcome agentOutcome) (bool, error) {
	candidate, treeChanged, err := s.prepareCandidate(ctx, execution.ID, workspace, env)
	if err != nil {
		return false, err
	}
	if !treeChanged && state.Incoming != "" {
		if err := workspace.VerifyEmptyRepair(ctx, state.Baseline, outcome.checkpoint.SHA); err != nil {
			s.logError(ctx, "cannot confirm local work survived branch repair", err)
			return false, safePhaseError(err, errRepairEmpty)
		}
	}
	if candidate == workspace.Expected {
		return false, nil
	}
	keepEmptyCommits := state.LocalCommits != 0 || execution.EventType == eventManualPublish
	if !treeChanged && !keepEmptyCommits {
		if err := workspace.DiscardHead(ctx); err != nil {
			s.logError(ctx, "cannot discard tree-unchanged candidate", err)
			return false, safePhaseError(err, errWorkspace)
		}
		return false, nil
	}
	params := db.RecordPublicationIntentParams{
		ID:           execution.ID,
		CandidateSha: candidate,
	}
	if outcome.summary != "" || outcome.checkpoint.Ref != "" {
		params.Result = s.cipher.Seal("executions", execution.ID, "result", outcome.report("Prepared a repository change."))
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
	s.setTaskLogAttrs(ctx, execution.TaskID, execution.OriginRepository, execution.OriginType, execution.OriginNumber,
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
	if execution.AutoMergeAttempted {
		return s.startPublicationReconciliation(ctx, execution, now)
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
	if execution.AutoMergeAttempted && !errors.Is(err, errAutoMergeTarget) {
		return s.startPublicationReconciliation(ctx, execution, now)
	}
	if errors.Is(err, errLinkedPullClosed) {
		return s.startConflictRecovery(ctx, execution, now, linkedPullClosedReason)
	}
	branchConflict := errors.Is(err, runner.ErrRemoteChanged) || errors.Is(err, errBranchMoved) ||
		errors.Is(err, errBranchOwner) || errors.Is(err, errBranchGone) || errors.Is(err, errLinkedPullMissing)
	if ctx.Err() != nil && !branchConflict {
		return s.retryPublication(ctx, execution, now)
	}

	record, cancel := recordContext(ctx)
	task, stateErr := s.loadOpenTask(record, execution.TaskID)
	cancel()
	pushed := task.PublishedSha == execution.CandidateSha
	var detail string
	switch {
	case errors.Is(err, errConflict), errors.Is(stateErr, errConflict):
		if execution.PublicationWrite != "" {
			return s.startPublicationReconciliation(ctx, execution, now)
		}
		return s.finish(ctx, execution.ID, execution.TaskID, "cancelled", "", "Execution stopped before publication.", false)
	case errors.Is(stateErr, errNotAllowed):
		detail = "Publication rejected. Changes were preserved."
	case stateErr != nil:
		return errors.Join(stateErr, s.retryPublication(ctx, execution, now))
	case errors.Is(err, errAutoMergeTarget):
		detail = errAutoMergeTarget.Error()
	case errors.Is(err, errHeadNotWritable), errors.Is(err, runner.ErrPushRejected):
		detail = err.Error() + ". Changes were preserved."
	case errors.Is(err, errPullRejected) && previousWrite != publicationPull:
		detail = "PR or MR creation was rejected. Changes were preserved."
	case execution.PublicationWrite == publicationPull &&
		(errors.Is(err, errPullRejected) || errors.Is(err, runner.ErrRemoteChanged)):
		return s.startPublicationReconciliation(ctx, execution, now)
	case pushed && errors.Is(err, errLinkedPullMissing):
		detail = "The branch was pushed but " + errLinkedPullMissing.Error() + "."
	case pushed && branchConflict:
		detail = "The branch changed after the push succeeded. The PR or MR could not be confirmed."
	case branchConflict:
		return s.startConflictRecovery(ctx, execution, now, unpublishedConflictMessage(task, err))
	case errors.Is(err, errPublicationInvalid), errors.Is(err, errStaleReview), errors.Is(err, errNotAllowed),
		errors.Is(err, runner.ErrWorkspaceIdentity), errors.Is(err, errNotFound):
		detail = "Publication rejected. Changes were preserved."
	case !s.retryable(err), execution.PublishAttempts+1 >= maxPublicationAttempts:
		if execution.PublicationWrite != "" {
			return s.startPublicationReconciliation(ctx, execution, now)
		}
		detail = "Publication could not be confirmed after retries. Changes were preserved."
	default:
		return s.retryPublication(ctx, execution, now)
	}
	return s.finish(ctx, execution.ID, execution.TaskID, "failed", "", detail, false)
}

func unpublishedConflictMessage(task db.Task, cause error) string {
	switch {
	case errors.Is(cause, errLinkedPullMissing):
		return "Publication stopped because " + errLinkedPullMissing.Error() + "."
	case errors.Is(cause, errBranchOwner):
		return errBranchOwner.Error()
	case errors.Is(cause, errBranchGone):
		return errBranchGone.Error()
	case task.PublishedSha == "":
		return runner.ErrBranchTaken.Error()
	default:
		return branchMovedReason
	}
}

func (s *Service) startConflictRecovery(ctx context.Context, execution db.ListPendingPublicationsRow, now int64, reason string) error {
	// Persist the conflict before restoring the checkout so a restart cannot retry the push.
	execution.Error = s.cipher.Seal("executions", execution.ID, "error", reason)
	return s.startPublicationReconciliation(ctx, execution, now)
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
		return s.finish(ctx, execution.ID, task.ID, "failed", "", errTaskData.Error(), false)
	}
	status := "failed"
	if detail == linkedPullClosedReason {
		status = "cancelled"
		detail = "Publication stopped because " + errLinkedPullClosed.Error() + "."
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
		if errors.Is(err, runner.ErrIgnoredFiles) && ref != "" {
			detail += " Abiline saved the prepared commit as `" + ref + "` and left it checked out. " + runner.ErrIgnoredFiles.Error()
		} else {
			detail += " The controller preserved the commit for execution `" + execution.ID + "`. The workspace requires manual reconciliation."
		}
	} else {
		canResume := detail == branchMovedReason && canRepairBranch(task, execution.EventType, execution.MergeBase)
		detail += " Saved the prepared commit as `" + ref + "` in the task workspace."
		if task.Lifecycle == lifecycleOpen && canResume {
			detail += " If the branch advanced normally, post a new work comment such as `@" + s.cfg.ControlBot +
				" continue` to reapply the changes. For rewritten history or a later retry, include the saved ref."
		} else if task.Lifecycle == lifecycleOpen {
			detail += " When the branch is ready, post a new work comment to retry. Mention the saved ref to reapply those changes."
		}
	}
	return s.finish(ctx, execution.ID, task.ID, status, "", detail, false)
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
				"Could not record the branch conflict. The workspace requires manual reconciliation.", false))
		}
		return errors.Join(err, s.retryPublication(ctx, execution, now))
	}
	s.notifyWorker()
	execution.PublishAttempts = 0
	return s.reconcilePublicationAttempt(ctx, execution, now)
}

func (s *Service) reconcilePublicationAttempt(ctx context.Context, execution db.ListPendingPublicationsRow, now int64) error {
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
		return s.finish(ctx, execution.ID, execution.TaskID, "cancelled", "", "Execution stopped before publication was confirmed.", false)
	case errors.Is(err, errPublicationInvalid), execution.PublishAttempts+1 >= maxPublicationAttempts:
		if execution.AutoMergeAttempted {
			return s.finish(ctx, execution.ID, execution.TaskID, "failed", "", autoMergeUnconfirmed, false)
		}
		return s.finish(ctx, execution.ID, execution.TaskID, "failed", "", "Publication could not be confirmed. Changes were preserved.", false)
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
	if execution.AutoMerge && pull != nil && execution.PublicationWrite != publicationPull {
		return publicationResult{}, errPublicationInvalid
	}
	needsPush := task.PublishedSha != candidate
	s.logger.DebugContext(ctx, "publication target verified", "needs_push", needsPush, "needs_pull", pull == nil)
	if needsPush {
		if err := s.pushCandidate(ctx, task, execution); err != nil {
			return publicationResult{}, err
		}
	}
	if pull == nil {
		if err := s.authorizePublicationWrite(ctx, execution, publicationPull); err != nil {
			return publicationResult{}, err
		}
		pull, err = s.createPublicationPR(ctx, task, !execution.AutoMerge)
	} else if needsPush && pull.sha != candidate {
		s.logger.DebugContext(ctx, "refreshing pull request after push")
		pull, err = s.getPull(ctx, task.SourceRepository, pull.number)
	}
	if err != nil {
		return publicationResult{}, err
	}
	result, err := confirmedPullResult(task, pull, execution)
	if err != nil || !execution.AutoMerge || result.autoMergeConfirmed || !pull.readyForAutoMerge() {
		return result, err
	}
	result.pullClosed, err = s.requestAutoMerge(ctx, task, execution, pull)
	result.autoMergeConfirmed = err == nil
	return result, err
}

func (s *Service) verifiedPublicationTarget(ctx context.Context, task db.Task, candidate string) (*pullRequest, error) {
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
		head, gitErr := s.workspace(task).RemoteHead(ctx, s.cfg.GitToken)
		if gitErr != nil {
			return nil, gitErr
		}
		if head == "" {
			return nil, errBranchGone
		}
	}
	if errors.Is(err, errConflict) && task.OriginType == targetPull {
		if err := s.requestFinalization(ctx, task.ID, pullClosed, sql.NullInt64{}); err != nil {
			s.logError(ctx, "cannot finalize closed pull request", err)
			return nil, errExecutionState
		}
	}
	return nil, err
}

func (s *Service) pushCandidate(ctx context.Context, task db.Task, execution *db.ListPendingPublicationsRow) error {
	reviewHead := task.PublishedSha
	if execution.MergeBase {
		// The controller already checked the reviewed head before advancing the branch.
		// Recheck the original review; the push guard checks the new published head.
		reviewHead = execution.ReviewedSha
	}
	if _, err := s.verifiedReview(ctx, execution.TargetRepository, int(execution.TargetNumber), common.TriggerEvent{
		Type:    execution.EventType,
		ID:      execution.EventID,
		HeadSHA: execution.ReviewedSha,
	}, reviewHead); err != nil {
		return err
	}
	if err := s.authorizePublicationWrite(ctx, execution, publicationPush); err != nil {
		return err
	}
	s.logger.DebugContext(ctx, "pushing validated commit", "branch", task.Branch,
		"expected_sha", task.PublishedSha, "candidate_sha", execution.CandidateSha)
	if err := s.workspace(task).Push(ctx, s.cfg.GitToken, execution.ID, execution.CandidateSha, task.PublishedSha); err != nil {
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
	if !task.PullNumber.Valid && execution.PublicationWrite != publicationPull {
		return publicationResult{}, nil
	}
	pull, err := s.findPublicationPR(ctx, task)
	if err != nil {
		if !s.retryable(err) || errors.Is(err, errNotFound) || errors.Is(err, errHeadNotWritable) {
			s.logError(ctx, "cannot confirm publication pull request", err)
			return publicationResult{}, errPublicationInvalid
		}
		return publicationResult{}, err
	}
	result, err := confirmedPullResult(task, pull, &execution)
	if err == nil && execution.AutoMergeAttempted && !result.autoMergeConfirmed && pull.readyForAutoMerge() && pull.sha == candidate {
		result.autoMergeConfirmed, err = s.autoMergeActive(ctx, pull)
	}
	return result, err
}

func confirmedPullResult(task db.Task, pull *pullRequest, execution *db.ListPendingPublicationsRow) (publicationResult, error) {
	if pull == nil {
		return publicationResult{}, errPublicationPending
	}
	if !matchesPullIdentity(task, pull) {
		return publicationResult{}, errPublicationInvalid
	}
	sameHead := pull.sha == execution.CandidateSha
	if !sameHead && !execution.AutoMerge {
		return publicationResult{}, errPublicationPending
	}
	return publicationResult{
		pullNumber:         pull.number,
		pullClosed:         pull.state == "closed",
		autoMergeConfirmed: sameHead && pull.autoMergeConfirmed(),
	}, nil
}

func (s *Service) confirmPush(ctx context.Context, task db.Task, candidate string) (bool, error) {
	if task.PublishedSha == candidate {
		s.logger.DebugContext(ctx, "push already recorded", "published_sha", task.PublishedSha)
		return true, nil
	}
	s.logger.DebugContext(ctx, "checking remote for previous push", "branch", task.Branch, "candidate_sha", candidate)
	head, err := s.workspace(task).RemoteHead(ctx, s.cfg.GitToken)
	if err != nil || head != candidate {
		return false, err
	}
	return true, s.recordPublishedHead(ctx, task.ID, candidate)
}

func (s *Service) verifyPublicationHead(ctx context.Context, task db.Task, pull *pullRequest, candidate string) error {
	if pull == nil {
		if task.PublishedSha == "" {
			return nil
		}
		if task.PublishedSha != candidate {
			return s.verifyWritableHead(ctx, task.SourceRepository, task.Branch, task.PublishedSha)
		}
		// A creation retry still needs the branch to point at the confirmed push.
		head, err := s.workspace(task).RemoteHead(ctx, s.cfg.GitToken)
		if err == nil && head != candidate {
			return runner.ErrRemoteChanged
		}
		return err
	}
	if !matchesPullIdentity(task, pull) {
		return errPublicationInvalid
	}
	if pull.state == "closed" {
		if task.OriginType == targetIssue && task.PullNumber.Valid && task.PublishedSha != candidate {
			return errLinkedPullClosed
		}
		return errConflict
	}
	if pull.state != "open" {
		return errPublicationInvalid
	}
	if task.PublishedSha == candidate {
		return nil
	}
	if pull.sha != task.PublishedSha && pull.sha != candidate {
		if !commitSHA.MatchString(pull.sha) {
			return errPublicationInvalid
		}
		return errBranchMoved
	}
	active, err := s.autoMergeActive(ctx, pull)
	if err != nil {
		return err
	}
	if active {
		return errAutoMergeActive
	}
	return s.verifyWritableHead(ctx, task.SourceRepository, pull.branch, pull.sha)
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

func publicationText(task db.Task) (title, body string) {
	issue := fmt.Sprintf("#%d", task.OriginNumber)
	if !strings.EqualFold(task.OriginRepository, task.SourceRepository) {
		issue = task.OriginRepository + issue
	}
	marker := "\n\n" + publicationMarker(task.ID)
	if task.KeepOpen {
		// GitLab also treats "Implement" in the MR title as a closing keyword.
		return "Work on " + issue, "Related to " + issue + marker
	}
	return "Implement " + issue, "Closes " + issue + marker
}

func (s *Service) createPublicationPR(ctx context.Context, task db.Task, draft bool) (*pullRequest, error) {
	s.logger.DebugContext(ctx, "creating pull request", "branch", task.Branch, "base_branch", task.BaseBranch, "draft", draft)
	title, body := publicationText(task)
	pull, err := s.createPull(ctx, task, title, body, draft)
	if !errors.Is(err, errPullRejected) {
		return pull, err
	}
	// A previous request may have created the pull before returning.
	s.logError(ctx, "creation rejected, checking for existing pull request", err)
	pull, err = s.findPublicationPR(ctx, task)
	if err == nil && pull == nil {
		return nil, errPullRejected
	}
	return pull, err
}

func (s *Service) findPublicationPR(ctx context.Context, task db.Task) (*pullRequest, error) {
	s.logger.DebugContext(ctx, "looking up publication pull request", "branch", task.Branch, "linked", task.PullNumber.Valid)
	if task.PullNumber.Valid {
		return s.getTaskPull(ctx, task)
	}
	pull, err := s.findPull(ctx, task)
	if err == nil && pull != nil && (!matchesPullIdentity(task, pull) || !strings.Contains(pull.body, publicationMarker(task.ID))) {
		return nil, errPublicationInvalid
	}
	return pull, err
}

func matchesPullIdentity(task db.Task, pull *pullRequest) bool {
	return pull.number > 0 && (!task.PullNumber.Valid || int64(pull.number) == task.PullNumber.Int64) &&
		pull.branch == task.Branch && pull.base == task.BaseBranch &&
		strings.EqualFold(pull.headRepo, task.SourceRepository) &&
		strings.EqualFold(pull.baseRepo, task.SourceRepository)
}

func publicationMarker(taskID string) string {
	return "<!-- abiline:task:" + taskID + " -->"
}

func (s *Service) recordPublicationResult(ctx context.Context, execution db.ListPendingPublicationsRow, result publicationResult, now int64) error {
	s.setTargetLogAttrs(common.LogAttrs(ctx), execution.SourceRepository, targetPull, int64(result.pullNumber))
	// Publication observed the linked PR open, so a stale pr_closed latch left by a
	// close->reopen bounce must be cleared before FinalizeClosedPullIfIdle runs. For
	// auto-merge executions the fetch and clear run inside the transaction so a closure
	// recorded during publication cannot be erased: the single DB connection serializes
	// this transaction against the closure handler's MarkLinkedPullClosed, so a closure
	// that races with the fetch blocks until the transaction commits, then sets its
	// marker after the clear. Only a marker that already predates the fetch is cleared,
	// and only if a fresh fetch confirms the PR is still open.
	// Tradeoff accepted per review: running the fetch inside the bounded recordContext
	// transaction (3s, see worker.go recordContext) rather than with the full 15s
	// requestTimeout means a slow provider, or a GitHub App token refresh during the
	// fetch that needs the same single connection (SetMaxOpenConns(1)), rolls the
	// publication back and reschedules it via RetryPublication. That reschedule does
	// not itself enforce maxPublicationAttempts: BeginPublicationAttempt already
	// incremented the attempt counter at the start of this attempt, and the limit is
	// only checked when publish() or reconcilePublication itself fails on a later
	// attempt. If reconciliation keeps succeeding but this lookup keeps timing out,
	// recordPublicationResult returns before that check, so retries can continue
	// without an enforced limit. A slow provider may time out again on the next
	// attempt, so recovery is not guaranteed. Moving the fetch outside the
	// transaction would restore the budget and free the connection but reintroduces
	// the closure-ordering race above, since MarkLinkedPullClosed sets
	// finalization_reason idempotently with no revision; guarding the clear needs a
	// schema migration plus regenerated sqlc, tracked as a separate follow-up.
	clearLinkedPull := execution.OriginType == targetIssue && result.pullNumber > 0 && !result.pullClosed
	ctx, cancel := recordContext(ctx)
	defer cancel()
	outcome := db.FinishExecutionParams{
		ID:     execution.ID,
		Status: "succeeded",
	}
	err := s.store.Transaction(ctx, func(q *db.Queries) error {
		pullNumber := sql.NullInt64{
			Int64: int64(result.pullNumber),
			Valid: true,
		}
		if result.pullNumber > 0 {
			if err := q.RecordAssociatedPull(ctx, db.RecordAssociatedPullParams{
				ID:         execution.TaskID,
				PullNumber: pullNumber,
			}); err != nil {
				return err
			}
		}
		if result.pullClosed && execution.OriginType == targetPull {
			if _, err := markFinalizing(ctx, q, execution.TaskID, pullClosed, sql.NullInt64{}); err != nil {
				return err
			}
		}
		if reason := result.failureReason(execution.AutoMerge); reason != "" {
			outcome.Status = "failed"
			outcome.Error = s.cipher.Seal("executions", execution.ID, "error", reason)
		}
		if execution.Result == nil {
			outcome.Result = s.cipher.Seal("executions", execution.ID, "result", "Published the validated commit.")
		}
		var err error
		switch {
		case execution.OriginType == targetIssue && result.pullClosed:
			err = q.MarkLinkedPullClosed(ctx, db.MarkLinkedPullClosedParams{
				ID:               execution.TaskID,
				SourceRepository: execution.SourceRepository,
				PullNumber:       pullNumber,
			})
		case clearLinkedPull:
			if execution.AutoMerge {
				task, taskErr := q.GetTaskByID(ctx, execution.TaskID)
				if taskErr != nil {
					return taskErr
				}
				if !task.FinalizationReason.Valid || task.FinalizationReason.String != pullClosed {
					break
				}
				verify, verifyCancel := context.WithTimeout(ctx, requestTimeout)
				open, fetchErr := s.linkedPullOpen(verify, execution.SourceRepository, result.pullNumber)
				verifyCancel()
				if fetchErr != nil {
					return fetchErr
				}
				if !open {
					break
				}
			}
			err = q.ClearLinkedPullClosed(ctx, db.ClearLinkedPullClosedParams{
				ID:               execution.TaskID,
				SourceRepository: execution.SourceRepository,
				PullNumber:       pullNumber,
			})
		}
		if err != nil {
			return err
		}
		return s.recordOutcome(ctx, q, execution.TaskID, outcome, false)
	})
	if err != nil {
		return errors.Join(err, s.retryPublication(ctx, execution, now))
	}
	if outcome.Status == "failed" {
		s.logger.ErrorContext(ctx, "publication recorded", common.LogExecutionStatus, outcome.Status,
			"pull_number", result.pullNumber, "auto_merge", execution.AutoMerge, "candidate_sha", execution.CandidateSha)
	} else {
		s.logger.InfoContext(ctx, "publication recorded", common.LogExecutionStatus, outcome.Status, "candidate_sha", execution.CandidateSha)
	}
	s.notify()
	s.notifyWorker()
	return nil
}
