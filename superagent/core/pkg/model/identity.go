package model

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// CreationKey scopes an idempotent operation to its creator.
func CreationKey(prefix, scope, operation string) string {
	sum := sha256.Sum256([]byte(scope + "\x00" + operation))
	return prefix + "_" + hex.EncodeToString(sum[:16])
}

// CreationDigest returns the stable digest used for idempotency comparisons.
func CreationDigest(request any) string {
	raw, err := json.Marshal(request)
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16])
}

func CreationID(key string, request any) string {
	return key + "_" + CreationDigest(request)
}
