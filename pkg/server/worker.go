package server

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
	"gitlab.com/intmaker/abiline/pkg/runner"
)

func (s *Service) claim(ctx context.Context) (db.ClaimExecutionRow, error) {
	limit := int64(s.cfg.MaxConcurrent)
	for _, other := range s.controller.services {
		if other == s {
			continue
		}
		busy, err := other.store.CountConcurrentExecutions(ctx)
		if err != nil {
			return db.ClaimExecutionRow{}, err
		}
		limit -= busy
	}
	return s.store.ClaimExecution(ctx, db.ClaimExecutionParams{
		BootID:            s.bootID,
		SystemdInvocation: s.systemdInvocation,
		MaxConcurrent:     limit,
	})
}

func (s *Service) notifyWorker() {
	select {
	case s.controller.workReady <- struct{}{}:
	default:
	}
}

func (c *Controller) RunWorkers(ctx context.Context) {
	s := c.services[0]
	s.logger.DebugContext(ctx, "starting execution workers", "max_concurrent", s.cfg.MaxConcurrent)
	var workers sync.WaitGroup
	defer workers.Wait()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	next, idle := 0, 0
	for ctx.Err() == nil {
		s := c.services[next]
		next = (next + 1) % len(c.services)
		claim, err := s.claim(ctx)
		if err == nil {
			idle = 0
			s.notify()
			workers.Go(func() {
				work := common.WithLogScope(ctx)
				fields := common.LogAttrs(work)
				fields.Operation = "execute queued task"
				fields.TaskID = claim.TaskID
				fields.ExecutionID = claim.ID
				s.setTargetLogAttrs(fields, claim.TargetRepository, claim.TargetType, claim.TargetNumber)
				if err := s.execute(work, claim.ID); err != nil {
					s.logError(work, "execution requires reconciliation", err)
				}
				s.notifyWorker()
			})
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) && ctx.Err() == nil {
			s.logError(ctx, "cannot claim queued execution", err)
		}
		idle++
		if idle < len(c.services) {
			continue
		}
		idle = 0
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-c.workReady:
		}
	}
}

func (s *Service) execute(ctx context.Context, id string) error {
	ctx = common.WithLogScope(ctx)
	common.LogAttrs(ctx).ExecutionID = id
	execution, err := s.store.GetExecutionByID(ctx, id)
	if err != nil {
		return err
	}
	s.setTaskLogAttrs(ctx, execution.TaskID, execution.OriginRepository, execution.OriginType, execution.OriginNumber,
		execution.SourceRepository, execution.PullNumber)
	s.logger.InfoContext(ctx, "execution claimed", "event_type", execution.EventType, "event_id", execution.EventID)
	var outcome agentOutcome
	if execution.EventType == eventManualPublish {
		outcome.publicationPending, err = s.executeManualPublish(ctx, execution)
	} else {
		outcome, err = s.executeAgent(ctx, execution)
	}
	if outcome.publicationPending {
		s.logger.DebugContext(ctx, "execution handed off for publication")
		return nil
	}
	var message string
	if outcome.merged {
		message = "Pushed the base branch merge."
	} else if err == nil && ctx.Err() == nil {
		message = "No repository changes."
	}
	outcome.summary = outcome.report(message)
	switch {
	case errors.Is(err, runner.ErrProcessActive):
		return err
	case outcome.blockedRestart != "":
		record, cancel := recordContext(ctx)
		defer cancel()
		if err := s.store.CancelQueuedRestart(record, db.CancelQueuedRestartParams{
			ID:    outcome.blockedRestart,
			Error: s.cipher.Seal("executions", outcome.blockedRestart, "error", errUnpublishedWorkspace.Error()),
		}); err != nil {
			return err
		}
		return s.finish(ctx, id, execution.TaskID, "failed", outcome.summary, errUnpublishedWorkspace.Error(), false)
	case errors.Is(err, errRunUnpublished):
		return s.finish(ctx, id, execution.TaskID, "cancelled", "", err.Error(), true)
	case errors.Is(err, errRunReviewOpen):
		return s.finish(ctx, id, execution.TaskID, "cancelled", "", err.Error(), true)
	case errors.Is(err, errConflict), ctx.Err() != nil:
		s.logger.DebugContext(ctx, "stopping execution", "error", err, "context_error", ctx.Err())
		return s.finish(ctx, id, execution.TaskID, "cancelled", outcome.summary, "Execution stopped.", false)
	case err != nil:
		return s.finish(ctx, id, execution.TaskID, "failed", outcome.summary, err.Error(), false)
	default:
		return s.finish(ctx, id, execution.TaskID, "succeeded", outcome.summary, "", false)
	}
}

type agentOutcome struct {
	summary            string
	checkpoint         runner.RepairCheckpoint
	merged             bool
	publicationPending bool
	blockedRestart     string
}

type activeRun struct {
	executionID   string
	replacementID string
	started       time.Time
	ctx           context.Context
	cancel        context.CancelFunc
}

func (s *Service) startRun(ctx context.Context, taskID, executionID string) (*activeRun, error) {
	s.runsMu.Lock()
	defer s.runsMu.Unlock()
	rows, err := s.store.StartExecution(ctx, executionID)
	if err := s.checkExecutionUpdate(ctx, "start execution", rows, err); err != nil {
		return nil, err
	}
	started := time.Now()
	runCtx, cancel := context.WithTimeout(ctx, time.Duration(s.cfg.Agent.TimeoutSeconds)*time.Second)
	run := &activeRun{
		executionID: executionID,
		started:     started,
		ctx:         runCtx,
		cancel:      cancel,
	}
	s.runs[taskID] = run
	return run, nil
}

func (s *Service) endRun(ctx context.Context, task db.Task, run *activeRun, summary string, err error) (stopped bool) {
	s.runsMu.Lock()
	stopped = s.runs[task.ID] == nil
	delete(s.runs, task.ID)
	s.runsMu.Unlock()

	duration := time.Since(run.started).Milliseconds()
	switch {
	case stopped:
		s.logger.InfoContext(ctx, "OpenCode stopped by request", "duration_ms", duration)
	case err != nil:
		s.logError(ctx, "OpenCode failed", err, "session_id", task.SessionID, "duration_ms", duration, "context_error", run.ctx.Err())
	default:
		s.logger.DebugContext(ctx, "OpenCode finished", "session_id", task.SessionID, "duration_ms", duration, "has_report", summary != "")
	}
	run.cancel()
	return stopped
}

func (s *Service) prepareExecution(ctx context.Context, execution db.GetExecutionByIDRow) (runner.WorkspaceState, db.Task, error) {
	s.logger.DebugContext(ctx, "preparing workspace", "repository", execution.SourceRepository)
	scheduled := execution.EventType == eventIssueRun
	if scheduled && execution.PullNumber.Valid {
		task, err := s.loadOpenTask(ctx, execution.TaskID)
		if err != nil {
			return runner.WorkspaceState{}, task, err
		}
		if err := s.prepareRunBranch(ctx, task); err != nil {
			return runner.WorkspaceState{}, task, err
		}
	}
	state, task, err := s.prepare(ctx, execution.TaskID)
	if errors.Is(err, errLinkedPullClosed) && canReplaceClosedReview(task, execution.TargetType) {
		reloaded, rErr := s.loadOpenTask(ctx, task.ID)
		if rErr != nil {
			return state, task, safePhaseError(rErr, errExecutionState)
		}
		task = reloaded
		if err := s.replaceClosedIssueBranch(ctx, task); err != nil {
			return state, task, err
		}
		state, task, err = s.prepare(ctx, execution.TaskID)
	}
	if err != nil {
		s.logError(ctx, "workspace preparation failed", err)
		return state, task, safePhaseError(err, errWorkspace)
	}
	if scheduled && state.Unpublished() {
		return state, task, errRunUnpublished
	}
	if execution.TargetType == targetPull && (task.SourceRepository != execution.TargetRepository || task.PullNumber.Int64 != execution.TargetNumber) {
		return state, task, errConflict
	}
	head, err := s.verifyTaskTarget(ctx, task)
	if err != nil {
		return state, task, err
	}
	if err := s.verifyExecutionReview(ctx, execution, head); err != nil {
		return state, task, err
	}
	canRepairBase := !task.PullNumber.Valid && task.PublishedSha == "" && execution.EventType == eventIssueComment
	canRepairBeforeRun := canRepairBase || canRepairBranch(task, execution.EventType, execution.MergeBase)
	if err := s.syncWorkspace(ctx, &task, head, &state, canRepairBeforeRun); err != nil {
		return state, task, err
	}
	if execution.EnableSubmodules {
		if err := s.workspace(task).InitializeSubmodules(ctx, s.cfg.GitToken); err != nil {
			if errors.Is(err, runner.ErrUnpublishedWorkspace) {
				return state, task, errRunUnpublished
			}
			s.logError(ctx, "submodule initialization failed", err)
			return state, task, safePhaseError(err, runner.ErrSubmodules)
		}
		if err := s.store.EnableSubmodules(ctx, task.ID); err != nil {
			s.logError(ctx, "cannot enable submodules", err)
			return state, task, errExecutionState
		}
		task.Submodules = true
		state.SubmoduleRefsAt = task.ExpectedSha
	}
	if scheduled && !state.Created {
		err = s.startSession(ctx, s.store.Queries, &task)
	}
	return state, task, err
}

func (s *Service) verifyExecutionReview(ctx context.Context, execution db.GetExecutionByIDRow, head string) error {
	_, err := s.verifiedReview(ctx, execution.TargetRepository, int(execution.TargetNumber), common.TriggerEvent{
		Type:    execution.EventType,
		ID:      execution.EventID,
		HeadSHA: execution.ReviewedSha,
	}, head)
	return err
}

func (s *Service) mergeTaskBase(ctx context.Context, task *db.Task, execution db.GetExecutionByIDRow) (bool, error) {
	base, err := s.verifiedWorkspaceHead(ctx, task.SourceRepository, task.BaseBranch, "")
	if err != nil {
		return false, err
	}
	authorize := func(ctx context.Context, head string) error {
		if _, err := s.verifiedPublicationTarget(ctx, *task, head); err != nil {
			return err
		}
		if err := s.verifyExecutionReview(ctx, execution, task.PublishedSha); err != nil {
			return err
		}
		_, err := s.loadOpenTask(ctx, task.ID)
		return err
	}
	head, err := s.workspace(*task).MergeBase(ctx, s.cfg.GitToken, task.BaseBranch, base, authorize)
	if head == "" {
		return false, err
	}
	if err == nil {
		err = s.completeSync(ctx, task, head)
	}
	return true, err
}

func (s *Service) executeAgent(ctx context.Context, execution db.GetExecutionByIDRow) (outcome agentOutcome, err error) {
	state, task, err := s.prepareExecution(ctx, execution)
	if err != nil {
		return outcome, err
	}
	mergeBase := execution.MergeBase && task.PublishedSha != ""
	if mergeBase && state.Unpublished() {
		return outcome, errMergeUnpublished
	}
	space := s.workspace(task)
	s.logger.DebugContext(ctx, "workspace ready", "branch", task.Branch, "expected_sha", task.ExpectedSha, "session_id", task.SessionID)
	s.logger.DebugContext(ctx, "preparing agent prompt and environment", "target_type", execution.TargetType)
	canRepairPush := canRepairBranch(task, execution.EventType, execution.MergeBase)
	prompt, err := s.prepareAgentPrompt(ctx, execution, task, state, canRepairPush)
	if err != nil {
		return outcome, err
	}
	env, err := s.prepareExecutionEnvironment(ctx, space, task)
	if err != nil {
		return outcome, err
	}
	if mergeBase {
		outcome.merged, err = s.mergeTaskBase(ctx, &task, execution)
		if err != nil && outcome.merged {
			s.logError(ctx, "cannot synchronize published merge", err)
			return outcome, safePhaseError(err, errSyncHead)
		}
		if err != nil {
			s.logError(ctx, "base branch merge failed", err, "base_branch", task.BaseBranch)
			return outcome, safePhaseError(err, errMergeBase)
		}
		space = s.workspace(task)
	}
	session := agentSession{
		executionID: execution.ID,
		task:        task,
		space:       space,
		prompt:      prompt,
		env:         env,
		repairPush:  canRepairPush,
	}
	if err := s.runAgent(ctx, session, &state, &outcome); err != nil {
		return outcome, err
	}
	if state.Incoming != "" {
		if err := s.completeBranchRepair(ctx, &space, state.Incoming); err != nil {
			return outcome, err
		}
	}
	outcome.publicationPending, err = s.preparePublication(ctx, execution, space, state, env, outcome)
	return outcome, err
}

type agentSession struct {
	executionID string
	task        db.Task
	space       runner.Workspace
	prompt      string
	env         executionEnvironment
	repairPush  bool
}

func (s *Service) runAgent(ctx context.Context, session agentSession, state *runner.WorkspaceState, outcome *agentOutcome) error {
	task, space, env := session.task, session.space, session.env
	// A recursive checkout already fetched the branches unless the parent advanced.
	if state.SubmoduleRefsAt != space.Expected {
		if err := space.RefreshSubmoduleRefs(ctx, s.cfg.GitToken); err != nil {
			s.logError(ctx, "submodule branch refresh failed", err)
			return safePhaseError(err, errSubmoduleRefresh)
		}
	}
	if err := s.hook(ctx, space, "before_run", s.cfg.Hooks.BeforeRun, env.hooks); err != nil {
		return err
	}
	if state.Incoming != "" {
		checkpoint, err := space.CheckpointRepair(ctx, session.executionID)
		if err != nil {
			s.logError(ctx, "cannot save workspace before branch repair", err)
			return safePhaseError(err, errRepairCheckpoint)
		}
		outcome.checkpoint = checkpoint
	}
	model := s.cfg.Agent.modelForEffort(task.Effort)
	run, err := s.startRun(ctx, task.ID, session.executionID)
	if err != nil {
		return err
	}
	s.logger.DebugContext(ctx, "starting OpenCode", "session_id", task.SessionID, "model", model, "timeout_seconds", s.cfg.Agent.TimeoutSeconds)
	runTurn := func(prompt string) (string, error) {
		return space.RunOpenCode(run.ctx, s.cfg.Agent.OpenCodeCommand, model, task.SessionID, prompt, env.agent)
	}
	summary, err := runTurn(session.prompt)
	if err == nil && session.repairPush && state.Incoming == "" {
		outcome.checkpoint, err = s.prepareConcurrentRepair(ctx, task, run, state)
		if err == nil && state.Incoming != "" {
			s.logger.InfoContext(ctx, "asking OpenCode to reconcile a concurrent push", "incoming_sha", state.Incoming)
			summary, err = runTurn(repairPrompt(task, state.Incoming))
		}
	}
	stopped := s.endRun(ctx, task, run, summary, err)
	if errors.Is(err, runner.ErrProcessActive) {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if stopped {
		outcome.blockedRestart, err = s.shelveStoppedRun(ctx, space, run)
		return err
	}
	secrets := s.secretValues(env.secrets, env.hooks)
	outcome.summary = strings.TrimSpace(redactValues(summary, secrets))
	if hookErr := s.hook(ctx, space, "after_run", s.cfg.Hooks.AfterRun, env.hooks); hookErr != nil {
		return hookErr
	}
	return safePhaseError(err, runner.ErrAgentFailed)
}

func (s *Service) shelveStoppedRun(ctx context.Context, space runner.Workspace, run *activeRun) (blockedRestart string, err error) {
	if err := space.ShelveChanges(ctx, run.executionID); err != nil {
		s.logError(ctx, "could not preserve interrupted workspace", err)
		return run.replacementID, safePhaseError(err, errUnpublishedWorkspace)
	}
	if err := s.clearCheckoutHold(ctx, space.TaskID); err != nil {
		return "", err
	}
	return "", errConflict
}

func (s *Service) checkExecutionUpdate(ctx context.Context, step string, rows int64, err error) error {
	if err != nil {
		s.logError(ctx, "execution state update failed", err, "step", step)
		return errExecutionState
	}
	if rows == 0 {
		s.logger.DebugContext(ctx, "execution state changed", "step", step)
		return errConflict
	}
	return nil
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

type executionEnvironment struct {
	hooks   map[string]string
	agent   map[string]string
	secrets []string
}

func (s *Service) prepareExecutionEnvironment(ctx context.Context, space runner.Workspace, task db.Task) (executionEnvironment, error) {
	hooks, err := s.prepareTaskEnvironment(ctx, space, task)
	if err != nil {
		return executionEnvironment{}, err
	}
	agent := s.passthroughEnvironment()
	secrets, err := s.rememberWorkspaceSecrets(ctx, task, agent)
	if err != nil {
		return executionEnvironment{}, err
	}
	maps.Copy(agent, hooks)
	return executionEnvironment{
		hooks:   hooks,
		agent:   agent,
		secrets: s.appendProtectedTokens(secrets),
	}, nil
}

// Only service values can rotate during a workspace's lifetime. Tag setup is stored separately.
func (s *Service) rememberWorkspaceSecrets(ctx context.Context, task db.Task, passthrough map[string]string) ([]string, error) {
	values := s.serviceSecrets(passthrough)
	var saved string
	if task.WorkspaceSecrets != nil {
		var err error
		saved, err = s.cipher.Open("tasks", task.ID, "workspace_secrets", task.WorkspaceSecrets)
		if err != nil {
			return nil, errTaskData
		}
		values = append(values, strings.Split(saved, "\x00")...)
	}

	// Environment values cannot contain NUL. Keep the database key out of its own ciphertext.
	key := os.Getenv("TASK_ENCRYPTION_KEY")
	trimmedKey := strings.TrimSpace(key)
	values = slices.DeleteFunc(values, func(value string) bool {
		return value == "" || value == key || value == trimmedKey
	})
	slices.Sort(values)
	values = slices.Compact(values)
	current := strings.Join(values, "\x00")
	if current == saved {
		return values, nil
	}

	err := s.store.SaveWorkspaceSecrets(ctx, db.SaveWorkspaceSecretsParams{
		ID:               task.ID,
		WorkspaceSecrets: s.cipher.Seal("tasks", task.ID, "workspace_secrets", current),
	})
	if err != nil {
		s.logError(ctx, "cannot save workspace secret checks", err)
		return nil, errExecutionState
	}
	return values, nil
}

func (s *Service) prepareTaskEnvironment(ctx context.Context, space runner.Workspace, task db.Task) (map[string]string, error) {
	environment, err := s.loadTaskEnvironment(task.ID, task.SetupEnvironment)
	if err != nil {
		s.logError(ctx, "cannot load task environment", err)
		return nil, errTaskData
	}
	tag, err := s.cfg.taskTag(task.Tag, task.SourceRepository)
	if err != nil {
		return nil, err
	}
	if task.AfterCreateState == "done" {
		return environment, nil
	}
	if task.TagSetup != (len(tag.Setup) != 0) || task.TagCleanup != (len(tag.Cleanup) != 0) {
		return nil, errTagUnavailable
	}
	rows, err := s.store.BeginCreateHook(ctx, task.ID)
	if err != nil {
		s.logError(ctx, "cannot begin workspace creation hook", err)
		return nil, errExecutionState
	}
	if rows != 1 {
		if task.AfterCreateState == "pending" {
			return nil, errConflict
		}
		return nil, errInitializationUnresolved
	}
	if task.TagSetup {
		environment, err = s.setupTag(ctx, tag.Setup, task.ID)
		if err != nil {
			s.logError(ctx, "task tag setup failed", err, "tag", task.Tag)
			return nil, safePhaseError(err, errTagSetup)
		}
	}
	if err := s.hook(ctx, space, "after_create", s.cfg.Hooks.AfterCreate, environment); err != nil {
		return nil, err
	}
	if err := s.store.CompleteCreateHook(ctx, task.ID); err != nil {
		s.logError(ctx, "cannot record workspace creation hook", err)
		return nil, errExecutionState
	}
	return environment, nil
}

func (s *Service) setupTag(ctx context.Context, command []string, id string) (map[string]string, error) {
	setup, cancel := context.WithTimeout(ctx, time.Duration(s.cfg.Hooks.TimeoutSeconds)*time.Second)
	defer cancel()
	environment, err := runner.TagSetup(setup, command, id)
	if err != nil || len(environment) == 0 {
		return environment, err
	}
	if err := s.cfg.validateSetupEnvironment(environment); err != nil {
		return nil, err
	}
	record, stop := recordContext(ctx)
	defer stop()
	err = s.store.SaveTagEnvironment(record, db.SaveTagEnvironmentParams{
		ID:               id,
		SetupEnvironment: s.cipher.Seal("tasks", id, "environment", runner.EncodeEnvironment(environment)),
	})
	return environment, err
}

func (s *Service) hook(ctx context.Context, space runner.Workspace, phase, path string, environment map[string]string) error {
	if path == "" {
		return nil
	}
	s.logger.DebugContext(ctx, "starting workspace hook", "hook", phase, "timeout_seconds", s.cfg.Hooks.TimeoutSeconds)
	if err := s.store.SetHookInProgress(ctx, db.SetHookInProgressParams{
		ID:             space.TaskID,
		HookInProgress: 1,
	}); err != nil {
		s.logError(ctx, "cannot start workspace hook", err, "hook", phase)
		return errExecutionState
	}
	hookCtx, cancel := context.WithTimeout(ctx, time.Duration(s.cfg.Hooks.TimeoutSeconds)*time.Second)
	defer cancel()
	err := space.Hook(hookCtx, s.cfg.Hooks.Command, path, environment)
	if err != nil {
		s.logError(ctx, "workspace hook failed", err, "hook", phase, "context_error", hookCtx.Err())
	} else {
		s.logger.DebugContext(ctx, "workspace hook completed", "hook", phase)
	}
	switch {
	case errors.Is(err, runner.ErrProcessActive):
		return runner.ErrProcessActive
	case errors.Is(err, runner.ErrHookSnapshot):
		err = runner.ErrHookSnapshot
	case errors.Is(err, runner.ErrHookChanges):
		return runner.ErrHookChanges
	}
	record, stop := recordContext(ctx)
	defer stop()
	if writeErr := s.store.SetHookInProgress(record, db.SetHookInProgressParams{
		ID: space.TaskID,
	}); writeErr != nil {
		s.logError(ctx, "cannot record workspace hook completion", writeErr, "hook", phase)
		return errExecutionState
	}
	return err
}

// Allow a bounded state write even if the operation was cancelled.
func recordContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
}

func (s *Service) finish(ctx context.Context, id, taskID, status, result, detail string, clearClosureMarker bool) error {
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
		return s.recordOutcome(ctx, q, taskID, params, clearClosureMarker)
	})
	if err == nil {
		if status == "failed" {
			s.logger.ErrorContext(ctx, "execution finished", common.LogExecutionStatus, status, "error", detail)
		} else {
			s.logger.InfoContext(ctx, "execution finished", common.LogExecutionStatus, status)
		}
		s.notify()
		s.notifyWorker()
	}
	return err
}

func (s *Service) recordOutcome(ctx context.Context, q *db.Queries, taskID string, outcome db.FinishExecutionParams, clearClosureMarker bool) error {
	if err := q.FinishExecution(ctx, outcome); err != nil {
		return err
	}
	if clearClosureMarker {
		if err := q.ClearLinkedPullClosedByID(ctx, taskID); err != nil {
			return err
		}
	}
	if err := q.FinalizeClosedPullIfIdle(ctx, taskID); err != nil {
		return err
	}
	return s.advanceOpenTask(ctx, q, taskID)
}

var (
	errWorkspace                = errors.New("Workspace could not be prepared or verified.")
	errSyncHead                 = errors.New("Could not synchronize the workspace with the updated branch head.")
	errTaskData                 = errors.New("Encrypted task data could not be read.")
	errExecutionState           = errors.New("Execution state could not be updated.")
	errTagSetup                 = errors.New("Task tag setup failed.")
	errSubmoduleRefresh         = errors.New("Could not refresh submodule branches. Check the submodule URLs and repository access.")
	errMergeBase                = errors.New("Could not merge the base branch. Check the branch and repository access.")
	errMergeUnpublished         = errors.New("The workspace has unpublished changes. Retry without `abi-merge: true` to finish and publish them before merging.")
	errInitializationUnresolved = errors.New("Task initialization did not complete previously.")
	errHookUnresolved           = errors.New("A previous hook left workspace changes that require reconciliation.")
	errCheckoutHold             = errors.New("This workspace requires reconciliation. Ask the server operator to save local work and restore the recorded checkout before retrying.")
	errUnpublishedWorkspace     = runner.ErrUnpublishedWorkspace
)

func safePhaseError(cause, summary error) error {
	if cause == nil {
		return nil
	}
	for _, safe := range []error{runner.ErrProcessActive, errConflict, errHookUnresolved, errCheckoutHold,
		runner.ErrAgentAuth, runner.ErrAgentLimit,
		errAutoMergeActive, runner.ErrGitOutputLimit, errUnpublishedWorkspace, runner.ErrConflictingIndex, runner.ErrUnexpectedDirectory,
		runner.ErrSubmoduleRemoval, runner.ErrDirtySubmodule, runner.ErrPinConfig,
		runner.ErrPinUnavailable, runner.ErrSubmodules, runner.ErrMergeConflict,
		runner.ErrBranchTaken, runner.ErrBranchReplaced, runner.ErrIgnoredFiles, runner.ErrRepairConflict, runner.ErrCheckpointSize} {
		if errors.Is(cause, safe) {
			return safe
		}
	}
	if reason, ok := errors.AsType[*runner.PublicationError](cause); ok {
		return reason
	}
	return summary
}

func (s *Service) loadOpenTask(ctx context.Context, id string) (db.Task, error) {
	task, err := s.store.GetTaskByID(ctx, id)
	if err == nil && task.Lifecycle != lifecycleOpen {
		return task, errConflict
	}
	if err == nil && (!s.cfg.validRepository(task.SourceRepository) || !s.cfg.validRepository(task.OriginRepository)) {
		return task, errNotAllowed
	}
	return task, err
}

func newIssueBranch(taskID string) string {
	return "agent/" + taskID + "-" + uuid.NewString()
}

func (s *Service) replaceClosedIssueBranch(ctx context.Context, task db.Task) error {
	if err := s.verifyOriginIssue(ctx, task); err != nil {
		return err
	}
	if err := s.verifySource(ctx, &common.IssueSource{
		Repository: task.SourceRepository,
		BaseBranch: task.BaseBranch,
	}); err != nil {
		return err
	}
	rows, err := s.store.ReplaceClosedIssueBranch(ctx, db.ReplaceClosedIssueBranchParams{
		ID:         task.ID,
		PullNumber: task.PullNumber,
		Branch:     newIssueBranch(task.ID),
	})
	return s.checkExecutionUpdate(ctx, "replace closed issue branch", rows, err)
}

func (s *Service) checkCheckoutHold(ctx context.Context, task *db.Task, changed bool) error {
	if !task.RequireCleanCheckout {
		return nil
	}
	if changed {
		return errCheckoutHold
	}
	if err := s.clearCheckoutHold(ctx, task.ID); err != nil {
		return err
	}
	task.RequireCleanCheckout = false
	return nil
}

func (s *Service) clearCheckoutHold(ctx context.Context, id string) error {
	if err := s.store.SetRequireCleanCheckout(ctx, db.SetRequireCleanCheckoutParams{ID: id}); err != nil {
		s.logError(ctx, "cannot clear workspace reconciliation hold", err)
		return errExecutionState
	}
	return nil
}

func (s *Service) loadWorkspaceTask(ctx context.Context, id string) (db.Task, error) {
	task, err := s.loadOpenTask(ctx, id)
	if err != nil {
		return task, err
	}
	if task.HookInProgress != 0 {
		return task, errHookUnresolved
	}
	cleanupConfigured := len(s.cfg.Workspace.CleanupCommand) != 0
	if task.WorkspaceCleanup && !cleanupConfigured {
		return task, errCleanupCommand
	}
	// Even a failed checkout can leave a workspace Git jail behind.
	if cleanupConfigured && !task.WorkspaceCleanup {
		if err := s.store.RequireWorkspaceCleanup(ctx, task.ID); err != nil {
			return task, err
		}
		task.WorkspaceCleanup = true
	}
	return task, nil
}

func (s *Service) prepare(ctx context.Context, id string) (runner.WorkspaceState, db.Task, error) {
	task, err := s.loadWorkspaceTask(ctx, id)
	if err != nil {
		return runner.WorkspaceState{}, task, err
	}
	if task.Branch == "" {
		task.Branch = "agent/" + task.ID
	}
	if task.SessionID == "" {
		return s.createWorkspace(ctx, task)
	}

	space := s.workspace(task)
	s.logger.DebugContext(ctx, "checking existing workspace", "branch", task.Branch, "expected_sha", task.ExpectedSha)
	state, err := space.Resume(ctx)
	if err != nil {
		return state, task, err
	}
	if err := s.checkCheckoutHold(ctx, &task, state.Unpublished()); err != nil {
		return state, task, err
	}
	if state.Baseline != task.ExpectedSha {
		s.logger.InfoContext(ctx, "recovering synchronized workspace", "published_sha", task.PublishedSha, "actual_sha", state.Baseline)
		err = s.completeSync(ctx, &task, state.Baseline)
	}
	return state, task, err
}

func (s *Service) createWorkspace(ctx context.Context, task db.Task) (runner.WorkspaceState, db.Task, error) {
	space := s.workspace(task)
	unlinked := hasUnlinkedBranch(task)
	var head string
	var err error
	if unlinked {
		head, err = s.issueBranchHead(ctx, task)
	} else {
		head, err = s.currentTaskHead(ctx, task)
	}
	if err != nil {
		return runner.WorkspaceState{}, task, err
	}

	refresh := head != "" && head != task.PublishedSha
	if refresh {
		space.Expected = head
		if task.PullNumber.Valid {
			space.Published = head
		}
		task.PublishedSha = head
	}
	// issueBranchHead already verified the repository, branch ownership and exact SHA.
	if !unlinked {
		space.Expected, err = s.verifiedWorkspaceHead(ctx, task.SourceRepository, space.BaseBranch, space.Expected)
		if err != nil {
			return runner.WorkspaceState{}, task, err
		}
	}
	s.logger.DebugContext(ctx, "creating workspace", "fetch_branch", space.BaseBranch, "branch", task.Branch)
	sha, err := space.Create(ctx, s.cfg.GitToken)
	if err != nil {
		return runner.WorkspaceState{}, task, err
	}
	task.ExpectedSha = sha
	err = s.store.Transaction(ctx, func(q *db.Queries) error {
		if refresh {
			if err := q.RecordPushedHead(ctx, db.RecordPushedHeadParams{
				ID:  task.ID,
				Sha: head,
			}); err != nil {
				return err
			}
		}
		return s.startSession(ctx, q, &task)
	})
	return runner.WorkspaceState{
		Created:         true,
		Baseline:        sha,
		SubmoduleRefsAt: sha,
	}, task, err
}

func (s *Service) startSession(ctx context.Context, q *db.Queries, task *db.Task) error {
	task.SessionID = "ses_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	s.logger.InfoContext(ctx, "OpenCode session ID generated", "session_id", task.SessionID)
	if err := q.RecordWorkspace(ctx, db.RecordWorkspaceParams{
		ID:          task.ID,
		Branch:      task.Branch,
		SessionID:   task.SessionID,
		ExpectedSha: task.ExpectedSha,
	}); err != nil {
		s.logError(ctx, "cannot record workspace session", err)
		return errExecutionState
	}
	return nil
}

func (s *Service) workspace(task db.Task) runner.Workspace {
	space := runner.Workspace{
		TaskID:         task.ID,
		Path:           filepath.Join(s.cfg.WorktreesPath, task.ID),
		Repository:     filepath.Join(s.cfg.RepositoriesPath, task.ID),
		Remote:         s.remoteURL(task.SourceRepository),
		GitBase:        s.cfg.gitBase(),
		Branch:         task.Branch,
		BaseBranch:     fetchBranch(task),
		UpstreamBranch: task.BaseBranch,
		Expected:       task.ExpectedSha,
		Published:      task.PublishedSha,
		Submodules:     task.Submodules,
		GitCommand:     s.cfg.Workspace.GitCommand,
		Logger:         s.logger,
	}
	if provider, ok := s.provider.(rotatingTokenProvider); ok {
		space.TokenSource = provider.gitTokenSource()
	}
	return space
}
