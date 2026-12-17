CREATE TABLE github_rate_limit (
	account_id TEXT NOT NULL CHECK (typeof(account_id) = 'text' AND account_id GLOB '[1-9]*' AND account_id NOT GLOB '*[^0-9]*' AND length(account_id) = length(CAST(account_id AS BLOB)) AND (length(account_id) < 20 OR (length(account_id) = 20 AND account_id <= '18446744073709551615'))),
	pause_until INTEGER NOT NULL,
	PRIMARY KEY (account_id)
);
CREATE TABLE github_repositories (
	account_id TEXT NOT NULL CHECK (typeof(account_id) = 'text' AND account_id GLOB '[1-9]*' AND account_id NOT GLOB '*[^0-9]*' AND length(account_id) = length(CAST(account_id AS BLOB)) AND (length(account_id) < 20 OR (length(account_id) = 20 AND account_id <= '18446744073709551615'))),
	id INTEGER PRIMARY KEY,
	name TEXT NOT NULL,
	backlog INTEGER NOT NULL DEFAULT 0 CHECK (backlog >= 0),
	accepted INTEGER NOT NULL DEFAULT 0 CHECK (accepted >= 0),
	duplicates INTEGER NOT NULL DEFAULT 0 CHECK (duplicates >= 0),
	last_receipt BLOB NOT NULL DEFAULT '{}',
	last_delivery_error TEXT NOT NULL DEFAULT '',
	next_delivery_at INTEGER NOT NULL DEFAULT 0,
	delivery_failures INTEGER NOT NULL DEFAULT 0 CHECK (delivery_failures >= 0),
	UNIQUE (account_id, name)
);
CREATE TABLE github_streams (
	account_id TEXT NOT NULL CHECK (typeof(account_id) = 'text' AND account_id GLOB '[1-9]*' AND account_id NOT GLOB '*[^0-9]*' AND length(account_id) = length(CAST(account_id AS BLOB)) AND (length(account_id) < 20 OR (length(account_id) = 20 AND account_id <= '18446744073709551615'))),
	repository TEXT NOT NULL,
	scope TEXT NOT NULL,
	kind TEXT NOT NULL CHECK (kind IN ('parent', 'discussion', 'ci')),
	active INTEGER NOT NULL CHECK (active IN (0, 1)),
	discussion_priority INTEGER NOT NULL DEFAULT 0,
	discussion_closed INTEGER NOT NULL DEFAULT 0,
	enabled_at INTEGER NOT NULL,
	last_success_at INTEGER NOT NULL DEFAULT 0,
	last_full_at INTEGER NOT NULL DEFAULT 0,
	next_attempt_at INTEGER NOT NULL DEFAULT 0,
	last_error TEXT NOT NULL DEFAULT '',
	failures INTEGER NOT NULL DEFAULT 0,
	match_key TEXT NOT NULL DEFAULT '',
	silent_baseline INTEGER NOT NULL DEFAULT 0 CHECK (silent_baseline IN (0, 1)),
	item_count INTEGER NOT NULL DEFAULT 0 CHECK (item_count >= 0),
	FOREIGN KEY (account_id, repository) REFERENCES github_repositories (account_id, name),
	PRIMARY KEY (account_id, repository, scope)
) WITHOUT ROWID;
CREATE INDEX github_due_streams_by_kind ON github_streams
	(account_id, kind, next_attempt_at, last_success_at, repository, scope) WHERE active = 1;
CREATE INDEX github_due_streams_by_repository ON github_streams
	(account_id, repository, kind, next_attempt_at, last_success_at, scope) WHERE active = 1;
CREATE TABLE github_snapshots (
	account_id TEXT NOT NULL CHECK (typeof(account_id) = 'text' AND account_id GLOB '[1-9]*' AND account_id NOT GLOB '*[^0-9]*' AND length(account_id) = length(CAST(account_id AS BLOB)) AND (length(account_id) < 20 OR (length(account_id) = 20 AND account_id <= '18446744073709551615'))),
	repository TEXT NOT NULL,
	scope TEXT NOT NULL,
	object_key TEXT NOT NULL,
	version INTEGER NOT NULL CHECK (version >= 0),
	updated_at INTEGER NOT NULL,
	data BLOB NOT NULL,
	PRIMARY KEY (account_id, repository, scope, object_key),
	FOREIGN KEY (account_id, repository, scope) REFERENCES github_streams (account_id, repository, scope)
) WITHOUT ROWID;
CREATE TRIGGER github_count_snapshot AFTER INSERT ON github_snapshots BEGIN
	UPDATE github_streams SET item_count = item_count + 1 WHERE account_id = NEW.account_id AND repository = NEW.repository AND scope = NEW.scope;
END;
CREATE TRIGGER github_uncount_snapshot AFTER DELETE ON github_snapshots BEGIN
	UPDATE github_streams SET item_count = item_count - 1 WHERE account_id = OLD.account_id AND repository = OLD.repository AND scope = OLD.scope;
END;
CREATE TABLE github_pending (
	account_id TEXT NOT NULL CHECK (typeof(account_id) = 'text' AND account_id GLOB '[1-9]*' AND account_id NOT GLOB '*[^0-9]*' AND length(account_id) = length(CAST(account_id AS BLOB)) AND (length(account_id) < 20 OR (length(account_id) = 20 AND account_id <= '18446744073709551615'))),
	sequence INTEGER PRIMARY KEY AUTOINCREMENT,
	repository TEXT NOT NULL,
	message_id TEXT NOT NULL,
	payload BLOB NOT NULL,
	rejection_code TEXT NOT NULL DEFAULT '',
	FOREIGN KEY (account_id, repository) REFERENCES github_repositories (account_id, name),
	UNIQUE (account_id, repository, message_id)
);
CREATE INDEX github_pending_fifo ON github_pending (account_id, repository, rejection_code, sequence);
CREATE TRIGGER github_count_pending AFTER INSERT ON github_pending BEGIN
	UPDATE github_repositories SET backlog = backlog + 1 WHERE account_id = NEW.account_id AND name = NEW.repository;
END;
CREATE TRIGGER github_reject_pending AFTER UPDATE OF rejection_code ON github_pending
WHEN OLD.rejection_code = '' AND NEW.rejection_code <> '' BEGIN
	UPDATE github_repositories SET backlog = backlog - 1 WHERE account_id = NEW.account_id AND name = NEW.repository;
END;
CREATE TRIGGER github_uncount_pending AFTER DELETE ON github_pending WHEN OLD.rejection_code = '' BEGIN
	UPDATE github_repositories SET backlog = backlog - 1 WHERE account_id = OLD.account_id AND name = OLD.repository;
END;
CREATE TABLE github_outbox_evidence (
	account_id TEXT NOT NULL CHECK (typeof(account_id) = 'text' AND account_id GLOB '[1-9]*' AND account_id NOT GLOB '*[^0-9]*' AND length(account_id) = length(CAST(account_id AS BLOB)) AND (length(account_id) < 20 OR (length(account_id) = 20 AND account_id <= '18446744073709551615'))),
  outbox_id TEXT NOT NULL,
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
  PRIMARY KEY (account_id, outbox_id),
  CHECK ((phase = 'sent' AND comment_id > 0 AND comment_url <> '') OR
         (phase <> 'sent' AND comment_id = 0 AND comment_url = ''))
) WITHOUT ROWID;

CREATE INDEX github_outbox_discussion ON github_outbox_evidence (account_id, repository, subject_type, number);
