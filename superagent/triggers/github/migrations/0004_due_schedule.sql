CREATE INDEX IF NOT EXISTS github_due_streams_by_kind ON github_streams
	(kind, next_attempt_at, last_success_at, repository, scope) WHERE active = 1;
CREATE INDEX IF NOT EXISTS github_due_streams_by_repository ON github_streams
	(repository, kind, next_attempt_at, last_success_at, scope) WHERE active = 1;
DROP INDEX IF EXISTS github_due_streams;
