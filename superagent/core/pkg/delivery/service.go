package delivery

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"

	"go.opentelemetry.io/otel/trace"

	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
)

// Service owns durable internal-event and outbox delivery state.
type Service struct {
	persistence storage.Handle
	hooks       Hooks
}

type Hooks struct {
	SaveTrace        func(context.Context, *sql.Tx, string, string, string, int) error
	MarkTicketTarget func(context.Context, string)
	StartOperation   func(context.Context, string, string) (context.Context, func(string))
	OperationOutcome func(error, string) string
	AddTraceLinks    func(context.Context, []trace.Link)
	OutboxTraceLinks func(context.Context, *sql.Tx, []trace.Link, string, int) []trace.Link
}

func New(persistence storage.Handle, hooks ...Hooks) *Service {
	var configured Hooks
	if len(hooks) != 0 {
		configured = hooks[0]
	}
	return &Service{persistence: persistence, hooks: configured}
}
func (s *Service) db() *sql.DB { return s.persistence.DB() }
func (s *Service) beginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	return s.persistence.BeginTx(ctx, opts)
}

func storageError() *model.Error {
	return model.Problem("unavailable", "storage operation failed; acceptance is unconfirmed; check the current resource before retrying")
}

// Binding is the delivery-facing subset of a Core session binding.
type Binding struct {
	ID                       string
	Role                     string
	OwnerID                  string
	Generation               int
	RuntimeType              string
	PreviousSessionBindingID string
	State                    string
	SessionID                string
	SessionUID               string
	IssueID                  string
	TicketID                 string
	StartEventID             string
	PreviousOwnerUnknown     bool
	HandoffPending           bool
}

func (b Binding) RecipientID() string {
	if b.Role == "router" {
		return "router"
	}
	return b.OwnerID
}

// IssueFacts and TicketFacts contain only values needed to render and fence delivery.
type IssueFacts struct {
	ID, Title, Workspace, Status string
	Revision                     int
}
type TicketFacts struct {
	ID, IssueID, Title, Status string
	Revision                   int
	CurrentSessionBindingID    string
	CurrentBindingID           string
}

func readIssue(ctx context.Context, tx *sql.Tx, id string) (IssueFacts, error) {
	var raw []byte
	if err := tx.QueryRowContext(ctx, `SELECT body FROM issues WHERE id=?`, id).Scan(&raw); err != nil {
		if err == sql.ErrNoRows {
			return IssueFacts{}, model.Problem("not_found", "resource not found")
		}
		return IssueFacts{}, storageError()
	}
	var value IssueFacts
	if json.Unmarshal(raw, &value) != nil {
		return value, storageError()
	}
	value.ID = id
	return value, nil
}

func readTicket(ctx context.Context, tx *sql.Tx, id string) (TicketFacts, error) {
	var raw []byte
	if err := tx.QueryRowContext(ctx, `SELECT body FROM tickets WHERE id=?`, id).Scan(&raw); err != nil {
		if err == sql.ErrNoRows {
			return TicketFacts{}, model.Problem("not_found", "resource not found")
		}
		return TicketFacts{}, storageError()
	}
	var value TicketFacts
	if json.Unmarshal(raw, &value) != nil {
		return value, storageError()
	}
	value.ID = id
	_ = tx.QueryRowContext(ctx, `SELECT coalesce((SELECT id FROM session_bindings WHERE role='ticket' AND owner_id=tickets.id AND retired_at IS NULL),'') FROM tickets WHERE id=?`, id).Scan(&value.CurrentBindingID)
	return value, nil
}

func checkBinding(ctx context.Context, tx *sql.Tx, b Binding) error {
	var role, owner, state, sessionID, sessionUID, startID string
	err := tx.QueryRowContext(ctx, `SELECT role,owner_id,state,coalesce(json_extract(body,'$.sessionId'),''),coalesce(json_extract(body,'$.sessionUid'),''),coalesce(json_extract(body,'$.startEventId'),'') FROM session_bindings WHERE id=?`, b.ID).Scan(&role, &owner, &state, &sessionID, &sessionUID, &startID)
	if err != nil || role != b.Role || owner != b.OwnerID || state != "ready" || sessionID != b.SessionID || sessionUID != b.SessionUID || startID != b.StartEventID {
		return model.Problem("stale_binding", "binding is no longer current")
	}
	return nil
}

func terminal(status string) bool { return status == "completed" || status == "canceled" }

func workEventCurrent(ctx context.Context, tx *sql.Tx, b Binding, d Event) (bool, error) {
	if b.Role != "ticket" {
		return false, nil
	}
	t, err := readTicket(ctx, tx, b.OwnerID)
	if err != nil {
		var e *model.Error
		if errors.As(err, &e) && (e.Code == "not_found" || e.Code == "stale_binding") {
			return false, nil
		}
		return false, err
	}
	if d.Kind == replyReminderKind {
		return t.Status == "active" && d.ID != "", nil
	}
	return d.Kind == contextSupplement || t.Status == "active", nil
}

func readJSON(ctx context.Context, tx *sql.Tx, query string, dest any, args ...any) error {
	var raw []byte
	if err := tx.QueryRowContext(ctx, query, args...).Scan(&raw); err != nil {
		if err == sql.ErrNoRows {
			return model.Problem("not_found", "resource not found")
		}
		return storageError()
	}
	if json.Unmarshal(raw, dest) != nil {
		return storageError()
	}
	return nil
}

func scheduleFollowupArchive(ctx context.Context, tx *sql.Tx, bindingID, eventID string) error {
	_, err := tx.ExecContext(ctx, `UPDATE session_bindings SET body=json_set(body,'$.archive',json_object('operationId',?1||':'||id,'expectedRevision',(SELECT body->>'$.revision' FROM issues WHERE id=session_bindings.owner_id),'nextAttemptAt',?3)) WHERE role='issue' AND id=?2 AND retired_at IS NULL AND EXISTS(SELECT 1 FROM issues WHERE id=session_bindings.owner_id AND body->>'$.status'='completed')`, eventID, bindingID, model.Now())
	return err
}

func (s *Service) saveTrace(ctx context.Context, tx *sql.Tx, collection, phase, id string, revision int) error {
	if s.hooks.SaveTrace == nil {
		return nil
	}
	return s.hooks.SaveTrace(ctx, tx, collection, phase, id, revision)
}

func (t TicketFacts) MarshalAgentPromptJSON() ([]byte, error) {
	return json.Marshal(map[string]any{"id": t.ID, "title": t.Title, "revision": t.Revision, "status": t.Status})
}

const unfinishedTicket = `json_extract(body,'$.status') NOT IN ('completed','canceled')`

func errorCode(err error) string {
	if e, ok := errors.AsType[*model.Error](err); ok {
		return e.Code
	}
	return ""
}

type cursor struct {
	Scope string `json:"s,omitempty"`
	Kind  string `json:"k"`
	Upper int64  `json:"u"`
	At    string `json:"a"`
	ID    string `json:"i"`
}

func (c *cursor) resume(token string) error {
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || json.Unmarshal(raw, c) != nil || c.At == "" || c.ID == "" || c.Upper < 1 {
		return model.Problem("invalid_argument", "invalid or mismatched cursor")
	}
	return nil
}

func readListPage(ctx context.Context, tx *sql.Tx, query string, args []any, limit int, c cursor) (model.Page, error) {
	p := model.Page{Items: []json.RawMessage{}}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return p, storageError()
	}
	defer rows.Close()
	var last cursor
	for rows.Next() {
		var b []byte
		var at, id string
		if err := rows.Scan(&b, &at, &id); err != nil {
			return p, storageError()
		}
		if len(p.Items) == limit {
			raw, err := json.Marshal(last)
			if err != nil {
				return p, storageError()
			}
			p.NextCursor = base64.RawURLEncoding.EncodeToString(raw)
			break
		}
		p.Items = append(p.Items, b)
		last = c
		last.At = at
		last.ID = id
	}
	return p, rows.Err()
}
