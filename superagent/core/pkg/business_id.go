package core

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/zoumo/mass/superagent/core/pkg/model"
)

// Scope the operation ID to its creator. The request digest detects changed
// replay parameters even when the resource ID is a separate number.
func creationKey(prefix, scope, operation string) string {
	sum := sha256.Sum256([]byte(scope + "\x00" + operation))
	return prefix + "_" + hex.EncodeToString(sum[:16])
}

func creationID(key string, request any) string {
	return key + "_" + creationDigest(request)
}

func creationDigest(request any) string {
	raw, err := json.Marshal(request)
	if err != nil {
		panic(err) // Only decoded, concrete command structs are passed here.
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16])
}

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
