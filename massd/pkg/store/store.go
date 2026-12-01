// Package store defines shared persistence errors and history query values.
package store

import (
	"errors"

	"github.com/zoumo/mass/massd/pkg/events"
)

var (
	ErrConflict = errors.New("resource conflict")
	ErrNotFound = errors.New("resource not found")
	ErrReadOnly = errors.New("store is read-only")

	// ErrReplicaNotReady means the committed history view cannot be read yet.
	ErrReplicaNotReady = errors.New("event SQL replica not ready")
	// ErrAppendPending means the file append is durable and the original
	// event IDs can be retried to settle its projection and checkpoint.
	ErrAppendPending = errors.New("event append pending")
)

type HistoryQuery struct {
	Types []string `json:"types,omitzero"`
	After string   `json:"after,omitempty"`
	Limit int      `json:"limit,omitempty"`
}
type HistoryPage struct {
	Events        []events.SessionEvent `json:"events"`
	Next          string                `json:"next,omitempty"`
	SyncedEventID *string               `json:"syncedEventId"`
}
