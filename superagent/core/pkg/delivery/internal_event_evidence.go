package delivery

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/zoumo/mass/massd/pkg/events"
)

// The attempt belongs to the actual Session, independent of the logical
// participant. Store a digest, not another copy of the Session input.

func (a Attempt) belongsTo(b Binding) bool {
	return a.BindingID == b.ID && a.SessionID == b.SessionID && a.SessionUID == b.SessionUID
}

func inputHash(content []events.ContentBlock) string {
	raw, err := json.Marshal(content)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func deliveryStatus(outcome, gap string) string {
	switch {
	case outcome == "delivered":
		return "sent"
	case outcome == "pending" || outcome == "blocked" && gap == "":
		return "pending"
	default:
		// Includes calls interrupted before any receipt was persisted.
		return "dispatching"
	}
}
