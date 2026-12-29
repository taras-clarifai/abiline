package server

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
	"gitlab.com/intmaker/abiline/pkg/common"
	"gitlab.com/intmaker/abiline/pkg/db"
	"golang.org/x/time/rate"
)

var errGitLab = errors.New("GitLab API unavailable or invalid response")
var errGitLabNotFound = reject(errNotFound, "GitLab returned 404; check the target and server token access")
var errGitLabBinding = reject(errConflict, "GitLab project identity conflicts with persisted state")
var errGitLabUnbound = errors.New("existing GitLab tasks lack project IDs; use a new state directory")

type gitLabHost struct {
	cfg          *Config
	store        *db.Store
	client       *gitlab.Client
	tokenOwnerID atomic.Int64
	authors      sync.Map // Lowercase allowlisted username -> gitLabAuthor.
}

func newGitLabHost(cfg *Config, store *db.Store) (*gitLabHost, error) {
	// Keep Abiline's request deadlines and reconcile uncertain writes before retrying.
	client, err := gitlab.NewClient(cfg.GitToken,
		gitlab.WithBaseURL(cfg.GitLab.URL),
		gitlab.WithoutRetries(),
		gitlab.WithCustomLimiter(rate.NewLimiter(rate.Inf, 0)),
		gitlab.WithHTTPClient(&http.Client{
			Timeout:       requestTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			Transport:     gitLabTransport{},
		}),
	)
	if err != nil {
		return nil, errGitLab
	}
	return &gitLabHost{
		cfg:    cfg,
		store:  store,
		client: client,
	}, nil
}

type gitLabTransport struct{}
type gitLabPageLimit struct{}

func (gitLabTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	res, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	limit, ok := req.Context().Value(gitLabPageLimit{}).(int64)
	if !ok {
		limit = 16 << 20
	}
	res.Body = http.MaxBytesReader(nil, res.Body, limit)
	return res, nil
}

type gitLabStatus int

func (*gitLabHost) retryable(err error) bool {
	if errors.Is(err, errNotAllowed) || errors.Is(err, errNotFound) || errors.Is(err, errGitLabBinding) {
		return false
	}
	status, ok := errors.AsType[gitLabStatus](err)
	return !ok || retryableStatus(int(status))
}

func (s gitLabStatus) Error() string { return fmt.Sprintf("GitLab returned HTTP %d", s) }
func (s gitLabStatus) Unwrap() error {
	if s == http.StatusNotFound {
		return errGitLabNotFound
	}
	return errGitLab
}

// SDK errors can include private request URLs and response bodies.
func gitLabError(res *gitlab.Response, err error) error {
	if res == nil {
		return errGitLab
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return gitLabStatus(res.StatusCode)
	}
	if err != nil {
		return errGitLab
	}
	return nil
}

func gitLabResult[T any](value *T, res *gitlab.Response, err error) (*T, error) {
	if err := gitLabError(res, err); err != nil {
		return nil, err
	}
	if value == nil {
		return nil, errGitLab
	}
	return value, nil
}

// Use client-go's request API for fields the SDK omits or cannot distinguish from zero values.
func (g *gitLabHost) get(path string, query, out any, opt gitlab.RequestOptionFunc) (*gitlab.Response, error) {
	req, err := g.client.NewRequest(http.MethodGet, path, query, []gitlab.RequestOptionFunc{opt})
	if err != nil {
		return nil, err
	}
	return g.client.Do(req, out)
}

type gitLabAuthor struct {
	id      int64
	bot     bool
	expires time.Time
}

func (g *gitLabHost) verifyAuthor(ctx context.Context, id int64, login string) error {
	key := strings.ToLower(login)
	cached, _ := g.authors.Load(key)
	author, ok := cached.(gitLabAuthor)
	if !ok || author.id != id || time.Now().After(author.expires) {
		bot, err := g.fetchBotStatus(ctx, id, login)
		if err != nil {
			return err
		}
		author = gitLabAuthor{
			id:      id,
			bot:     bot,
			expires: time.Now().Add(5 * time.Minute),
		}
		g.authors.Store(key, author)
	}
	if author.bot {
		return errAutomatedEvent
	}
	return nil
}

// Issue and note authors are UserBasic objects. Only the full profile reliably includes bot.
func (g *gitLabHost) fetchBotStatus(ctx context.Context, id int64, login string) (bool, error) {
	var profile struct {
		ID       int64
		Username string
		Bot      *bool
	}
	path := "users/" + strconv.FormatInt(id, 10)
	if err := gitLabError(g.get(path, nil, &profile, gitlab.WithContext(ctx))); err != nil {
		return false, err
	}
	if profile.ID != id || !strings.EqualFold(profile.Username, login) || profile.Bot == nil {
		return false, errGitLab
	}
	return *profile.Bot, nil
}

type gitLabListMode int

const (
	gitLabLookup gitLabListMode = iota
	gitLabContext
)

type gitLabPage[T any] func(gitlab.ListOptions, gitlab.RequestOptionFunc) ([]*T, *gitlab.Response, error)

func gitLabList[T any](ctx context.Context, mode gitLabListMode, fetch gitLabPage[T]) iter.Seq2[*T, error] {
	return func(yield func(*T, error) bool) {
		pages, pageBytes := 16, int64(4<<20)
		if mode == gitLabContext {
			pages, pageBytes = 4, 2<<20
		}
		opt := gitlab.WithContext(context.WithValue(ctx, gitLabPageLimit{}, pageBytes))
		for page := 1; page <= pages; page++ {
			items, res, err := fetch(gitlab.ListOptions{
				Page:    int64(page),
				PerPage: 50,
			}, opt)
			if _, tooLarge := errors.AsType[*http.MaxBytesError](err); mode == gitLabContext && tooLarge {
				return
			}
			if err := gitLabError(res, err); err != nil {
				yield(nil, err)
				return
			}
			if items == nil {
				yield(nil, errGitLab)
				return
			}
			for _, item := range items {
				if item == nil {
					yield(nil, errGitLab)
					return
				}
				if !yield(item, nil) {
					return
				}
			}
			// Only advance numeric offsets on the configured instance, never follow Link URLs.
			switch res.Header.Get("X-Next-Page") {
			case "":
				if mode == gitLabLookup && (res.NextLink != "" || res.TotalPages > int64(page)) {
					yield(nil, errGitLab)
				}
				return
			case strconv.Itoa(page + 1):
				continue
			default:
				yield(nil, errGitLab)
				return
			}
		}
		// Incomplete lookups must never authorize a second draft or result note.
		if mode == gitLabLookup {
			yield(nil, errGitLab)
		}
	}
}

func gitLabTargetPath(t common.Target) string {
	kind := "issues/"
	if t.Type == targetPull {
		kind = "merge_requests/"
	}
	return kind + strconv.Itoa(t.Number)
}

func (g *gitLabHost) verifySource(ctx context.Context, source *common.IssueSource) error {
	project, err := g.repository(ctx, source.Repository)
	if err != nil {
		return err
	}
	if source.BaseBranch == "" {
		source.BaseBranch = project.DefaultBranch
	}
	_, err = g.branch(ctx, project, source.BaseBranch, "")
	return err
}

func (g *gitLabHost) workspaceHead(ctx context.Context, repo, ref string) (string, error) {
	project, err := g.repository(ctx, repo)
	if err != nil {
		return "", err
	}
	return g.branch(ctx, project, ref, "")
}

func (g *gitLabHost) verifyWritableHead(ctx context.Context, repo, ref, sha string) error {
	project, err := g.repository(ctx, repo)
	if err != nil {
		return err
	}
	if ref == project.DefaultBranch {
		return errDefaultBranch
	}
	_, err = g.branch(ctx, project, ref, sha)
	return err
}

func (g *gitLabHost) branch(ctx context.Context, project *gitlab.Project, ref, expected string) (string, error) {
	branch, err := gitLabResult(g.client.Branches.GetBranch(project.ID, ref, gitlab.WithContext(ctx)))
	if errors.Is(err, errNotFound) {
		return "", errBranchNotFound
	}
	if err != nil {
		return "", err
	}
	if branch.Name != ref || branch.Commit == nil || !commitSHA.MatchString(branch.Commit.ID) {
		return "", errPublicationInvalid
	}
	if expected == "" {
		return branch.Commit.ID, nil
	}
	if branch.Commit.ID != expected {
		return "", errBranchMoved
	}
	if branch.Protected {
		return "", errProtectedBranch
	}
	if !branch.CanPush {
		return "", errNoPushAccess
	}
	return branch.Commit.ID, nil
}

func gitLabOriginal(created, updated *time.Time) bool {
	return created != nil && updated != nil && !created.IsZero() && updated.Equal(*created)
}

func gitLabState(state string) string {
	switch state {
	case "opened", "locked":
		return "open"
	case "closed", "merged":
		return "closed"
	}
	return ""
}

func (g *gitLabHost) issue(ctx context.Context, repo string, number int) (issueInfo, error) {
	project, err := g.verifiedProject(ctx, repo)
	if err != nil {
		return issueInfo{}, err
	}
	// Avoid inheriting Issue.UnmarshalJSON, which would discard the extended author.
	type issueFields gitlab.Issue
	var issue struct {
		issueFields
		Author gitlab.User `json:"author"`
	}
	path := fmt.Sprintf("projects/%d/issues/%d", project.ID, number)
	if err := gitLabError(g.get(path, nil, &issue, gitlab.WithContext(ctx))); err != nil {
		return issueInfo{}, err
	}
	if issue.ID <= 0 || issue.IID != int64(number) || issue.ProjectID != project.ID || issue.Confidential ||
		issue.IssueType != nil && *issue.IssueType != "" && *issue.IssueType != "issue" {
		return issueInfo{}, errNotFound
	}
	if issue.Author.ID <= 0 || issue.CreatedAt == nil || issue.UpdatedAt == nil || issue.CreatedAt.IsZero() {
		issue.Author.Username = ""
	}
	// Owners can restore updated_at. GitLab 19.7+ also reports title and description edits via lock_version.
	updated := !gitLabOriginal(issue.CreatedAt, issue.UpdatedAt) || issue.LockVersion != nil && *issue.LockVersion != 0
	return issueInfo{
		id:       issue.ID,
		updated:  updated,
		authorID: issue.Author.ID,
		author:   issue.Author.Username,
		bot:      issue.Author.Bot,
		title:    issue.Title,
		body:     issue.Description,
		state:    gitLabState(issue.State),
	}, nil
}

type gitLabDescriptionWidget struct {
	Description  string
	Edited       *bool
	LastEditedBy *struct{ ID, Username string }
}

func (g *gitLabHost) issueDescription(ctx context.Context, issueID int64) (gitLabDescriptionWidget, error) {
	query := gitlab.GraphQLQuery{
		Query: `query($id: WorkItemID!) {
			workItem(id: $id) { widgets { ... on WorkItemWidgetDescription {
				description edited lastEditedBy { id username }
			} } }
		}`,
		Variables: map[string]any{"id": fmt.Sprintf("gid://gitlab/WorkItem/%d", issueID)},
	}
	var result struct {
		Errors []any
		Data   struct {
			WorkItem struct {
				Widgets []gitLabDescriptionWidget
			}
		}
	}
	if err := gitLabError(g.client.GraphQL.Do(query, &result, gitlab.WithContext(ctx))); err != nil {
		return gitLabDescriptionWidget{}, err
	}
	if len(result.Errors) != 0 {
		return gitLabDescriptionWidget{}, errGitLab
	}
	for _, widget := range result.Data.WorkItem.Widgets {
		if widget.Edited != nil {
			return widget, nil
		}
	}
	return gitLabDescriptionWidget{}, errGitLab
}

// A label change also updates the issue. Verify the editor of the exact description used as the prompt.
func (g *gitLabHost) verifyIssueEditor(ctx context.Context, issue issueInfo) error {
	widget, err := g.issueDescription(ctx, issue.id)
	if err != nil {
		return err
	}
	if widget.Description != issue.body {
		return errConflict
	}
	editor := widget.LastEditedBy
	if !*widget.Edited && editor == nil {
		return nil
	}
	if editor == nil || g.cfg.authorize(editor.Username) != nil {
		return errNotAllowed
	}
	raw, ok := strings.CutPrefix(editor.ID, "gid://gitlab/User/")
	id, err := strconv.ParseInt(raw, 10, 64)
	if !ok || err != nil || id <= 0 {
		return errGitLab
	}
	return g.verifyAuthor(ctx, id, editor.Username)
}

func gitLabPull(project *gitlab.Project, mr *gitlab.BasicMergeRequest) (*pullRequest, error) {
	if mr.IID <= 0 || mr.TargetProjectID <= 0 || mr.TargetProjectID != project.ID {
		return nil, errNotFound
	}
	if mr.SourceProjectID != mr.TargetProjectID {
		return nil, reject(errConflict, "fork merge requests are unsupported")
	}
	return &pullRequest{
		title:     mr.Title,
		body:      mr.Description,
		number:    int(mr.IID),
		state:     gitLabState(mr.State),
		branch:    mr.SourceBranch,
		base:      mr.TargetBranch,
		sha:       mr.SHA,
		draft:     mr.Draft,
		autoMerge: mr.MergeWhenPipelineSucceeds,
		merged:    mr.State == "merged",
		headRepo:  project.PathWithNamespace,
		baseRepo:  project.PathWithNamespace,
	}, nil
}

func (g *gitLabHost) getPull(ctx context.Context, repo string, number int) (*pullRequest, error) {
	project, err := g.verifiedProject(ctx, repo)
	if err != nil {
		return nil, err
	}
	mr, err := gitLabResult(g.client.MergeRequests.GetMergeRequest(project.ID, int64(number), nil, gitlab.WithContext(ctx)))
	if err != nil {
		return nil, err
	}
	if mr.IID != int64(number) {
		return nil, errNotFound
	}
	return gitLabPull(project, &mr.BasicMergeRequest)
}

func (g *gitLabHost) findPull(ctx context.Context, task db.Task) (*pullRequest, error) {
	// Git uses paths while the API uses IDs. Recheck the mapping before the first push.
	project, err := g.repository(ctx, task.SourceRepository)
	if err != nil {
		return nil, err
	}
	var matched *pullRequest
	fetch := func(page gitlab.ListOptions, opt gitlab.RequestOptionFunc) ([]*gitlab.BasicMergeRequest, *gitlab.Response, error) {
		return g.client.MergeRequests.ListProjectMergeRequests(project.ID, &gitlab.ListProjectMergeRequestsOptions{
			ListOptions:  page,
			Scope:        new("all"),
			State:        new("all"),
			SourceBranch: &task.Branch,
		}, opt)
	}
	for mr, err := range gitLabList(ctx, gitLabLookup, fetch) {
		if err != nil {
			return nil, err
		}
		if mr.SourceProjectID != mr.TargetProjectID {
			continue
		}
		if matched != nil {
			return nil, errPublicationInvalid
		}
		matched, err = gitLabPull(project, mr)
		if err != nil {
			return nil, err
		}
	}
	return matched, nil
}

func (g *gitLabHost) createPull(ctx context.Context, task db.Task, title, body string, draft bool) (*pullRequest, error) {
	project, err := g.repository(ctx, task.SourceRepository)
	if err != nil {
		return nil, err
	}
	if draft {
		title = "Draft: " + title
	}
	mr, err := gitLabResult(g.client.MergeRequests.CreateMergeRequest(project.ID, &gitlab.CreateMergeRequestOptions{
		Title:        &title,
		Description:  &body,
		SourceBranch: &task.Branch,
		TargetBranch: &task.BaseBranch,
	}, gitlab.WithContext(ctx)))
	switch err {
	case nil:
		return gitLabPull(project, &mr.BasicMergeRequest)
	case gitLabStatus(400), gitLabStatus(409), gitLabStatus(422):
		return nil, errPullRejected
	default:
		return nil, err
	}
}

func (*gitLabHost) autoMergeActive(_ context.Context, pull *pullRequest) (bool, error) {
	return pull.autoMerge, nil
}

func (g *gitLabHost) enableAutoMerge(ctx context.Context, pull *pullRequest, authorize func() error) (bool, error) {
	project, err := g.verifiedProject(ctx, pull.baseRepo)
	if err != nil {
		return false, err
	}
	if err := authorize(); err != nil {
		return false, err
	}
	mr, err := gitLabResult(g.client.MergeRequests.AcceptMergeRequest(project.ID, int64(pull.number), &gitlab.AcceptMergeRequestOptions{
		AutoMerge: new(true),
		SHA:       &pull.sha,
	}, gitlab.WithContext(ctx)))
	if err == gitLabStatus(http.StatusMethodNotAllowed) || err == gitLabStatus(http.StatusTooManyRequests) {
		// GitLab may still be preparing the MR and its pipeline.
		return false, errAutoMergeRetry
	}
	if err != nil {
		return false, err
	}
	updated, err := gitLabPull(project, &mr.BasicMergeRequest)
	if err != nil || updated.number != pull.number || updated.branch != pull.branch || updated.base != pull.base || updated.sha != pull.sha {
		return false, errAutoMergeTarget
	}
	if !updated.autoMergeConfirmed() {
		return false, errConflict
	}
	return updated.merged, nil
}

func (g *gitLabHost) pullLink(repo string, number int64) string {
	return fmt.Sprintf("Merge request: %s/%s/-/merge_requests/%d", g.cfg.GitLab.URL, repo, number)
}
