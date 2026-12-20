package core

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strconv"

	"go.opentelemetry.io/otel/trace"

	coreent "github.com/zoumo/mass/superagent/core/internal/ent"
	"github.com/zoumo/mass/superagent/core/internal/ent/triggermessage"
	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
)

func (s *Store) submitMessage(ctx context.Context, source Source, message model.Message, canonical []byte) (result model.Receipt, retErr error) {
	ctx, finish := s.telemetry.startOperation(ctx, "message.admit", "")
	defer func() {
		outcome := "accepted"
		if result.Duplicate {
			outcome = "duplicate"
		}
		finish(operationOutcome(retErr, outcome))
	}()
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return result, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	result, err = admitTriggerMessage(ctx, tx, source, message, canonical)
	if err != nil {
		return model.Receipt{}, err
	}
	if err = tx.Commit(); err != nil {
		return model.Receipt{}, storageError()
	}
	if s.telemetry.tracesEnabled {
		trace.SpanFromContext(ctx).SetAttributes(messageIDAttribute(result.MessageID))
	}
	return result, nil
}

// admitTriggerMessage takes a validated input and its canonical form. Keeping
// this inside the caller's transaction lets scheduled intake commit its firing
// state with the same Message, Thread and delivery facts as channel intake.
func admitTriggerMessage(ctx context.Context, tx *sql.Tx, source Source, m model.Message, canonical []byte) (model.Receipt, error) {
	var result model.Receipt
	messages := storage.EntClientForTx(tx).TriggerMessage
	previous, err := triggerMessageByNativeID(messages, source.Source, source.AccountID, m.SourceMessageID).
		Select(triggermessage.FieldCanonical, triggermessage.FieldBody).Only(ctx)
	if err == nil {
		if !bytes.Equal(previous.Canonical, canonical) {
			return result, model.Problem("conflict", "sourceMessageId already has different business content")
		}
		stored, err := decodeEntityJSON[model.Message](previous.Body, nil)
		if err != nil {
			return result, err
		}
		return messageReceipt(stored, true), nil
	}
	if !coreent.IsNotFound(err) {
		return result, storageError()
	}
	if m.InReplyToOutboxID != "" {
		if err := validateReplyReference(ctx, tx, m); err != nil {
			return result, err
		}
	}

	at := model.Now()
	m.ReceivedAt, m.Acceptance = at, "accepted"
	m.EventID = model.NewID("evt")
	policy, err := upsertThread(ctx, tx, m.ThreadID, m.Source, m.RoutingPolicy, at, at)
	if err != nil {
		return model.Receipt{}, err
	}
	if m.RoutingPolicy != "" && m.RoutingPolicy != policy {
		m.RoutingPolicyConflict = "declared " + m.RoutingPolicy + ", retained " + policy
	}
	create := messages.Create().SetSource(source.Source).SetAccountID(source.AccountID).
		SetNativeID(m.SourceMessageID).SetThreadID(m.ThreadID).SetAcceptedAt(at).
		SetCanonical(canonical).SetBody([]byte("{}"))
	if activation := m.Scheduled; activation != nil {
		create.SetScheduledTaskID(activation.TaskID).SetScheduledTaskRevision(activation.Revision).
			SetScheduledTrigger(triggermessage.ScheduledTrigger(activation.Method))
		if activation.ScheduledFor != "" {
			create.SetScheduledFor(activation.ScheduledFor)
		}
	}
	row, err := create.Save(ctx)
	if err != nil {
		return model.Receipt{}, storageError()
	}
	// The SQLite-generated business ID belongs in the body and routing refs.
	stored, err := messages.Query().Where(triggermessage.IDEQ(row.ID)).Select(triggermessage.FieldBusinessID).Only(ctx)
	if err != nil || stored.BusinessID == "" {
		return model.Receipt{}, storageError()
	}
	m.ID = stored.BusinessID
	body, err := json.Marshal(m)
	if err != nil {
		return model.Receipt{}, storageError()
	}
	if err := messages.Update().Where(triggermessage.IDEQ(row.ID)).SetBody(body).Exec(ctx); err != nil {
		return model.Receipt{}, storageError()
	}
	if err := messageAdmission.save(ctx, tx, m.ID, 0); err != nil {
		return model.Receipt{}, err
	}
	return messageReceipt(m, false), acceptRoute(ctx, tx, m, policy, at)
}

func messageReceipt(m model.Message, duplicate bool) model.Receipt {
	return model.Receipt{
		Status: m.Acceptance, Duplicate: duplicate, MessageID: m.ID,
		ThreadID: m.ThreadID, AcceptedAt: m.ReceivedAt, EventID: m.EventID,
	}
}

func (s *Store) channelMessageReceipt(ctx context.Context, source Source, nativeID string) (model.Receipt, error) {
	m, err := readTriggerMessage(ctx, triggerMessageByNativeID(s.entClient().TriggerMessage, source.Source, source.AccountID, nativeID))
	if err != nil {
		return model.Receipt{}, err
	}
	return messageReceipt(m, false), nil
}

// A pre-registered PR or an undeclared message leaves the policy open.
func upsertThread(ctx context.Context, tx *sql.Tx, threadID, source, policy, createdAt, lastMessageAt string) (string, error) {
	var effective string
	err := tx.QueryRowContext(ctx, `INSERT INTO threads(id,source,native_id,routing_policy,created_at,last_message_at)
 VALUES(?,?,?,nullif(?,''),?,?) ON CONFLICT(id) DO UPDATE SET
 source=CASE WHEN threads.source='' THEN excluded.source ELSE threads.source END,
 routing_policy=coalesce(threads.routing_policy,excluded.routing_policy),
 last_message_at=coalesce(nullif(excluded.last_message_at,''),threads.last_message_at)
 RETURNING coalesce(routing_policy,'router')`, threadID, source, threadID, policy, createdAt, lastMessageAt).Scan(&effective)
	if err != nil {
		return "", storageError()
	}
	return effective, nil
}

type cursor struct {
	Scope           string `json:"s,omitempty"`
	Kind            string `json:"k"`
	Mode            string `json:"m,omitempty"`
	Thread          string `json:"t,omitempty"`
	Parent          string `json:"p,omitempty"`
	Filter          string `json:"f,omitempty"`
	Source          string `json:"source,omitempty"`
	ScheduledTaskID string `json:"scheduledTaskId,omitempty"`
	OwnerType       string `json:"ownerType,omitempty"`
	OwnerID         string `json:"ownerId,omitempty"`
	Newest          bool   `json:"n,omitempty"`
	Upper           int64  `json:"u"`
	UpperAt         string `json:"ua,omitempty"`
	At              string `json:"a"`
	ID              string `json:"i"`
}

// A continuation must match the collection, filters, role and ordering of the first page.
func (c *cursor) resume(token string) error {
	var next cursor
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || json.Unmarshal(raw, &next) != nil || next.At == "" || next.ID == "" {
		return model.Problem("invalid_argument", "invalid or mismatched cursor")
	}
	if next.Mode == issueTicketChangeMode {
		if next.UpperAt == "" {
			return model.Problem("invalid_argument", "invalid or mismatched cursor")
		}
	} else if next.Upper < 1 {
		return model.Problem("invalid_argument", "invalid or mismatched cursor")
	}
	scope := next
	scope.Upper, scope.UpperAt, scope.At, scope.ID = 0, "", "", ""
	if scope != *c {
		return model.Problem("invalid_argument", "invalid or mismatched cursor")
	}
	*c = next
	return nil
}

func (s *Store) listScoped(ctx context.Context, q QueryRequest, binding *SessionBinding, source *Source) (model.Page, error) {
	p := model.Page{Items: []json.RawMessage{}}
	kind, thread, token, limit := q.Collection, q.ThreadID, q.Cursor, q.Limit
	if limit < 1 || limit > 200 {
		return p, model.Problem("invalid_argument", "limit must be between 1 and 200")
	}
	if source != nil {
		return s.delivery.ListOutboxDelivery(ctx, delivery.Source{Source: source.Source, AccountID: source.AccountID}, token, limit)
	}
	scopeID := ""
	if binding != nil {
		scopeID = binding.ID
	}
	var parentColumn, parent string
	var relatedFilter string
	switch {
	case q.IssueID != "" && q.TicketID == "" && kind == "tickets":
		parentColumn, parent = "issue_id", q.IssueID
	case q.IssueID != "" && q.TicketID == "" && binding == nil && kind == "outbox":
		parentColumn, parent = "author_id", q.IssueID
		relatedFilter = "author_kind='issue' AND author_id=?"
	case q.TicketID != "" && q.IssueID == "" && binding == nil && kind == "internal-events":
		parentColumn, parent = "participant_ticket", q.TicketID
	case q.TicketID != "" && q.IssueID == "" && kind == "session-bindings" && binding == nil:
		parentColumn, parent = "owner_id", q.TicketID
		relatedFilter = "role='ticket' AND owner_id=?"
	case q.IssueID != "" || q.TicketID != "":
		return p, model.Problem("invalid_argument", "unsupported issueId or ticketId filter; use only one parent")
	}
	taskHistory := q.Source != "" || q.ScheduledTaskID != ""
	if taskHistory && (kind != "messages" || binding != nil) {
		return p, model.Problem("invalid_argument", "source and scheduledTaskId filter Operator Trigger Message history")
	}
	hasOwnerFilter := q.OwnerType != "" || q.OwnerID != ""
	if hasOwnerFilter && (kind != "scheduled-tasks" || q.OwnerType != "issue" || q.OwnerID == "") {
		return p, model.Problem("invalid_argument", "ScheduledTask owner filtering requires ownerType=issue and ownerId")
	}
	c := cursor{
		Kind: kind, Thread: thread, Parent: parent, Scope: scopeID, Newest: q.newest,
		Source: q.Source, ScheduledTaskID: q.ScheduledTaskID, OwnerType: q.OwnerType, OwnerID: q.OwnerID,
	}
	changeMode := q.updatedSince != ""
	if changeMode && kind != "issues" && kind != "tickets" {
		return p, model.Problem("invalid_argument", "updatedSince filters Issues and Tickets")
	}
	if q.issueCreatedAtFrom != "" && (kind != "tickets" || !changeMode) {
		return p, model.Problem("invalid_argument", "issueCreatedAtFrom requires a Ticket updatedSince query")
	}
	if changeMode && q.newest {
		return p, model.Problem("invalid_argument", "updatedSince reads in ascending change order")
	}
	var changeSince, issueCreatedFrom string
	if changeMode {
		var err error
		if changeSince, err = model.NormalizeChangeTime(q.updatedSince); err != nil {
			return p, err
		}
		if q.issueCreatedAtFrom != "" {
			if issueCreatedFrom, err = model.NormalizeChangeTime(q.issueCreatedAtFrom); err != nil {
				return p, err
			}
		}
		c.Mode = issueTicketChangeMode
	}
	scope, scopeArgs, scopeErr := scopeSQL(kind, binding)
	if scopeErr != nil {
		return p, scopeErr
	}
	var table, timeCol, idCol string
	switch kind {
	case "messages":
		table, timeCol, idCol = "trigger_messages", "accepted_at", "id"
	case "threads":
		table, timeCol, idCol = "threads", "created_at", "id"
	case "internal-events":
		table, timeCol, idCol = "internal_events", "seq", "event_id"
	case "session-bindings":
		table, timeCol, idCol = "session_bindings", "created_at", "id"
	case "outbox":
		table, timeCol, idCol = "(SELECT rowid AS seq,* FROM outbox) AS outbox", "printf('%020d',outbox.seq)", "id"
	case "issues", "tickets":
		table, timeCol, idCol = kind, "created_at", "id"
		if changeMode {
			timeCol = "updated_at"
		}
	case "scheduled-tasks":
		// Keep the shared snapshot and cursor semantics for collection reads.
		table, timeCol, idCol = "scheduled_tasks", "created_at", "id"
	default:
		return p, model.Problem("not_found", "unknown collection")
	}
	if thread != "" && kind != "messages" && kind != "outbox" {
		return p, model.Problem("invalid_argument", "threadId filters Messages and Outbox")
	}
	if q.MessageID != "" {
		grantFilter := kind == "tickets" && binding == nil
		internalEventFilter := kind == "internal-events" && binding == nil
		if parent != "" || (!grantFilter && !internalEventFilter && kind != "outbox") {
			return p, model.Problem("invalid_argument", "unsupported messageId filter; use only one parent")
		}
		parentColumn, parent, c.Parent = "message_id", q.MessageID, q.MessageID
		if grantFilter {
			relatedFilter = `EXISTS (SELECT 1 FROM internal_events e, json_each(e.refs) ref
 WHERE e.sender_kind='issue' AND e.sender_id=tickets.issue_id AND e.receiver_kind='ticket' AND e.receiver_id=tickets.id
 AND e.kind IN ('ticket_session_started','ticket_session_update','context_supplement')
 AND ref.value->>'$.kind'='trigger_message' AND ref.value->>'$.id'=?)`
		}
		if internalEventFilter {
			// The indexed first reference is the Trigger Message for routing events.
			table = "routing_events"
		}
	}
	c.Filter = parentColumn
	if changeMode {
		c.Filter += "updatedSince:" + changeSince
		if issueCreatedFrom != "" {
			c.Filter += "issueCreatedFrom:" + issueCreatedFrom
		}
	}
	if q.search != "" {
		c.Filter += "search:" + q.search
	}
	if q.status != "" {
		c.Filter += "status:" + q.status
	}
	// One read transaction binds the high-water mark and first-page data to one snapshot.
	tx, err := s.beginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return p, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	if binding != nil {
		if err := checkBinding(ctx, tx, *binding); err != nil {
			return p, err
		}
	}
	if token != "" {
		if err := c.resume(token); err != nil {
			return p, err
		}
	} else if changeMode {
		if err = tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(updated_at),'') FROM "+table).Scan(&c.UpperAt); err != nil {
			return p, storageError()
		}
	} else if err = tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq),0) FROM "+table).Scan(&c.Upper); err != nil {
		return p, storageError()
	}
	projection := projection(kind, binding)
	if kind == "issues" && (binding == nil || binding.Role != "router") {
		projection = "json_remove(" + projection + ",'$.pullRequests')"
	}
	if kind == "internal-events" && q.MessageID != "" {
		projection = routingEventProjection
	}
	if q.preview {
		previewKind := kind
		if kind == "internal-events" && table == "routing_events" {
			previewKind = "routing-events"
		}
		projection = observerListProjection(previewKind, projection)
		if q.MessageID != "" && (kind == "tickets" || table == "routing_events") {
			projection = "json_set(" + projection + ",'$.issueTitle',(SELECT json_extract(t.body,'$.title') FROM issues t WHERE t.id=" + table + ".issue_id))"
		}
	}
	if taskHistory {
		projection = "json_patch(" + projection + ",json_object('scheduledTaskId',scheduled_task_id))"
	}
	if q.observerTrace && s.hasTraceAssociations() && binding == nil {
		projection = observerTraceProjection(kind, idCol, projection)
	}
	query := "SELECT " + projection + "," + timeCol + "," + idCol + " FROM " + table
	args := projectionArgs(kind, binding)
	if changeMode {
		if token == "" {
			query += " WHERE updated_at>? AND updated_at<=?"
			args = append(args, changeSince, c.UpperAt)
		} else {
			if c.At <= changeSince || c.At > c.UpperAt {
				return p, model.Problem("invalid_argument", "invalid or mismatched cursor")
			}
			query += " WHERE updated_at>=? AND updated_at<=?"
			args = append(args, c.At, c.UpperAt)
		}
		if issueCreatedFrom != "" {
			query += " AND EXISTS (SELECT 1 FROM issues t WHERE t.id=tickets.issue_id AND t.created_at>=?)"
			args = append(args, issueCreatedFrom)
		}
	} else {
		query += " WHERE seq<=?"
		args = append(args, c.Upper)
	}
	if kind == "scheduled-tasks" {
		query += " AND deleted_at IS NULL"
	}
	if hasOwnerFilter {
		query += " AND owner_type=? AND owner_id=?"
		args = append(args, q.OwnerType, q.OwnerID)
	}
	if q.Source != "" {
		query += " AND source=?"
		args = append(args, q.Source)
	}
	if q.ScheduledTaskID != "" {
		query += " AND scheduled_task_id=?"
		args = append(args, q.ScheduledTaskID)
	}
	operator, order := ">", " ASC"
	if q.newest {
		operator, order = "<", " DESC"
	}
	if parentColumn == "participant_ticket" {
		lower, upper := int64(1), c.Upper
		if token != "" {
			seq, err := strconv.ParseInt(c.At, 10, 64)
			if err != nil || seq < 1 || seq > c.Upper {
				return p, model.Problem("invalid_argument", "invalid Ticket event cursor")
			}
			if q.newest {
				upper = seq - 1
			} else {
				lower = seq + 1
			}
		}
		query += ticketEventPageSQL(order)
		args = append(args, sql.Named("ticket", parent), sql.Named("lower", lower), sql.Named("upper", upper), sql.Named("limit", limit+1))
		return readListPage(ctx, tx, query, args, limit, c)
	}
	if token != "" {
		if changeMode || kind == "issues" || (kind == "tickets" && (parentColumn == "issue_id" || q.status != "")) {
			query += " AND (" + timeCol + "," + idCol + ")" + operator + "(?,?)"
			args = append(args, c.At, c.ID)
		} else {
			query += " AND (" + timeCol + operator + "? OR (" + timeCol + "=? AND " + idCol + operator + "?))"
			args = append(args, c.At, c.At, c.ID)
		}
	}
	if thread != "" {
		if kind == "outbox" {
			query += " AND message_id IN (SELECT id FROM trigger_messages WHERE thread_id=?)"
		} else {
			query += " AND thread_id=?"
		}
		args = append(args, thread)
	}
	if parentColumn != "" {
		if relatedFilter == "" {
			relatedFilter = parentColumn + "=?"
		}
		query += " AND " + relatedFilter
		args = append(args, parent)
	}
	if q.search != "" {
		query += ` AND (instr(lower(id),lower(?))>0 OR instr(lower(json_extract(body,'$.title')),lower(?))>0)`
		args = append(args, q.search, q.search)
	}
	if q.status != "" {
		query += " AND " + ticketStatus + "=?"
		args = append(args, q.status)
	}
	query += scope
	args = append(args, scopeArgs...)
	query += " ORDER BY " + timeCol + order + "," + idCol + order + " LIMIT ?"
	args = append(args, limit+1)
	return readListPage(ctx, tx, query, args, limit, c)
}

func ticketEventPageSQL(order string) string {
	return ` AND seq IN (
 SELECT seq FROM (SELECT seq FROM internal_events WHERE sender_kind='ticket' AND sender_id=:ticket AND seq BETWEEN :lower AND :upper ORDER BY seq` + order + ` LIMIT :limit)
 UNION
 SELECT seq FROM (SELECT seq FROM internal_events WHERE receiver_kind='ticket' AND receiver_id=:ticket AND seq BETWEEN :lower AND :upper ORDER BY seq` + order + ` LIMIT :limit)
 ) ORDER BY seq` + order + ` LIMIT :limit`
}

func readListPage(ctx context.Context, tx *sql.Tx, query string, args []any, limit int, c cursor) (model.Page, error) {
	p := model.Page{Items: []json.RawMessage{}, UpdatedThrough: c.UpperAt}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return p, storageError()
	}
	defer func() { _ = rows.Close() }()
	var last cursor
	for rows.Next() {
		var b []byte
		var at, id string
		if err = rows.Scan(&b, &at, &id); err != nil {
			return p, storageError()
		}
		if len(p.Items) == limit {
			b, err = json.Marshal(last)
			if err != nil {
				return p, storageError()
			}
			p.NextCursor = base64.RawURLEncoding.EncodeToString(b)
			break
		}
		p.Items = append(p.Items, json.RawMessage(b))
		last = c
		last.At = at
		last.ID = id
	}
	if rows.Err() != nil {
		return p, storageError()
	}
	return p, nil
}

func (s *Store) Get(ctx context.Context, kind, id string) (json.RawMessage, error) {
	return s.getScoped(ctx, kind, id, nil, nil)
}

func (s *Store) getScoped(ctx context.Context, kind, id string, binding *SessionBinding, source *Source) (json.RawMessage, error) {
	return s.getRecord(ctx, kind, id, binding, source, false)
}

func (s *Store) getRecord(ctx context.Context, kind, id string, binding *SessionBinding, source *Source, observerTrace bool) (json.RawMessage, error) {
	scope, args, err := scopeSQL(kind, binding)
	if err != nil {
		return nil, err
	}
	table, idCol := kind, "id"
	switch kind {
	case "messages":
		table = "trigger_messages"
	case "internal-events":
		table, idCol = "internal_events", "event_id"
	case "session-bindings":
		table = "session_bindings"
	case "threads", "issues", "tickets", "outbox":
	case "scheduled-tasks":
		table = "scheduled_tasks"
		scope += " AND deleted_at IS NULL"
	default:
		return nil, model.Problem("not_found", "unknown collection")
	}
	tx, err := s.beginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, storageError()
	}
	defer func() { _ = tx.Rollback() }()
	if binding != nil {
		if err := checkBinding(ctx, tx, *binding); err != nil {
			return nil, err
		}
	}
	var body []byte
	args = append(append(projectionArgs(kind, binding), id), args...)
	project := projection(kind, binding)
	if kind == "issues" && (binding == nil || binding.Role == "issue") {
		project = issueWithSubscriptions
	}
	if kind == "internal-events" {
		project = "COALESCE((SELECT " + routingEventProjection + " FROM routing_events WHERE event_id=internal_events.event_id)," + project + ")"
	}
	if source != nil {
		project = channelOutboxProjection
		scope += channelOutboxScope
		args = append(args, source.Source, source.AccountID)
	}
	includeTrace := observerTrace && s.hasTraceAssociations() && binding == nil && source == nil
	if includeTrace {
		project = observerTraceProjection(kind, table+"."+idCol, project)
	}
	err = tx.QueryRowContext(ctx, "SELECT "+project+" FROM "+table+" WHERE "+idCol+"=?"+scope, args...).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, model.Problem("not_found", "resource not found in current scope")
	}
	if err != nil {
		return nil, storageError()
	}
	return body, nil
}
