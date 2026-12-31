package server

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
)

var (
	errLinkedPullClosed  = reject(errConflict, "the linked PR or MR is closed. Reopen it to continue")
	errLinkedPullMissing = reject(errNotFound, "the linked PR or MR was not found. Check server access")

	errPullNotOpen     = reject(errConflict, "pull request is not open")
	errPullIdentity    = reject(errConflict, "linked pull request repository or branch changed")
	errPullHeadInvalid = reject(errConflict, "pull request has an invalid head SHA")
	errBranchMoved     = reject(errPublicationInvalid, "branch head changed; retry after the remote updates")
	errBranchNotFound  = reject(errNotFound, "branch not found; check the branch and server token access")
	errHeadNotWritable = errors.New("Pull request head is not writable")
	errRepoArchived    = reject(errHeadNotWritable, "repository is archived")
	errRepoDisabled    = reject(errHeadNotWritable, "repository is disabled")
	errNoPushAccess    = reject(errHeadNotWritable, "missing repository push permission")
	errDefaultBranch   = reject(errHeadNotWritable, "pull request branch is the default branch")
	errProtectedBranch = reject(errHeadNotWritable, "pull request branch is protected")
	errAutoMergeActive = reject(errHeadNotWritable, "Disable auto-merge or remove the PR or MR from the merge queue before publishing")
)

func taskForTarget(ctx context.Context, q *db.Queries, t common.Target) (db.Task, error) {
	if t.Type == targetPull {
		return q.GetTaskByPull(ctx, db.GetTaskByPullParams{
			SourceRepository: t.Repository,
			PullNumber: sql.NullInt64{
				Int64: int64(t.Number),
				Valid: true,
			},
		})
	}
	return q.GetTaskByOrigin(ctx, db.GetTaskByOriginParams{
		OriginRepository: t.Repository,
		OriginType:       t.Type,
		OriginNumber:     int64(t.Number),
	})
}

func (s *Service) reservePull(ctx context.Context, request common.InitRequest, verified *verifiedControl) (common.InitResponse, error) {
	t := request.Target
	original, err := s.getPull(ctx, t.Repository, t.Number)
	if err != nil {
		return common.InitResponse{}, err
	}
	if err := validatePull(t, original); err != nil {
		return common.InitResponse{}, err
	}
	*verified, err = s.verifyWorkTrigger(ctx, t, request.Event, original.sha)
	if err != nil {
		return common.InitResponse{}, err
	}
	reply, err := s.reserveVerified(ctx, request, original)
	if err == nil && !*reply.Created {
		// Standalone init must check access even when no submission follows.
		err = s.verifyWritableHead(ctx, t.Repository, original.branch, original.sha)
	}
	return reply, err
}

func validatePull(t common.Target, original *pullRequest) error {
	switch {
	case original.state != "open":
		return errPullNotOpen
	case !strings.EqualFold(original.headRepo, t.Repository):
		return reject(errConflict, "pull request head must be in the same repository")
	case !validBranch(original.branch) || !validBranch(original.base) || original.branch == original.base:
		return reject(errConflict, "pull request requires distinct valid head and base branches")
	case !commitSHA.MatchString(original.sha):
		return errPullHeadInvalid
	}
	return nil
}

func (s *Service) reserveNewPull(ctx context.Context, request common.InitRequest, original *pullRequest) (common.InitResponse, error) {
	t := request.Target
	if err := s.verifyWritableHead(ctx, t.Repository, original.branch, original.sha); err != nil {
		return common.InitResponse{}, err
	}
	lock := s.admissionLock(t)
	lock.Lock()
	defer lock.Unlock()
	pull, err := s.getPull(ctx, t.Repository, t.Number)
	if err != nil {
		return common.InitResponse{}, err
	}
	if pull.state != "open" || !strings.EqualFold(pull.headRepo, t.Repository) ||
		pull.branch != original.branch || pull.sha != original.sha ||
		pull.base != original.base {
		return common.InitResponse{}, reject(errConflict, "pull request changed during reservation; retry with the current head")
	}
	return s.insertReservation(ctx, request, pull, false)
}

func (s *Service) verifyCurrentPull(ctx context.Context, task db.Task, pull *pullRequest) error {
	var err error
	switch {
	case task.OriginType == targetIssue && pull.state == "closed":
		err = errLinkedPullClosed
	case pull.state != "open":
		err = errPullNotOpen
	case !matchesPullIdentity(task, pull):
		err = errPullIdentity
	case !commitSHA.MatchString(pull.sha):
		err = errPullHeadInvalid
	default:
		return nil
	}
	s.logger.DebugContext(ctx, "linked pull request conflicts with task",
		"expected_state", "open", "actual_state", pull.state, "draft", pull.draft,
		"expected_sha", task.PublishedSha, "actual_sha", pull.sha,
		"expected_branch", task.Branch, "actual_branch", pull.branch,
		"expected_base_branch", task.BaseBranch, "actual_base_branch", pull.base,
		"expected_repository", task.SourceRepository, "actual_head_repository", pull.headRepo,
		"actual_base_repository", pull.baseRepo)
	return err
}

func (s *Service) verifyTaskTarget(ctx context.Context, task db.Task) (string, error) {
	s.logger.DebugContext(ctx, "verifying task target", "branch", task.Branch, "published_sha", task.PublishedSha)
	if err := s.verifyOriginIssue(ctx, task); err != nil {
		return "", err
	}
	return s.verifyTaskPull(ctx, task)
}

func (s *Service) getTaskPull(ctx context.Context, task db.Task) (*pullRequest, error) {
	pull, err := s.getPull(ctx, task.SourceRepository, int(task.PullNumber.Int64))
	if task.OriginType == targetIssue && errors.Is(err, errNotFound) {
		return nil, errLinkedPullMissing
	}
	return pull, err
}

// linkedPullOpen re-fetches the linked pull request to confirm it is still open.
// It gates ClearLinkedPullClosed during auto-merge publication: the publication's
// earlier observation may have raced with a close event, so a fresh fetch prevents
// wiping a genuine pr_closed latch while still clearing a stale one left by a
// close->reopen bounce (whose reopen event no provider path handles).
func (s *Service) linkedPullOpen(ctx context.Context, repository string, number int) (bool, error) {
	pull, err := s.getPull(ctx, repository, number)
	if err != nil {
		return false, err
	}
	return pull.state == "open", nil
}

func (s *Service) currentTaskHead(ctx context.Context, task db.Task) (string, error) {
	if !task.PullNumber.Valid {
		return "", nil
	}
	pull, err := s.getTaskPull(ctx, task)
	if err != nil {
		return "", err
	}
	if err := s.verifyCurrentPull(ctx, task, pull); err != nil {
		return "", err
	}
	s.clearLinkedPullClosed(ctx, task)
	return pull.sha, nil
}

func canReplaceClosedReview(task db.Task, targetType string) bool {
	return targetType == targetIssue && task.OriginType == targetIssue && task.SessionID == ""
}

// Admission can wait for cleanup. The worker must have a fresh workspace before replacing the branch.
func reviewAdmissionError(task db.Task, targetType string, err error) error {
	if targetType != targetIssue || !errors.Is(err, errLinkedPullClosed) {
		return err
	}
	if canReplaceClosedReview(task, targetType) || task.Lifecycle != lifecycleOpen || pastExpiry(task) {
		return nil
	}
	return err
}

func (s *Service) verifyTaskPull(ctx context.Context, task db.Task) (string, error) {
	head, err := s.currentTaskHead(ctx, task)
	if errors.Is(err, errLinkedPullClosed) {
		return "", reject(err, err.Error()+". To use a new branch instead, post `@"+s.cfg.ControlBot+" task-finish` on the issue, then request work there")
	}
	if err != nil || head == "" {
		return "", err
	}
	if err := s.verifyWritableHead(ctx, task.SourceRepository, task.Branch, head); err != nil {
		return "", err
	}
	return head, nil
}
