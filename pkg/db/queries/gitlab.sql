-- name: HasUnboundGitLabTasks :one
SELECT EXISTS(
    SELECT 1 FROM tasks
    WHERE origin_repository NOT IN (SELECT path FROM gitlab_projects)
       OR source_repository NOT IN (SELECT path FROM gitlab_projects)
) AS unbound;

-- name: GetGitLabProjectID :one
SELECT project_id FROM gitlab_projects WHERE path = ?;

-- name: GetGitLabProjectPath :one
SELECT path FROM gitlab_projects WHERE project_id = ?;

-- name: BindGitLabProject :execrows
INSERT INTO gitlab_projects (path, project_id) VALUES (?, ?)
ON CONFLICT DO UPDATE SET path = excluded.path
WHERE gitlab_projects.path = excluded.path AND gitlab_projects.project_id = excluded.project_id;
