CREATE INDEX IF NOT EXISTS outbox_delivery_pending ON outbox(status) WHERE status='pending';
CREATE INDEX IF NOT EXISTS outbox_delivery_retry ON outbox(json_extract(receipt,'$.retryAt'))
 WHERE status='failed' AND json_extract(receipt,'$.retryAt') IS NOT NULL;
