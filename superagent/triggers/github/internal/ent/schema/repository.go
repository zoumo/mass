package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

type Repository struct {
	ent.Schema
}

func (Repository) Fields() []ent.Field {
	return []ent.Field{
		field.String("account_id"), field.String("name"),
		field.Int("backlog").Default(0),
		field.Uint64("accepted").Default(0),
		field.Uint64("duplicates").Default(0),
		field.Bytes("last_receipt").Default([]byte("{}")).Annotations(entsql.Default("{}")),
		field.String("last_delivery_error").Default(""),
		field.Int64("next_delivery_at").Default(0),
		field.Int("delivery_failures").Default(0),
	}
}

func (Repository) Indexes() []ent.Index {
	return []ent.Index{index.Fields("account_id", "name").Unique()}
}

func (Repository) Annotations() []schema.Annotation {
	return []schema.Annotation{
		entsql.Annotation{Table: "github_repositories"},
		entsql.Check("backlog >= 0 AND accepted >= 0 AND duplicates >= 0 AND delivery_failures >= 0"),
	}
}
