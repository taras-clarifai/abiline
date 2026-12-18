package abicli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-github/v93/github"
	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/mention"
)

const (
	targetIssue       = "issue"
	targetPull        = "pull_request"
	issueCommentEvent = "issue_comment"
	pullReviewEvent   = "pull_request_review"
	workflowRunEvent  = "workflow_run"
)

var (
	errInvalidEvent = errors.New("invalid GitHub event payload")
	errFileTooLarge = errors.New("input file exceeds size limit")
	shaPattern      = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

func validTarget(t common.Target) bool {
	return t.Number > 0 && (t.Type == targetIssue || t.Type == targetPull) &&
		common.ValidateGitHubRepository(t.Repository)
}

type githubEvent struct {
	Action     string                    `json:"action"`
	Repository *github.Repository        `json:"repository"`
	Issue      *github.Issue             `json:"issue"`
	Comment    *github.IssueComment      `json:"comment"`
	Pull       *github.PullRequest       `json:"pull_request"`
	Review     *github.PullRequestReview `json:"review"`
	Run        *github.WorkflowRun       `json:"workflow_run"`
	Number     int                       `json:"number"`
}

type trigger struct {
	bot        string
	target     common.Target
	event      common.TriggerEvent
	author     *github.User
	mentioned  bool
	skipReason string
	control    string
	message    string
	directives mention.Directives
	at         time.Time
}

func (e githubEvent) trigger(name, bot string) (trigger, error) {
	switch name {
	case "issues":
		return e.issueOpened(bot)
	case issueCommentEvent:
		return e.issueComment(bot)
	case pullReviewEvent:
		if e.Action == "submitted" {
			return reviewTrigger(e.Repository.GetFullName(), e.Pull.GetNumber(), e.Review, bot)
		}
	}
	return trigger{}, errInvalidEvent
}

func (e githubEvent) issueOpened(bot string) (trigger, error) {
	t := common.Target{
		Repository: e.Repository.GetFullName(),
		Type:       targetIssue,
		Number:     e.Issue.GetNumber(),
	}
	if e.Action != "opened" || !validTarget(t) || e.Issue.IsPullRequest() ||
		e.Issue.GetID() <= 0 || e.Issue.GetUser().GetLogin() == "" {
		return trigger{}, errInvalidEvent
	}
	message, directives := mention.ParseIssueStart(e.Issue.GetBody(), e.Issue.GetTitle(), bot)
	return trigger{
		bot:    bot,
		target: t,
		event: common.TriggerEvent{
			Type: common.EventIssueOpened,
			ID:   strconv.FormatInt(e.Issue.GetID(), 10),
		},
		author:     e.Issue.GetUser(),
		mentioned:  message != "",
		message:    message,
		directives: directives,
	}, nil
}

func (e githubEvent) issueComment(bot string) (trigger, error) {
	if e.Action != "created" || e.Issue == nil {
		return trigger{}, errInvalidEvent
	}
	t := common.Target{
		Repository: e.Repository.GetFullName(),
		Type:       targetIssue,
		Number:     e.Issue.GetNumber(),
	}
	if e.Issue.IsPullRequest() {
		t.Type = targetPull
	}
	if !validTarget(t) || e.Comment.GetID() <= 0 || e.Comment.GetUser().GetLogin() == "" {
		return trigger{}, errInvalidEvent
	}
	control, message, directives := mention.Parse(e.Comment.GetBody(), bot, t.Type == targetIssue)
	return trigger{
		bot:    bot,
		target: t,
		event: common.TriggerEvent{
			Type: issueCommentEvent,
			ID:   strconv.FormatInt(e.Comment.GetID(), 10),
		},
		author:     e.Comment.GetUser(),
		mentioned:  mention.Contains(e.Comment.GetBody(), bot),
		control:    control,
		message:    message,
		directives: directives,
		at:         e.Comment.GetCreatedAt().Time,
	}, nil
}

func reviewTrigger(repo string, number int, review *github.PullRequestReview, bot string) (trigger, error) {
	t := common.Target{
		Repository: repo,
		Type:       targetPull,
		Number:     number,
	}
	if !validTarget(t) || review.GetID() <= 0 || review.GetUser().GetLogin() == "" {
		return trigger{}, errInvalidEvent
	}
	if !shaPattern.MatchString(review.GetCommitID()) || review.GetSubmittedAt().IsZero() {
		return trigger{}, errInvalidEvent
	}
	var control, message, skipReason string
	switch strings.ToUpper(review.GetState()) {
	case "COMMENTED", "CHANGES_REQUESTED":
		control, message, _ = mention.Parse(review.GetBody(), bot, false)
	default:
		skipReason = common.SkipReviewState
	}
	return trigger{
		bot:    bot,
		target: t,
		event: common.TriggerEvent{
			Type:    pullReviewEvent,
			ID:      strconv.FormatInt(review.GetID(), 10),
			HeadSHA: review.GetCommitID(),
		},
		author:     review.GetUser(),
		mentioned:  mention.Contains(review.GetBody(), bot),
		skipReason: skipReason,
		control:    control,
		message:    message,
		at:         review.GetSubmittedAt().Time,
	}, nil
}

func botLogin(bot string) string {
	if login := os.Getenv("ABI_BOT_LOGIN"); login != "" {
		return login
	}
	return bot
}

func (t trigger) fromAutomation() bool {
	return strings.EqualFold(t.author.GetType(), "Bot") || strings.EqualFold(t.author.GetLogin(), botLogin(t.bot))
}

func readEvent() (githubEvent, error) {
	var event githubEvent
	body, err := readLimited(os.Getenv("GITHUB_EVENT_PATH"), 2<<20)
	if err != nil {
		return event, fmt.Errorf("read GITHUB_EVENT_PATH: %w", err)
	}
	if json.Unmarshal(body, &event) != nil {
		return event, errInvalidEvent
	}
	return event, nil
}

func (e githubEvent) closure(name string) (common.Target, string, error) {
	if e.Action != "closed" {
		return common.Target{}, "", errInvalidEvent
	}
	t := common.Target{
		Repository: e.Repository.GetFullName(),
	}
	var reason string
	switch name {
	case "issues":
		t.Type = targetIssue
		t.Number = e.Issue.GetNumber()
		reason = "issue_closed"
	case "pull_request", "pull_request_target":
		t.Type = targetPull
		t.Number = e.Pull.GetNumber()
		if t.Number == 0 {
			t.Number = e.Number
		}
		reason = "pr_closed"
	}
	if !validTarget(t) {
		return common.Target{}, "", errInvalidEvent
	}
	return t, reason, nil
}

func readLimited(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err == nil && int64(len(data)) > limit {
		return nil, errFileTooLarge
	}
	return data, err
}
