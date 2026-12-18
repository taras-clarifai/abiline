package server

import (
	"context"
	"database/sql"
	"time"

	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
)

// Providers verify remote identities. Admission, branch ownership and retries stay in the service.
type provider interface {
	retryable(error) bool
	issue(context.Context, string, int) (issueInfo, error)
	comment(context.Context, common.Target, int64) (commentInfo, error)
	verifySource(context.Context, *common.IssueSource) error
	verifyWritableHead(context.Context, string, string, string) error
	getPull(context.Context, string, int) (*pullRequest, error)
	findPull(context.Context, db.Task) (*pullRequest, error)
	createDraft(context.Context, db.Task, string, string) (*pullRequest, error)
	pullLink(string, int64) string
	postComment(context.Context, common.Target, string) (int64, error)
	editFeedback(context.Context, common.Target, int64, string) error
	feedbackAnchor(common.TriggerEvent) string
	findResultComment(context.Context, common.Target, string, sql.NullInt64) (int64, error)
	react(context.Context, common.Target, common.TriggerEvent, string) error
	applyLabel(context.Context, common.Target, string) error
}

type sleepingProvider interface {
	setSleeping(context.Context, common.Target, common.TriggerEvent, bool) error
}

// ID-based providers must bind path-based Git fetches to the same project and commit.
type workspaceVerifier interface {
	workspaceHead(context.Context, string, string) (string, error)
}

func (s *Service) verifiedWorkspaceHead(ctx context.Context, repo, ref, expected string) (string, error) {
	host, ok := s.provider.(workspaceVerifier)
	if !ok {
		return expected, nil
	}
	head, err := host.workspaceHead(ctx, repo, ref)
	if err == nil && expected != "" && head != expected {
		return "", errBranchMoved
	}
	return head, err
}

type issueInfo struct {
	id                         int64
	title, body, author, state string
}

type commentInfo struct {
	author, body string
	at           time.Time
	inline       bool
}

type pullRequest struct {
	title, body              string
	number                   int
	state, branch, base, sha string
	headRepo, baseRepo       string
	draft                    bool
}
