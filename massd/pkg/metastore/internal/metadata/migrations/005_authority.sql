CREATE TABLE authority (format INTEGER NOT NULL);
CREATE TABLE runtime (name TEXT PRIMARY KEY, type TEXT NOT NULL, state TEXT NOT NULL, payload BLOB NOT NULL, resource_version TEXT NOT NULL);
CREATE TABLE session (key TEXT PRIMARY KEY, uid TEXT UNIQUE NOT NULL, namespace TEXT NOT NULL, name TEXT NOT NULL, runtime_ref TEXT NOT NULL, state TEXT NOT NULL, archived BOOLEAN NOT NULL DEFAULT FALSE CONSTRAINT session_archived_bool CHECK (archived IN (0, 1)), payload BLOB NOT NULL, resource_version TEXT NOT NULL, session_id TEXT CHECK (session_id <> ''));
CREATE UNIQUE INDEX session_name ON session(namespace,name);
CREATE INDEX session_archive_name ON session(archived,namespace,name);
