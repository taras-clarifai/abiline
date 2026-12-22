package server

import (
	"context"
	"database/sql"
	"errors"
	"hash/maphash"
	"strings"
	"sync"
	"time"

	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
)

// Serialize delivery and corrections for an event without holding a DB connection during provider calls.
func (s *Service) feedbackLock(key db.GetCommandFeedbackParams) *sync.Mutex {
	return &s.feedbackLocks[maphash.Comparable(admissionHash, key)%uint64(len(s.feedbackLocks))]
}

func feedbackMarker(e common.TriggerEvent, suffix string) string {
	return common.FeedbackMarkerPrefix + e.Type + ":" + e.ID + suffix + " -->\n" + common.StatusMarker
}

func (s *Service) acknowledge(ctx context.Context, t common.Target, e common.TriggerEvent, reviewID, outcome, detail string) {
	key := db.GetCommandFeedbackParams(eventKey(t, e))
	lock := s.feedbackLock(key)
	lock.Lock()
	defer lock.Unlock()
	err := s.store.QueueCommandFeedback(ctx, db.QueueCommandFeedbackParams{
		TargetRepository: t.Repository,
		EventType:        e.Type,
		EventID:          e.ID,
		TargetType:       t.Type,
		TargetNumber:     int64(t.Number),
		ReviewID:         reviewID,
		Outcome:          outcome,
		Detail:           detail,
	})
	if err == nil {
		err = s.deliverFeedback(ctx, key, 0, outcome == feedbackStatus)
	}
	if err != nil {
		s.logError(ctx, "could not record command feedback", err, "event_id", e.ID)
	}
}

func (s *Service) retryFeedback(ctx context.Context, row db.ListPendingCommandFeedbackRow, now int64) error {
	key := db.GetCommandFeedbackParams(row)
	lock := s.feedbackLock(key)
	lock.Lock()
	defer lock.Unlock()
	return s.deliverFeedback(ctx, key, now, false)
}

func (s *Service) replayFeedback(ctx context.Context, t common.Target, e common.TriggerEvent) {
	err := s.retryFeedback(ctx, db.ListPendingCommandFeedbackRow(eventKey(t, e)), 0)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		s.logError(ctx, "could not retry command feedback", err, "event_id", e.ID)
	}
}

func (s *Service) deliverFeedback(ctx context.Context, key db.GetCommandFeedbackParams, now int64, freshStatus bool) error {
	f, err := s.store.GetCommandFeedback(ctx, key)
	if err != nil || f.RetryAfter == 0 {
		return err
	}
	// Only scheduled retries honor the backoff and permanent rejection cutoff.
	if now != 0 && (f.RetryAfter < 0 || f.RetryAfter > now) {
		return nil
	}
	t := common.Target{
		Repository: f.TargetRepository,
		Type:       f.TargetType,
		Number:     int(f.TargetNumber),
	}
	e := common.TriggerEvent{
		Type: f.EventType,
		ID:   f.EventID,
	}
	// Deliver status before optional reactions. A prior skipped reply may still need correction.
	if f.Outcome == feedbackStatus && f.Detail != "" {
		err = s.sendStatus(ctx, t, f, freshStatus)
		if err == nil {
			f.Detail = ""
		}
	}
	err = errors.Join(err, s.feedbackReactions(ctx, t, e, &f))
	if err == nil {
		err = s.sendFeedbackReply(ctx, t, e, &f)
	}
	return s.recordFeedbackDelivery(ctx, &f, now, err)
}

func (s *Service) recordFeedbackDelivery(ctx context.Context, f *db.CommandFeedback, now int64, deliveryErr error) error {
	var retryAfter int64
	if deliveryErr != nil {
		retryAfter = -1
		if s.retryable(deliveryErr) {
			retryAfter = max(now, time.Now().Unix()) + retrySeconds(f.Attempts)
		}
		s.logError(ctx, "could not deliver command feedback", deliveryErr, "event_id", f.EventID, "retry_after", retryAfter)
	}
	return s.store.SaveCommandFeedback(ctx, db.SaveCommandFeedbackParams{
		TargetRepository: f.TargetRepository,
		EventType:        f.EventType,
		EventID:          f.EventID,
		Detail:           f.Detail,
		Eyes:             f.Eyes,
		Sleeping:         f.Sleeping,
		ReplyOutcome:     f.ReplyOutcome,
		ReplyID:          f.ReplyID,
		RetryAfter:       retryAfter,
	})
}

func (s *Service) sendStatus(ctx context.Context, t common.Target, f db.CommandFeedback, fresh bool) error {
	ctx, cancel := context.WithTimeout(ctx, feedbackTimeout)
	defer cancel()
	if !fresh {
		id, err := s.recoverComment(ctx, t, common.CommentMarker(f.Detail), sql.NullInt64{
			Int64: f.CreatedAt,
			Valid: true,
		})
		if err != nil || id != 0 {
			return err
		}
	}
	_, err := s.publishComment(ctx, t, f.Detail)
	return err
}

func (s *Service) feedbackReactions(ctx context.Context, t common.Target, e common.TriggerEvent, f *db.CommandFeedback) error {
	ctx, cancel := context.WithTimeout(ctx, feedbackTimeout)
	defer cancel()
	if !f.Eyes {
		err := s.react(ctx, t, e, f.ReviewID)
		f.Eyes = err == nil
		if err != nil {
			s.logError(ctx, "could not react to triggering event", err, "event_id", e.ID, "emoji", "eyes")
			if e.Type == common.EventIssueOpened && f.Outcome != feedbackSkipped && f.ReplyOutcome == "" && f.Detail == "" {
				return err
			}
		}
	}
	wantSleep := f.Outcome == feedbackSkipped
	host, native := s.provider.(sleepingProvider)
	if !native || f.Sleeping == wantSleep {
		return nil
	}
	err := host.setSleeping(ctx, t, e, wantSleep)
	if err == nil {
		f.Sleeping = wantSleep
		return nil
	}
	if !wantSleep && s.retryable(err) {
		return err
	}
	s.logError(ctx, "could not update sleeping reaction", err, "event_id", e.ID, "emoji", "zzz", "sleeping", wantSleep)
	return nil
}

func (s *Service) sendFeedbackReply(ctx context.Context, t common.Target, e common.TriggerEvent, f *db.CommandFeedback) error {
	ctx, cancel := context.WithTimeout(ctx, feedbackTimeout)
	defer cancel()
	marker := feedbackMarker(e, "")
	// A timeout can hide a successful POST. Recover only the token owner's marked reply.
	if f.ReplyID == 0 && f.ReplyOutcome != "" {
		id, err := s.recoverComment(ctx, t, marker, sql.NullInt64{
			Int64: f.CreatedAt,
			Valid: true,
		})
		if err != nil {
			return err
		}
		f.ReplyID = id
	}
	if f.ReplyID > 0 && f.ReplyOutcome == f.Outcome {
		return nil
	}
	reply := s.feedbackReply(e, f)
	if reply == "" {
		return nil
	}
	reply += "\n\n" + marker
	if f.ReplyID > 0 {
		if err := s.updateComment(ctx, t, f.ReplyID, reply); err != nil {
			return err
		}
		f.ReplyOutcome = f.Outcome
		return nil
	}
	if err := s.store.BeginFeedbackReply(ctx, db.BeginFeedbackReplyParams(eventKey(t, e))); err != nil {
		return err
	}
	f.ReplyOutcome = f.Outcome
	id, err := s.publishComment(ctx, t, reply)
	if err != nil {
		return err
	}
	f.ReplyID = id
	return nil
}

func (s *Service) feedbackReply(e common.TriggerEvent, f *db.CommandFeedback) string {
	var fallback []string
	_, supportsSleep := s.provider.(sleepingProvider)
	correctSleep := f.Sleeping && f.Outcome != feedbackSkipped
	missingEyes := !f.Eyes && (f.Outcome != feedbackStatus || supportsSleep)
	if correctSleep || f.ReplyID > 0 || missingEyes {
		fallback = append(fallback, ":eyes:")
	}
	if f.Outcome == feedbackSkipped && !f.Sleeping {
		fallback = append(fallback, ":zzz:")
	}
	reply := f.Detail
	if correctSleep || f.ReplyID > 0 && f.Outcome == feedbackAccepted {
		reply = strings.TrimSpace("Accepted on retry.\n\n" + reply)
	} else if f.Outcome == feedbackWorking {
		reply = workingReply
	} else if f.Outcome == feedbackSkipped && reply == "" {
		reply = "The runner skipped this request. Check the CI job log for details."
	}
	label := strings.Join(fallback, " ")
	if e.Type == common.EventIssueOpened {
		return strings.TrimSpace(label + " " + reply)
	}
	if label == "" && f.Outcome == feedbackSkipped {
		return "[In reply to this request](" + s.feedbackAnchor(e) + "): " + reply
	}
	if label != "" {
		reply = strings.TrimSpace("[" + label + "](" + s.feedbackAnchor(e) + ") " + reply)
	}
	return reply
}
