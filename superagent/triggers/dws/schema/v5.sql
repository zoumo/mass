CREATE TABLE dws_submissions (
	sequence INTEGER PRIMARY KEY AUTOINCREMENT,
	account_id TEXT NOT NULL,
	native_message_id TEXT NOT NULL,
	observed_at TEXT NOT NULL,
	payload BLOB NOT NULL,
	failure TEXT,
	UNIQUE (account_id, native_message_id)
);
CREATE INDEX dws_pending_sequence ON dws_submissions(sequence) WHERE failure IS NULL;

CREATE TABLE dws_forwarded_messages (
	conversation_id TEXT NOT NULL,
	native_message_id TEXT NOT NULL,
	root_message_id TEXT NOT NULL,
	thread_id TEXT NOT NULL,
	confirmed_at TEXT NOT NULL,
	input_digest BLOB NOT NULL,
	PRIMARY KEY (native_message_id)
) WITHOUT ROWID;
CREATE INDEX dws_forwarded_root ON dws_forwarded_messages(conversation_id, root_message_id);
