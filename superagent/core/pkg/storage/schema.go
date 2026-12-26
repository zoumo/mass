package storage

import _ "embed"

const (
	// SchemaVersion identifies the physical Core database format.
	SchemaVersion = 42
	// ApplicationID identifies databases owned by Core storage.
	ApplicationID uint32 = 1398096210
)

// Schema initializes a fresh Core store with the current physical format.
//
//go:embed schema/0042.sql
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

// OutboxDeliveryIndexes is the delivery-specific index fragment used by
// package-local outbox tests.
var OutboxDeliveryIndexes = outboxDeliveryIndexes

var queryIndexSchema = baseQueryIndexes + outboxDeliveryIndexes + exporterQueryIndexes

var queryIndexNames = []string{
	"session_bindings_archive",
	"session_bindings_stop_readback",
	"session_bindings_board_stop_readback",
	"session_bindings_pending",
	"session_bindings_ready_owner",
	"work_items_type_seq",
	"work_items_parent_seq",
	"work_items_type_status_seq",
	"work_items_type_created",
	"work_items_parent_created",
	"work_items_type_status_created",
	"work_items_parent_status_created",
	"work_items_unfinished",
	"outbox_delivery_pending",
	"outbox_delivery_retry",
	"work_items_type_updated",
	"work_items_updated",
}
