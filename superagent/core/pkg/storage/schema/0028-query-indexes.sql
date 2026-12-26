CREATE INDEX IF NOT EXISTS session_bindings_archive ON session_bindings(json_extract(body,'$.archive.nextAttemptAt')) WHERE json_extract(body,'$.archive.nextAttemptAt') IS NOT NULL;
CREATE INDEX IF NOT EXISTS session_bindings_stop_readback ON session_bindings(id)
 WHERE body->>'$.stop.status'='unknown' AND coalesce(body->>'$.stop.observationGap','') NOT IN ('stop_target_changed','stop_quiescent_work_unconfirmed');
CREATE INDEX IF NOT EXISTS session_bindings_board_stop_readback ON session_bindings(id)
 WHERE body->>'$.stop.status'='observed' AND body->>'$.stop.boardEventId'<>'' AND coalesce(body->>'$.stop.observationGap','') NOT IN ('stop_target_changed','stop_quiescent_work_unconfirmed');
CREATE INDEX IF NOT EXISTS session_bindings_pending ON session_bindings(next_attempt_at,id) WHERE state='pending';
CREATE INDEX IF NOT EXISTS session_bindings_ready_owner ON session_bindings(role,owner_id,id) WHERE state='ready';
CREATE INDEX IF NOT EXISTS work_items_type_seq ON work_items(type,seq);
CREATE INDEX IF NOT EXISTS work_items_parent_seq ON work_items(parent_id,seq);
CREATE INDEX IF NOT EXISTS work_items_type_status_seq ON work_items(type,status,seq);
CREATE INDEX IF NOT EXISTS work_items_type_created ON work_items(type,created_at,id);
CREATE INDEX IF NOT EXISTS work_items_parent_created ON work_items(type,parent_id,created_at,id);
CREATE INDEX IF NOT EXISTS work_items_type_status_created ON work_items(type,status,created_at,id);
CREATE INDEX IF NOT EXISTS work_items_parent_status_created ON work_items(type,parent_id,status,created_at,id);
CREATE INDEX IF NOT EXISTS work_items_unfinished ON work_items(parent_id,seq)
 WHERE type='ticket' AND status NOT IN ('completed','canceled');
