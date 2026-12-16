package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema"

	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

type Pending struct {
	ent.Schema
}

func (Pending) Fields() []ent.Field {
	return []ent.Field{
		field.Int64("id").StorageKey("sequence"),
		field.String("account_id"), field.String("repository"),
		field.String("message_id"),
		field.Bytes("payload"),
		field.String("rejection_code").Default(""),
	}
}

func (Pending) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("account_id", "repository", "message_id").Unique(),
		index.Fields("account_id", "repository", "rejection_code", "id").StorageKey("github_pending_fifo"),
	}
}

func (Pending) Annotations() []schema.Annotation {
	return []schema.Annotation{entsql.Annotation{Table: "github_pending"}}
}
