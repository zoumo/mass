package server

const recordedReplyProjection = `CASE WHEN body->>'$.inReplyToOutboxId' IS NOT NULL
 THEN json_object('outboxId',body->>'$.inReplyToOutboxId') END`
