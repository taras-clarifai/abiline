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
var errReviewHead = reject(errStaleReview, "review does not match the current pull request head")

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
	s.logger.DebugContext(ctx, "checking pull request review", "review_id", event.ID, "expected_sha", expected, "actual_sha", event.HeadSHA)
	if event.HeadSHA != expected {
		return nil, errReviewHead
	}
	owner, repo, _ := strings.Cut(repository, "/")
	id, _ := strconv.ParseInt(event.ID, 10, 64)
	review, response, err := s.github.PullRequests.GetReview(ctx, owner, repo, number, id)
	if err != nil {
		return nil, s.githubValidationError(ctx, "get pull request review", response, err)
	}
	if review.GetID() != id || review.GetSubmittedAt().IsZero() {
		return nil, reject(errStaleReview, "GitHub did not return the submitted review")
	}
	if review.GetCommitID() != expected {
		return nil, errReviewHead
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
		return nil, reject(errStaleReview, "review must be COMMENTED or CHANGES_REQUESTED")
	}
}

func (s *Service) currentChangeRequest(ctx context.Context, owner, repo string, number int, review *github.PullRequestReview) error {
	reviewer := review.GetUser().GetID()
	if reviewer == 0 {
		return reject(errStaleReview, "reviewer identity is missing")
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
					return reject(errStaleReview, "review no longer requests changes")
				}
				found = true
			} else if found && (state == "APPROVED" || state == "CHANGES_REQUESTED" || state == "DISMISSED") {
				return reject(errStaleReview, "a later review superseded this change request")
			}
		}
		if response.NextPage == 0 {
			break
		}
		if response.NextPage <= options.Page {
			return reject(errGitHub, "GitHub returned invalid review pagination")
		}
		options.Page = response.NextPage
	}
	if !found {
		return reject(errStaleReview, "change request is missing from the pull request reviews")
	}
	return nil
}
