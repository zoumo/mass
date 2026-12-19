CREATE INDEX IF NOT EXISTS issues_updated_at ON issues(updated_at,id);
CREATE INDEX IF NOT EXISTS tickets_updated_at ON tickets(updated_at,id);
