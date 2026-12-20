package delivery

import "time"

const (
	contextSupplement       = "context_supplement"
	outboxFailedKind        = "outbox_failed"
	RouteRequestKind        = "route_request"
	RoutedMessageKind       = "routed_message"
	ticketSessionStarted    = "ticket_session_started"
	ticketSessionUpdateKind = "ticket_session_update"
	ticketReplyKind         = "ticket_reply"
	uncertainReplyKind      = "uncertain_reply"
	replyReminderKind       = "reply_reminder"
)

const MessageRefKind = "trigger_message"

const (
	batchWindow  = 200 * time.Millisecond
	batchLimit   = 20
	batchBytes   = 64 * 1024
	previewBytes = 8 * 1024
)
