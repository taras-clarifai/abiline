package server

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"gitlab.com/intmaker/abiline/pkg/db"
	"gitlab.com/intmaker/abiline/pkg/runner"
)

func (s *Service) executionInput(execution db.GetExecutionByIDRow) (string, string, error) {
	message, err := s.cipher.Open("executions", execution.ID, "message", execution.Message)
	if err != nil {
		return "", "", errTaskData
	}
	contextText, err := s.cipher.Open("executions", execution.ID, "context", execution.Context)
	if err != nil {
		return "", "", errTaskData
	}
	return message, contextText, nil
}

func (s *Service) renderPrompt(execution db.GetExecutionByIDRow) (string, error) {
	message, contextText, err := s.executionInput(execution)
	if err != nil {
		return "", err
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

func (s *Service) prepareAgentPrompt(ctx context.Context, execution db.GetExecutionByIDRow, task db.Task,
	state runner.WorkspaceState, canRepair bool) (string, error) {
	prompt, err := s.renderPrompt(execution)
	if err != nil {
		return "", err
	}
	if state.Unpublished() {
		prompt += "\n\n" + resumeNote(state)
		if state.Incoming != "" {
			prompt += "\n\n" + repairPrompt(task, state.Incoming)
		}
	} else if !canRepair || state.Created || state.Baseline == task.ExpectedSha {
		return prompt, nil
	}

	note, err := s.previousWorkNote(ctx, execution.ID, task, state, canRepair)
	if err != nil {
		s.logError(ctx, "could not verify prior saved work", err)
		if errors.Is(err, runner.ErrProcessActive) {
			return "", err
		}
		return prompt, nil
	}
	if note != "" {
		prompt += "\n\n" + note
	}
	return prompt, nil
}

func resumeNote(state runner.WorkspaceState) string {
	return fmt.Sprintf("This task has unpublished work.\nBaseline: %s\nLocal commits: %d\nChanged paths: %d\nUntracked paths: %d\n\n"+
		"Inspect `git status` and local commits since the baseline before continuing. Preserve relevant work. "+
		"After a successful run, Abiline will try to publish all eligible changes, including existing edits and commits.",
		state.Baseline, state.LocalCommits, state.ChangedPaths, state.UntrackedPaths)
}

func repairPrompt(task db.Task, incoming string) string {
	branch := "remote branch"
	if task.PublishedSha == "" {
		branch = "base branch for this unpublished task"
	}
	return fmt.Sprintf("The %s advanced from %s to %s (available locally as %s). "+
		"Inspect the incoming changes and reconcile unpublished commits and edits with this exact tip. "+
		"Preserve both sets of changes, resolve conflicts and finish any Git operation. "+
		"Leave the task branch checked out with HEAD equal to or descending from the new tip. "+
		"Do not push. Rerun relevant checks and report the combined result.", branch, task.ExpectedSha, incoming, runner.IncomingRef)
}

func (s *Service) previousWorkNote(ctx context.Context, executionID string, task db.Task, state runner.WorkspaceState, canRepair bool) (string, error) {
	previous, err := s.store.GetPreviousExecutionResult(ctx, executionID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil || previous.Status != "failed" {
		return "", err
	}
	// Publication errors can contain human retry instructions and a mutable workspace ref.
	if previous.CandidateSha == "" {
		if !state.Unpublished() || previous.Error == nil {
			return "", nil
		}
		detail, err := s.executionErrorDetail(previous.ID, previous.Error)
		if err != nil {
			return "", err
		}
		if state.Incoming != "" && detail == errSyncUnpublished.Error() {
			return "", nil
		}
		return "Previous execution failed: " + detail, nil
	}
	head := cmp.Or(state.Incoming, task.PublishedSha)
	if !canRepair || head == state.Baseline || !canRepairBranch(task, previous.EventType, previous.MergeBase) {
		return "", nil
	}
	ref, err := s.workspace(task).SavedConflict(ctx, previous.ID, previous.CandidateSha, state.Baseline, head)
	if err != nil || ref == "" {
		return "", err
	}
	return fmt.Sprintf("The previous publication stopped when this branch moved. Its work is saved at %s (%s). "+
		"Inspect the changes since %s and reapply those still relevant to this request on top of %s. "+
		"Resolve conflicts and rerun relevant checks. Do not push.", ref, previous.CandidateSha, state.Baseline, head), nil
}
