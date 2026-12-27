package common

import (
	"strings"

	"github.com/google/uuid"
)

type EventReference struct {
	ProjectID  int64  `json:"project_id"`
	Target     string `json:"target"`
	Number     int    `json:"number"`
	Event      string `json:"event"`
	ID         int64  `json:"id,omitempty"`
	SkipReason string `json:"skip_reason,omitempty"`
}

// RunRequest identifies a GitHub repository or a GitLab project and one CI run.
type RunRequest struct {
	Repository string `json:"repository,omitempty"`
	ProjectID  int64  `json:"project_id,omitempty"`
	Issue      int    `json:"issue"`
	RunID      int64  `json:"run_id"`
	AutoMerge  bool   `json:"auto_merge,omitempty"`
	Submodules bool   `json:"submodules,omitempty"`
}

type Target struct {
	Repository string `json:"repository"`
	Type       string `json:"type"`
	Number     int    `json:"number"`
}

const EventIssueOpened = "issue_opened"

type TriggerEvent struct {
	Type    string `json:"type"`
	ID      string `json:"id"`
	HeadSHA string `json:"head_sha,omitempty"`
}

type IssueSource struct {
	Repository string `json:"repository"`
	BaseBranch string `json:"base_branch"`
}

type InitRequest struct {
	Target Target       `json:"target"`
	Source *IssueSource `json:"source,omitempty"`
	// NewIssueSource is used only when creating an issue task. An empty base uses the source repository's default.
	NewIssueSource *IssueSource `json:"new_issue_source,omitempty"`
	Event          TriggerEvent `json:"event"`
	Submodules     bool         `json:"submodules,omitempty"`
	Tag            string       `json:"tag,omitempty"`
	Effort         string       `json:"effort,omitempty"`
}

const DefaultEffort = "default"

func ValidateEffort(effort string) bool {
	return effort == "easy" || effort == DefaultEffort || effort == "hard"
}

func ParseEffort(effort string) (string, bool) {
	switch effort {
	case "low":
		effort = "easy"
	case "medium", "normal":
		effort = DefaultEffort
	case "high", "xhigh":
		effort = "hard"
	}
	return effort, ValidateEffort(effort)
}

type InitResponse struct {
	TaskID string `json:"task_id"`
	Tag    string `json:"tag,omitempty"`
	// A pointer lets clients distinguish an explicit false from a missing value.
	Created *bool `json:"created"`
}

func ValidateTaskID(taskID string) bool {
	id, ok := strings.CutPrefix(taskID, "task_")
	return ok && len(id) == 36 && uuid.Validate(id) == nil
}

const (
	MaxMessageBytes = 8 << 10
	MaxContextBytes = 32 << 10
)

type SubmitRequest struct {
	TaskID  string       `json:"task_id"`
	Target  Target       `json:"target"`
	Event   TriggerEvent `json:"event"`
	Message string       `json:"message"`
	Context string       `json:"context,omitempty"`
}

type ExecutionReceipt struct {
	TaskID      string `json:"task_id"`
	ExecutionID string `json:"execution_id"`
	Status      string `json:"status"`
}

const (
	ControlStatus  = "status"
	ControlStop    = "stop"
	ControlRestart = "restart"
	ControlFinish  = "finish"
	ControlSkipped = "skipped"
)

// Report only fixed reason codes, never runner errors or command text.
const (
	SkipCommandSize = "command_size"
	SkipRequestSize = "request_size"
	SkipContext     = "context_failed"
	SkipGitHub      = "github_unavailable"
	SkipClosedPull  = "closed_pull"
	SkipFork        = "fork"
	SkipStaleReview = "stale_review"
	SkipReviewState = "review_state"
	SkipState       = "state_failed"
	SkipDispatch    = "dispatch_failed"
)

type ControlRequest struct {
	Target     Target       `json:"target"`
	Event      TriggerEvent `json:"event"`
	Command    string       `json:"command"`
	Message    string       `json:"message,omitempty"`
	Context    string       `json:"context,omitempty"`
	SkipReason string       `json:"skip_reason,omitempty"`
}

type FinalizeRequest struct {
	Target Target `json:"target"`
	Reason string `json:"reason"`
}
