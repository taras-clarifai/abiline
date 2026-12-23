package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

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

func (s *Service) validateRequestTarget(ctx context.Context, t *common.Target) error {
	t.Repository = strings.ToLower(t.Repository)
	if (t.Type != targetIssue && t.Type != targetPull) || t.Number <= 0 || !s.cfg.validRepository(t.Repository) {
		return reject(errInvalidRequest, "invalid target repository, type or number")
	}
	s.setTargetLogAttrs(common.LogAttrs(ctx), t.Repository, t.Type, int64(t.Number))
	return nil
}

func (s *Service) validateIssueSource(source *common.IssueSource, allowDefaultBranch bool) bool {
	source.Repository = strings.ToLower(source.Repository)
	return s.cfg.validRepository(source.Repository) &&
		(allowDefaultBranch && source.BaseBranch == "" || validBranch(source.BaseBranch))
}

func (s *Service) validateTrigger(ctx context.Context, t *common.Target, e common.TriggerEvent) error {
	if err := s.validateRequestTarget(ctx, t); err != nil {
		return err
	}
	id, err := strconv.ParseInt(e.ID, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != e.ID {
		return reject(errInvalidRequest, "trigger event ID must be a positive decimal integer")
	}
	switch {
	case e.Type == eventIssueComment && e.HeadSHA == "":
		return s.checkCommentID(ctx, *t, id)
	case e.Type == common.EventIssueOpened && t.Type == targetIssue && e.HeadSHA == "":
		return nil
	case e.Type == eventPullReview && t.Type == targetPull && commitSHA.MatchString(e.HeadSHA):
		return nil
	default:
		return reject(errInvalidRequest, "invalid trigger type or head SHA for this target")
	}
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
	var verified verifiedControl
	reply, err := s.reserve(r.Context(), request.InitRequest, &verified)
	if err != nil {
		s.rejectTask(w, r, request.Target, request.Event, sql.NullString{}, verified, err)
		return
	}
	s.logger.InfoContext(r.Context(), "task reservation accepted", common.LogStatus, http.StatusOK, "created", reply.Created)
	s.notify()
	common.WriteJSON(w, http.StatusOK, reply)
}

func (s *Service) rejectTask(w http.ResponseWriter, r *http.Request, t common.Target, e common.TriggerEvent,
	taskID sql.NullString, verified verifiedControl, cause error) {
	if errors.Is(cause, errAutomatedEvent) {
		// A marker can appear between init and submit, or before a retry of init.
		if err := s.store.ReleaseIgnoredReservation(r.Context(), db.ReleaseIgnoredReservationParams{
			OriginRepository: strings.ToLower(t.Repository),
			OriginType:       t.Type,
			OriginNumber:     int64(t.Number),
			InitialEventType: e.Type,
			InitialEventID:   e.ID,
			TaskID:           taskID,
		}); err != nil {
			cause = err
		}
	} else {
		s.acknowledgeRejection(r.Context(), t, e, verified, cause)
	}
	s.respondError(w, r, cause)
}

func (s *Service) reserve(ctx context.Context, request common.InitRequest, verified *verifiedControl) (common.InitResponse, error) {
	if err := s.validateTrigger(ctx, &request.Target, request.Event); err != nil {
		return common.InitResponse{}, err
	}
	t := request.Target
	s.logger.DebugContext(ctx, "reserving task", "event_type", request.Event.Type, "event_id", request.Event.ID)
	if t.Type == targetPull {
		request.Source = nil
		request.NewIssueSource = nil
		return s.reservePull(ctx, request, verified)
	}
	source := request.Source
	if source != nil && (request.NewIssueSource != nil || !s.validateIssueSource(source, false)) {
		return common.InitResponse{}, reject(errInvalidRequest, "source requires a repository and base branch and cannot be combined with new_issue_source")
	}
	if err := s.verifyIssueTrigger(ctx, t, request.Event, "", verified); err != nil {
		return common.InitResponse{}, err
	}

	return s.reserveVerified(ctx, request, nil)
}

func (s *Service) reserveVerified(ctx context.Context, request common.InitRequest, pull *pullRequest) (common.InitResponse, error) {
	t := request.Target
	if _, ok := s.cfg.TaskTags[request.Tag]; request.Tag != "" && !ok {
		return common.InitResponse{}, reject(errInvalidRequest, "unknown task tag")
	}
	reply, err := s.existingReservation(ctx, request, pull)
	if !errors.Is(err, sql.ErrNoRows) {
		return reply, err
	}
	if pull != nil {
		return s.reserveNewPull(ctx, request, pull)
	}
	if err := s.verifyNewIssueSource(ctx, request); err != nil {
		return common.InitResponse{}, err
	}
	lock := s.admissionLock(t)
	lock.Lock()
	defer lock.Unlock()
	issue, err := s.verifiedIssue(ctx, t.Repository, t.Number, "open")
	if err != nil {
		return common.InitResponse{}, err
	}
	keepOpen, err := s.reservationKeepOpen(ctx, issue, request.Event.Type)
	if err != nil {
		return common.InitResponse{}, err
	}
	return s.insertReservation(ctx, request, nil, keepOpen)
}

func (s *Service) reservationKeepOpen(ctx context.Context, issue issueInfo, eventType string) (bool, error) {
	_, directives, _ := mention.ParseIssueBody(issue.body, s.cfg.ControlBot)
	if len(directives.KeepOpens) == 0 {
		return false, nil
	}
	if err := s.authorizeIssueDescription(ctx, issue); err != nil {
		// An independently authorized comment does not grant authority to the issue author.
		if eventType == eventIssueComment && (errors.Is(err, errNotAllowed) || errors.Is(err, errAutomatedEvent)) {
			return false, nil
		}
		return false, err
	}
	keepOpen, err := directives.KeepOpen()
	if err != nil {
		return false, reject(errInvalidRequest, err.Error())
	}
	return keepOpen, nil
}

func (s *Service) authorizeIssueDescription(ctx context.Context, issue issueInfo) error {
	if issue.state != "open" || issue.id <= 0 || issue.bot {
		return errNotAllowed
	}
	if err := s.authorizeTrigger(ctx, issue.authorID, issue.author); err != nil {
		return err
	}
	return s.verifyIssueEditor(ctx, issue)
}

func (s *Service) verifyNewIssueSource(ctx context.Context, request common.InitRequest) error {
	if request.Source != nil {
		return s.verifySource(ctx, request.Source)
	}
	source := request.NewIssueSource
	if source == nil || !s.validateIssueSource(source, true) {
		return reject(errInvalidRequest, "a new issue task requires a valid source repository and optional base branch")
	}
	return s.verifySource(ctx, source)
}

func (s *Service) reservationParams(request common.InitRequest, pull *pullRequest, keepOpen bool) (db.ReserveTaskParams, error) {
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
		KeepOpen:         keepOpen,
	}
	if pull != nil {
		params.SourceRepository = request.Target.Repository
		params.BaseBranch = pull.base
		params.Branch = pull.branch
		params.PullNumber = sql.NullInt64{
			Int64: params.OriginNumber,
			Valid: true,
		}
		params.ExpectedSha = pull.sha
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
		return db.ReserveTaskParams{}, err
	}
	params.TagSetup = len(tag.Setup) != 0
	params.TagCleanup = len(tag.Cleanup) != 0
	return params, nil
}

func (s *Service) insertReservation(ctx context.Context, request common.InitRequest, pull *pullRequest, keepOpen bool) (common.InitResponse, error) {
	params, err := s.reservationParams(request, pull, keepOpen)
	if err != nil {
		return common.InitResponse{}, err
	}
	var rows int64
	err = s.queueTransaction(ctx, func(q *db.Queries) error {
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

func awaitingInitialSubmission(task db.Task) bool {
	return !task.InitializedAt.Valid && task.Lifecycle == lifecycleOpen && !pastExpiry(task)
}

func checkTaskEvent(task db.Task, event common.TriggerEvent) error {
	if task.InitialEventType == event.Type && task.InitialEventID == event.ID {
		return nil
	}
	if awaitingInitialSubmission(task) {
		return reject(errConflict, "task is waiting for its initial submission; rerun the original workflow")
	}
	if event.Type == common.EventIssueOpened {
		return reject(errConflict, "issue opening event does not match the existing task")
	}
	return nil
}

func (s *Service) existingReservation(ctx context.Context, request common.InitRequest, pull *pullRequest) (common.InitResponse, error) {
	task, err := taskForTarget(ctx, s.store.Queries, request.Target)
	if err != nil {
		return common.InitResponse{}, err
	}
	s.setStoredTaskLogAttrs(ctx, task)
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
	if _, err := s.cfg.taskTag(task.Tag, task.SourceRepository); err != nil {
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

func (s *Service) verifiedIssue(ctx context.Context, repository string, number int, state string) (issueInfo, error) {
	issue, err := s.issue(ctx, repository, number)
	if err != nil {
		return issueInfo{}, err
	}
	s.logger.DebugContext(ctx, "checking issue state", "expected_state", state, "actual_state", issue.state)
	if issue.state != state {
		return issueInfo{}, reject(errConflict, "issue must be "+state)
	}
	return issue, nil
}

func (s *Service) verifyWorkTrigger(ctx context.Context, t common.Target, event common.TriggerEvent, head string) (verifiedControl, error) {
	verified, err := s.verifyTrigger(ctx, t, event, head)
	if err != nil {
		return verified, err
	}
	_, _, directives := mention.Parse(verified.body, s.cfg.ControlBot, t.Type == targetIssue)
	err = verified.applyExecutionDirectives(directives)
	return verified, err
}

func (s *Service) verifyIssueTrigger(ctx context.Context, t common.Target, event common.TriggerEvent, message string, verified *verifiedControl) error {
	issue, err := s.verifiedIssue(ctx, t.Repository, t.Number, "open")
	if err != nil {
		return err
	}
	if event.Type == eventIssueComment {
		*verified, err = s.verifyWorkTrigger(ctx, t, event, "")
		return err
	}
	request, directives, err := s.issueStart(ctx, issue, event)
	if err != nil {
		return err
	}
	verified.body = issue.body
	if message != "" && message != request {
		return reject(errInvalidRequest, "submission does not match the current issue request")
	}
	return verified.applyExecutionDirectives(directives)
}

func (s *Service) issueStart(ctx context.Context, issue issueInfo, event common.TriggerEvent) (string, mention.Directives, error) {
	if strconv.FormatInt(issue.id, 10) != event.ID {
		return "", mention.Directives{}, reject(errInvalidRequest, "opening event ID does not match the issue")
	}
	if issue.bot {
		return "", mention.Directives{}, errAutomatedEvent
	}
	if s.cfg.GitLab != nil && issue.updated {
		return "", mention.Directives{}, errNotAllowed
	}
	if err := s.authorizeTrigger(ctx, issue.authorID, issue.author); err != nil {
		return "", mention.Directives{}, err
	}
	request, directives := mention.ParseIssueStart(issue.body, issue.title, s.cfg.ControlBot)
	if request == "" {
		return "", mention.Directives{}, reject(errInvalidRequest, "issue does not contain a valid task-start request")
	}
	return request, directives, nil
}

func (s *Service) verifiedComment(ctx context.Context, t common.Target, e common.TriggerEvent) (commentInfo, error) {
	id, _ := strconv.ParseInt(e.ID, 10, 64)
	c, err := s.comment(ctx, t, id)
	if err != nil {
		return commentInfo{}, err
	}
	// A webhook can arrive before we receive the provider's create response.
	if common.IsGeneratedComment(c.body) {
		return commentInfo{}, errAutomatedEvent
	}
	return c, s.authorizeTrigger(ctx, c.authorID, c.author)
}

func (c *Config) authorize(login string) error {
	users := c.allowedUsers()
	if login == "" || len(users) != 0 && !slices.ContainsFunc(users, func(allowed string) bool {
		return strings.EqualFold(login, allowed)
	}) {
		return errNotAllowed
	}
	return nil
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
