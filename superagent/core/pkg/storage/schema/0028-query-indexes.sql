CREATE INDEX IF NOT EXISTS session_bindings_archive ON session_bindings(json_extract(body,'$.archive.nextAttemptAt')) WHERE json_extract(body,'$.archive.nextAttemptAt') IS NOT NULL;
CREATE INDEX IF NOT EXISTS session_bindings_stop_readback ON session_bindings(id)
 WHERE body->>'$.stop.status'='unknown' AND coalesce(body->>'$.stop.observationGap','') NOT IN ('stop_target_changed','stop_quiescent_work_unconfirmed');
CREATE INDEX IF NOT EXISTS session_bindings_board_stop_readback ON session_bindings(id)
 WHERE body->>'$.stop.status'='observed' AND body->>'$.stop.boardEventId'<>'' AND coalesce(body->>'$.stop.observationGap','') NOT IN ('stop_target_changed','stop_quiescent_work_unconfirmed');
CREATE INDEX IF NOT EXISTS session_bindings_pending ON session_bindings(next_attempt_at,id) WHERE state='pending';
CREATE INDEX IF NOT EXISTS session_bindings_ready_owner ON session_bindings(role,owner_id,id) WHERE state='ready';
CREATE INDEX IF NOT EXISTS issues_created_at ON issues(created_at,id);
CREATE INDEX IF NOT EXISTS tickets_issue_status ON tickets(issue_id,json_extract(body,'$.status'),created_at,id);
CREATE INDEX IF NOT EXISTS tickets_unfinished ON tickets(issue_id) WHERE json_extract(body,'$.status') NOT IN ('completed','canceled');
