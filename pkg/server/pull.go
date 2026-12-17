package server

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/google/go-github/v93/github"
	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
)

var (
	errPullNotOpen     = reject(errConflict, "pull request is not open")
	errPullIdentity    = reject(errConflict, "linked pull request repository or branch changed")
	errPullHeadInvalid = reject(errConflict, "pull request has an invalid head SHA")
	errBranchMoved     = reject(errPublicationInvalid, "branch head changed; retry after GitHub updates")
	errBranchNotFound  = reject(errNotFound, "GitHub could not find the branch; check the branch and server token access")
	errHeadNotWritable = errors.New("Pull request head is not writable")
	errRepoArchived    = reject(errHeadNotWritable, "repository is archived")
	errRepoDisabled    = reject(errHeadNotWritable, "repository is disabled")
	errNoPushAccess    = reject(errHeadNotWritable, "missing repository push permission")
	errDefaultBranch   = reject(errHeadNotWritable, "pull request branch is the default branch")
	errProtectedBranch = reject(errHeadNotWritable, "pull request branch is protected")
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

func (s *Service) reservePull(ctx context.Context, request common.InitRequest) (common.InitResponse, error) {
	t := request.Target
	pull, err := s.getPull(ctx, t.Repository, t.Number)
	if err != nil {
		return common.InitResponse{}, err
	}
	head, base := pull.GetHead(), pull.GetBase()
	switch {
	case pull.GetState() != "open":
		return common.InitResponse{}, errPullNotOpen
	case !strings.EqualFold(head.GetRepo().GetFullName(), t.Repository):
		return common.InitResponse{}, reject(errConflict, "pull request head must be in the same repository")
	case !validBranch(head.GetRef()) || !validBranch(base.GetRef()) || head.GetRef() == base.GetRef():
		return common.InitResponse{}, reject(errConflict, "pull request requires distinct valid head and base branches")
	case !commitSHA.MatchString(head.GetSHA()):
		return common.InitResponse{}, errPullHeadInvalid
	}
	if err := s.verifyTrigger(ctx, t, request.Event, head.GetSHA()); err != nil {
		return common.InitResponse{}, err
	}
	if err := s.verifyWritableHead(ctx, t.Repository, head.GetRef(), head.GetSHA()); err != nil {
		return common.InitResponse{}, err
	}
	reply, err := s.existingReservation(ctx, request, pull)
	if !errors.Is(err, sql.ErrNoRows) {
		return reply, err
	}

	lock := s.admissionLock(t)
	lock.Lock()
	defer lock.Unlock()
	pull, err = s.getPull(ctx, t.Repository, t.Number)
	if err != nil {
		return common.InitResponse{}, err
	}
	if pull.GetState() != "open" || !strings.EqualFold(pull.GetHead().GetRepo().GetFullName(), t.Repository) ||
		pull.GetHead().GetRef() != head.GetRef() || pull.GetHead().GetSHA() != head.GetSHA() ||
		pull.GetBase().GetRef() != base.GetRef() {
		return common.InitResponse{}, reject(errConflict, "pull request changed during reservation; retry with the current head")
	}
	return s.insertReservation(ctx, request, pull)
}

func (s *Service) verifyCurrentPull(ctx context.Context, task db.Task, pull *github.PullRequest) error {
	head, base := pull.GetHead(), pull.GetBase()
	var err error
	switch {
	case pull.GetState() != "open":
		err = errPullNotOpen
	case !matchesPullIdentity(task, pull):
		err = errPullIdentity
	case !commitSHA.MatchString(head.GetSHA()):
		err = errPullHeadInvalid
	default:
		return nil
	}
	s.logger.DebugContext(ctx, "linked pull request conflicts with task",
		"expected_state", "open", "actual_state", pull.GetState(), "draft", pull.GetDraft(),
		"expected_sha", task.PublishedSha, "actual_sha", head.GetSHA(),
		"expected_branch", task.Branch, "actual_branch", head.GetRef(),
		"expected_base_branch", task.BaseBranch, "actual_base_branch", base.GetRef(),
		"expected_repository", task.SourceRepository, "actual_head_repository", head.GetRepo().GetFullName(),
		"actual_base_repository", base.GetRepo().GetFullName())
	return err
}

func (s *Service) getPull(ctx context.Context, repository string, number int) (*github.PullRequest, error) {
	s.logger.DebugContext(ctx, "fetching pull request")
	owner, repo, _ := strings.Cut(repository, "/")
	pull, response, err := s.github.PullRequests.Get(ctx, owner, repo, number)
	if err != nil {
		return nil, s.githubValidationError(ctx, "get pull request", response, err)
	}
	if pull.GetNumber() != number || !strings.EqualFold(pull.GetBase().GetRepo().GetFullName(), repository) {
		return nil, reject(errNotFound, "GitHub returned a different pull request or base repository")
	}
	return pull, nil
}

func (s *Service) verifyWritableHead(ctx context.Context, repository, ref, expected string) error {
	s.logger.DebugContext(ctx, "checking repository push access", "repository", repository, "branch", ref)
	// GetBranch calls the GitHub client's transport directly.
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	owner, name, _ := strings.Cut(repository, "/")
	repo, response, err := s.github.Repositories.Get(ctx, owner, name)
	if err != nil {
		return s.githubValidationError(ctx, "get pull request repository", response, err)
	}
	switch {
	case !strings.EqualFold(repo.GetFullName(), repository):
		return reject(errPublicationInvalid, "GitHub returned a different pull request repository")
	case repo.GetArchived():
		return errRepoArchived
	case repo.GetDisabled():
		return errRepoDisabled
	case !repo.GetPermissions().GetPush():
		return errNoPushAccess
	case ref == repo.GetDefaultBranch():
		return errDefaultBranch
	}
	branch, response, err := s.github.Repositories.GetBranch(ctx, owner, name, ref, 0)
	if err != nil {
		failure := s.githubValidationError(ctx, "get branch", response, err)
		if errors.Is(failure, errNotFound) {
			return errBranchNotFound
		}
		return failure
	}
	s.logger.DebugContext(ctx, "checking branch identity and protection", "expected_sha", expected,
		"actual_sha", branch.GetCommit().GetSHA(), "protected", branch.GetProtected())
	if branch.GetName() != ref || !commitSHA.MatchString(branch.GetCommit().GetSHA()) {
		return reject(errPublicationInvalid, "GitHub returned an unexpected branch or invalid commit")
	}
	if branch.GetCommit().GetSHA() != expected {
		return errBranchMoved
	}
	if branch.GetProtected() {
		return errProtectedBranch
	}
	return nil
}

func (s *Service) verifyTaskTarget(ctx context.Context, task db.Task) (string, error) {
	s.logger.DebugContext(ctx, "verifying task target", "branch", task.Branch, "published_sha", task.PublishedSha)
	if err := s.verifyOriginIssue(ctx, task); err != nil {
		return "", err
	}
	return s.verifyTaskPull(ctx, task)
}

func (s *Service) currentTaskHead(ctx context.Context, task db.Task) (*github.PullRequestBranch, error) {
	if !task.PullNumber.Valid {
		return nil, nil
	}
	pull, err := s.getPull(ctx, task.SourceRepository, int(task.PullNumber.Int64))
	if err != nil {
		return nil, err
	}
	if err := s.verifyCurrentPull(ctx, task, pull); err != nil {
		return nil, err
	}
	return pull.GetHead(), nil
}

func (s *Service) verifyTaskPull(ctx context.Context, task db.Task) (string, error) {
	head, err := s.currentTaskHead(ctx, task)
	if err != nil || head == nil {
		return "", err
	}
	if err := s.verifyWritableHead(ctx, task.SourceRepository, head.GetRef(), head.GetSHA()); err != nil {
		return "", err
	}
	return head.GetSHA(), nil
}
