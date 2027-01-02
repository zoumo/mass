package client

import (
	"context"
	"encoding/json"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/store"
)

func (c *Client) HistoryV7(ctx context.Context, ref resource.SessionRef, query store.HistoryQuery) (store.HistoryPage, error) {
	var page struct {
		store.HistoryPage
		Events []json.RawMessage `json:"events"`
	}
	if err := c.History(ctx, ref, query, &page); err != nil {
		return store.HistoryPage{}, err
	}
	page.HistoryPage.Events = make([]events.SessionEvent, 0, len(page.Events))
	for _, raw := range page.Events {
		event, err := decodeSessionEventV7(raw)
		if err != nil {
			return store.HistoryPage{}, err
		}
		page.HistoryPage.Events = append(page.HistoryPage.Events, event)
	}
	return page.HistoryPage, nil
}

func (c *Client) History(ctx context.Context, ref resource.SessionRef, query store.HistoryQuery, out any) error {
	if query.Limit < 0 || query.Types != nil && len(query.Types) == 0 ||
		query.Order != "" && query.Order != store.HistoryOrderAsc && query.Order != store.HistoryOrderDesc {
		return invalid()
	}
	target, err := encodeSessionRefV7(ref)
	if err != nil {
		return err
	}
	params := struct {
		SessionRef sessionRefV7 `json:"sessionRef"`
		Query      struct {
			Types []string `json:"types,omitempty"`
			Order string   `json:"order,omitempty"`
		} `json:"query,omitzero"`
		Page resource.PageRequest `json:"page,omitzero"`
	}{SessionRef: target, Page: resource.PageRequest{After: query.After, Limit: query.Limit}}
	params.Query.Types, params.Query.Order = query.Types, query.Order
	return c.call(ctx, "session/history", params, out)
}

func decodeSessionEventV7(raw json.RawMessage) (events.SessionEvent, error) {
	var event rpcwire.ObservedEvent
	err := json.Unmarshal(raw, &event)
	return event.SessionEvent, err
}
