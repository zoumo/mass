DROP INDEX IF EXISTS issues_board_lane;
DROP INDEX IF EXISTS tickets_board_lane;
CREATE INDEX IF NOT EXISTS issues_board_status_order ON issues(CASE WHEN json_valid(body) THEN json_extract(body,'$.status') END,created_at,id);
CREATE INDEX IF NOT EXISTS tickets_board_status_order ON tickets(CASE WHEN json_valid(body) THEN json_extract(body,'$.status') END,created_at,id);
