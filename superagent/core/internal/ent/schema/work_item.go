package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

type WorkItem struct{ ent.Schema }

func (WorkItem) Fields() []ent.Field {
	return []ent.Field{
		field.Int64("id").StorageKey("seq"),
		field.String("business_id").StorageKey("id").Unique().Optional().Immutable(),
		field.Enum("type").Values("issue", "ticket").Immutable(),
		field.String("parent_id").Optional().Nillable().Immutable(),
		field.String("parent_type").Optional().Nillable().Immutable(),
		field.String("title"),
		field.String("workspace"),
		field.String("summary").Optional().Nillable(),
		field.String("status_content").Optional().Nillable(),
		field.String("pull_requests").Default("[]"),
		field.Enum("status").Values("pending", "active", "blocked", "completed", "canceled"),
		field.Int("revision").Positive(),
		field.String("creation_key").NotEmpty().Immutable(),
		field.String("meta").Default("{}"),
		field.String("extra_info").Default("{}"),
		field.String("created_at").Immutable(),
		field.String("updated_at"),
		field.String("unsubscribe_operations").Default("{}"),
		field.String("ticket_template").Optional().Nillable().Immutable(),
		field.String("ticket_execution_profile").Optional().Nillable().Immutable(),
	}
}

func (WorkItem) Annotations() []schema.Annotation {
	return []schema.Annotation{entsql.Table("work_items"), entsql.Skip()}
}

func (WorkItem) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("business_id", "type").Unique(),
		index.Fields("type", "creation_key").Unique(),
		index.Fields("type", "id").StorageKey("work_items_type_seq"),
		index.Fields("parent_id", "id").StorageKey("work_items_parent_seq"),
		index.Fields("type", "status", "id").StorageKey("work_items_type_status_seq"),
		index.Fields("type", "created_at", "business_id").StorageKey("work_items_type_created"),
		index.Fields("type", "parent_id", "created_at", "business_id").StorageKey("work_items_parent_created"),
		index.Fields("type", "status", "created_at", "business_id").StorageKey("work_items_type_status_created"),
		index.Fields("type", "parent_id", "status", "created_at", "business_id").StorageKey("work_items_parent_status_created"),
		index.Fields("parent_id", "id").StorageKey("work_items_unfinished").
			Annotations(entsql.IndexWhere("type='ticket' AND status NOT IN ('completed','canceled')")),
		index.Fields("type", "updated_at", "business_id").StorageKey("work_items_type_updated"),
		index.Fields("updated_at").StorageKey("work_items_updated"),
	}
}
