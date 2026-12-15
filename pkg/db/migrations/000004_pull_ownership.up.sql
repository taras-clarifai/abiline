CREATE UNIQUE INDEX tasks_source_pull ON tasks (source_repository, pull_number) WHERE pull_number IS NOT NULL;
