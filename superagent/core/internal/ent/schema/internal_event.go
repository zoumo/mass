package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/field"
)

// InternalEvent maps internal_events in core/schema/0041.sql.
type InternalEvent struct{ ent.Schema }

func (InternalEvent) Fields() []ent.Field {
	return []ent.Field{
		field.String("id").StorageKey("event_id").Immutable(),
		field.String("kind").Immutable(),
		field.String("sender_kind").Immutable(),
		field.String("sender_id").Immutable(),
		field.String("receiver_kind").Immutable(),
		field.String("receiver_id").Immutable(),
		field.String("content").Optional().Immutable(),
		field.String("internal_info").Optional().Immutable(),
		field.String("refs").Default("[]").Immutable(),
		field.String("created_at").Immutable(),
		field.Bool("requires_delivery").Immutable(),
		field.Enum("status").StorageKey("delivery_status").Optional().Values("pending", "dispatching", "sent", "superseded"),
		field.String("sent_at").Optional(),
	}
}

func (InternalEvent) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Table("internal_events"),
		// SQLite owns the JSON checks, expression indexes and event sequence.
		entsql.Skip(),
	}
}
