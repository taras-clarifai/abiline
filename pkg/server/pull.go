package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/google/go-github/v93/github"
	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
)

var (
	errHeadNotWritable = errors.New("Pull request head is not writable")
	errRepoArchived    = fmt.Errorf("%w: repository is archived", errHeadNotWritable)
	errRepoDisabled    = fmt.Errorf("%w: repository is disabled", errHeadNotWritable)
	errNoPushAccess    = fmt.Errorf("%w: missing repository push permission", errHeadNotWritable)
	errDefaultBranch   = fmt.Errorf("%w: branch is the default branch", errHeadNotWritable)
	errProtectedBranch = fmt.Errorf("%w: branch is protected", errHeadNotWritable)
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
	if pull.GetState() != "open" || !strings.EqualFold(head.GetRepo().GetFullName(), t.Repository) ||
		!validBranch(head.GetRef()) || !validBranch(base.GetRef()) || head.GetRef() == base.GetRef() ||
		!commitSHA.MatchString(head.GetSHA()) {
		return common.InitResponse{}, errConflict
	}
	if err := s.verifyTrigger(ctx, t, request.Event, head.GetSHA()); err != nil {
		return common.InitResponse{}, err
	}
	if err := s.verifyWritableHead(ctx, t.Repository, head); err != nil {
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
		return common.InitResponse{}, errConflict
	}
	return s.insertReservation(ctx, request, pull)
}

func matchesCurrentPull(task db.Task, pull *github.PullRequest) bool {
	return pull.GetState() == "open" && matchesPullIdentity(task, pull) && pull.GetHead().GetSHA() == task.PublishedSha
}

func (s *Service) getPull(ctx context.Context, repository string, number int) (*github.PullRequest, error) {
	s.logger.DebugContext(ctx, "fetching pull request")
	owner, repo, _ := strings.Cut(repository, "/")
	pull, response, err := s.github.PullRequests.Get(ctx, owner, repo, number)
	if err != nil {
		return nil, s.githubValidationError(ctx, "get pull request", response, err)
	}
	if pull.GetNumber() != number || !strings.EqualFold(pull.GetBase().GetRepo().GetFullName(), repository) {
		return nil, errNotFound
	}
	return pull, nil
}

func (s *Service) verifyWritableHead(ctx context.Context, repository string, head *github.PullRequestBranch) error {
	s.logger.DebugContext(ctx, "checking repository push access", "repository", repository, "branch", head.GetRef())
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
		return errPublicationInvalid
	case repo.GetArchived():
		return errRepoArchived
	case repo.GetDisabled():
		return errRepoDisabled
	case !repo.GetPermissions().GetPush():
		return errNoPushAccess
	case head.GetRef() == repo.GetDefaultBranch():
		return errDefaultBranch
	}
	s.logger.DebugContext(ctx, "checking PR branch identity and protection", "expected_sha", head.GetSHA())
	branch, response, err := s.github.Repositories.GetBranch(ctx, owner, name, head.GetRef(), 0)
	if err != nil {
		return s.githubValidationError(ctx, "get pull request branch", response, err)
	}
	if branch.GetName() != head.GetRef() || branch.GetCommit().GetSHA() != head.GetSHA() {
		return errPublicationInvalid
	}
	if branch.GetProtected() {
		return errProtectedBranch
	}
	return nil
}

func (s *Service) verifyTaskTarget(ctx context.Context, task db.Task) error {
	s.logger.DebugContext(ctx, "verifying task target", "branch", task.Branch, "published_sha", task.PublishedSha)
	if err := s.verifyOriginIssue(ctx, task); err != nil {
		return err
	}
	return s.verifyTaskPull(ctx, task)
}

func (s *Service) verifyTaskPull(ctx context.Context, task db.Task) error {
	if !task.PullNumber.Valid {
		return nil
	}
	pull, err := s.getPull(ctx, task.SourceRepository, int(task.PullNumber.Int64))
	if err != nil {
		return err
	}
	if !matchesCurrentPull(task, pull) {
		return errConflict
	}
	return s.verifyWritableHead(ctx, task.SourceRepository, pull.GetHead())
}
