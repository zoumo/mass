package core

// Version 2 fences Reports with the Internal Event sequence.
const reportTimelineVersion = 2

// Core writes a single Report reference for each of these notifications.
const reportNotice = `d.kind IN ('report_submitted','context_supplement')
 AND d.recipient->>'$.kind'='issue' AND d.refs->>'$[0].kind'='report'`

// Start with distinct Ticket references from notifications inside the fence.
// Expand each referenced Ticket once, even if it has many notifications. Match
// the saved event ID, recipient and full reference before exposing the Report.
const reportFactsStart = `WITH report_facts AS (
 SELECT i.id AS ticket_id,i.issue_id,i.body->>'$.title' AS title,r.value AS report
 FROM (SELECT DISTINCT d.refs->>'$[0].ticket_id' AS ticket_id FROM internal_events d
 WHERE ` + reportNotice + ` AND d.rowid<=:internalEvents`

const reportEventJoin = `
 CROSS JOIN json_each(i.body,'$.reports') r
 CROSS JOIN internal_events d ON d.event_id=r.value->>'$.eventId'
 AND d.recipient->>'$.issue_id'=i.issue_id AND d.refs->>'$[0].ticket_id'=i.id
 AND d.refs->>'$[0].id'=r.value->>'$.id' AND d.refs->>'$[0].goal_revision'=r.value->>'$.goalRevision'
 AND r.value->>'$.ticketId'=i.id AND r.value->>'$.issueId'=i.issue_id`

const reportFactsEnd = `) notified CROSS JOIN tickets i ON i.id=notified.ticket_id AND i.seq<=:tickets
 ` + reportEventJoin + ` WHERE ` + reportNotice + ` AND d.rowid<=:internalEvents`

const (
	scopedReportFacts = reportFactsStart + ` AND d.recipient->>'$.issue_id'=:issue` + reportFactsEnd + ` AND i.issue_id=:issue), `
	allReportFacts    = reportFactsStart + reportFactsEnd + `), `
)
