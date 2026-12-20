package server

import (
	"context"
	"database/sql"
	"errors"

	"github.com/zoumo/mass/superagent/core/pkg/model"
)

func existingCreation(ctx context.Context, tx *sql.Tx, table, idColumn, key, id string) (bool, error) {
	var found string
	err := tx.QueryRowContext(ctx, "SELECT "+idColumn+" FROM "+table+" WHERE "+idColumn+" GLOB ?", key+"_*").Scan(&found)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, storageError()
	case found != id:
		return false, model.Problem("conflict", "operationId has different creation parameters")
	default:
		return true, nil
	}
}
