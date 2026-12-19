package server

import (
	"context"
	"strconv"
	"strings"

	"github.com/google/go-github/v93/github"
	"gitlab.com/intmaker/abiline/pkg/common"
)

func (s *githubHost) review(ctx context.Context, repository string, number int, event common.TriggerEvent, requireCurrent bool) (verifiedControl, error) {
	owner, repo, _ := strings.Cut(repository, "/")
	id, _ := strconv.ParseInt(event.ID, 10, 64)
	review, response, err := s.github.PullRequests.GetReview(ctx, owner, repo, number, id)
	if err != nil {
		return verifiedControl{}, s.githubValidationError(ctx, "get pull request review", response, err)
	}
	if review.GetID() != id || review.GetSubmittedAt().IsZero() {
		return verifiedControl{}, reject(errStaleReview, "GitHub did not return the submitted review")
	}
	if review.GetCommitID() != event.HeadSHA {
		return verifiedControl{}, errReviewHead
	}
	if strings.EqualFold(review.GetUser().GetType(), "Bot") {
		return verifiedControl{}, errAutomatedEvent
	}
	if err := s.cfg.authorize(review.GetUser().GetLogin()); err != nil {
		return verifiedControl{}, err
	}
	// A stale review can still receive feedback after its identity and author are verified.
	verified := verifiedControl{
		body:     review.GetBody(),
		at:       review.GetSubmittedAt().Time,
		reviewID: review.GetNodeID(),
	}
	if !requireCurrent || review.GetState() == "COMMENTED" {
		return verified, nil
	}
	if review.GetState() != "CHANGES_REQUESTED" {
		return verified, reject(errStaleReview, "review must be COMMENTED or CHANGES_REQUESTED")
	}
	return verified, s.currentChangeRequest(ctx, owner, repo, number, review)
}

func (s *githubHost) currentChangeRequest(ctx context.Context, owner, repo string, number int, review *github.PullRequestReview) error {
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
