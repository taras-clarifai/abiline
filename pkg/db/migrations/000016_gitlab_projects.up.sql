CREATE TABLE gitlab_projects (
    path TEXT NOT NULL PRIMARY KEY,
    project_id INTEGER NOT NULL UNIQUE
);
