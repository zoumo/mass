// Package backend composes the configured metadata authority.
package backend

import (
	"context"
	"errors"

	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/metastore/internal/metadata"
)

type Store interface {
	metastore.MetaStore
	Close() error
}

// SQLiteFormatError is a format diagnostic that is safe to report at startup.
type SQLiteFormatError = metadata.SQLiteFormatError

// MigrateSQLite upgrades an existing, offline SQLite metadata authority.
func MigrateSQLite(ctx context.Context, dir string) error {
	return metadata.MigrateSQLite(ctx, dir)
}

func Open(dir string, config metastore.Config, readOnly bool) (Store, error) {
	switch config.Backend {
	case "", "sqlite":
		return metadata.OpenSQLite(dir, readOnly)
	case "file":
		return metadata.OpenFile(dir, readOnly)
	default:
		return nil, errors.New("unknown MetaStore backend: select sqlite or file")
	}
}
