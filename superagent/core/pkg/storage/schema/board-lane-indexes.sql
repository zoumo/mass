CREATE INDEX IF NOT EXISTS issues_board_lane ON issues(json_extract(body,'$.status'),created_at,id);
CREATE INDEX IF NOT EXISTS tickets_board_lane ON tickets(json_extract(body,'$.status'),created_at,id);
