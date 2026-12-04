CREATE INDEX IF NOT EXISTS internal_events_report_issues ON internal_events(recipient->>'$.issue_id',refs->>'$[0].ticket_id')
 WHERE kind IN ('report_submitted','context_supplement') AND recipient->>'$.kind'='issue' AND refs->>'$[0].kind'='report';
CREATE INDEX IF NOT EXISTS internal_events_watchdog_sent ON internal_events(julianday(sent_at))
 WHERE kind='report_submitted' AND status='sent' AND recipient->>'$.kind'='issue' AND refs->>'$[0].kind'='report';
