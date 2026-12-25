package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/zoumo/mass/superagent/core/pkg/model"
)

const WorkItemProjection = `json_remove(json_object(
 'id',work_items.id,'title',work_items.title,'workspace',work_items.workspace,
 'status',work_items.status,'revision',work_items.revision,'createdAt',work_items.created_at,'updatedAt',work_items.updated_at,
 'statusContent',json(work_items.status_content)),
 CASE WHEN work_items.status_content IS NULL THEN '$.statusContent' ELSE '$.unused' END)`

const CurrentWorkBindingID = `(SELECT id FROM session_bindings WHERE role=work_items.type AND owner_id=work_items.id AND retired_at IS NULL)`

type WorkItem struct {
	ID, ParentID, Title, Workspace, Status, CreatedAt string
	Revision                                          int
	Summary, StatusContent                            *model.StructuredContent
	PullRequests                                      json.RawMessage
}

func (item WorkItem) Insert(ctx context.Context, tx *sql.Tx, kind, key string, template, profile any) (string, string, error) {
	at, err := NextUpdatedAt(ctx, tx, item.CreatedAt)
	if err != nil {
		return "", "", err
	}
	var id string
	err = tx.QueryRowContext(ctx, `INSERT INTO work_items
 (type,parent_id,title,workspace,status,revision,creation_key,created_at,updated_at,ticket_template,ticket_execution_profile)
 VALUES (?,NULLIF(?,''),?,?,?,?,?,?,?,?,?) RETURNING id`,
		kind, item.ParentID, item.Title, item.Workspace, item.Status, item.Revision, key, item.CreatedAt, at, template, profile).Scan(&id)
	if err != nil {
		return "", "", storageError()
	}
	return id, at, nil
}

func (item WorkItem) Update(ctx context.Context, tx *sql.Tx, kind string, expected int) (string, error) {
	at, err := NextUpdatedAt(ctx, tx, item.CreatedAt)
	if err != nil {
		return "", err
	}
	summary, err := contentColumn(item.Summary)
	if err != nil {
		return "", err
	}
	statusContent, err := contentColumn(item.StatusContent)
	if err != nil {
		return "", err
	}
	var pulls any
	if item.PullRequests != nil {
		pulls = string(item.PullRequests)
	}
	result, err := tx.ExecContext(ctx, `UPDATE work_items SET title=?,workspace=?,status=?,revision=?,updated_at=?,
 summary=CASE WHEN type='issue' THEN ? ELSE summary END,status_content=?,pull_requests=COALESCE(?,pull_requests)
 WHERE id=? AND type=? AND revision=?`, item.Title, item.Workspace, item.Status, item.Revision, at,
		summary, statusContent, pulls, item.ID, kind, expected)
	if err := checkWorkWrite(ctx, tx, result, err, item.ID, kind); err != nil {
		return "", err
	}
	return at, nil
}

func (item WorkItem) Touch(ctx context.Context, tx *sql.Tx, kind string) error {
	at, err := NextUpdatedAt(ctx, tx, item.CreatedAt)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, "UPDATE work_items SET updated_at=? WHERE id=? AND type=? AND revision=?",
		at, item.ID, kind, item.Revision)
	return checkWorkWrite(ctx, tx, result, err, item.ID, kind)
}

func checkWorkWrite(ctx context.Context, tx *sql.Tx, result sql.Result, err error, id, kind string) error {
	if err != nil {
		return storageError()
	}
	count, err := result.RowsAffected()
	if err != nil {
		return storageError()
	}
	if count == 1 {
		return nil
	}
	var current int
	err = tx.QueryRowContext(ctx, "SELECT revision FROM work_items WHERE id=? AND type=?", id, kind).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Problem("not_found", "resource not found")
	}
	if err != nil {
		return storageError()
	}
	return &model.Error{Code: "conflict", Message: "revision changed; read current state", Resource: id, CurrentRevision: current}
}

func contentColumn(content *model.StructuredContent) (any, error) {
	if content == nil {
		return nil, nil
	}
	data, err := json.Marshal(content)
	if err != nil {
		return nil, storageError()
	}
	return string(data), nil
}

func ReadWorkItem[T any](ctx context.Context, tx *sql.Tx, projection, kind, id, parent string) (T, error) {
	var value T
	query := "SELECT " + projection + " FROM work_items WHERE type=? AND id=?"
	args := []any{kind, id}
	if parent != "" {
		query += " AND parent_id=?"
		args = append(args, parent)
	}
	var raw []byte
	err := tx.QueryRowContext(ctx, query, args...).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return value, model.Problem("not_found", "resource not found")
	}
	if err != nil || json.Unmarshal(raw, &value) != nil {
		return value, storageError()
	}
	return value, nil
}
