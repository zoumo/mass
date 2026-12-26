CREATE INDEX IF NOT EXISTS work_items_type_updated ON work_items(type,updated_at,id);
CREATE INDEX IF NOT EXISTS work_items_updated ON work_items(updated_at);
