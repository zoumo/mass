package core

import _ "embed"

// schema initializes a fresh Core store with the current physical format.
//
//go:embed schema/0032.sql
var issueTicketSchema string

// Applications that create a fresh database use the same column definitions
// as the upgrade from the Issue/Ticket schema 32.
var schema = issueTicketSchema + exporterResourceSchema

const exporterResourceSchema = `
ALTER TABLE issues ADD COLUMN updated_at TEXT NOT NULL DEFAULT '';
ALTER TABLE issues ADD COLUMN meta TEXT NOT NULL DEFAULT '{}';
ALTER TABLE tickets ADD COLUMN updated_at TEXT NOT NULL DEFAULT '';
ALTER TABLE tickets ADD COLUMN meta TEXT NOT NULL DEFAULT '{}';
`

const (
	ticketStatus     = `json_extract(body,'$.status')`
	unfinishedTicket = ticketStatus + ` NOT IN ('completed','canceled')`
)

//go:embed schema/0028-trace-associations.sql
var traceAssociationSchema string

// Core installs these indexes on startup for both new and existing stores.
//
//go:embed schema/0028-query-indexes.sql
var baseQueryIndexes string

//go:embed schema/0029-report-event-indexes.sql
var reportEventIndexes string

//go:embed schema/outbox-delivery-indexes.sql
var outboxDeliveryIndexes string

//go:embed schema/exporter-query-indexes.sql
var exporterQueryIndexes string

var queryIndexSchema = baseQueryIndexes + reportEventIndexes + outboxDeliveryIndexes + exporterQueryIndexes

// TestStartupQueryIndexNamesMatchSchema checks this list against queryIndexSchema.
var queryIndexNames = []string{
	"session_bindings_pending",
	"session_bindings_ready_owner",
	"issues_created_at",
	"tickets_issue_status",
	"tickets_unfinished",
	"internal_events_report_issues",
	"internal_events_watchdog_sent",
	"outbox_delivery_pending",
	"outbox_delivery_retry",
	"issues_updated_at",
	"tickets_updated_at",
}
