package server

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/google/go-github/v93/github"
	"gitlab.com/intmaker/abiline/pkg/common"
)

const eventPullReview = "pull_request_review"

var errStaleReview = errors.New("review is stale, dismissed or superseded")

func (s *Service) verifyTrigger(ctx context.Context, t common.Target, event common.TriggerEvent, expected string) error {
	if event.Type == eventPullReview {
		_, err := s.verifiedReview(ctx, t.Repository, t.Number, event, expected)
		return err
	}
	_, err := s.verifiedComment(ctx, t, event)
	return err
}

func (s *Service) verifiedReview(ctx context.Context, repository string, number int, event common.TriggerEvent, expected string) (*github.PullRequestReview, error) {
	// Only review triggers need revalidation before execution and publication.
	if event.Type != eventPullReview {
		return nil, nil
	}
	s.logger.DebugContext(ctx, "checking pull request review", "review_id", event.ID, "expected_sha", expected)
	if event.HeadSHA != expected {
		return nil, errStaleReview
	}
	owner, repo, _ := strings.Cut(repository, "/")
	id, _ := strconv.ParseInt(event.ID, 10, 64)
	review, response, err := s.github.PullRequests.GetReview(ctx, owner, repo, number, id)
	if err != nil {
		return nil, s.githubValidationError(ctx, "get pull request review", response, err)
	}
	if review.GetID() != id || review.GetSubmittedAt().IsZero() || review.GetCommitID() != expected {
		return nil, errStaleReview
	}
	if err := s.authorize(review.GetUser().GetLogin()); err != nil {
		return nil, err
	}
	switch review.GetState() {
	case "COMMENTED":
		return review, nil
	case "CHANGES_REQUESTED":
		return review, s.currentChangeRequest(ctx, owner, repo, number, review)
	default:
		return nil, errStaleReview
	}
}

func (s *Service) currentChangeRequest(ctx context.Context, owner, repo string, number int, review *github.PullRequestReview) error {
	reviewer := review.GetUser().GetID()
	if reviewer == 0 {
		return errStaleReview
	}
	options := &github.ListOptions{PerPage: 100}
	found := false
	for {
		items, response, err := s.github.PullRequests.ListReviews(ctx, owner, repo, number, options)
		if err != nil {
			return s.githubValidationError(ctx, "list pull request reviews", response, err)
		}
		for _, item := range items {
			if item.GetUser().GetID() != reviewer {
				continue
			}
			state := item.GetState()
			if item.GetID() == review.GetID() {
				if state != "CHANGES_REQUESTED" {
					return errStaleReview
				}
				found = true
			} else if found && (state == "APPROVED" || state == "CHANGES_REQUESTED" || state == "DISMISSED") {
				return errStaleReview
			}
		}
		if response.NextPage == 0 {
			break
		}
		if response.NextPage <= options.Page {
			return errGitHub
		}
		options.Page = response.NextPage
	}
	if !found {
		return errStaleReview
	}
	return nil
}
