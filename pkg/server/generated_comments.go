package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"time"

	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
)

func (s *Service) checkCommentID(ctx context.Context, t common.Target, id int64) error {
	_, err := s.store.GetGeneratedComment(ctx, db.GetGeneratedCommentParams{
		Host:             s.cfg.gitBase(),
		TargetRepository: t.Repository,
		TargetType:       t.Type,
		TargetNumber:     int64(t.Number),
		CommentID:        id,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return errAutomatedEvent
}

func (s *Service) publishComment(ctx context.Context, t common.Target, body string) (int64, error) {
	comment, err := s.postComment(ctx, t, body)
	if err != nil {
		return 0, err
	}
	return comment.id, s.recordComment(ctx, t, comment)
}

func (s *Service) updateComment(ctx context.Context, t common.Target, id int64, body string) error {
	if err := s.editFeedback(ctx, t, id, body); err != nil {
		return err
	}
	return s.recordComment(ctx, t, postedComment{
		id:   id,
		body: body,
	})
}

func (s *Service) recoverComment(ctx context.Context, t common.Target, marker string, started sql.NullInt64) (int64, error) {
	comment, err := s.findResultComment(ctx, t, marker, started)
	if err != nil || comment.id == 0 {
		return 0, err
	}
	return comment.id, s.recordComment(ctx, t, comment)
}

func (s *Service) recordComment(ctx context.Context, t common.Target, comment postedComment) error {
	if comment.id <= 0 {
		return errInvalidCommentResponse
	}
	if comment.createdAt.IsZero() {
		comment.createdAt = time.Now()
	}
	digest := sha256.Sum256([]byte(comment.body))
	return s.store.RecordGeneratedComment(ctx, db.RecordGeneratedCommentParams{
		Host:             s.cfg.gitBase(),
		TargetRepository: t.Repository,
		TargetType:       t.Type,
		TargetNumber:     int64(t.Number),
		CommentID:        comment.id,
		CreatedAt:        comment.createdAt.Unix(),
		BodySha256:       digest[:],
	})
}
