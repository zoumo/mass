ALTER TABLE github_pending ADD COLUMN rejection_code TEXT NOT NULL DEFAULT '';
DROP INDEX github_pending_fifo;
CREATE INDEX github_pending_fifo ON github_pending (repository, rejection_code, sequence);

CREATE TRIGGER github_reject_pending AFTER UPDATE OF rejection_code ON github_pending
WHEN OLD.rejection_code = '' AND NEW.rejection_code <> '' BEGIN
	UPDATE github_repositories SET backlog = backlog - 1 WHERE name = NEW.repository;
END;
DROP TRIGGER github_uncount_pending;
CREATE TRIGGER github_uncount_pending AFTER DELETE ON github_pending WHEN OLD.rejection_code = '' BEGIN
	UPDATE github_repositories SET backlog = backlog - 1 WHERE name = OLD.repository;
END;
