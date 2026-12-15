package server

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/google/go-github/v93/github"
	"gitlab.com/intmaker/abiline/pkg/db"
)

var progressStates = []string{"assigned", "in progress", "finished", "failed"}

func (s *Service) reconcileLabels(ctx context.Context, now int64) error {
	pending, err := s.store.ListPendingLabels(ctx, db.ListPendingLabelsParams{
		AgentName: s.cfg.Agent.Name,
		Now:       now,
	})
	if err != nil {
		return err
	}
	return runBatch(ctx, now, pending, s.reconcileLabel)
}

func (s *Service) reconcileLabel(ctx context.Context, task db.ListPendingLabelsRow, now int64) error {
	setTaskLogAttrs(ctx, task.ID, task.OriginRepository, task.OriginType, task.OriginNumber, task.SourceRepository, task.PullNumber)
	delivery := db.RecordLabelDeliveryParams{
		ID:             task.ID,
		LabelDelivered: task.Fingerprint,
		LabelRevision:  task.LabelRevision,
	}
	if task.Fingerprint == task.LabelDelivered {
		s.logger.DebugContext(ctx, "progress labels already current", "progress", task.Progress)
		return s.store.RecordLabelDelivery(ctx, delivery)
	}
	attempt := task.LabelAttempts
	if task.Fingerprint != task.LabelAttempted {
		attempt = 0
	}
	rows, err := s.store.RecordLabelAttempt(ctx, db.RecordLabelAttemptParams{
		ID:             task.ID,
		LabelAttempted: task.Fingerprint,
		LabelAttempts:  attempt + 1,
		LabelAfter:     now + retrySeconds(attempt),
		LabelRevision:  task.LabelRevision,
	})
	if err != nil || rows == 0 {
		return err
	}
	s.logger.DebugContext(ctx, "applying progress labels", "progress", task.Progress, "attempt", attempt+1)
	if err := s.labelTask(ctx, task); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.logError(ctx, "will retry progress labels", err, "progress", task.Progress, "attempt", attempt+1)
		return nil
	}
	s.logger.DebugContext(ctx, "progress labels applied", "progress", task.Progress)
	return s.store.RecordLabelDelivery(ctx, delivery)
}

func (s *Service) labelTask(ctx context.Context, task db.ListPendingLabelsRow) error {
	label := s.cfg.Agent.Name + ": " + task.Progress
	var issueErr error
	if task.OriginType == targetIssue {
		issueErr = s.applyLabel(ctx, task.OriginRepository, int(task.OriginNumber), label)
	}
	if task.PullNumber.Valid {
		return errors.Join(issueErr, s.applyLabel(ctx, task.SourceRepository, int(task.PullNumber.Int64), label))
	}
	return issueErr
}

func (s *Service) applyLabel(ctx context.Context, repository string, number int, desired string) error {
	owner, repo, _ := strings.Cut(repository, "/")
	options := &github.ListOptions{PerPage: 100}
	var previous []string
	present := false
	prefix := s.cfg.Agent.Name + ": "
	for label, err := range s.github.Issues.ListLabelsByIssueIter(ctx, owner, repo, number, options) {
		if err != nil {
			return err
		}
		name := label.GetName()
		if strings.EqualFold(name, desired) {
			present = true
			continue
		}
		if len(name) >= len(prefix) && strings.EqualFold(name[:len(prefix)], prefix) &&
			slices.Contains(progressStates, strings.ToLower(name[len(prefix):])) {
			previous = append(previous, name)
		}
	}
	if !present {
		if _, response, err := s.github.Issues.GetLabel(ctx, owner, repo, url.PathEscape(desired)); err != nil {
			if response == nil || response.StatusCode != http.StatusNotFound {
				return err
			}
			if _, _, err := s.github.Issues.CreateLabel(ctx, owner, repo, github.CreateIssueLabelRequest{Name: desired}); err != nil {
				return err
			}
		}
		if _, _, err := s.github.Issues.AddLabelsToIssue(ctx, owner, repo, number, []string{desired}); err != nil {
			return err
		}
	}
	for _, label := range previous {
		response, err := s.github.Issues.RemoveLabelForIssue(ctx, owner, repo, number, url.PathEscape(label))
		if err != nil && (response == nil || response.StatusCode != http.StatusNotFound) {
			return err
		}
	}
	return nil
}
