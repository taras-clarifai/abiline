package server

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
	"gitlab.com/intmaker/abiline/pkg/db"
)

type gitLabEventProjectKey struct{}

// A bound path is enough to recognize duplicate deliveries without calling GitLab.
func (g *gitLabHost) eventRepository(ctx context.Context, id int64) (context.Context, string, error) {
	repo, err := g.store.GetGitLabProjectPath(ctx, id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return ctx, "", err
	}
	if repo != "" {
		if !g.cfg.validRepository(repo) {
			return ctx, "", errNotAllowed
		}
		return ctx, repo, nil
	}
	project, err := g.fetchProject(ctx, id, "")
	if err != nil {
		return ctx, "", err
	}
	return context.WithValue(ctx, gitLabEventProjectKey{}, project), project.PathWithNamespace, nil
}

// Reuse the event's verified project only during dispatch. Workers and retries check it afresh.
func (g *gitLabHost) verifiedProject(ctx context.Context, repo string) (*gitlab.Project, error) {
	if project, ok := ctx.Value(gitLabEventProjectKey{}).(*gitlab.Project); ok && project.PathWithNamespace == repo {
		return project, nil
	}
	if !g.cfg.validRepository(repo) {
		return nil, errNotAllowed
	}
	id, err := g.store.GetGitLabProjectID(ctx, repo)
	if err != nil {
		return nil, err
	}
	return g.fetchProject(ctx, id, repo)
}

// Events supply an ID, abi-repo supplies a path. Once bound, both must still match.
func (g *gitLabHost) fetchProject(ctx context.Context, id int64, repo string) (*gitlab.Project, error) {
	var key any = id
	if id == 0 {
		key = repo
	}
	project, err := gitLabResult(g.client.Projects.GetProject(key, nil, gitlab.WithContext(ctx)))
	if err != nil {
		return nil, err
	}
	project.PathWithNamespace = strings.ToLower(project.PathWithNamespace)
	if project.ID <= 0 || id != 0 && project.ID != id || repo != "" && project.PathWithNamespace != repo {
		return nil, errNotFound
	}
	if project.Namespace == nil || project.Namespace.Kind != "group" || !g.cfg.validRepository(project.PathWithNamespace) {
		return nil, reject(errNotAllowed, "project is outside the allowed GitLab groups")
	}
	if id != 0 && repo != "" {
		return project, nil
	}
	rows, err := g.store.BindGitLabProject(ctx, db.BindGitLabProjectParams{
		Path:      project.PathWithNamespace,
		ProjectID: project.ID,
	})
	if err != nil {
		return nil, err
	}
	if rows != 1 {
		return nil, errGitLabBinding
	}
	return project, nil
}

func (g *gitLabHost) repository(ctx context.Context, repo string) (*gitlab.Project, error) {
	project, err := g.verifiedProject(ctx, repo)
	if errors.Is(err, sql.ErrNoRows) {
		project, err = g.fetchProject(ctx, 0, repo)
	}
	if err != nil {
		return nil, err
	}
	if !validBranch(project.DefaultBranch) {
		return nil, errNotFound
	}
	if project.Archived {
		return nil, errRepoArchived
	}
	if p := project.Permissions; p != nil {
		if p.ProjectAccess != nil && p.ProjectAccess.AccessLevel >= gitlab.DeveloperPermissions {
			return project, nil
		}
		if p.GroupAccess != nil && p.GroupAccess.AccessLevel >= gitlab.DeveloperPermissions {
			return project, nil
		}
	}
	return nil, errNoPushAccess
}
