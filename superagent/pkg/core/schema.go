package core

import _ "embed"

// schema creates the base Core tables. Startup applies later migrations.
//
//go:embed schema/0029.sql
var schema string

const (
	issueStatus     = `json_extract(body,'$.status')`
	unfinishedIssue = issueStatus + ` NOT IN ('completed','canceled')`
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

//go:embed schema/0031-query-indexes.sql
var changeQueryIndexes string

var queryIndexSchema = baseQueryIndexes + reportEventIndexes + outboxDeliveryIndexes + changeQueryIndexes

// TestStartupQueryIndexNamesMatchSchema checks this list against queryIndexSchema.
var queryIndexNames = []string{
	"session_bindings_pending",
	"session_bindings_ready_owner",
	"topics_created_at",
	"issues_topic_status",
	"issues_unfinished",
	"internal_events_report_topics",
	"internal_events_watchdog_sent",
	"outbox_delivery_pending",
	"outbox_delivery_retry",
	"topics_updated_at",
	"issues_updated_at",
}

const (
	changeTimestampSchemaVersion = 31
	resourceMetaSchemaVersion    = 32
)

// Meta is separate from the business JSON that Core replaces on mutations.
const resourceMetaSchema = `
ALTER TABLE topics ADD COLUMN meta TEXT NOT NULL DEFAULT '{}';
ALTER TABLE issues ADD COLUMN meta TEXT NOT NULL DEFAULT '{}';
`
