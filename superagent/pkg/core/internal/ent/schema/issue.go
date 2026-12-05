package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// Issue maps issues in core/schema/0032.sql.
type Issue struct{ ent.Schema }

func (Issue) Fields() []ent.Field {
	return []ent.Field{
		field.Int64("id").StorageKey("seq"),
		field.String("business_id").StorageKey("id").Unique().Optional().Immutable(),
		field.String("created_at").Immutable(),
		field.Bytes("body"),
		field.String("creation_key").Unique().Immutable(),
		field.String("creation_digest").Immutable(),
		field.Int64("ticket_number").Default(0),
	}
}

func (Issue) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Table("issues"),
		// SQLite generates the business ID and increments the Ticket number in place.
		entsql.Skip(),
	}
}

func (Issue) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("created_at", "business_id").StorageKey("issues_created_at"),
	}
}
