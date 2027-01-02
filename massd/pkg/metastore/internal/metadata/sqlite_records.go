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
	sessionSQLColumns = "key, uid, namespace, name, runtime_ref, state, archived, payload, session_id"
)

func validateSQLAuthority(ctx context.Context, tx *sql.Tx, markerFormat int) error {
	var format, count int
	if err := tx.QueryRowContext(ctx, "SELECT format, (SELECT count(*) FROM authority) FROM authority").Scan(&format, &count); err != nil {
		return fmt.Errorf("invalid metadata authority: %w", err)
	}
	if count != 1 {
		return errors.New("invalid metadata authority identity record")
	}
	if format != markerFormat {
		return &SQLiteFormatError{fmt.Sprintf("SQLite authority format mismatch: marker is %d, database is %d", markerFormat, format)}
	}
	if err := checkSQLVersionColumns(ctx, tx); err != nil {
		return err
	}
	var nativeIndex bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name = 'session_native_id' AND tbl_name = 'session' AND sql = ?)`,
		sessionNativeIDIndexDDL).Scan(&nativeIndex); err != nil {
		return err
	}
	if !nativeIndex {
		return errors.New("missing SQLite Session native ID unique index")
	}
	_, err := readSQLSnapshot(ctx, tx, authorityFormat)
	return err
}

func readSQLSnapshot(ctx context.Context, tx *sql.Tx, format int) (snapshot, error) {
	// The in-memory snapshot format is independent of the SQLite authority format.
	data := snapshot{Format: fileStoreFormat}
	versioned := format != previousAuthorityFormat
	versionColumn := "''"
	if versioned {
		versionColumn = "resource_version"
	}
	var err error
	data.Runtimes, err = readSQLRecords(ctx, tx, "SELECT "+runtimeSQLColumns+", "+versionColumn+" FROM runtime", versioned, scanRuntimeSQL)
	if err != nil {
		return snapshot{}, err
	}
	columns, scan := sessionSQLColumns, scanSessionSQL
	if format != authorityFormat {
		columns = "key, session_id, namespace, name, runtime_ref, state, archived, payload, NULL"
		scan = func(row rowScanner, versioned bool) (string, resource.Session, error) {
			return scanSessionColumns(row, versioned, false)
		}
	}
	data.Sessions, err = readSQLRecords(ctx, tx, "SELECT "+columns+", "+versionColumn+" FROM session", versioned, scan)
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

func decodeSQLResource(payload []byte, out any) error {
	if session, ok := out.(*resource.Session); ok {
		return fileio.Decode(payload, (*storedSession)(session))
	}
	return fileio.Decode(payload, out)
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
	return scanSessionColumns(row, versioned, true)
}

func scanSessionColumns(row rowScanner, versioned, checkNative bool) (string, resource.Session, error) {
	var key, uid, namespace, name, runtimeRef, state, version string
	var nativeID sql.NullString
	var archived bool
	var payload []byte
	var r resource.Session
	if err := row.Scan(&key, &uid, &namespace, &name, &runtimeRef, &state, &archived, &payload, &nativeID, &version); err != nil {
		return "", r, err
	}
	if err := decodeSQLResource(payload, &r); err != nil {
		return "", r, fmt.Errorf("session %q: %w", key, err)
	}
	if namespace != r.Metadata.Namespace || name != r.Metadata.Name || runtimeRef != r.Spec.RuntimeRef ||
		state != string(r.Status.State) || uid != r.Status.SessionID || archived != r.Spec.Archived ||
		checkNative && (nativeID.String != r.Status.NativeID || nativeID.Valid != (r.Status.NativeID != "")) {
		return "", r, fmt.Errorf("session query columns do not match payload for %q", key)
	}
	if versioned && version != r.Metadata.ResourceVersion {
		return "", r, fmt.Errorf("session resource_version does not match payload for %q", key)
	}
	return key, r, nil
}
