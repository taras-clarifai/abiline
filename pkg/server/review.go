package server

import (
	"context"
	"errors"

	"gitlab.com/intmaker/abiline/pkg/common"
)

const eventPullReview = "pull_request_review"

var errStaleReview = errors.New("review is stale, dismissed or superseded")
var errReviewHead = reject(errStaleReview, "review does not match the current pull request head")

type reviewProvider interface {
	review(context.Context, string, int, common.TriggerEvent) (verifiedControl, error)
}

func (s *Service) verifyTrigger(ctx context.Context, t common.Target, event common.TriggerEvent, expected string) error {
	if event.Type == eventPullReview {
		_, err := s.verifiedReview(ctx, t.Repository, t.Number, event, expected)
		return err
	}
	_, err := s.verifiedComment(ctx, t, event)
	return err
}

func (s *Service) verifiedReview(ctx context.Context, repository string, number int, event common.TriggerEvent, expected string) (verifiedControl, error) {
	// Only review triggers need revalidation before execution and publication.
	if event.Type != eventPullReview {
		return verifiedControl{}, nil
	}
	s.logger.DebugContext(ctx, "checking pull request review", "review_id", event.ID, "expected_sha", expected, "actual_sha", event.HeadSHA)
	if event.HeadSHA != expected {
		return verifiedControl{}, errReviewHead
	}
	host, ok := s.provider.(reviewProvider)
	if !ok {
		return verifiedControl{}, errInvalidRequest
	}
	return host.review(ctx, repository, number, event)
}
