package delivery

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"

	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/superagent/core/pkg/model"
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

type unresolvedInput struct {
	event *Event
	index int
}

// Only a matching committed user input on the verified Session can settle
// a lost response. A failed history read leaves the attempt unresolved.
// With no match, ADR 0002 permits same-Session replay with stable event IDs.
func (s *Service) ReconcileEventInput(ctx context.Context, c *client.Client, b Binding, batch Batch) (bool, error) {
	pending := make(map[string][]unresolvedInput)
	for i := range batch.items {
		item := &batch.items[i]
		if item.deliveryStatus != "dispatching" {
			continue
		}
		var attempts []Attempt
		if err := json.Unmarshal([]byte(item.attempts), &attempts); err != nil {
			return false, storageError()
		}
		for index, prev := range attempts {
			if deliveryStatus(prev.Status, prev.ObservationGap) != "dispatching" {
				continue
			}
			if prev.ID == "" || prev.InputHash == "" || !prev.belongsTo(b) {
				return false, model.Problem("stale_binding", "unconfirmed input belongs to a different Session")
			}
			// Identical retries share one piece of evidence. Attribute it
			// once, to the earliest unresolved attempt for this event.
			matches := pending[prev.InputHash]
			if len(matches) > 0 && matches[len(matches)-1].event == item {
				continue
			}
			pending[prev.InputHash] = append(matches, unresolvedInput{item, index})
		}
	}
	if len(pending) == 0 {
		return false, nil
	}
	q := store.HistoryQuery{Types: []string{string(agent.EventUserMessage)}, Order: store.HistoryOrderDesc, Limit: 100}
	for {
		page, err := readSessionHistoryPage(ctx, c, resource.SessionRef{SessionID: b.SessionID}, q)
		if err != nil {
			return false, err
		}
		for _, e := range page.Events {
			msg, ok := e.Payload().(events.UserMessage)
			if !ok {
				continue
			}
			hash := inputHash(msg.Content)
			if matches := pending[hash]; len(matches) > 0 {
				return true, s.confirmHistoryInput(ctx, b, matches)
			}
		}
		if page.Next == "" {
			return false, nil
		}
		q.After = page.Next
	}
}

func (s *Service) confirmHistoryInput(ctx context.Context, b Binding, matches []unresolvedInput) error {
	tx, err := s.beginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := checkBinding(ctx, tx, b); err != nil {
		return err
	}
	var delivered string
	for _, match := range matches {
		item := match.event
		path := "$[" + strconv.Itoa(match.index) + "].confirmedBy"
		// Fence receipts and retries that changed the ledger during History.
		result, err := tx.ExecContext(ctx, `UPDATE internal_events SET delivery_status='sent',sent_at=?,attempts=json_set(attempts,?,'history')
 WHERE event_id=? AND delivery_status='dispatching' AND attempts=?`, model.Now(), path, item.ID, item.attempts)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if changed == 1 {
			delivered = item.ID
		}
	}
	if delivered != "" && b.Role == "issue" {
		if err := scheduleFollowupArchive(ctx, tx, b.ID, delivered); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func readSessionHistoryPage(ctx context.Context, historyClient *client.Client, ref resource.SessionRef, query store.HistoryQuery) (store.HistoryPage, error) {
	for {
		var page store.HistoryPage
		err := historyClient.History(ctx, ref, query, &page)
		if err == nil || query.Order == "" || query.Limit <= 1 {
			return page, err
		}
		failure, ok := errors.AsType[*runtime.OperationError](err)
		if !ok || failure.Code != "resource_exhausted" || failure.Reason != "history_page_capacity" {
			return page, err
		}
		query.Limit /= 2
	}
}
