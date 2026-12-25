package storage

import _ "embed"

const (
	// SchemaVersion identifies the physical Core database format.
	SchemaVersion = 41
	// ApplicationID identifies databases owned by Core storage.
	ApplicationID uint32 = 1398096210
)

// Schema initializes a fresh Core store with the current physical format.
//
//go:embed schema/0041.sql
var Schema string

// TraceAssociationSchema adds optional trace association persistence.
//
//go:embed schema/0028-trace-associations.sql
var TraceAssociationSchema string

// QueryIndexSchema contains indexes installed for both new and existing stores.
var QueryIndexSchema = queryIndexSchema

// QueryIndexNames is the set of indexes installed during storage startup.
var QueryIndexNames = append([]string(nil), queryIndexNames...)

//go:embed schema/0028-query-indexes.sql
var baseQueryIndexes string

//go:embed schema/outbox-delivery-indexes.sql
var outboxDeliveryIndexes string

//go:embed schema/exporter-query-indexes.sql
var exporterQueryIndexes string

//go:embed schema/board-lane-indexes.sql
var boardLaneIndexes string

// OutboxDeliveryIndexes is the delivery-specific index fragment used by
// package-local outbox tests.
var OutboxDeliveryIndexes = outboxDeliveryIndexes

var queryIndexSchema = baseQueryIndexes + outboxDeliveryIndexes + exporterQueryIndexes + boardLaneIndexes

var queryIndexNames = []string{
	"session_bindings_archive",
	"session_bindings_stop_readback",
	"session_bindings_pending",
	"session_bindings_ready_owner",
	"issues_created_at",
	"tickets_issue_status",
	"tickets_unfinished",
	"outbox_delivery_pending",
	"outbox_delivery_retry",
	"issues_updated_at",
	"tickets_updated_at",
	"issues_board_status_order",
	"tickets_board_status_order",
}
