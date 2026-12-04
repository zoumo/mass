package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// Ticket maps tickets in core/schema/0031.sql.
type Ticket struct{ ent.Schema }

func (Ticket) Fields() []ent.Field {
	return []ent.Field{
		field.Int64("id").StorageKey("seq"),
		field.String("topic_id").Immutable(),
		field.Int64("number").Positive().Immutable(),
		field.String("business_id").StorageKey("id").Unique().Optional().Immutable(),
		field.String("created_at").Immutable(),
		field.Bytes("body"),
		field.String("creation_key").Unique().Immutable(),
		field.String("creation_digest").Immutable(),
		field.String("report_creations").Default("{}"),
	}
}

func (Ticket) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Table("tickets"),
		// SQLite generates the business ID, enforces the Topic foreign key, and indexes JSON status.
		entsql.Skip(),
	}
}

func (Ticket) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("topic_id", "number").Unique(),
		index.Fields("topic_id", "created_at", "business_id").StorageKey("tickets_topic"),
		index.Fields("topic_id").StorageKey("tickets_unfinished").
			Annotations(entsql.IndexWhere("json_extract(body,'$.status') NOT IN ('completed','canceled')")),
	}
}
