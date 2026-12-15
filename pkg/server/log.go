package server

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
)

func setGitHubTarget(fields *common.LogFields, repository, kind string, number int64) {
	if repository == "" || number <= 0 {
		return
	}
	ref := fmt.Sprintf("%s#%d", strings.ToLower(repository), number)
	switch kind {
	case targetIssue:
		fields.GitHubIssue = ref
	case targetPull:
		fields.GitHubPR = ref
	}
}

func setTaskLogAttrs(ctx context.Context, id, originRepository, originType string, originNumber int64,
	sourceRepository string, pullNumber sql.NullInt64) {
	fields := common.LogAttrs(ctx)
	fields.TaskID = id
	setGitHubTarget(fields, originRepository, originType, originNumber)
	if pullNumber.Valid {
		setGitHubTarget(fields, sourceRepository, targetPull, pullNumber.Int64)
	}
}

func setStoredTaskLogAttrs(ctx context.Context, task db.Task) {
	setTaskLogAttrs(ctx, task.ID, task.OriginRepository, task.OriginType, task.OriginNumber, task.SourceRepository, task.PullNumber)
}
