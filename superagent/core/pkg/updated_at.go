package core

import (
	"context"
	"database/sql"
	"time"

	"github.com/zoumo/mass/superagent/core/pkg/model"
)

const issueTicketChangeMode = "issue-ticket-change"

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
		return "", model.Problem("invalid_argument", "change time must be RFC 3339")
	}
	return at.UTC().Format(utcTimestamp), nil
}
