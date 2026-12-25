package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"net/url"
	"strings"
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
	"modernc.org/sqlite"
)

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("mass_board_lower", 1,
		func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			value, _ := args[0].(string)
			return cases.Lower(language.Und).String(value), nil
		})
}

func NormalizeBoardSearch(raw string) string {
	trimmed := strings.TrimFunc(raw, func(character rune) bool {
		return character == '\uFEFF' || (character != '\u0085' && unicode.IsSpace(character))
	})
	return cases.Lower(language.Und).String(trimmed)
}

type boardConnector struct {
	driver.Connector
	changes uint64
}

func (connector *boardConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := connector.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	// Replacing the writer invalidates its previous connection-local data_version.
	connector.changes++
	board := &boardConn{sqliteConn: conn.(sqliteConn)}
	board.RegisterPreUpdateHook(func(change sqlite.SQLitePreUpdateData) {
		if change.DatabaseName == "main" && (change.TableName == "issues" || change.TableName == "tickets") {
			connector.changes++
		}
	})
	return board, nil
}

// Preserve database/sql's optional methods when wrapping the SQLite driver.
type sqliteConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
	driver.Pinger
	driver.SessionResetter
	driver.Validator
	RegisterPreUpdateHook(sqlite.PreUpdateHookFn)
}

type boardConn struct {
	sqliteConn
}

func (conn *boardConn) Close() error {
	conn.RegisterPreUpdateHook(nil)
	return conn.sqliteConn.Close()
}

type boardRevisionCache struct {
	stamp    boardWriteStamp
	revision string
}

type boardWriteStamp struct {
	changes         uint64
	externalVersion int64
}

func openBoardReader(path string) (*sql.DB, error) {
	query := url.Values{"mode": {"ro"}, "_pragma": {"busy_timeout(5000)"}}
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: query.Encode()}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// ReadBoard gives read a revision and a matching snapshot on the Board reader.
// The writer is leased only to associate the snapshot with observed writes.
func (s *Store) ReadBoard(ctx context.Context, read func(*sql.Tx, string) error) error {
	db := s.boardDB
	if db == nil {
		// FromDB supplies a single connection in package-local fixtures.
		db = s.db
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stamp, stable, err := s.boardSnapshotStamp(ctx, tx)
	if err != nil {
		return err
	}
	cache := &s.boardRevision
	revision := cache.revision
	if !stable || cache.stamp != stamp || revision == "" {
		revision, err = boardFingerprint(ctx, tx)
		if err != nil {
			return err
		}
		if stable {
			*cache = boardRevisionCache{stamp: stamp, revision: revision}
		}
	}
	if err := read(tx, revision); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) boardSnapshotStamp(ctx context.Context, tx *sql.Tx) (boardWriteStamp, bool, error) {
	var stamp boardWriteStamp
	if s.boardWriter == nil {
		return stamp, false, nil
	}
	writer, err := s.db.Conn(ctx)
	if err != nil {
		return stamp, false, err
	}
	defer writer.Close()
	stamp.changes = s.boardWriter.changes
	err = writer.QueryRowContext(ctx, "PRAGMA main.data_version").Scan(&stamp.externalVersion)
	if err != nil {
		return stamp, false, err
	}

	// The first read pins the reader's WAL snapshot. Any commit from outside
	// Core between the writer probes makes this snapshot unsafe to cache.
	var externalVersion int64
	err = tx.QueryRowContext(ctx, "PRAGMA main.data_version").Scan(&externalVersion)
	if err != nil {
		return stamp, false, err
	}
	err = writer.QueryRowContext(ctx, "PRAGMA main.data_version").Scan(&externalVersion)
	if err != nil {
		return stamp, false, err
	}
	return stamp, stamp.externalVersion == externalVersion, nil
}

func boardFingerprint(ctx context.Context, tx *sql.Tx) (string, error) {
	// The integer primary keys give both scans a stable, sequential order.
	hash := sha256.New()
	for _, query := range []string{
		`SELECT json_array('issue',id,created_at,updated_at,
 CASE WHEN json_valid(body) THEN body->>'$.title' END,
 CASE WHEN json_valid(body) THEN json_extract(body,'$.status') END) FROM issues ORDER BY seq`,
		`SELECT json_array('ticket',id,created_at,updated_at,
 CASE WHEN json_valid(body) THEN body->>'$.title' END,
 CASE WHEN json_valid(body) THEN json_extract(body,'$.status') END,issue_id) FROM tickets ORDER BY seq`,
	} {
		rows, err := tx.QueryContext(ctx, query)
		if err != nil {
			return "", err
		}
		for rows.Next() {
			var row sql.RawBytes
			if err := rows.Scan(&row); err != nil {
				_ = rows.Close()
				return "", err
			}
			_, _ = hash.Write(row)
			_, _ = hash.Write([]byte{'\n'})
		}
		if err := rows.Err(); err != nil {
			return "", err
		}
	}
	return "v1." + hex.EncodeToString(hash.Sum(nil)), nil
}
