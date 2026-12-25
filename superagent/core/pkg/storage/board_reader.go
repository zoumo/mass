package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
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
	snapshot boardRevisionCache
}

func (connector *boardConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := connector.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	// Store limits the pool to one physical connection. Reset the cache when
	// that connection is replaced since data_version is connection-local.
	connector.snapshot = boardRevisionCache{}
	board := &boardConn{sqliteConn: conn.(sqliteConn)}
	board.RegisterPreUpdateHook(func(change sqlite.SQLitePreUpdateData) {
		if change.DatabaseName == "main" && (change.TableName == "issues" || change.TableName == "tickets") {
			connector.snapshot.revision = ""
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
	dataVersion int64
	revision    string
}

// ReadBoard gives read a revision and access to the same SQLite snapshot. The
// sole Core connection detects local Issue and Ticket writes with the hook and
// commits from other connections with data_version. A rolled-back local write
// may invalidate the cache, but cannot change the revision of committed data.
func (s *Store) ReadBoard(ctx context.Context, read func(*sql.Tx, string) error) error {
	// The caller's context can cancel statements and connection acquisition.
	// Keep the transaction lease until this function unwinds, so database/sql
	// cannot hand the connection (and its cache) to a writer during cancellation.
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// The PRAGMA starts the SQLite read snapshot. All following reads use
	// that snapshot even if an external writer commits during this request.
	var dataVersion int64
	if err := tx.QueryRowContext(ctx, "PRAGMA main.data_version").Scan(&dataVersion); err != nil {
		return err
	}
	cache := s.boardRevision
	var revision string
	if cache == nil || cache.revision == "" || cache.dataVersion != dataVersion {
		revision, err = boardFingerprint(ctx, tx)
		if err != nil {
			return err
		}
		if cache != nil {
			cache.dataVersion, cache.revision = dataVersion, revision
		}
	} else {
		revision = cache.revision
	}
	if err := read(tx, revision); err != nil {
		return err
	}
	return tx.Commit()
}

func boardFingerprint(ctx context.Context, tx *sql.Tx) (string, error) {
	// The integer primary keys give both scans a stable, sequential order.
	hash := sha256.New()
	for _, query := range []string{
		`SELECT json_array('issue',id,created_at,updated_at,body->>'$.title',body->>'$.status') FROM issues ORDER BY seq`,
		`SELECT json_array('ticket',id,created_at,updated_at,body->>'$.title',body->>'$.status',issue_id) FROM tickets ORDER BY seq`,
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
