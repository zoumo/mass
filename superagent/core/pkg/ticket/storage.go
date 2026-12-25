package ticket

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/zoumo/mass/superagent/core/internal/ent"
	"github.com/zoumo/mass/superagent/core/internal/ent/triggermessage"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
)

const Projection = `json_patch(` + storage.WorkItemProjection + `,json_object(
 'issueId',work_items.parent_id,'template',COALESCE(work_items.ticket_template,''),
 'executionProfile',json(COALESCE(work_items.ticket_execution_profile,'{}')),
 'currentSessionBindingId',` + storage.CurrentWorkBindingID + `))`

func storageError() *model.Error {
	return model.Problem("unavailable", "storage operation failed; acceptance is unconfirmed; check the current resource before retrying")
}

func readJSON(ctx context.Context, tx *sql.Tx, query string, dest any, args ...any) error {
	var raw []byte
	if err := tx.QueryRowContext(ctx, query, args...).Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Problem("not_found", "resource not found")
		}
		return storageError()
	}
	if json.Unmarshal(raw, dest) != nil {
		return storageError()
	}
	return nil
}

func Read(ctx context.Context, tx *sql.Tx, id string) (Ticket, error) {
	return storage.ReadWorkItem[Ticket](ctx, tx, Projection, "ticket", id, "")
}

func Save(ctx context.Context, tx *sql.Tx, value *Ticket) error {
	item := storage.WorkItem{ID: value.ID, Title: value.Title, Workspace: value.Workspace, Status: value.Status,
		Revision: value.Revision, CreatedAt: value.CreatedAt, StatusContent: value.StatusContent}
	at, err := item.Update(ctx, tx, "ticket", value.Revision-1)
	if err == nil {
		value.UpdatedAt = at
	}
	return err
}

func ReadInIssue(ctx context.Context, tx *sql.Tx, issueID, id string) (Ticket, error) {
	if id == "" {
		return Ticket{}, model.Problem("invalid_argument", "ticketId is required")
	}
	if issueID == "" {
		return Ticket{}, model.Problem("not_found", "resource not found")
	}
	return storage.ReadWorkItem[Ticket](ctx, tx, Projection, "ticket", id, issueID)
}

func ReadTriggerMessage(ctx context.Context, tx *sql.Tx, id string) (model.Message, error) {
	row, err := storage.EntClientForTx(tx).TriggerMessage.Query().Where(triggermessage.BusinessIDEQ(id)).Select(triggermessage.FieldBody).Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return model.Message{}, model.Problem("not_found", "resource not found")
		}
		return model.Message{}, storageError()
	}
	var message model.Message
	if json.Unmarshal(row.Body, &message) != nil {
		return model.Message{}, storageError()
	}
	return message, nil
}

func CheckWorkspace(path string) error {
	if info, err := os.Stat(path); err != nil || !info.IsDir() {
		return model.Problem("invalid_argument", "workspace must be an existing directory")
	}
	return nil
}

func CleanWorkspace(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", model.Problem("invalid_argument", "workspace must be an absolute path")
	}
	clean := filepath.Clean(path)
	if err := CheckWorkspace(clean); err != nil {
		return "", err
	}
	return clean, nil
}

func Terminal(status string) bool { return status == "completed" || status == "canceled" }

func CheckRevision(id string, expected, current int) error {
	if expected < 1 {
		return model.Problem("invalid_argument", "expectedRevision is required")
	}
	if expected != current {
		return &model.Error{Code: "conflict", Message: "revision changed; read current state", Resource: id, CurrentRevision: current}
	}
	return nil
}

func decodeStrict(data []byte, value any) error {
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return model.Problem("invalid_argument", "invalid or unknown JSON fields")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return model.Problem("invalid_argument", "exactly one JSON value is required")
	}
	return nil
}

func errorCode(err error) string {
	if value, ok := errors.AsType[*model.Error](err); ok {
		return value.Code
	}
	return ""
}
