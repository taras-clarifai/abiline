package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/go-github/v93/github"
	"github.com/jpillora/backoff"
	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
	"gitlab.com/intmaker/abiline/pkg/runner"
)

const (
	feedbackTimeout = 3 * time.Second
	workingReply    = "Working on it."
)

var errInvalidCommentResponse = errors.New("GitHub did not return a result comment ID")
var errReviewReaction = errors.New("GitHub did not confirm the review reaction")
var checksLine = regexp.MustCompile(`(?i)checks:[ \t]*([^\r\n]+)`)

func (s *Service) acknowledgeSubmission(ctx context.Context, target common.Target, event common.TriggerEvent) {
	if target.Type == targetPull {
		s.postFeedback(ctx, target, workingReply)
	}
	switch event.Type {
	case common.EventIssueOpened:
		owner, repo, _ := strings.Cut(target.Repository, "/")
		ctx, cancel := context.WithTimeout(ctx, feedbackTimeout)
		defer cancel()
		if _, _, err := s.reactions.Reactions.CreateIssueReaction(ctx, owner, repo, target.Number, "eyes"); err != nil {
			s.logError(ctx, "could not react to triggering issue", err)
		}
	case eventIssueComment:
		s.reactToComment(ctx, target.Repository, event.ID)
	}
}

func (s *Service) acknowledgeControl(ctx context.Context, request common.ControlRequest, reviewID, status string, applied bool) {
	s.logger.InfoContext(ctx, "task control acknowledged", "command", request.Command, "event_id", request.Event.ID)
	if status != "" {
		s.postFeedback(ctx, request.Target, status+"\n\n"+common.StatusMarker)
	} else if applied && request.Command == common.ControlRestart && request.Target.Type == targetPull {
		s.postFeedback(ctx, request.Target, workingReply)
	}
	switch request.Event.Type {
	case eventIssueComment:
		s.reactToComment(ctx, request.Target.Repository, request.Event.ID)
	case eventPullReview:
		if err := s.reactToReview(ctx, reviewID); err != nil {
			s.logError(ctx, "could not react to triggering review", err)
		}
	}
}

func (s *Service) reactToComment(ctx context.Context, repository, commentID string) {
	owner, repo, _ := strings.Cut(repository, "/")
	ctx, cancel := context.WithTimeout(ctx, feedbackTimeout)
	defer cancel()
	id, _ := strconv.ParseInt(commentID, 10, 64)
	s.logger.DebugContext(ctx, "reacting to triggering comment", "comment_id", id)
	if _, _, err := s.reactions.Reactions.CreateIssueCommentReaction(ctx, owner, repo, id, "eyes"); err != nil {
		s.logError(ctx, "could not react to triggering comment", err, "comment_id", id)
	}
}

// GitHub's REST reaction endpoints cover inline comments, but not the review body.
func (s *Service) reactToReview(ctx context.Context, nodeID string) error {
	if nodeID == "" {
		return errReviewReaction
	}
	ctx, cancel := context.WithTimeout(ctx, feedbackTimeout)
	defer cancel()
	req, err := s.reactions.NewRequest(ctx, http.MethodPost, "graphql", map[string]any{
		"query":     `mutation($id: ID!) { addReaction(input: {subjectId: $id, content: EYES}) { reaction { id } } }`,
		"variables": map[string]string{"id": nodeID},
	})
	if err != nil {
		return err
	}
	var result struct {
		Data struct {
			AddReaction struct {
				Reaction struct{ ID string }
			}
		}
	}
	if _, err := s.reactions.Do(req, &result); err != nil {
		return err
	}
	if result.Data.AddReaction.Reaction.ID == "" {
		return errReviewReaction
	}
	return nil
}

func (s *Service) postFeedback(ctx context.Context, target common.Target, body string) {
	ctx, cancel := context.WithTimeout(ctx, feedbackTimeout)
	defer cancel()
	owner, repo, _ := strings.Cut(target.Repository, "/")
	if _, _, err := s.feedback.Issues.CreateComment(ctx, owner, repo, target.Number, github.IssueCommentRequest{
		Body: body,
	}); err != nil {
		s.logError(ctx, "could not post GitHub feedback", err)
	}
}

func (s *Service) deliverComments(ctx context.Context, now int64) error {
	pending, err := s.store.ListPendingComments(ctx, now)
	if err != nil {
		return err
	}
	return runBatch(ctx, now, pending, s.deliverComment)
}

func (s *Service) deliverComment(ctx context.Context, execution db.ListPendingCommentsRow, now int64) error {
	common.LogAttrs(ctx).ExecutionID = execution.ID
	setTaskLogAttrs(ctx, execution.TaskID, execution.OriginRepository, execution.OriginType, execution.OriginNumber,
		execution.SourceRepository, execution.PullNumber)
	now = max(now, time.Now().Unix())
	s.logger.DebugContext(ctx, "delivering result comment", "attempt", execution.CommentAttempts+1, common.LogExecutionStatus, execution.Status)
	if err := s.store.BeginCommentAttempt(ctx, db.BeginCommentAttemptParams{
		ID: execution.ID,
		CommentStartedAt: sql.NullInt64{
			Int64: now,
			Valid: true,
		},
		CommentAfter: now + retrySeconds(execution.CommentAttempts),
	}); err != nil {
		return err
	}
	attempt, cancel := context.WithTimeout(ctx, requestTimeout)
	commentID, err := s.ensureResultComment(attempt, execution)
	cancel()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err == nil {
		s.logger.DebugContext(ctx, "result comment confirmed", "comment_id", commentID)
		return s.store.RecordResultComment(ctx, db.RecordResultCommentParams{
			ID:        execution.ID,
			CommentID: sql.NullInt64{Int64: commentID, Valid: true},
		})
	}
	if errors.Is(err, errTaskData) {
		s.logError(ctx, "cannot decrypt result details", err)
		return nil
	}
	if retryableGitHub(err) {
		s.logError(ctx, "will retry result comment", err, "attempt", execution.CommentAttempts+1)
		return nil
	}
	s.logError(ctx, "result comment permanently rejected", err, "attempt", execution.CommentAttempts+1)
	return s.store.FailResultComment(ctx, execution.ID)
}

func (s *Service) ensureResultComment(ctx context.Context, execution db.ListPendingCommentsRow) (int64, error) {
	text, err := s.resultText(execution)
	if err != nil {
		return 0, err
	}
	owner, repo, _ := strings.Cut(execution.TargetRepository, "/")
	number := int(execution.TargetNumber)
	marker := "<!-- abiline:execution:" + execution.ID + " -->"
	if execution.CommentAttempts > 0 {
		s.logger.DebugContext(ctx, "checking for existing result comment")
		id, err := s.findResultComment(ctx, owner, repo, number, marker, execution.CommentStartedAt)
		if err != nil || id != 0 {
			return id, err
		}
	}
	s.logger.DebugContext(ctx, "posting result comment")
	comment, _, err := s.feedback.Issues.CreateComment(ctx, owner, repo, number, github.IssueCommentRequest{
		Body: text + "\n\n" + marker,
	})
	if err != nil {
		return 0, err
	}
	if comment.GetID() <= 0 {
		return 0, errInvalidCommentResponse
	}
	return comment.GetID(), nil
}

func (s *Service) findResultComment(ctx context.Context, owner, repo string, number int, marker string, startedAt sql.NullInt64) (int64, error) {
	authorID := s.commentAuthorID.Load()
	if authorID == 0 {
		user, _, err := s.feedback.Users.Get(ctx, "")
		if err != nil {
			return 0, err
		}
		authorID = user.GetID()
		if authorID <= 0 {
			return 0, errInvalidCommentResponse
		}
		s.commentAuthorID.Store(authorID)
	}
	options := &github.IssueListCommentsOptions{
		ListOptions: github.ListOptions{PerPage: 100},
	}
	if startedAt.Valid {
		since := time.Unix(startedAt.Int64, 0).UTC().Add(-time.Minute)
		options.Since = &since
	}
	for {
		comments, response, err := s.feedback.Issues.ListComments(ctx, owner, repo, number, options)
		if err != nil {
			return 0, err
		}
		for _, comment := range comments {
			if comment.GetID() > 0 && comment.GetUser().GetID() == authorID &&
				strings.HasSuffix(strings.TrimSpace(comment.GetBody()), marker) {
				return comment.GetID(), nil
			}
		}
		if response.NextPage == 0 {
			return 0, nil
		}
		if response.NextPage <= options.Page {
			return 0, errGitHub
		}
		options.Page = response.NextPage
	}
}

func (s *Service) resultText(execution db.ListPendingCommentsRow) (string, error) {
	const reportLimit = 8000
	const noChecks = "\n\nChecks: none reported."

	text := "Execution " + execution.Status + "."
	if execution.Error != nil {
		detail, err := s.cipher.Open("executions", execution.ID, "error", execution.Error)
		if err != nil {
			return "", errTaskData
		}
		text += "\n\n" + truncateComment(s.redact(detail), 1000)
	}
	if execution.Result == nil {
		text += noChecks
	} else {
		report, err := s.cipher.Open("executions", execution.ID, "result", execution.Result)
		if err != nil {
			return "", errTaskData
		}
		report = s.redact(report)
		checks := checksLine.FindStringSubmatch(report)
		switch {
		case len(checks) == 0 || strings.TrimSpace(checks[1]) == "":
			text += noChecks
		case !strings.Contains(report[:min(len(report), reportLimit)], checks[0]):
			text += "\n\nChecks: " + truncateComment(strings.TrimSpace(checks[1]), 1000)
		}
		text += "\n\n" + truncateComment(report, reportLimit)
	}
	if execution.PullNumber.Valid {
		text += fmt.Sprintf("\n\nPull request: https://github.com/%s/pull/%d",
			execution.SourceRepository, execution.PullNumber.Int64)
	}
	return strings.ToValidUTF8(text, string(utf8.RuneError)), nil
}

func truncateComment(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	return strings.ToValidUTF8(text[:limit], "") + "\n\n[truncated]"
}

func (s *Service) redact(text string) string {
	return redactValues(text, s.secretValues(s.passthroughEnvironment()))
}

func (s *Service) secretValues(environment map[string]string, excludeNames ...string) []string {
	secrets := []string{s.cfg.APIKey, s.cfg.GitHubPAT, os.Getenv("TASK_ENCRYPTION_KEY")}
	for name, value := range environment {
		if !slices.Contains(excludeNames, name) {
			secrets = append(secrets, value)
		}
	}
	for _, value := range secrets {
		if trimmed := strings.TrimSpace(value); trimmed != "" && trimmed != value {
			secrets = append(secrets, trimmed)
		}
	}
	return secrets
}

func redactValues(text string, secrets []string) string {
	if text == "" {
		return ""
	}
	if runner.ContainsLiteralCredential(text) {
		return "[redacted]"
	}
	ordered := slices.Clone(secrets)
	slices.SortFunc(ordered, func(a, b string) int { return len(b) - len(a) })
	replacements := make([]string, 0, len(ordered)*2)
	for _, secret := range ordered {
		if secret != "" {
			replacements = append(replacements, secret, "[redacted]")
		}
	}
	return strings.NewReplacer(replacements...).Replace(text)
}

func withAgentReport(outcome, summary string) string {
	if summary == "" {
		return outcome
	}
	return outcome + "\n\nAgent report:\n\n" + summary
}

func retrySeconds(attempt int64) int64 {
	delays := backoff.Backoff{
		Min:    5 * time.Second,
		Max:    5 * time.Minute,
		Jitter: true,
	}
	return int64(delays.ForAttempt(float64(attempt)) / time.Second)
}

func retryableGitHub(err error) bool {
	var rate *github.RateLimitError
	var abuse *github.AbuseRateLimitError
	if errors.As(err, &rate) || errors.As(err, &abuse) {
		return true
	}
	response, ok := errors.AsType[*github.ErrorResponse](err)
	if !ok || response.Response == nil {
		return true
	}
	status := response.Response.StatusCode
	return status == http.StatusTooManyRequests || status == http.StatusRequestTimeout || status >= 500
}
