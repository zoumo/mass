package metadata

import (
	"context"
	"database/sql"
	"errors"
	"math"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/store"
)

func querySQLResource[T any](conn *sql.Conn, query string, args ...any) (T, error) {
	var item T
	var payload []byte
	err := conn.QueryRowContext(context.Background(), query, args...).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return item, store.ErrNotFound
	}
	if err != nil {
		return item, err
	}
	if err := decodeSQLResource(payload, &item); err != nil {
		var empty T
		return empty, err
	}
	return item, nil
}

func (d *database) listRuntimes(q resource.RuntimeQuery, after string, limit int) ([]resource.Runtime, bool, error) {
	query := "SELECT payload FROM runtime WHERE TRUE"
	var args []any
	if q.Type != "" {
		query += " AND type = ?"
		args = append(args, q.Type)
	}
	if q.State != "" {
		query += " AND state = ?"
		args = append(args, q.State)
	}
	if after != "" {
		query += " AND name > ?"
		args = append(args, after)
	}
	query += " ORDER BY name"
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, lookaheadLimit(limit))
	}
	return querySQLResources[resource.Runtime](d.conn, limit, query, args...)
}

func (d *database) listSessions(q resource.SessionQuery, after sessionPosition, limit int) ([]resource.Session, bool, error) {
	query, args := sessionPageSQL(q, after, limit)
	return querySQLResources[resource.Session](d.conn, limit, query, args...)
}

func sessionPageSQL(q resource.SessionQuery, after sessionPosition, limit int) (string, []any) {
	query := "SELECT payload FROM session WHERE TRUE"
	var args []any
	if q.PublishedOnly {
		query += " AND coalesce(json_extract(payload, '$._recovery.importPending'), 0) = 0"
	}
	if q.Namespace != "" {
		query += " AND namespace = ?"
		args = append(args, q.Namespace)
	}
	if q.RuntimeRef != "" {
		query += " AND runtime_ref = ?"
		args = append(args, q.RuntimeRef)
	}
	if q.State != "" {
		query += " AND state = ?"
		args = append(args, string(q.State))
	}
	if q.SessionID != "" {
		query += " AND uid = ?"
		args = append(args, q.SessionID)
	}
	switch q.Archive {
	case resource.SessionArchiveExclude, resource.SessionArchiveOnly:
		query += " AND archived = ?"
		args = append(args, q.Archive == resource.SessionArchiveOnly)
	}
	if after != (sessionPosition{}) {
		if q.Namespace != "" {
			query += " AND name > ?"
			args = append(args, after.Name)
		} else {
			query += " AND (namespace, name) > (?, ?)"
			args = append(args, after.Namespace, after.Name)
		}
	}
	query += " ORDER BY namespace, name LIMIT ?"
	return query, append(args, lookaheadLimit(limit))
}

func lookaheadLimit(limit int) int64 {
	rowLimit := int64(limit)
	if rowLimit < math.MaxInt64 {
		rowLimit++
	}
	return rowLimit
}

// A positive limit leaves one lookahead row for pagination without decoding it.
func querySQLResources[T any](conn *sql.Conn, limit int, query string, args ...any) ([]T, bool, error) {
	rows, err := conn.QueryContext(context.Background(), query, args...)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = rows.Close() }()
	items := []T{}
	for rows.Next() {
		if limit > 0 && len(items) == limit {
			return items, true, rows.Close()
		}
		var payload []byte
		if err := rows.Scan(&payload); err != nil {
			return nil, false, err
		}
		var item T
		if err := decodeSQLResource(payload, &item); err != nil {
			return nil, false, err
		}
		items = append(items, item)
	}
	return items, false, rows.Err()
}
