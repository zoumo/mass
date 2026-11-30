package metadata

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/zoumo/mass/massd/pkg/internal/fileio"
	"github.com/zoumo/mass/massd/pkg/resource"
)

const (
	runtimeSQLColumns = "name, type, state, payload"
	sessionSQLColumns = "key, session_id, namespace, name, runtime_ref, state, archived, payload"
)

func readSQLAuthority(ctx context.Context, tx *sql.Tx) (format int, cursorKey string, err error) {
	var count int
	err = tx.QueryRowContext(ctx, "SELECT format, cursor_key, (SELECT count(*) FROM authority) FROM authority").
		Scan(&format, &cursorKey, &count)
	if err != nil {
		return 0, "", fmt.Errorf("invalid metadata authority: %w", err)
	}
	if count != 1 || cursorKey == "" {
		return 0, "", errors.New("invalid metadata authority identity record")
	}
	return format, cursorKey, nil
}

func validateSQLAuthority(ctx context.Context, tx *sql.Tx, markerFormat int) (string, error) {
	format, cursorKey, err := readSQLAuthority(ctx, tx)
	if err != nil {
		return "", err
	}
	switch {
	case format != previousAuthorityFormat && format != authorityFormat:
		return "", &SQLiteFormatError{fmt.Sprintf("unsupported metadata authority format %d; use a new data directory", format)}
	case markerFormat == previousAuthorityFormat:
		return "", &SQLiteFormatError{"SQLite authority upgrade required; stop the writer and run massd migrate-metastore --data ABSOLUTE_DIR"}
	case format != markerFormat:
		return "", &SQLiteFormatError{fmt.Sprintf("SQLite authority format mismatch: marker is %d, database is %d", markerFormat, format)}
	}
	if err := checkSQLVersionColumns(ctx, tx); err != nil {
		return "", err
	}
	_, err = readSQLSnapshot(ctx, tx, cursorKey, true)
	return cursorKey, err
}

func readSQLSnapshot(ctx context.Context, tx *sql.Tx, cursorKey string, versioned bool) (snapshot, error) {
	// The in-memory snapshot format is independent of the SQLite authority format.
	data := snapshot{Format: 2, CursorKey: cursorKey}
	versionColumn := "''"
	if versioned {
		versionColumn = "resource_version"
	}
	var err error
	data.Runtimes, err = readSQLRecords(ctx, tx, "SELECT "+runtimeSQLColumns+", "+versionColumn+" FROM runtime", versioned, scanRuntimeSQL)
	if err != nil {
		return snapshot{}, err
	}
	data.Sessions, err = readSQLRecords(ctx, tx, "SELECT "+sessionSQLColumns+", "+versionColumn+" FROM session", versioned, scanSessionSQL)
	if err != nil {
		return snapshot{}, err
	}
	return data, data.validate()
}

type rowScanner interface {
	Scan(...any) error
}

// Encode the persisted payload and decode the detached snapshot derived from it.
func encodeSQLRecord[T any](r T) (T, []byte, error) {
	var saved T
	payload, err := json.Marshal(r)
	if err == nil {
		err = fileio.Decode(payload, &saved)
	}
	return saved, payload, err
}

func readSQLRecords[T any](ctx context.Context, tx *sql.Tx, query string, versioned bool, scan func(rowScanner, bool) (string, T, error)) (map[string]T, error) {
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	records := make(map[string]T)
	for rows.Next() {
		key, item, err := scan(rows, versioned)
		if err != nil {
			return nil, err
		}
		records[key] = item
	}
	return records, rows.Err()
}

func scanRuntimeSQL(row rowScanner, versioned bool) (string, resource.Runtime, error) {
	var name, driverType, state, version string
	var payload []byte
	var r resource.Runtime
	if err := row.Scan(&name, &driverType, &state, &payload, &version); err != nil {
		return "", r, err
	}
	if err := fileio.Decode(payload, &r); err != nil {
		return "", r, fmt.Errorf("runtime %q: %w", name, err)
	}
	if driverType != r.Spec.Type || state != r.Status.State {
		return "", r, fmt.Errorf("runtime query columns do not match payload for %q", name)
	}
	if versioned && version != r.Metadata.ResourceVersion {
		return "", r, fmt.Errorf("runtime resource_version does not match payload for %q", name)
	}
	return name, r, nil
}

func scanSessionSQL(row rowScanner, versioned bool) (string, resource.Session, error) {
	var key, sessionID, namespace, name, runtimeRef, state, version string
	var archived bool
	var payload []byte
	var r resource.Session
	if err := row.Scan(&key, &sessionID, &namespace, &name, &runtimeRef, &state, &archived, &payload, &version); err != nil {
		return "", r, err
	}
	if err := fileio.Decode(payload, &r); err != nil {
		return "", r, fmt.Errorf("session %q: %w", key, err)
	}
	if namespace != r.Metadata.Namespace || name != r.Metadata.Name || runtimeRef != r.Spec.RuntimeRef ||
		state != string(r.Status.State) || sessionID != r.Status.SessionID || archived != r.Archived {
		return "", r, fmt.Errorf("session query columns do not match payload for %q", key)
	}
	if versioned && version != r.Metadata.ResourceVersion {
		return "", r, fmt.Errorf("session resource_version does not match payload for %q", key)
	}
	return key, r, nil
}
