package core

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"time"
)

// migrateUpdatedAt adds the indexed change column to stores created before
// schema 31. Existing resources keep their business update time when Core
// recorded one; otherwise their creation time is the best available change
// marker. Later duplicates and clock regressions move forward by one
// nanosecond in (created_at,id) order.
func migrateUpdatedAt(ctx context.Context, tx *sql.Tx) error {
	for _, table := range []string{"topics", "issues"} {
		exists, err := hasColumn(ctx, tx, table, "updated_at")
		if err != nil {
			return err
		}
		if !exists {
			if _, err := tx.ExecContext(ctx, "ALTER TABLE "+table+" ADD COLUMN updated_at TEXT NOT NULL DEFAULT ''"); err != nil {
				return storageError()
			}
		}
	}
	var rows []updatedAtMigrationRow
	for _, table := range []string{"topics", "issues"} {
		result, err := tx.QueryContext(ctx, `SELECT id,created_at,
 coalesce(CAST(json_extract(body,'$.updatedAt') AS TEXT),'')
 FROM `+table+` ORDER BY created_at,id`)
		if err != nil {
			return storageError()
		}
		for result.Next() {
			var row updatedAtMigrationRow
			row.table = table
			if err := result.Scan(&row.id, &row.createdAt, &row.bodyUpdatedAt); err != nil {
				_ = result.Close()
				return storageError()
			}
			rows = append(rows, row)
		}
		if err := result.Err(); err != nil {
			_ = result.Close()
			return storageError()
		}
		if err := result.Close(); err != nil {
			return storageError()
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].createdAt != rows[j].createdAt {
			return rows[i].createdAt < rows[j].createdAt
		}
		if rows[i].id != rows[j].id {
			return rows[i].id < rows[j].id
		}
		return rows[i].table < rows[j].table
	})
	setUpdatedAt := make(map[string]*sql.Stmt, 2)
	setUpdatedAtAndBody := make(map[string]*sql.Stmt, 2)
	defer func() {
		for _, statement := range setUpdatedAt {
			_ = statement.Close()
		}
		for _, statement := range setUpdatedAtAndBody {
			_ = statement.Close()
		}
	}()
	for _, table := range []string{"topics", "issues"} {
		var err error
		setUpdatedAt[table], err = tx.PrepareContext(ctx, "UPDATE "+table+" SET updated_at=? WHERE id=?")
		if err != nil {
			return storageError()
		}
		setUpdatedAtAndBody[table], err = tx.PrepareContext(ctx,
			"UPDATE "+table+" SET updated_at=?,body=CAST(json_set(CAST(body AS TEXT),'$.updatedAt',?) AS BLOB) WHERE id=?")
		if err != nil {
			return storageError()
		}
	}
	var previous time.Time
	for _, row := range rows {
		at := migrationUpdatedAt(row.bodyUpdatedAt, row.createdAt)
		if !previous.IsZero() && !at.After(previous) {
			at = previous.Add(time.Nanosecond)
		}
		stamp := at.UTC().Format(utcTimestamp)
		var err error
		if row.bodyUpdatedAt == stamp {
			_, err = setUpdatedAt[row.table].ExecContext(ctx, stamp, row.id)
		} else {
			_, err = setUpdatedAtAndBody[row.table].ExecContext(ctx, stamp, stamp, row.id)
		}
		if err != nil {
			return storageError()
		}
		previous = at
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", schemaVersion)); err != nil {
		return storageError()
	}
	return nil
}

type updatedAtMigrationRow struct {
	table, id, createdAt, bodyUpdatedAt string
}

func migrationUpdatedAt(candidates ...string) time.Time {
	for _, raw := range candidates {
		if raw == "" {
			continue
		}
		if parsed, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			return parsed.UTC()
		}
	}
	return time.Unix(0, 0).UTC()
}

func hasColumn(ctx context.Context, tx *sql.Tx, table, column string) (bool, error) {
	rows, err := tx.QueryContext(ctx, "PRAGMA table_info("+table+")")
	if err != nil {
		return false, storageError()
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var cid int
		var name, kind string
		var notNull, primaryKey int
		var defaultValue any
		if err := rows.Scan(&cid, &name, &kind, &notNull, &defaultValue, &primaryKey); err != nil {
			return false, storageError()
		}
		if name == column {
			return true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, storageError()
	}
	return false, nil
}

// nextUpdatedAt returns a UTC timestamp strictly greater than every stored
// Topic and Issue change time. SQLite serializes Core writes, so the indexed
// maxima plus a nanosecond step keep the change cursor monotonic even when the
// wall clock repeats or moves backwards.
func nextUpdatedAt(ctx context.Context, tx *sql.Tx, createdAt string) (string, error) {
	var latest string
	for _, table := range []string{"topics", "issues"} {
		var value sql.NullString
		if err := tx.QueryRowContext(ctx, "SELECT MAX(updated_at) FROM "+table).Scan(&value); err != nil {
			return "", storageError()
		}
		if value.Valid && value.String > latest {
			latest = value.String
		}
	}
	at := time.Now().UTC()
	if created, err := time.Parse(time.RFC3339Nano, createdAt); err == nil && created.After(at) {
		at = created
	}
	if latest == "" {
		return at.Format(utcTimestamp), nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, latest)
	if err != nil {
		return "", storageError()
	}
	if at.After(parsed) {
		return at.Format(utcTimestamp), nil
	}
	return parsed.Add(time.Nanosecond).UTC().Format(utcTimestamp), nil
}

// normalizeChangeTime makes a caller-provided RFC 3339 boundary comparable to
// the fixed-width UTC timestamps Core stores.
func normalizeChangeTime(raw string) (string, error) {
	at, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return "", problem("invalid_argument", "change time must be RFC 3339")
	}
	return at.UTC().Format(utcTimestamp), nil
}
