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
	verifyIssueEditor(context.Context, issueInfo) error
	comment(context.Context, common.Target, int64) (commentInfo, error)
	verifySource(context.Context, *common.IssueSource) error
	verifyWritableHead(context.Context, string, string, string) error
	getPull(context.Context, string, int) (*pullRequest, error)
	findPull(context.Context, db.Task) (*pullRequest, error)
	createPull(context.Context, db.Task, string, string, bool) (*pullRequest, error)
	autoMergeActive(context.Context, *pullRequest) (bool, error)
	enableAutoMerge(ctx context.Context, pull *pullRequest, authorize func() error) (merged bool, err error)
	pullLink(string, int64) string
	postComment(context.Context, common.Target, string) (postedComment, error)
	editFeedback(context.Context, common.Target, int64, string) error
	feedbackAnchor(common.TriggerEvent) string
	findResultComment(context.Context, common.Target, string, sql.NullInt64) (postedComment, error)
	react(context.Context, common.Target, common.TriggerEvent, string) error
	applyLabel(context.Context, common.Target, string) error
}

type sleepingProvider interface {
	setSleeping(context.Context, common.Target, common.TriggerEvent, bool) error
}

// Rotating credentials must be protected before the provider uses them.
type rotatingTokenProvider interface {
	gitTokenSource() func(context.Context) (string, error)
	setTokenProtector(func(context.Context, string, time.Time) error)
}

// Some providers omit bot status from the author embedded in a trigger.
type authorVerifier interface {
	verifyAuthor(context.Context, int64, string) error
}

func (s *Service) authorizeTrigger(ctx context.Context, id int64, login string) error {
	if err := s.cfg.authorize(login); err != nil {
		return err
	}
	if host, ok := s.provider.(authorVerifier); ok {
		return host.verifyAuthor(ctx, id, login)
	}
	return nil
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
	id, authorID               int64
	title, body, author, state string
	nodeID                     string
	bot, updated               bool
}

type commentInfo struct {
	authorID     int64
	author, body string
	at           time.Time
	inline       bool
}

type postedComment struct {
	id        int64
	body      string
	createdAt time.Time
}

type pullRequest struct {
	title, body              string
	number                   int
	nodeID                   string
	state, branch, base, sha string
	headRepo, baseRepo       string
	draft, autoMerge, merged bool
}
