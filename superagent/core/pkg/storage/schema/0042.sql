CREATE TABLE threads (
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE,
 source TEXT NOT NULL, native_id TEXT NOT NULL, created_at TEXT NOT NULL,
 last_message_at TEXT NOT NULL, routing_policy TEXT CHECK(routing_policy IN ('direct','router')),
 UNIQUE(source,native_id)
);
CREATE TABLE trigger_messages (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 id TEXT GENERATED ALWAYS AS ('mass-m' || seq) STORED NOT NULL UNIQUE,
 source TEXT NOT NULL, account_id TEXT NOT NULL, native_id TEXT NOT NULL,
 thread_id TEXT NOT NULL REFERENCES threads(id), accepted_at TEXT NOT NULL,
 canonical BLOB NOT NULL, body BLOB NOT NULL, routing_state TEXT,
 scheduled_task_id TEXT REFERENCES scheduled_tasks(id),
 scheduled_task_revision INTEGER,
 scheduled_trigger TEXT CHECK(scheduled_trigger IN ('scheduled','manual')),
 scheduled_for TEXT,
 UNIQUE(source,account_id,native_id)
);
CREATE INDEX trigger_messages_thread ON trigger_messages(thread_id,accepted_at,id);
CREATE INDEX trigger_messages_scheduled_task ON trigger_messages(scheduled_task_id,accepted_at,id) WHERE scheduled_task_id IS NOT NULL;
CREATE INDEX trigger_messages_source ON trigger_messages(source,accepted_at,id);
CREATE TABLE work_items (
 seq INTEGER PRIMARY KEY AUTOINCREMENT CHECK(seq>0),
 type TEXT NOT NULL CHECK(type IN ('issue','ticket')),
 parent_id TEXT,
 parent_type TEXT GENERATED ALWAYS AS (CASE WHEN parent_id IS NOT NULL THEN 'issue' END) STORED,
 id TEXT GENERATED ALWAYS AS (
  CASE type WHEN 'issue' THEN 'mass-i' || seq ELSE parent_id || '-t' || seq END
 ) STORED NOT NULL UNIQUE,
 title TEXT NOT NULL, workspace TEXT NOT NULL,
 summary TEXT CHECK(summary IS NULL OR json_type(summary)='object'),
 status_content TEXT CHECK(status_content IS NULL OR json_type(status_content)='object'),
 pull_requests TEXT NOT NULL DEFAULT '[]' CHECK(json_type(pull_requests)='array'),
 status TEXT NOT NULL CHECK(status IN ('active','blocked','completed','canceled') OR (type='ticket' AND status='pending')),
 revision INTEGER NOT NULL CHECK(revision>=1),
 creation_key TEXT NOT NULL CHECK(length(creation_key)>0),
 meta TEXT NOT NULL DEFAULT '{}' CHECK(json_type(meta)='object'),
 extra_info TEXT NOT NULL DEFAULT '{}' CHECK(json_type(extra_info)='object'),
 created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
 CHECK((type='issue') = (parent_id IS NULL)),
 UNIQUE(id,type), UNIQUE(type,creation_key),
 FOREIGN KEY(parent_id,parent_type) REFERENCES work_items(id,type)
);
CREATE TRIGGER immutable_work_item BEFORE UPDATE ON work_items
 WHEN OLD.seq IS NOT NEW.seq OR OLD.type IS NOT NEW.type OR OLD.parent_id IS NOT NEW.parent_id
 BEGIN SELECT RAISE(ABORT,'work item identity is immutable'); END;
CREATE TABLE session_bindings (seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE, role TEXT NOT NULL, owner_id TEXT NOT NULL, generation INTEGER NOT NULL, created_at TEXT NOT NULL, token TEXT NOT NULL UNIQUE, state TEXT NOT NULL, next_attempt_at TEXT NOT NULL DEFAULT '', body BLOB NOT NULL,
 owner_type TEXT GENERATED ALWAYS AS (CASE WHEN role <> 'router' THEN role END) STORED,
 recovery_operations TEXT NOT NULL DEFAULT '{}',
 runtime_ref TEXT GENERATED ALWAYS AS (coalesce(body->>'$.runtimeRef','')) STORED NOT NULL,
 session_id TEXT GENERATED ALWAYS AS (nullif(body->>'$.sessionId','')) STORED,
 session_uid TEXT GENERATED ALWAYS AS (nullif(body->>'$.sessionUid','')) STORED UNIQUE,
 retired_at TEXT GENERATED ALWAYS AS (nullif(body->>'$.retiredAt','')) STORED,
 retired_reason TEXT GENERATED ALWAYS AS (nullif(body->>'$.retiredReason','')) STORED,
 CHECK(role IN ('router','issue','ticket')),
 CHECK(role <> 'router' OR owner_id=''),
 CHECK((session_id IS NULL) = (session_uid IS NULL)),
 CHECK(state <> 'ready' OR session_uid IS NOT NULL),
 CHECK(state <> 'unassigned' OR (role='ticket' AND session_uid IS NULL AND
  NOT coalesce(body->>'$.preparationStarted',0) AND body->>'$.startEventId' IS NULL)),
 CHECK((retired_at IS NULL) = (retired_reason IS NULL)),
 CHECK((state='revoked') = (retired_at IS NOT NULL)),
 UNIQUE(role,owner_id,generation),
 FOREIGN KEY(owner_id,owner_type) REFERENCES work_items(id,type));
CREATE UNIQUE INDEX current_session_per_owner ON session_bindings(role,owner_id) WHERE retired_at IS NULL;
CREATE TRIGGER immutable_binding BEFORE UPDATE ON session_bindings
 WHEN OLD.id<>NEW.id OR OLD.role<>NEW.role OR OLD.owner_id<>NEW.owner_id OR OLD.token<>NEW.token
 OR OLD.generation<>NEW.generation OR OLD.runtime_ref<>NEW.runtime_ref
 OR (OLD.body->>'$.preparationStarted'=1 AND (NEW.body->>'$.preparationStarted' IS NOT 1
  OR NEW.body->>'$.namespace' IS NOT OLD.body->>'$.namespace' OR NEW.body->>'$.name' IS NOT OLD.body->>'$.name'
  OR NEW.body->>'$.creationDigest' IS NOT OLD.body->>'$.creationDigest' OR NEW.body->>'$.identityDigest' IS NOT OLD.body->>'$.identityDigest'))
 OR (OLD.session_uid IS NOT NULL AND (NEW.body->>'$.sessionUid' IS NOT OLD.session_uid OR NEW.body->>'$.sessionId' IS NOT OLD.session_id))
 OR (OLD.retired_at IS NOT NULL AND NEW.body->>'$.retiredAt' IS NOT OLD.retired_at)
 BEGIN SELECT RAISE(ABORT,'binding identity is immutable'); END;
CREATE INDEX session_bindings_stop ON session_bindings(id) WHERE json_extract(body,'$.stop.status')='requested';
CREATE INDEX session_bindings_config_readback ON session_bindings((body->>'$.configChange.nextCheckAt'))
 WHERE retired_at IS NULL AND state IN ('ready','pending','blocked') AND body->>'$.configChange.nextCheckAt' IS NOT NULL;
CREATE TABLE scheduled_tasks (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 id TEXT GENERATED ALWAYS AS ('mass-st' || seq) STORED NOT NULL UNIQUE,
 owner_type TEXT CHECK(owner_type='issue'), owner_id TEXT,
 created_at TEXT NOT NULL, schedule_anchor TEXT NOT NULL, deleted_at TEXT, body BLOB NOT NULL,
 status TEXT GENERATED ALWAYS AS (body->>'$.status') STORED NOT NULL CHECK(status IN ('active','paused','completed')),
 next_run_at TEXT GENERATED ALWAYS AS (body->>'$.nextRunAt') STORED,
 creation_key TEXT NOT NULL UNIQUE, creation_digest TEXT NOT NULL,
 CHECK((owner_type IS NULL) = (owner_id IS NULL)),
 CHECK((status='active') = (next_run_at IS NOT NULL)),
 FOREIGN KEY(owner_id,owner_type) REFERENCES work_items(id,type)
);
CREATE INDEX scheduled_tasks_owner ON scheduled_tasks(owner_type,owner_id,created_at,id) WHERE deleted_at IS NULL;
CREATE INDEX scheduled_tasks_due ON scheduled_tasks(next_run_at,seq) WHERE status='active' AND deleted_at IS NULL;
CREATE TABLE outbox (
 id TEXT PRIMARY KEY NOT NULL,
 message_id TEXT NOT NULL REFERENCES trigger_messages(id),
 content TEXT NOT NULL CHECK (CASE WHEN typeof(content)='text' AND json_valid(content)
 THEN json_type(content)='object' ELSE 0 END),
 status TEXT NOT NULL CHECK(status IN ('pending','sent','failed')),
 receipt TEXT,
 author_kind TEXT NOT NULL CHECK(author_kind IN ('router','issue')),
 author_id TEXT NOT NULL CHECK((author_kind='router' AND author_id='router') OR (author_kind='issue' AND length(author_id)>0))
);
CREATE INDEX outbox_message ON outbox(message_id);
CREATE TABLE internal_events (
 seq INTEGER PRIMARY KEY AUTOINCREMENT, event_id TEXT NOT NULL UNIQUE, kind TEXT NOT NULL,
 sender_kind TEXT NOT NULL, sender_id TEXT NOT NULL, receiver_kind TEXT NOT NULL, receiver_id TEXT NOT NULL,
 content TEXT CHECK (content IS NULL OR (CASE WHEN typeof(content)='text' AND json_valid(content)
 THEN json_type(content)='object' ELSE 0 END)),
 route_key TEXT, route_result TEXT,
 internal_info TEXT, refs TEXT NOT NULL DEFAULT '[]', created_at TEXT NOT NULL,
 requires_delivery INTEGER NOT NULL CHECK(requires_delivery IN (0,1)),
 delivery_status TEXT CHECK(delivery_status IN ('pending','dispatching','sent','superseded')), sent_at TEXT, attempts TEXT NOT NULL DEFAULT '[]',
 CHECK(requires_delivery=(delivery_status IS NOT NULL)),
 CHECK(sent_at IS NULL OR (requires_delivery AND delivery_status='sent'))
);
CREATE INDEX internal_events_sender ON internal_events(sender_kind,sender_id,seq);
CREATE INDEX internal_events_receiver ON internal_events(receiver_kind,receiver_id,seq);
CREATE INDEX internal_events_pending ON internal_events(receiver_kind,receiver_id,seq)
 WHERE delivery_status IN ('pending','dispatching');

CREATE INDEX internal_events_route_message ON internal_events(json_extract(refs,'$[0].id'))
 WHERE kind IN ('routed_message','route_request');
CREATE UNIQUE INDEX internal_events_return ON internal_events(json_extract(refs,'$[1].id'))
 WHERE kind='route_request' AND json_extract(refs,'$[1].id') IS NOT NULL;

CREATE UNIQUE INDEX internal_events_route_key ON internal_events(route_key) WHERE route_key IS NOT NULL;
CREATE TABLE thread_subscriptions (
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE,
 thread_id TEXT NOT NULL REFERENCES threads(id), issue_id TEXT NOT NULL,
 issue_type TEXT GENERATED ALWAYS AS ('issue') STORED,
 created_at TEXT NOT NULL, body TEXT NOT NULL, UNIQUE(thread_id,issue_id),
 FOREIGN KEY(issue_id,issue_type) REFERENCES work_items(id,type)
);
CREATE INDEX subscriptions_issue ON thread_subscriptions(issue_id,thread_id);

CREATE VIEW routing_events AS
 SELECT seq, event_id, kind, created_at, delivery_status AS status, sent_at, sender_kind, sender_id, receiver_kind, receiver_id,
 json_object('kind',sender_kind,'issue_id',CASE WHEN sender_kind='issue' THEN sender_id END) AS sender, json_object('kind',receiver_kind,'issue_id',CASE WHEN receiver_kind='issue' THEN receiver_id END) AS recipient,
 content, internal_info, refs,
 json_extract(refs,'$[0].id') AS message_id, json_extract(refs,'$[1].id') AS returned_event_id,
 CASE WHEN receiver_kind='issue' THEN receiver_id WHEN sender_kind='issue' THEN sender_id END AS issue_id
 FROM internal_events WHERE kind IN ('routed_message','route_request');

CREATE VIEW routing_relations AS
 SELECT d.seq,d.event_id AS id,d.message_id,d.issue_id,d.created_at,
 json_object('id',d.event_id,'messageId',d.message_id,'issueId',d.issue_id,'createdAt',d.created_at,
 'action',CASE d.kind WHEN 'routed_message' THEN 'received' ELSE 'returned' END,
 'status',d.status,'eventId',coalesce(d.returned_event_id,d.event_id),'reason',json_extract(d.internal_info,'$'),
 'returned',json(CASE WHEN EXISTS(SELECT 1 FROM internal_events r WHERE r.kind='route_request'
 AND json_extract(refs,'$[1].id')=d.event_id) THEN 'true' ELSE 'false' END)) AS body
 FROM routing_events d WHERE d.issue_id IS NOT NULL;

CREATE VIEW issue_message_history AS
 SELECT message_id,issue_id FROM routing_events WHERE kind='routed_message';
