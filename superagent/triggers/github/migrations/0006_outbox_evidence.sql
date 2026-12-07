CREATE TABLE github_outbox_evidence (
  outbox_id TEXT PRIMARY KEY NOT NULL,
  repository TEXT NOT NULL,
  subject_type TEXT NOT NULL CHECK (subject_type IN ('issue', 'pull_request')),
  number INTEGER NOT NULL CHECK (number > 0),
  subject_id TEXT NOT NULL,
  phase TEXT NOT NULL CHECK (phase IN ('unknown', 'sent', 'retryable', 'uncertain', 'rejected')),
  started_at INTEGER NOT NULL,
  comment_id INTEGER NOT NULL DEFAULT 0,
  comment_url TEXT NOT NULL DEFAULT '',
  error_code TEXT NOT NULL DEFAULT '',
  retry_from TEXT NOT NULL DEFAULT '',
  CHECK ((phase = 'sent' AND comment_id > 0 AND comment_url <> '') OR
         (phase <> 'sent' AND comment_id = 0 AND comment_url = ''))
) WITHOUT ROWID;

CREATE INDEX github_outbox_discussion ON github_outbox_evidence (repository, subject_type, number);
