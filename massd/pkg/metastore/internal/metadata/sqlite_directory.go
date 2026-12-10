package metadata

import (
	"context"
	"database/sql"
	"errors"
	"math"

	"github.com/zoumo/mass/massd/pkg/internal/fileio"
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
	if err := fileio.Decode(payload, &item); err != nil {
		var empty T
		return empty, err
	}
	return item, nil
}

func (d *database) listRuntimes(q resource.RuntimeQuery) ([]resource.Runtime, error) {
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
	query += " ORDER BY name"
	items, _, err := querySQLResources[resource.Runtime](d.conn, 0, query, args...)
	for index, r := range items {
		items[index] = withoutRetiredProcessConfig(r)
	}
	return items, err
}

func (d *database) listSessions(q resource.SessionQuery, after sessionPosition, limit int) ([]resource.Session, bool, error) {
	query, args := sessionPageSQL(q, after, limit)
	return querySQLResources[resource.Session](d.conn, limit, query, args...)
}

func sessionPageSQL(q resource.SessionQuery, after sessionPosition, limit int) (string, []any) {
	query := "SELECT payload FROM session WHERE TRUE"
	var args []any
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
		query += " AND session_id = ?"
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
	rowLimit := int64(limit)
	if rowLimit < math.MaxInt64 {
		rowLimit++
	}
	return query, append(args, rowLimit)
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
		if err := fileio.Decode(payload, &item); err != nil {
			return nil, false, err
		}
		items = append(items, item)
	}
	return items, false, rows.Err()
}
