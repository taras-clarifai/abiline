CREATE UNIQUE INDEX tasks_source_branch ON tasks (source_repository, branch)
WHERE branch <> '' AND lifecycle <> 'finalized';
