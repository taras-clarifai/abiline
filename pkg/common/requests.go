package common

type Target struct {
	Repository string `json:"repository"`
	Type       string `json:"type"`
	Number     int    `json:"number"`
}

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
}

type InitResponse struct {
	TaskID string `json:"task_id"`
	// A pointer lets clients distinguish an explicit false from a missing value.
	SetupRequired *bool `json:"setup_required"`
}

type TaskSetup struct {
	Environment map[string]string `json:"environment,omitempty"`
	Cleanup     string            `json:"cleanup,omitempty"`
}

type SubmitRequest struct {
	TaskID             string       `json:"task_id"`
	Target             Target       `json:"target"`
	Event              TriggerEvent `json:"event"`
	Message            string       `json:"message"`
	ProjectInstruction string       `json:"project_instruction,omitempty"`
	Context            string       `json:"context,omitempty"`
	Setup              *TaskSetup   `json:"setup,omitempty"`
}

type ExecutionReceipt struct {
	TaskID      string `json:"task_id"`
	ExecutionID string `json:"execution_id"`
	Status      string `json:"status"`
}

type FinalizeRequest struct {
	Target Target `json:"target"`
	Reason string `json:"reason"`
}
