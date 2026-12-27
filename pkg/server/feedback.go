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
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jpillora/backoff"
	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
	"gitlab.com/intmaker/abiline/pkg/mention"
	"gitlab.com/intmaker/abiline/pkg/runner"
)

const (
	feedbackTimeout  = 3 * time.Second
	workingReply     = "Working on it."
	feedbackAccepted = "accepted"
	feedbackWorking  = "working"
	feedbackStatus   = "status"
	feedbackSkipped  = "skipped"
)

var errInvalidCommentResponse = errors.New("provider did not return a result comment ID")
var checksLine = regexp.MustCompile(`(?i)checks:[ \t]*([^\r\n]+)`)

func (s *Service) directiveFeedback(ctx context.Context, event common.TriggerEvent, body string, applied ...string) string {
	const maxPrefix = 24
	const maxWarnings = 3
	var suggestions []string
	warnings := 0
	for prefix, value := range mention.DirectiveLines(body) {
		if slices.Contains(applied, prefix) {
			continue
		}
		if warnings < maxWarnings {
			s.logger.WarnContext(ctx, "ignored task directive", "event_id", event.ID, "prefix", fmt.Sprintf("%.*s", maxPrefix, prefix))
			warnings++
		}
		name := strings.ToLower(strings.TrimSpace(strings.TrimSuffix(prefix, ":")))
		if !s.cfg.validDirectiveValue(name, value) {
			continue
		}
		hint := "Did you mean `abi-" + name + ":` instead of `" + name + ":`?"
		if !slices.Contains(suggestions, hint) {
			suggestions = append(suggestions, hint)
		}
	}
	return strings.Join(suggestions, "\n\n")
}

func (c *Config) validDirectiveValue(name, value string) bool {
	switch name {
	case "repo":
		return c.validRepository(value)
	case "tag":
		return common.ValidateTaskTag(value)
	case "effort":
		_, valid := common.ParseEffort(value)
		return valid
	default:
		return false
	}
}

func (s *Service) acknowledgeSubmission(ctx context.Context, target common.Target, event common.TriggerEvent, verified verifiedControl) {
	outcome := feedbackAccepted
	var detail string
	if target.Type == targetPull {
		outcome = feedbackWorking
	} else if verified.initial {
		applied := []string{"abi-repo:", "abi-tag:", "abi-effort:", "abi-merge:"}
		if event.Type == common.EventIssueOpened {
			applied = append(applied, "abi-keep-open:")
		}
		detail = s.directiveFeedback(ctx, event, verified.body, applied...)
	} else {
		detail = s.directiveFeedback(ctx, event, verified.body, "abi-merge:")
	}
	s.acknowledge(ctx, target, event, verified.reviewID, outcome, detail)
}

func (s *Service) acknowledgeControl(ctx context.Context, request common.ControlRequest, verified verifiedControl, status string, applied bool) {
	s.logger.InfoContext(ctx, "task control acknowledged", "command", request.Command, "event_id", request.Event.ID)
	if request.Command == common.ControlRestart && request.Target.Type == targetIssue {
		hint := s.directiveFeedback(ctx, request.Event, verified.body, "abi-repo:", "abi-merge:")
		status = strings.TrimSpace(status + "\n\n" + hint)
	} else if request.Command == common.ControlRestart {
		s.directiveFeedback(ctx, request.Event, verified.body, "abi-merge:")
	} else {
		s.directiveFeedback(ctx, request.Event, verified.body)
	}
	outcome := feedbackAccepted
	switch {
	case request.Command == common.ControlStatus:
		outcome = feedbackStatus
		// Repeating the same command requests a fresh snapshot, distinct from a delivery retry.
		status += "\n\n" + feedbackMarker(request.Event, ":status:"+uuid.NewString())
	case !applied:
		outcome = feedbackSkipped
	case request.Command == common.ControlRestart && request.Target.Type == targetPull:
		outcome = feedbackWorking
	}
	s.acknowledge(ctx, request.Target, request.Event, verified.reviewID, outcome, status)
}

func rejectionDetail(ctx context.Context, err error) string {
	_, reason := requestError(ctx, err)
	return "I couldn't process this request: " + reason + "."
}

func (s *Service) missingCommand() string {
	return "I couldn't find a request. Start a comment with `@" + s.cfg.ControlBot + "` followed by a task or command."
}

var runnerSkipDetails = map[string]string{
	common.SkipCommandSize: "The request exceeds the 8 KiB limit. Please shorten it and try again.",
	common.SkipRequestSize: "The request and its context exceed the server's 256 KiB limit.",
	common.SkipContext:     "abi-cli couldn't collect the discussion from GitHub. Check the workflow log for details.",
	common.SkipGitHub:      "abi-cli couldn't access GitHub. Check the workflow token and repository permissions.",
	common.SkipClosedPull:  "The pull request is closed.",
	common.SkipFork:        "Pull requests from forks aren't supported.",
	common.SkipStaleReview: "The review is for an older commit. Submit a review on the current pull request head.",
	common.SkipReviewState: "Only comments and requests for changes can start work from a review.",
	common.SkipState:       "abi-cli couldn't save the task state or workflow outputs. Check the workflow log for details.",
	common.SkipDispatch:    "abi-cli couldn't confirm delivery to the server. Check the CI job log before retrying.",
}

func (s *Service) acknowledgeRejection(ctx context.Context, t common.Target, e common.TriggerEvent, verified verifiedControl, cause error) {
	if errors.Is(cause, errAutomatedEvent) || s.validateTrigger(ctx, &t, e) != nil {
		return
	}
	if err := s.skippedMention(ctx, t, e, verified, rejectionDetail(ctx, cause)); err != nil {
		s.logger.DebugContext(ctx, "cannot verify skipped mention", "event_id", e.ID, "error", err)
	}
}

func (s *Service) skippedMention(ctx context.Context, t common.Target, e common.TriggerEvent, verified verifiedControl, detail string) error {
	// A rejected retry of an accepted request is not a skipped command.
	if _, err := s.store.GetExecutionByEvent(ctx, eventKey(t, e)); !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if verified == (verifiedControl{}) {
		var err error
		verified, err = s.verifySkippedTrigger(ctx, t, e)
		if err != nil {
			return err
		}
	}
	if !mention.Contains(verified.body, s.cfg.ControlBot) {
		return reject(errInvalidRequest, "triggering comment does not mention the bot")
	}
	s.acknowledgeSkipped(ctx, t, e, verified, detail)
	return nil
}

func (s *Service) acknowledgeSkipped(ctx context.Context, t common.Target, e common.TriggerEvent, verified verifiedControl, detail string) {
	if t.Type == targetIssue {
		hint := s.directiveFeedback(ctx, e, verified.body, "abi-repo:", "abi-tag:", "abi-effort:", "abi-merge:")
		detail = strings.TrimSpace(detail + "\n\n" + hint)
	}
	s.acknowledge(ctx, t, e, verified.reviewID, feedbackSkipped, detail)
}

// Skipped mentions can include inline comments and reviews that are no longer current.
func (s *Service) verifySkippedTrigger(ctx context.Context, t common.Target, e common.TriggerEvent) (verifiedControl, error) {
	var verified verifiedControl
	switch e.Type {
	case common.EventIssueOpened:
		issue, err := s.issue(ctx, t.Repository, t.Number)
		if err != nil {
			return verified, err
		}
		if _, _, err := s.issueStart(ctx, issue, e); err != nil {
			return verified, err
		}
		verified.body = issue.body
	case eventPullReview:
		host, ok := s.provider.(reviewProvider)
		if !ok {
			return verified, errInvalidRequest
		}
		return host.review(ctx, t.Repository, t.Number, e, false)
	default:
		comment, err := s.verifiedComment(ctx, t, e)
		if err != nil {
			return verified, err
		}
		verified.body = comment.body
	}
	return verified, nil
}

func (s *Service) deliverComments(ctx context.Context, now int64) error {
	pending, err := s.store.ListPendingComments(ctx, now)
	if err != nil {
		return err
	}
	if err := runBatch(ctx, now, pending, s.deliverComment); err != nil {
		return err
	}
	feedback, err := s.store.ListPendingCommandFeedback(ctx, now)
	if err != nil {
		return err
	}
	return runBatch(ctx, now, feedback, s.retryFeedback)
}

func (s *Service) deliverComment(ctx context.Context, execution db.ListPendingCommentsRow, now int64) error {
	common.LogAttrs(ctx).ExecutionID = execution.ID
	s.setTaskLogAttrs(ctx, execution.TaskID, execution.OriginRepository, execution.OriginType, execution.OriginNumber,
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
	if s.retryable(err) {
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
	target := common.Target{
		Repository: execution.TargetRepository,
		Type:       execution.TargetType,
		Number:     int(execution.TargetNumber),
	}
	marker := common.ExecutionMarkerPrefix + execution.ID + " -->"
	if execution.CommentAttempts > 0 {
		s.logger.DebugContext(ctx, "checking for existing result comment")
		id, err := s.recoverComment(ctx, target, marker, execution.CommentStartedAt)
		if err != nil || id != 0 {
			return id, err
		}
	}
	s.logger.DebugContext(ctx, "posting result comment")
	return s.publishComment(ctx, target, text+"\n\n"+marker)
}

func (s *Service) executionErrorDetail(id string, encrypted []byte) (string, error) {
	detail, err := s.cipher.Open("executions", id, "error", encrypted)
	if err != nil {
		return "", errTaskData
	}
	return truncateComment(s.redact(detail), 1000), nil
}

func (s *Service) resultText(execution db.ListPendingCommentsRow) (string, error) {
	const reportLimit = 8000
	const noChecks = "\n\nChecks: none reported."

	text := "Execution " + execution.Status + "."
	if execution.Error != nil {
		detail, err := s.executionErrorDetail(execution.ID, execution.Error)
		if err != nil {
			return "", err
		}
		text += "\n\n" + detail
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
		text += "\n\n" + s.pullLink(execution.SourceRepository, execution.PullNumber.Int64)
		if execution.AutoMerge && execution.Status == "succeeded" {
			text += "\n\nRequested auto-merge. Check the link above for the current status."
		}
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
	return redactValues(text, s.secretValues(s.serviceSecrets(s.passthroughEnvironment()), nil))
}

func (s *Service) serviceSecrets(passthrough map[string]string) []string {
	secrets := []string{s.cfg.APIKey}
	for _, service := range s.controller.services {
		secrets = append(secrets, service.cfg.configuredToken())
	}
	for _, value := range passthrough {
		secrets = append(secrets, value)
	}
	return secrets
}

func (s *Service) secretValues(service []string, setup map[string]string, excludeNames ...string) []string {
	secrets := append(slices.Clip(service), os.Getenv("TASK_ENCRYPTION_KEY"))
	secrets = s.appendProtectedTokens(secrets)
	for name, value := range setup {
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

func (outcome agentOutcome) report(message string) string {
	if saved := outcome.checkpoint; saved.Ref != "" {
		message = strings.TrimSpace(message + " Local work before branch repair was saved as `" + saved.Ref + "` (`" + saved.SHA + "`).")
	}
	if message == "" {
		return outcome.summary
	}
	if outcome.summary == "" {
		return message
	}
	return message + "\n\nAgent report:\n\n" + outcome.summary
}

func retrySeconds(attempt int64) int64 {
	delays := backoff.Backoff{
		Min:    5 * time.Second,
		Max:    5 * time.Minute,
		Jitter: true,
	}
	return int64(delays.ForAttempt(float64(attempt)) / time.Second)
}

func retryableStatus(status int) bool {
	return status == http.StatusTooManyRequests || status == http.StatusRequestTimeout || status >= 500 && status < 600
}
