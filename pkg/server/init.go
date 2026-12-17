package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/google/go-github/v93/github"
	"github.com/google/uuid"
	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
	"gitlab.com/intmaker/abiline/pkg/mention"
)

const (
	targetIssue       = "issue"
	targetPull        = "pull_request"
	eventIssueComment = "issue_comment"
)

var commitSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

func validateRequestTarget(ctx context.Context, t *common.Target) error {
	t.Repository = strings.ToLower(t.Repository)
	if (t.Type != targetIssue && t.Type != targetPull) || t.Number <= 0 || !common.ValidateGitHubRepository(t.Repository) {
		return reject(errInvalidRequest, "invalid target repository, type or number")
	}
	setGitHubTarget(common.LogAttrs(ctx), t.Repository, t.Type, int64(t.Number))
	return nil
}

func validateIssueSource(source *common.IssueSource, allowDefaultBranch bool) bool {
	source.Repository = strings.ToLower(source.Repository)
	return common.ValidateGitHubRepository(source.Repository) &&
		(allowDefaultBranch && source.BaseBranch == "" || validBranch(source.BaseBranch))
}

func validateTrigger(ctx context.Context, t *common.Target, e common.TriggerEvent) error {
	if err := validateRequestTarget(ctx, t); err != nil {
		return err
	}
	id, err := strconv.ParseInt(e.ID, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != e.ID {
		return reject(errInvalidRequest, "trigger event ID must be a positive decimal integer")
	}
	if e.Type == eventIssueComment && e.HeadSHA == "" ||
		e.Type == common.EventIssueOpened && t.Type == targetIssue && e.HeadSHA == "" ||
		e.Type == eventPullReview && t.Type == targetPull && commitSHA.MatchString(e.HeadSHA) {
		return nil
	}
	return reject(errInvalidRequest, "invalid trigger type or head SHA for this target")
}

// The JSON decoder calls UnmarshalJSON for each occurrence, including null.
type singleString struct {
	value *string
}

func (field *singleString) UnmarshalJSON(data []byte) error {
	if field.value != nil || json.Unmarshal(data, &field.value) != nil || field.value == nil {
		return reject(errInvalidRequest, "task tag and effort must each be a single string")
	}
	return nil
}

func (s *Service) initTask(w http.ResponseWriter, r *http.Request) {
	var request struct {
		common.InitRequest
		Tag    singleString `json:"tag"`
		Effort singleString `json:"effort"`
	}
	if err := decodeRequest(w, r, &request); err != nil {
		s.respondError(w, r, err)
		return
	}
	if request.Tag.value != nil {
		request.InitRequest.Tag = *request.Tag.value
	}
	if request.Effort.value != nil {
		effort, ok := common.ParseEffort(*request.Effort.value)
		if !ok {
			s.respondError(w, r, reject(errInvalidRequest, "effort must be easy, default or hard"))
			return
		}
		request.InitRequest.Effort = effort
	}
	reply, err := s.reserve(r.Context(), request.InitRequest)
	if err != nil {
		s.respondError(w, r, err)
		return
	}
	s.logger.InfoContext(r.Context(), "task reservation accepted", common.LogStatus, http.StatusOK, "created", reply.Created)
	s.notify()
	common.WriteJSON(w, http.StatusOK, reply)
}

func (s *Service) reserve(ctx context.Context, request common.InitRequest) (common.InitResponse, error) {
	if err := validateTrigger(ctx, &request.Target, request.Event); err != nil {
		return common.InitResponse{}, err
	}
	if _, ok := s.cfg.TaskTags[request.Tag]; request.Tag != "" && !ok {
		return common.InitResponse{}, reject(errInvalidRequest, "unknown task tag")
	}
	t := request.Target
	s.logger.DebugContext(ctx, "reserving task", "event_type", request.Event.Type, "event_id", request.Event.ID)
	if t.Type == targetPull {
		request.Source = nil
		request.NewIssueSource = nil
		return s.reservePull(ctx, request)
	}
	source := request.Source
	if source != nil && (request.NewIssueSource != nil || !validateIssueSource(source, false)) {
		return common.InitResponse{}, reject(errInvalidRequest, "source requires a repository and base branch and cannot be combined with new_issue_source")
	}
	if err := s.verifyIssueTrigger(ctx, t, request.Event, ""); err != nil {
		return common.InitResponse{}, err
	}

	reply, err := s.existingReservation(ctx, request, nil)
	if !errors.Is(err, sql.ErrNoRows) {
		return reply, err
	}
	if source == nil {
		source = request.NewIssueSource
		if source == nil || !validateIssueSource(source, true) {
			return common.InitResponse{}, reject(errInvalidRequest, "a new issue task requires a valid source repository and optional base branch")
		}
	}
	if err := s.verifySource(ctx, source); err != nil {
		return common.InitResponse{}, err
	}
	lock := s.admissionLock(t)
	lock.Lock()
	defer lock.Unlock()
	if err := s.verifyIssueState(ctx, t.Repository, t.Number, "open"); err != nil {
		return common.InitResponse{}, err
	}
	return s.insertReservation(ctx, request, nil)
}

func (s *Service) insertReservation(ctx context.Context, request common.InitRequest, pull *github.PullRequest) (common.InitResponse, error) {
	params := db.ReserveTaskParams{
		ID:               "task_" + uuid.NewString(),
		OriginType:       request.Target.Type,
		OriginRepository: request.Target.Repository,
		OriginNumber:     int64(request.Target.Number),
		InitialEventType: request.Event.Type,
		InitialEventID:   request.Event.ID,
		ExpiresAt:        s.expiry(),
		Submodules:       request.Submodules,
		Tag:              request.Tag,
		Effort:           request.Effort,
	}
	if pull != nil {
		params.SourceRepository = request.Target.Repository
		params.BaseBranch = pull.GetBase().GetRef()
		params.Branch = pull.GetHead().GetRef()
		params.PullNumber = sql.NullInt64{
			Int64: params.OriginNumber,
			Valid: true,
		}
		params.ExpectedSha = pull.GetHead().GetSHA()
		params.PublishedSha = params.ExpectedSha
	} else {
		source := request.Source
		if source == nil {
			source = request.NewIssueSource
		}
		params.SourceRepository = source.Repository
		params.BaseBranch = source.BaseBranch
	}
	tag, err := s.cfg.taskTag(params.Tag, params.SourceRepository)
	if err != nil {
		return common.InitResponse{}, err
	}
	params.TagSetup = len(tag.Setup) != 0
	params.TagCleanup = len(tag.Cleanup) != 0
	var rows int64
	err = s.store.Transaction(ctx, func(q *db.Queries) error {
		var err error
		rows, err = q.ReserveTask(ctx, params)
		if err != nil || rows == 0 {
			return err
		}
		return s.requireQueueSpace(ctx, q)
	})
	if err != nil {
		return common.InitResponse{}, err
	}
	if rows == 1 {
		common.LogAttrs(ctx).TaskID = params.ID
		s.logger.DebugContext(ctx, "new task reserved", "repository", params.SourceRepository, "base_branch", params.BaseBranch, "branch", params.Branch, "tag", params.Tag)
		return common.InitResponse{
			TaskID:  params.ID,
			Tag:     params.Tag,
			Created: new(true),
		}, nil
	}
	reply, err := s.existingReservation(ctx, request, pull)
	if pull != nil && errors.Is(err, sql.ErrNoRows) {
		return common.InitResponse{}, reject(errConflict, "pull request branch is already reserved by another task")
	}
	return reply, err
}

func checkTaskEvent(task db.Task, event common.TriggerEvent) error {
	if task.InitialEventType == event.Type && task.InitialEventID == event.ID {
		return nil
	}
	if !task.InitializedAt.Valid {
		return reject(errConflict, "task is waiting for its initial submission; rerun the original workflow")
	}
	if event.Type == common.EventIssueOpened {
		return reject(errConflict, "issue opening event does not match the existing task")
	}
	return nil
}

func (s *Service) existingReservation(ctx context.Context, request common.InitRequest, pull *github.PullRequest) (common.InitResponse, error) {
	task, err := taskForTarget(ctx, s.store.Queries, request.Target)
	if err != nil {
		return common.InitResponse{}, err
	}
	setStoredTaskLogAttrs(ctx, task)
	s.logger.DebugContext(ctx, "found existing task", "lifecycle", task.Lifecycle, "initialized", task.InitializedAt.Valid)
	if err := checkTaskEvent(task, request.Event); err != nil {
		return common.InitResponse{}, err
	}
	if pull != nil {
		if err := s.verifyCurrentPull(ctx, task, pull); err != nil {
			return common.InitResponse{}, err
		}
	}
	source := request.Source
	if source != nil && (source.Repository != task.SourceRepository || source.BaseBranch != task.BaseBranch) {
		return common.InitResponse{}, reject(errConflict, "source repository or base branch differs from the reserved task")
	}
	if err := s.checkTaskAdmission(ctx, s.store.Queries, task); err != nil {
		return common.InitResponse{}, err
	}
	return common.InitResponse{
		TaskID:  task.ID,
		Tag:     task.Tag,
		Created: new(false),
	}, nil
}

func (s *Service) verifyOriginIssue(ctx context.Context, task db.Task) error {
	if task.OriginType != targetIssue {
		return nil
	}
	return s.verifyIssueState(ctx, task.OriginRepository, int(task.OriginNumber), "open")
}

func (s *Service) verifyIssueState(ctx context.Context, repository string, number int, state string) error {
	_, err := s.verifiedIssue(ctx, repository, number, state)
	return err
}

func (s *Service) verifiedIssue(ctx context.Context, repository string, number int, state string) (*github.Issue, error) {
	owner, repo, _ := strings.Cut(repository, "/")
	issue, response, err := s.github.Issues.Get(ctx, owner, repo, number)
	if err != nil {
		return nil, s.githubValidationError(ctx, "get issue", response, err)
	}
	s.logger.DebugContext(ctx, "checking issue state", "expected_state", state, "actual_state", issue.GetState())
	if issue.GetNumber() != number || issue.IsPullRequest() {
		return nil, reject(errNotFound, "GitHub did not return the requested issue")
	}
	if issue.GetState() != state {
		return nil, reject(errConflict, "issue must be "+state)
	}
	return issue, nil
}

func (s *Service) verifyIssueTrigger(ctx context.Context, t common.Target, event common.TriggerEvent, message string) error {
	issue, err := s.verifiedIssue(ctx, t.Repository, t.Number, "open")
	if err != nil {
		return err
	}
	if event.Type == eventIssueComment {
		_, err := s.verifiedComment(ctx, t, event)
		return err
	}
	if strconv.FormatInt(issue.GetID(), 10) != event.ID {
		return reject(errInvalidRequest, "opening event ID does not match the issue")
	}
	if err := s.authorize(issue.GetUser().GetLogin()); err != nil {
		return err
	}
	request, _ := mention.ParseIssueStart(issue.GetBody(), issue.GetTitle(), s.cfg.ControlBot)
	if request == "" {
		return reject(errInvalidRequest, "issue does not contain a valid task-start request")
	}
	if message != "" && message != request {
		return reject(errInvalidRequest, "submission does not match the current issue request")
	}
	return nil
}

func (s *Service) verifiedComment(ctx context.Context, t common.Target, e common.TriggerEvent) (*github.IssueComment, error) {
	s.logger.DebugContext(ctx, "verifying triggering comment", "comment_id", e.ID)
	owner, repo, _ := strings.Cut(t.Repository, "/")
	id, _ := strconv.ParseInt(e.ID, 10, 64)
	comment, response, err := s.github.Issues.GetComment(ctx, owner, repo, id)
	if err != nil {
		return nil, s.githubValidationError(ctx, "get comment", response, err)
	}
	wantURL := fmt.Sprintf("https://api.github.com/repos/%s/issues/%d", t.Repository, t.Number)
	if comment.GetID() != id || !strings.EqualFold(comment.GetIssueURL(), wantURL) {
		return nil, reject(errInvalidRequest, "triggering comment does not belong to the requested target")
	}
	return comment, s.authorize(comment.GetUser().GetLogin())
}

func (s *Service) authorize(login string) error {
	if login == "" || len(s.cfg.AllowedUsers) != 0 && !slices.ContainsFunc(s.cfg.AllowedUsers, func(allowed string) bool {
		return strings.EqualFold(login, allowed)
	}) {
		return errNotAllowed
	}
	return nil
}

func (s *Service) verifySource(ctx context.Context, source *common.IssueSource) error {
	s.logger.DebugContext(ctx, "checking source repository", "repository", source.Repository, "base_branch", source.BaseBranch)
	owner, repo, _ := strings.Cut(source.Repository, "/")
	result, response, err := s.github.Repositories.Get(ctx, owner, repo)
	if err != nil {
		return s.githubValidationError(ctx, "get source repository", response, err)
	}
	switch {
	case !strings.EqualFold(result.GetFullName(), source.Repository):
		return reject(errNotFound, "GitHub returned a different source repository")
	case result.GetArchived():
		return errRepoArchived
	case result.GetDisabled():
		return errRepoDisabled
	case !result.GetPermissions().GetPush():
		return errNoPushAccess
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

func (s *Service) githubValidationError(ctx context.Context, step string, response *github.Response, err error) error {
	if response != nil && response.Response != nil {
		s.logFailure(ctx, "GitHub validation failed", errGitHub.Error(), response.Response, "step", step)
		if response.StatusCode >= 200 && response.StatusCode < 300 {
			return reject(errGitHub, step+": GitHub returned an invalid response")
		}
		if response.StatusCode == http.StatusNotFound {
			return reject(errNotFound, step+": GitHub returned 404; check the target and server token access")
		}
		return reject(errGitHub, fmt.Sprintf("%s: GitHub returned HTTP %d", step, response.StatusCode))
	}
	s.logError(ctx, "GitHub validation failed", err, "step", step)
	return reject(errGitHub, step+": GitHub validation unavailable")
}

func validBranch(branch string) bool {
	if len(branch) == 0 || len(branch) > 255 || strings.HasPrefix(branch, "-") ||
		strings.HasSuffix(branch, ".") || strings.Contains(branch, "..") || strings.Contains(branch, "@{") ||
		strings.ContainsAny(branch, `~^:?*[\`) || branch == "@" {
		return false
	}
	for _, character := range branch {
		if character <= ' ' || character == 127 {
			return false
		}
	}
	for _, part := range strings.Split(branch, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}
