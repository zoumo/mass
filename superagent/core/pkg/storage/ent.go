// Package storage owns Core persistence adapters and generated Ent access.
package storage

import (
	"context"
	"database/sql"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"

	coreent "github.com/zoumo/mass/superagent/core/internal/ent"
)

// NewEntClient opens an Ent client on an existing Core SQL database.
func NewEntClient(db *sql.DB) *coreent.Client {
	return coreent.NewClient(coreent.Driver(entsql.OpenDB(dialect.SQLite, db)))
}

// EntClientForTx binds generated operations to the same connection as raw SQL.
// The caller owns the transaction outcome and connection lifecycle.
func EntClientForTx(tx *sql.Tx) *coreent.Client {
	conn := entsql.NewDriver(dialect.SQLite, entsql.Conn{ExecQuerier: tx})
	return coreent.NewClient(coreent.Driver(entTxDriver{Conn: conn.Conn}))
}

type entTxDriver struct{ entsql.Conn }

func (entTxDriver) Dialect() string                          { return dialect.SQLite }
func (entTxDriver) Close() error                             { return nil }
func (d entTxDriver) Tx(context.Context) (dialect.Tx, error) { return dialect.NopTx(d), nil }
