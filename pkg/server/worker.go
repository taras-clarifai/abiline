package server

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
	"gitlab.com/intmaker/abiline/pkg/runner"
)

func (s *Service) claim(ctx context.Context) (db.ClaimExecutionRow, error) {
	return s.store.ClaimExecution(ctx, db.ClaimExecutionParams{
		BootID:            s.bootID,
		SystemdInvocation: s.systemdInvocation,
		MaxConcurrent:     int64(s.cfg.MaxConcurrent),
	})
}

func (s *Service) notifyWorker() {
	select {
	case s.workReady <- struct{}{}:
	default:
	}
}

func (s *Service) RunWorkers(ctx context.Context) {
	var workers sync.WaitGroup
	defer workers.Wait()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		claim, err := s.claim(ctx)
		if err == nil {
			s.notify()
			workers.Go(func() {
				work := common.WithLogScope(ctx)
				fields := common.LogAttrs(work)
				fields.Operation = "execute queued task"
				fields.TaskID = claim.TaskID
				fields.ExecutionID = claim.ID
				setGitHubTarget(fields, claim.TargetRepository, claim.TargetType, claim.TargetNumber)
				if err := s.execute(work, claim.ID); err != nil {
					s.logger.ErrorContext(work, "execution requires reconciliation")
				}
				s.notifyWorker()
			})
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) && ctx.Err() == nil {
			s.logger.ErrorContext(ctx, "cannot claim queued execution")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-s.workReady:
		}
	}
}

func (s *Service) execute(ctx context.Context, id string) error {
	execution, err := s.store.GetExecutionByID(ctx, id)
	if err != nil {
		return err
	}
	setTaskLogAttrs(ctx, execution.TaskID, execution.OriginRepository, execution.OriginType, execution.OriginNumber,
		execution.SourceRepository, execution.PullNumber)
	s.logger.InfoContext(ctx, "execution claimed")
	outcome, err := s.executeAgent(ctx, execution)
	switch {
	case outcome.publicationPending:
		return nil
	case errors.Is(err, runner.ErrProcessActive):
		return err
	case errors.Is(err, errConflict), ctx.Err() != nil:
		return s.finish(ctx, id, execution.TaskID, "cancelled", outcome.summary, "Execution stopped before publication.")
	case err != nil:
		return s.finish(ctx, id, execution.TaskID, "failed", outcome.summary, err.Error())
	default:
		return s.finish(ctx, id, execution.TaskID, "succeeded", withAgentReport("No repository changes.", outcome.summary), "")
	}
}

type agentOutcome struct {
	summary            string
	publicationPending bool
}

func (s *Service) executeAgent(ctx context.Context, execution db.GetExecutionByIDRow) (agentOutcome, error) {
	var outcome agentOutcome
	space, task, err := s.prepare(ctx, execution.TaskID)
	if err != nil {
		return outcome, safePhaseError(err, errWorkspace)
	}
	if err := s.verifyTaskTarget(ctx, task); err != nil {
		return outcome, err
	}
	if err := s.verifyReview(ctx, execution.TargetRepository, int(execution.TargetNumber), common.TriggerEvent{
		Type:    execution.EventType,
		ID:      execution.EventID,
		HeadSHA: execution.ReviewedSha,
	}, task.PublishedSha); err != nil {
		return outcome, err
	}
	prompt, err := s.renderPrompt(execution)
	if err != nil {
		return outcome, err
	}
	environment, err := s.taskEnvironment(task.ID, task.SetupEnvironment)
	if err != nil {
		return outcome, errTaskData
	}
	agentEnvironment := s.passthroughEnvironment()
	for name, value := range environment {
		if _, exists := agentEnvironment[name]; exists {
			return outcome, runner.ErrInvalidEnvironment
		}
		agentEnvironment[name] = value
	}
	if err := s.createHook(ctx, space, task, environment); err != nil {
		return outcome, err
	}
	if err := s.hook(ctx, space, task.ID, s.cfg.Hooks.BeforeRun, environment); err != nil {
		return outcome, err
	}
	if err := checkExecutionUpdate(s.store.StartExecution(ctx, execution.ID)); err != nil {
		return outcome, err
	}
	model := s.cfg.Agent.DefaultModel
	if model != "" && s.cfg.Agent.DefaultReasoningLevel != "" {
		model += "#" + s.cfg.Agent.DefaultReasoningLevel
	}
	run, cancel := context.WithTimeout(ctx, time.Duration(s.cfg.Agent.TimeoutSeconds)*time.Second)
	summary, err := space.RunOpenCode(run, s.cfg.Agent.OpenCodeCommand, model, task.SessionID, prompt, agentEnvironment)
	cancel()
	if errors.Is(err, runner.ErrProcessActive) {
		return outcome, err
	}
	if ctx.Err() != nil {
		return outcome, ctx.Err()
	}
	secrets := s.secretValues(agentEnvironment)
	outcome.summary = strings.TrimSpace(redactValues(summary, secrets))
	if hookErr := s.hook(ctx, space, task.ID, s.cfg.Hooks.AfterRun, environment); hookErr != nil {
		return outcome, hookErr
	}
	if err != nil {
		if errors.Is(err, runner.ErrAgentLimit) {
			s.logger.WarnContext(ctx, runner.ErrAgentLimit.Error())
			return outcome, runner.ErrAgentLimit
		}
		return outcome, safePhaseError(err, runner.ErrAgentFailed)
	}
	if err := space.Verify(ctx); err != nil {
		return outcome, safePhaseError(err, errWorkspace)
	}
	changed, err := space.HasChanges(ctx)
	if err != nil || !changed {
		return outcome, safePhaseError(err, errWorkspace)
	}
	if err := s.hook(ctx, space, task.ID, s.cfg.Hooks.BeforePublish, environment); err != nil {
		return outcome, err
	}
	outcome.publicationPending, err = s.stagePublication(ctx, execution, space, secrets, outcome.summary)
	return outcome, err
}

func checkExecutionUpdate(rows int64, err error) error {
	if err != nil {
		return errExecutionState
	}
	if rows == 0 {
		return errConflict
	}
	return nil
}

func (s *Service) renderPrompt(execution db.GetExecutionByIDRow) (string, error) {
	message, err := s.cipher.Open("executions", execution.ID, "message", execution.Message)
	if err != nil {
		return "", errTaskData
	}
	contextText, err := s.cipher.Open("executions", execution.ID, "context", execution.Context)
	if err != nil {
		return "", errTaskData
	}
	tmpl, promptErr := s.cfg.IssueTemplate, errIssuePrompt
	if execution.TargetType == targetPull {
		tmpl, promptErr = s.cfg.PRTemplate, errPRPrompt
	}
	var prompt strings.Builder
	if err := tmpl.Execute(&prompt, struct{ UserRequest, TaskContext string }{
		UserRequest: message,
		TaskContext: contextText,
	}); err != nil {
		return "", promptErr
	}
	return prompt.String(), nil
}

func (s *Service) passthroughEnvironment() map[string]string {
	passthrough := s.cfg.Agent.PassthroughEnvironment
	environment := make(map[string]string, len(passthrough))
	for _, key := range passthrough {
		if value, ok := os.LookupEnv(key); ok {
			environment[key] = value
		}
	}
	return environment
}

func (s *Service) createHook(ctx context.Context, space runner.Workspace, task db.Task, environment map[string]string) error {
	if task.AfterCreateState == "done" {
		return nil
	}
	rows, err := s.store.BeginCreateHook(ctx, task.ID)
	if err != nil {
		return errExecutionState
	}
	if rows != 1 {
		return errCreateHookUnresolved
	}
	if err := s.hook(ctx, space, task.ID, s.cfg.Hooks.AfterCreate, environment); err != nil {
		return err
	}
	if err := s.store.CompleteCreateHook(ctx, task.ID); err != nil {
		return errExecutionState
	}
	return nil
}

func (s *Service) hook(ctx context.Context, space runner.Workspace, taskID, path string, environment map[string]string) error {
	if path == "" {
		return nil
	}
	if err := s.store.SetHookInProgress(ctx, db.SetHookInProgressParams{
		ID:             taskID,
		HookInProgress: 1,
	}); err != nil {
		return errExecutionState
	}
	hookCtx, cancel := context.WithTimeout(ctx, time.Duration(s.cfg.Hooks.TimeoutSeconds)*time.Second)
	defer cancel()
	err := space.Hook(hookCtx, s.cfg.Hooks.Command, path, environment)
	if errors.Is(err, runner.ErrProcessActive) {
		return runner.ErrProcessActive
	}
	if errors.Is(err, runner.ErrHookChanges) {
		return runner.ErrHookChanges
	}
	record, stop := recordContext(ctx)
	defer stop()
	if writeErr := s.store.SetHookInProgress(record, db.SetHookInProgressParams{
		ID: taskID,
	}); writeErr != nil {
		return errExecutionState
	}
	return err
}

// Allow a bounded state write even if the operation was cancelled.
func recordContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
}

func (s *Service) finish(ctx context.Context, id, taskID, status, result, detail string) error {
	ctx, cancel := recordContext(ctx)
	defer cancel()
	params := db.FinishExecutionParams{
		ID:     id,
		Status: status,
	}
	if result != "" {
		params.Result = s.cipher.Seal("executions", id, "result", result)
	}
	if detail != "" {
		params.Error = s.cipher.Seal("executions", id, "error", detail)
	}
	err := s.store.Transaction(ctx, func(q *db.Queries) error {
		return s.recordOutcome(ctx, q, taskID, params)
	})
	if err == nil {
		s.logger.InfoContext(ctx, "execution finished", common.LogExecutionStatus, status)
		s.notify()
		s.notifyWorker()
	}
	return err
}

func (s *Service) recordOutcome(ctx context.Context, q *db.Queries, taskID string, outcome db.FinishExecutionParams) error {
	if err := q.FinishExecution(ctx, outcome); err != nil {
		return err
	}
	if err := q.RenewExpiry(ctx, db.RenewExpiryParams{
		ID:        taskID,
		ExpiresAt: s.expiry(),
	}); err != nil {
		return err
	}
	return q.FinalizeIdleTask(ctx, taskID)
}

var (
	errWorkspace            = errors.New("Workspace could not be prepared or verified.")
	errTaskData             = errors.New("Encrypted task data could not be read.")
	errExecutionState       = errors.New("Execution state could not be updated.")
	errCreateHookUnresolved = errors.New("The workspace creation hook did not complete previously.")
	errHookUnresolved       = errors.New("A previous hook left workspace changes that require reconciliation.")
	errUnpublishedWorkspace = errors.New("The workspace has unpublished changes that require reconciliation.")
)

func safePhaseError(cause, summary error) error {
	if cause == nil || errors.Is(cause, runner.ErrProcessActive) || errors.Is(cause, errConflict) ||
		errors.Is(cause, errHookUnresolved) || errors.Is(cause, errUnpublishedWorkspace) ||
		errors.Is(cause, runner.ErrConflictingIndex) || errors.Is(cause, runner.ErrUnstagedNewFiles) {
		return cause
	}
	return summary
}

func (s *Service) loadOpenTask(ctx context.Context, id string) (db.Task, error) {
	task, err := s.store.GetTaskByID(ctx, id)
	if err == nil && task.Lifecycle != lifecycleOpen {
		return task, errConflict
	}
	return task, err
}

func (s *Service) prepare(ctx context.Context, id string) (runner.Workspace, db.Task, error) {
	task, err := s.loadOpenTask(ctx, id)
	if err != nil {
		return runner.Workspace{}, task, err
	}
	if task.HookInProgress != 0 {
		return runner.Workspace{}, task, errHookUnresolved
	}
	if task.Branch == "" {
		task.Branch = "agent/" + task.ID
	}
	space := s.workspace(task)
	if task.SessionID != "" {
		if err := space.Verify(ctx); err != nil {
			return space, task, err
		}
		changed, err := space.HasChanges(ctx)
		if err == nil && changed {
			err = errUnpublishedWorkspace
		}
		return space, task, err
	}
	sha, err := space.Create(ctx, s.cfg.GitHubPAT)
	if err != nil {
		return space, task, err
	}
	task.ExpectedSha = sha
	task.SessionID = "ses_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	s.logger.InfoContext(ctx, "OpenCode session ID generated", "session_id", task.SessionID)
	space.Expected = sha
	err = s.store.RecordWorkspace(ctx, db.RecordWorkspaceParams{
		ID:          task.ID,
		Branch:      task.Branch,
		SessionID:   task.SessionID,
		ExpectedSha: task.ExpectedSha,
	})
	return space, task, err
}

func (s *Service) workspace(task db.Task) runner.Workspace {
	fetchBranch := task.BaseBranch
	if task.OriginType == targetPull {
		fetchBranch = task.Branch
	}
	return runner.Workspace{
		Path:       filepath.Join(s.cfg.WorktreesPath, task.ID),
		Repository: filepath.Join(s.cfg.RepositoriesPath, task.ID),
		Remote:     s.remoteURL(task.SourceRepository),
		Branch:     task.Branch,
		BaseBranch: fetchBranch,
		Expected:   task.ExpectedSha,
		Published:  task.PublishedSha,
		GitCommand: s.cfg.Workspace.GitCommand,
	}
}
