package storage

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"net/url"
	"strings"
	"sync/atomic"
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
	generation atomic.Pointer[string]
}

func (connector *boardConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := connector.Connector.Connect(ctx)
	if err == nil {
		generation := rand.Text()
		connector.generation.Store(&generation)
	}
	return conn, err
}

func (s *Store) openBoardReader(path string) error {
	query := url.Values{"mode": {"ro"}, "_pragma": {"busy_timeout(5000)"}}
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: query.Encode()}
	connector, err := sqlite.NewConnector(dsn.String())
	if err != nil {
		return err
	}
	s.boardConnector = &boardConnector{Connector: connector}
	s.boardDB = sql.OpenDB(s.boardConnector)
	s.boardDB.SetMaxOpenConns(1)
	return nil
}

func (s *Store) BoardReadConn(ctx context.Context) (*sql.Conn, string, error) {
	if s.boardDB == nil {
		return nil, "", storageError()
	}
	conn, err := s.boardDB.Conn(ctx)
	if err != nil {
		return nil, "", err
	}
	return conn, *s.boardConnector.generation.Load(), nil
}
