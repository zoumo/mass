package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/zoumo/mass/superagent/core/pkg/model"
)

func putJSON(ctx context.Context, tx *sql.Tx, query string, value any, args ...any) error {
	body, err := json.Marshal(value)
	if err != nil {
		return storageError()
	}
	args = append(args, body)
	if _, err := tx.ExecContext(ctx, query, args...); err != nil {
		return storageError()
	}
	return nil
}

func readJSON(ctx context.Context, tx *sql.Tx, query string, dest any, args ...any) error {
	var body []byte
	if err := tx.QueryRowContext(ctx, query, args...).Scan(&body); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Problem("not_found", "resource not found")
		}
		return storageError()
	}
	if json.Unmarshal(body, dest) != nil {
		return storageError()
	}
	return nil
}
