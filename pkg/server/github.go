package server

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/go-github/v93/github"
	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
)

var errReviewReaction = errors.New("GitHub did not confirm the review reaction")
var errGitHubPermanent = fmt.Errorf("%w: permanent rejection", errGitHub)

func (s *githubHost) retryable(err error) bool {
	if errors.Is(err, errNotFound) || errors.Is(err, errGitHubPermanent) {
		return false
	}
	var rate *github.RateLimitError
	var abuse *github.AbuseRateLimitError
	if errors.As(err, &rate) || errors.As(err, &abuse) {
		return true
	}
	response, ok := errors.AsType[*github.ErrorResponse](err)
	if !ok || response.Response == nil {
		return true
	}
	// Reconcile writes before trying again with a fresh installation token.
	status := response.Response.StatusCode
	return retryableGitHubStatus(status) || status == http.StatusUnauthorized && s.installation != nil
}

type githubHost struct {
	github, feedback, reactions *github.Client
	logger                      *slog.Logger
	cfg                         *Config
	installation                *githubInstallation
	tokenOwnerID                atomic.Int64
}

func (s *githubHost) gitTokenSource() func(context.Context) (string, error) {
	if s.installation != nil {
		return s.installation.token
	}
	return nil
}

func (s *githubHost) setTokenProtector(protect func(context.Context, string, time.Time) error) {
	if s.installation != nil {
		s.installation.protect = protect
	}
}

func newGitHubHost(cfg *Config, logger *slog.Logger, options ...github.ClientOptionsFunc) (*githubHost, error) {
	base, err := github.NewClient(options...)
	if err != nil {
		return nil, err
	}
	transport := cmp.Or(base.Client().Transport, http.DefaultTransport)
	var installation *githubInstallation
	if app := cfg.githubApp(); app != nil {
		if strings.TrimSpace(app.ignoredPAT) != "" {
			logger.Error("Both github.app and GITHUB_PAT are configured; using GitHub App and ignoring GITHUB_PAT")
		}
		installation = newGitHubInstallation(app, base, logger)
		transport = installation
	}
	// Keep reaction, comment and task API rate-limit caches independent.
	newClient := func() (*github.Client, error) {
		opts := []github.ClientOptionsFunc{
			github.WithTimeout(requestTimeout),
			github.WithTransport(&githubRetryTransport{
				base:   transport,
				logger: logger,
			}),
		}
		if installation == nil && cfg.GitToken != "" {
			opts = append(opts, github.WithAuthToken(cfg.GitToken))
		}
		return base.Clone(opts...)
	}
	client, err := newClient()
	if err != nil {
		return nil, err
	}
	feedback, err := newClient()
	if err != nil {
		return nil, err
	}
	reactions, err := newClient()
	if err != nil {
		return nil, err
	}
	return &githubHost{
		github:       client,
		feedback:     feedback,
		reactions:    reactions,
		logger:       logger,
		cfg:          cfg,
		installation: installation,
	}, nil
}

func fromGitHub(p *github.PullRequest) *pullRequest {
	if p == nil {
		return nil
	}
	return &pullRequest{
		number:    p.GetNumber(),
		nodeID:    p.GetNodeID(),
		title:     p.GetTitle(),
		body:      p.GetBody(),
		state:     p.GetState(),
		draft:     p.GetDraft(),
		autoMerge: p.AutoMerge != nil,
		merged:    p.GetMerged() || p.MergedAt != nil,
		branch:    p.GetHead().GetRef(),
		base:      p.GetBase().GetRef(),
		sha:       p.GetHead().GetSHA(),
		headRepo:  p.GetHead().GetRepo().GetFullName(),
		baseRepo:  p.GetBase().GetRepo().GetFullName(),
	}
}

func (s *githubHost) issue(ctx context.Context, repository string, number int) (issueInfo, error) {
	owner, repo, _ := strings.Cut(repository, "/")
	issue, response, err := s.github.Issues.Get(ctx, owner, repo, number)
	if err != nil {
		return issueInfo{}, s.githubValidationError(ctx, "get issue", response, err)
	}
	if issue.GetNumber() != number || issue.IsPullRequest() {
		return issueInfo{}, reject(errNotFound, "GitHub did not return the requested issue")
	}
	return issueInfo{
		state:    issue.GetState(),
		id:       issue.GetID(),
		nodeID:   issue.GetNodeID(),
		authorID: issue.GetUser().GetID(),
		author:   issue.GetUser().GetLogin(),
		bot:      strings.EqualFold(issue.GetUser().GetType(), "Bot"),
		body:     issue.GetBody(),
		title:    issue.GetTitle(),
	}, nil
}

func (s *githubHost) verifyIssueEditor(ctx context.Context, issue issueInfo) error {
	ctx = context.WithValue(ctx, githubReplayablePost{}, true)
	req, err := s.github.NewRequest(ctx, http.MethodPost, "graphql", map[string]any{
		"query":     `query($id: ID!) { node(id: $id) { ... on Issue { body lastEditedAt editor { __typename login } } } }`,
		"variables": map[string]string{"id": issue.nodeID},
	})
	if err != nil {
		return errGitHub
	}
	var result struct {
		Errors []any
		Data   struct {
			Node struct {
				Body         string
				LastEditedAt *time.Time
				Editor       *struct {
					Type  string `json:"__typename"`
					Login string
				}
			}
		}
	}
	if _, err := s.github.Do(req, &result); err != nil || len(result.Errors) != 0 {
		return errGitHub
	}
	node := result.Data.Node
	if node.Body == "" || node.Body != issue.body {
		return errConflict
	}
	if node.Editor == nil && node.LastEditedAt == nil {
		return nil
	}
	if node.Editor == nil || node.Editor.Type != "User" {
		return errNotAllowed
	}
	return s.cfg.authorize(node.Editor.Login)
}

func (s *githubHost) comment(ctx context.Context, t common.Target, id int64) (commentInfo, error) {
	s.logger.DebugContext(ctx, "verifying triggering comment", "comment_id", id)
	owner, repo, _ := strings.Cut(t.Repository, "/")

	comment, response, err := s.github.Issues.GetComment(ctx, owner, repo, id)
	if err != nil {
		return commentInfo{}, s.githubValidationError(ctx, "get comment", response, err)
	}
	wantURL := fmt.Sprintf("https://api.github.com/repos/%s/issues/%d", t.Repository, t.Number)
	if comment.GetID() != id || !strings.EqualFold(comment.GetIssueURL(), wantURL) {
		return commentInfo{}, reject(errInvalidRequest, "triggering comment does not belong to the requested target")
	}
	if strings.EqualFold(comment.GetUser().GetType(), "Bot") {
		return commentInfo{}, errAutomatedEvent
	}
	return commentInfo{
		authorID: comment.GetUser().GetID(),
		body:     comment.GetBody(),
		at:       comment.GetCreatedAt().Time,
		author:   comment.GetUser().GetLogin(),
	}, nil
}

func (s *githubHost) checkPushAccess(ctx context.Context, repo *github.Repository) error {
	switch {
	case repo.GetArchived():
		return errRepoArchived
	case repo.GetDisabled():
		return errRepoDisabled
	case repo.GetPermissions().GetPush():
		return nil
	case s.installation == nil:
		return errNoPushAccess
	}
	// GitHub can omit or report false for user-level push access on an installation token.
	client, err := s.installation.appClient()
	if err != nil {
		return err
	}
	owner, name, _ := strings.Cut(repo.GetFullName(), "/")
	installation, response, err := client.Apps.GetRepositoryInstallation(ctx, owner, name)
	if err != nil {
		return s.githubValidationError(ctx, "get repository installation", response, err)
	}
	if installation.GetID() != s.installation.app.InstallationID || !installation.GetSuspendedAt().IsZero() ||
		installation.GetPermissions().GetContents() != "write" {
		return errNoPushAccess
	}
	return nil
}

func (s *githubHost) verifySource(ctx context.Context, source *common.IssueSource) error {
	s.logger.DebugContext(ctx, "checking source repository", "repository", source.Repository, "base_branch", source.BaseBranch)
	owner, repo, _ := strings.Cut(source.Repository, "/")
	result, response, err := s.github.Repositories.Get(ctx, owner, repo)
	if err != nil {
		return s.githubValidationError(ctx, "get source repository", response, err)
	}
	if !strings.EqualFold(result.GetFullName(), source.Repository) {
		return reject(errNotFound, "GitHub returned a different source repository")
	}
	if err := s.checkPushAccess(ctx, result); err != nil {
		return err
	}
	if source.BaseBranch == "" {
		source.BaseBranch = result.GetDefaultBranch()
		if !validBranch(source.BaseBranch) {
			return reject(errInvalidRequest, "source repository has no valid default branch")
		}
	}
	ref := "refs/heads/" + source.BaseBranch
	actual, response, err := s.github.Git.GetRef(ctx, owner, repo, ref)
	if err != nil {
		return s.githubValidationError(ctx, "get source branch", response, err)
	}
	if actual.GetRef() != ref || !commitSHA.MatchString(actual.GetObject().GetSHA()) {
		return reject(errNotFound, "source branch did not resolve to a valid commit")
	}
	return nil
}

func (s *githubHost) githubValidationError(ctx context.Context, step string, response *github.Response, err error) error {
	if response != nil && response.Response != nil {
		logFailure(s.logger, ctx, "GitHub validation failed", errGitHub.Error(), response.Response, "step", step)
		if response.StatusCode >= 200 && response.StatusCode < 300 {
			return reject(errGitHub, step+": GitHub returned an invalid response")
		}
		if response.StatusCode == http.StatusNotFound {
			return reject(errNotFound, step+": GitHub returned 404; check the target and server token access")
		}
		kind := errGitHub
		if !s.retryable(err) {
			kind = errGitHubPermanent
		}
		return reject(kind, fmt.Sprintf("%s: GitHub returned HTTP %d", step, response.StatusCode))
	}
	s.logger.ErrorContext(ctx, "GitHub validation failed", "step", step, "error_type", fmt.Sprintf("%T", err))
	return reject(errGitHub, step+": GitHub validation unavailable")
}

func (s *githubHost) getPull(ctx context.Context, repository string, number int) (*pullRequest, error) {
	s.logger.DebugContext(ctx, "fetching pull request")
	owner, repo, _ := strings.Cut(repository, "/")
	pull, response, err := s.github.PullRequests.Get(ctx, owner, repo, number)
	if err != nil {
		return nil, s.githubValidationError(ctx, "get pull request", response, err)
	}
	if pull.GetNumber() != number || !strings.EqualFold(pull.GetBase().GetRepo().GetFullName(), repository) {
		return nil, reject(errNotFound, "GitHub returned a different pull request or base repository")
	}
	return fromGitHub(pull), nil
}

func (s *githubHost) verifyWritableHead(ctx context.Context, repository, ref, expected string) error {
	s.logger.DebugContext(ctx, "checking repository push access", "repository", repository, "branch", ref)
	// GetBranch calls the GitHub client's transport directly.
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	owner, name, _ := strings.Cut(repository, "/")
	repo, response, err := s.github.Repositories.Get(ctx, owner, name)
	if err != nil {
		return s.githubValidationError(ctx, "get pull request repository", response, err)
	}
	if !strings.EqualFold(repo.GetFullName(), repository) {
		return reject(errPublicationInvalid, "GitHub returned a different pull request repository")
	}
	if err := s.checkPushAccess(ctx, repo); err != nil {
		return err
	}
	if ref == repo.GetDefaultBranch() {
		return errDefaultBranch
	}
	branch, response, err := s.github.Repositories.GetBranch(ctx, owner, name, ref, 0)
	if err != nil {
		failure := s.githubValidationError(ctx, "get branch", response, err)
		if errors.Is(failure, errNotFound) {
			return errBranchNotFound
		}
		return failure
	}
	s.logger.DebugContext(ctx, "checking branch identity and protection", "expected_sha", expected,
		"actual_sha", branch.GetCommit().GetSHA(), "protected", branch.GetProtected())
	if branch.GetName() != ref || !commitSHA.MatchString(branch.GetCommit().GetSHA()) {
		return reject(errPublicationInvalid, "GitHub returned an unexpected branch or invalid commit")
	}
	if branch.GetCommit().GetSHA() != expected {
		return errBranchMoved
	}
	if branch.GetProtected() {
		return errProtectedBranch
	}
	return nil
}

func (s *githubHost) createPull(ctx context.Context, task db.Task, title, body string, draft bool) (*pullRequest, error) {
	owner, repo, _ := strings.Cut(task.SourceRepository, "/")
	pull, _, err := s.github.PullRequests.Create(ctx, owner, repo, github.CreatePullRequest{
		Title: github.Ptr(title),
		Body:  github.Ptr(body),
		Base:  task.BaseBranch,
		Head:  task.Branch,
		Draft: github.Ptr(draft),
	})
	response, ok := errors.AsType[*github.ErrorResponse](err)
	if !ok || response.Response == nil || response.Response.StatusCode != http.StatusUnprocessableEntity {
		return fromGitHub(pull), err
	}
	return nil, errPullRejected
}

const githubAutoMergeFields = `id baseRefName headRefName headRefOid merged isInMergeQueue autoMergeRequest { enabledAt }`

type githubAutoMergeStatus struct {
	ID, BaseRefName, HeadRefName, HeadRefOid string
	Merged                                   bool
	IsInMergeQueue                           *bool
	AutoMergeRequest                         *struct{}
}

func (pr githubAutoMergeStatus) matches(pull *pullRequest) bool {
	return pr.ID == pull.nodeID && pr.BaseRefName == pull.base && pr.HeadRefName == pull.branch && pr.HeadRefOid == pull.sha
}

func (pr githubAutoMergeStatus) active() bool {
	return pr.AutoMergeRequest != nil || pr.IsInMergeQueue != nil && *pr.IsInMergeQueue
}

func (s *githubHost) autoMergeActive(ctx context.Context, pull *pullRequest) (bool, error) {
	if pull.autoMerge || pull.draft {
		return pull.autoMerge, nil
	}
	if pull.nodeID == "" {
		return false, errGitHub
	}
	// REST's auto_merge field does not describe membership in a merge queue.
	ctx = context.WithValue(ctx, githubReplayablePost{}, true)
	req, err := s.github.NewRequest(ctx, http.MethodPost, "graphql", map[string]any{
		"query":     `query($id: ID!) { node(id: $id) { ... on PullRequest { ` + githubAutoMergeFields + ` } } }`,
		"variables": map[string]string{"id": pull.nodeID},
	})
	if err != nil {
		return false, errGitHub
	}
	var result struct {
		Errors []any
		Data   struct{ Node githubAutoMergeStatus }
	}
	if _, err := s.github.Do(req, &result); err != nil {
		return false, err
	}
	pr := result.Data.Node
	if len(result.Errors) != 0 || !pr.matches(pull) || pr.IsInMergeQueue == nil {
		return false, errGitHub
	}
	if pr.Merged {
		return false, errPublicationPending
	}
	return pr.active(), nil
}

func (s *githubHost) autoMergeMethod(ctx context.Context, repository string) (string, error) {
	owner, name, _ := strings.Cut(repository, "/")
	repo, response, err := s.github.Repositories.Get(ctx, owner, name)
	if err != nil {
		return "", s.githubValidationError(ctx, "get merge methods", response, err)
	}
	if !strings.EqualFold(repo.GetFullName(), repository) {
		return "", errGitHubPermanent
	}
	if repo.GetAllowSquashMerge() {
		return "SQUASH", nil
	}
	if !repo.GetAllowMergeCommit() && repo.GetAllowRebaseMerge() {
		return "REBASE", nil
	}
	return "MERGE", nil
}

func (s *githubHost) enableAutoMerge(ctx context.Context, pull *pullRequest, authorize func() error) (bool, error) {
	if pull.nodeID == "" {
		return false, errGitHubPermanent
	}
	method, err := s.autoMergeMethod(ctx, pull.baseRepo)
	if err != nil {
		return false, err
	}
	req, err := s.github.NewRequest(ctx, http.MethodPost, "graphql", map[string]any{
		"query": `mutation($input: EnablePullRequestAutoMergeInput!) {
			enablePullRequestAutoMerge(input: $input) {
				pullRequest { ` + githubAutoMergeFields + ` }
			}
		}`,
		"variables": map[string]any{"input": map[string]string{
			"pullRequestId":   pull.nodeID,
			"expectedHeadOid": pull.sha,
			"mergeMethod":     method,
		}},
	})
	if err != nil {
		return false, errGitHub
	}
	var result githubAutoMergeResponse
	if err := authorize(); err != nil {
		return false, err
	}
	var rateLimited *github.RateLimitError
	var secondaryLimited *github.AbuseRateLimitError
	if response, err := s.github.Do(req, &result); err != nil {
		if response != nil && (response.StatusCode == http.StatusTooManyRequests ||
			response.StatusCode == http.StatusUnauthorized && s.installation != nil) ||
			errors.As(err, &rateLimited) || errors.As(err, &secondaryLimited) {
			return false, errAutoMergeRetry
		}
		return false, err
	}
	return result.outcome(pull)
}

type githubAutoMergeResponse struct {
	Errors []struct{ Type string }
	Data   struct {
		EnablePullRequestAutoMerge struct {
			PullRequest githubAutoMergeStatus
		}
	}
}

func (result *githubAutoMergeResponse) outcome(pull *pullRequest) (merged bool, err error) {
	pr := result.Data.EnablePullRequestAutoMerge.PullRequest
	if len(result.Errors) == 1 && pr.ID == "" {
		switch result.Errors[0].Type {
		case "RATE_LIMITED":
			return false, errAutoMergeRetry
		case "FORBIDDEN", "UNPROCESSABLE", "NOT_FOUND":
			return false, errGitHubPermanent
		}
	}
	if len(result.Errors) != 0 {
		return false, errGitHub
	}
	if !pr.matches(pull) {
		return false, errAutoMergeTarget
	}
	if !pr.Merged && !pr.active() {
		return false, errConflict
	}
	return pr.Merged, nil
}

func (s *githubHost) findPull(ctx context.Context, task db.Task) (*pullRequest, error) {
	owner, repo, _ := strings.Cut(task.SourceRepository, "/")
	options := &github.PullRequestListOptions{
		State: "all",
		Head:  owner + ":" + task.Branch,
	}
	var matched *pullRequest
	for pull, err := range s.github.PullRequests.ListIter(ctx, owner, repo, options) {
		if err != nil {
			return nil, err
		}
		if matched != nil || pull == nil {
			return nil, errPublicationInvalid
		}
		matched = fromGitHub(pull)
	}
	return matched, nil
}

func (*githubHost) feedbackAnchor(e common.TriggerEvent) string {
	if e.Type == eventPullReview {
		return "#pullrequestreview-" + e.ID
	}
	return "#issuecomment-" + e.ID
}

func (s *githubHost) editFeedback(ctx context.Context, t common.Target, id int64, body string) error {
	owner, repo, _ := strings.Cut(t.Repository, "/")
	_, _, err := s.feedback.Issues.UpdateComment(ctx, owner, repo, id, github.IssueCommentRequest{
		Body: body,
	})
	return err
}

func (s *githubHost) react(ctx context.Context, t common.Target, e common.TriggerEvent, reviewID string) error {
	ctx = context.WithValue(ctx, githubReplayablePost{}, true)
	owner, repo, _ := strings.Cut(t.Repository, "/")
	switch e.Type {
	case common.EventIssueOpened:
		_, _, err := s.reactions.Reactions.CreateIssueReaction(ctx, owner, repo, t.Number, "eyes")
		return err
	case eventPullReview:
		return s.reactToReview(ctx, reviewID)
	default:
		id, _ := strconv.ParseInt(e.ID, 10, 64)
		_, _, err := s.reactions.Reactions.CreateIssueCommentReaction(ctx, owner, repo, id, "eyes")
		return err
	}
}

// GitHub's REST reaction endpoints cover inline comments, but not the review body.
func (s *githubHost) reactToReview(ctx context.Context, nodeID string) error {
	if nodeID == "" {
		return errReviewReaction
	}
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

func githubPostedComment(comment *github.IssueComment, fallback string) postedComment {
	return postedComment{
		id:        comment.GetID(),
		body:      cmp.Or(comment.GetBody(), fallback),
		createdAt: comment.GetCreatedAt().Time,
	}
}

func (s *githubHost) postComment(ctx context.Context, t common.Target, body string) (postedComment, error) {
	owner, repo, _ := strings.Cut(t.Repository, "/")
	comment, _, err := s.feedback.Issues.CreateComment(ctx, owner, repo, t.Number, github.IssueCommentRequest{
		Body: body,
	})
	return githubPostedComment(comment, body), err
}

func (s *githubHost) pullLink(repository string, number int64) string {
	return fmt.Sprintf("Pull request: https://github.com/%s/pull/%d", repository, number)
}

func (s *githubHost) currentUserID(ctx context.Context) (int64, error) {
	if id := s.tokenOwnerID.Load(); id != 0 {
		return id, nil
	}
	user, _, err := s.feedback.Users.Get(ctx, "")
	if err != nil {
		return 0, err
	}
	id := user.GetID()
	if id <= 0 {
		return 0, errInvalidCommentResponse
	}
	s.tokenOwnerID.Store(id)
	return id, nil
}

func (s *githubHost) ownsComment(comment *github.IssueComment, patUserID int64) bool {
	if s.installation != nil {
		return comment.GetPerformedViaGithubApp().GetID() == s.installation.app.ID && comment.GetUser().GetType() == "Bot"
	}
	return comment.GetUser().GetID() == patUserID
}

func (s *githubHost) findResultComment(ctx context.Context, t common.Target, marker string, startedAt sql.NullInt64) (postedComment, error) {
	var patUserID int64
	if s.installation == nil {
		var err error
		patUserID, err = s.currentUserID(ctx)
		if err != nil {
			return postedComment{}, err
		}
	}
	owner, repo, _ := strings.Cut(t.Repository, "/")
	options := &github.IssueListCommentsOptions{
		ListOptions: github.ListOptions{PerPage: 100},
	}
	if startedAt.Valid {
		since := time.Unix(startedAt.Int64, 0).UTC().Add(-time.Minute)
		options.Since = &since
	}
	for {
		comments, response, err := s.feedback.Issues.ListComments(ctx, owner, repo, t.Number, options)
		if err != nil {
			return postedComment{}, err
		}
		for _, comment := range comments {
			if s.ownsComment(comment, patUserID) && comment.GetID() > 0 && common.CommentMarker(comment.GetBody()) == marker {
				return githubPostedComment(comment, ""), nil
			}
		}
		if response.NextPage == 0 {
			return postedComment{}, nil
		}
		if response.NextPage <= options.Page {
			return postedComment{}, errGitHub
		}
		options.Page = response.NextPage
	}
}

func (s *githubHost) ensureLabel(ctx context.Context, owner, repo, name string) error {
	_, response, err := s.github.Issues.GetLabel(ctx, owner, repo, url.PathEscape(name))
	if err == nil || response == nil || response.StatusCode != http.StatusNotFound {
		return err
	}
	_, _, err = s.github.Issues.CreateLabel(ctx, owner, repo, github.CreateIssueLabelRequest{
		Name: name,
	})
	return err
}

func (s *githubHost) applyLabel(ctx context.Context, target common.Target, desired string) error {
	ctx = context.WithValue(ctx, githubReplayablePost{}, true)
	owner, repo, _ := strings.Cut(target.Repository, "/")
	number := target.Number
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
		if err := s.ensureLabel(ctx, owner, repo, desired); err != nil {
			return err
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
