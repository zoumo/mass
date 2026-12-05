package core

import (
	"context"
	"database/sql"
	"net/url"
	"time"
)

const issueTicketChangeMode = "issue-ticket-change"

// Two Core releases used schema number 32. Read the main file
// without creating or replaying sidecars. Both releases committed their base
// schema before enabling WAL, so this discriminator is in the main file.
func checkIssueTicketSchema(ctx context.Context, path string) error {
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&immutable=1"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return storageError()
	}
	defer func() { _ = db.Close() }()
	var current bool
	err = db.QueryRowContext(ctx, `SELECT
 (SELECT count(*) FROM sqlite_schema WHERE type='table' AND name IN ('issues','tickets'))=2
 AND NOT EXISTS (SELECT 1 FROM sqlite_schema WHERE type='table' AND name='topics')
 AND EXISTS (SELECT 1 FROM pragma_table_xinfo('issues') WHERE name='ticket_number')
 AND EXISTS (SELECT 1 FROM pragma_table_xinfo('tickets') WHERE name='issue_id')`).Scan(&current)
	if err != nil {
		return storageError()
	}
	if !current {
		return problem("unsupported", "schema version 32 does not have the Issue/Ticket layout; set dataDir to a new empty directory")
	}
	return nil
}

func migrateExporterResources(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, exporterResourceSchema); err != nil {
		return storageError()
	}
	for _, table := range []string{"issues", "tickets"} {
		if err := backfillUpdatedAt(ctx, tx, table); err != nil {
			return err
		}
	}
	return nil
}

func backfillUpdatedAt(ctx context.Context, tx *sql.Tx, table string) error {
	rows, err := tx.QueryContext(ctx, `SELECT id,created_at,coalesce(body->>'$.updatedAt','') FROM `+table)
	if err != nil {
		return storageError()
	}
	// Finish the read before writing to the same table. Preserve ties and the
	// original business facts. Change pages break ties by business ID.
	type change struct{ id, stamp, original string }
	var updates []change
	for rows.Next() {
		var item change
		var created string
		if err := rows.Scan(&item.id, &created, &item.original); err != nil {
			_ = rows.Close()
			return storageError()
		}
		at, err := time.Parse(time.RFC3339Nano, item.original)
		if err != nil {
			at, err = time.Parse(time.RFC3339Nano, created)
			if err != nil {
				_ = rows.Close()
				return storageError()
			}
		}
		item.stamp = at.UTC().Format(utcTimestamp)
		updates = append(updates, item)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return storageError()
	}
	if err := rows.Close(); err != nil {
		return storageError()
	}
	stamp, err := tx.PrepareContext(ctx, "UPDATE "+table+" SET updated_at=? WHERE id=?")
	if err != nil {
		return storageError()
	}
	defer func() { _ = stamp.Close() }()
	normalize, err := tx.PrepareContext(ctx, "UPDATE "+table+" SET updated_at=?,body=CAST(json_set(body,'$.updatedAt',?) AS BLOB) WHERE id=?")
	if err != nil {
		return storageError()
	}
	defer func() { _ = normalize.Close() }()
	for _, item := range updates {
		if item.stamp == item.original {
			_, err = stamp.ExecContext(ctx, item.stamp, item.id)
		} else {
			_, err = normalize.ExecContext(ctx, item.stamp, item.stamp, item.id)
		}
		if err != nil {
			return storageError()
		}
	}
	return nil
}

// nextUpdatedAt returns a UTC timestamp strictly greater than every stored
// Issue and Ticket change time. SQLite serializes Core writes, so the indexed
// maxima plus a nanosecond step keep the change cursor monotonic even when the
// wall clock repeats or moves backwards.
func nextUpdatedAt(ctx context.Context, tx *sql.Tx, createdAt string) (string, error) {
	var latest string
	for _, table := range []string{"issues", "tickets"} {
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
