package client

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/store"
)

func (c *Client) HistoryV7(ctx context.Context, ref resource.SessionRef, query store.HistoryQuery) (store.HistoryPage, error) {
	target, err := encodeSessionRefV7(ref)
	if err != nil {
		return store.HistoryPage{}, err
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
	var page struct {
		store.HistoryPage
		Events []json.RawMessage `json:"events"`
	}
	if err := c.call(ctx, "session/history", params, &page); err != nil {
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

func (c *Client) SubscribeChatV7(ctx context.Context, ref resource.SessionRef) (*Subscription, error) {
	return c.subscribeVersion(ctx, ref, subscriptionChat, true)
}

func (c *Client) SubscribeBusinessV7(ctx context.Context, ref resource.SessionRef) (*Subscription, error) {
	return c.subscribeVersion(ctx, ref, subscriptionBusiness, true)
}

func decodeSessionEventV7(raw json.RawMessage) (events.SessionEvent, error) {
	var event events.SessionEvent
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return event, err
	}
	var identity struct {
		Namespace   string `json:"namespace"`
		SessionName string `json:"sessionName"`
	}
	if json.Unmarshal(raw, &identity) != nil || !validSegment(identity.Namespace) || !validSegment(identity.SessionName) || fields["sessionId"] != nil {
		return event, errors.New("invalid v7 Session event identity")
	}
	encodedID, err := json.Marshal(identity.Namespace + "/" + identity.SessionName)
	if err != nil {
		return event, err
	}
	fields["sessionId"] = encodedID
	if target := fields["agent"]; target != nil {
		var origin rpcwire.SessionAgentV7
		if err := rpcwire.DecodeFixed(target, &origin); err != nil {
			return event, err
		}
		fields["agent"], err = json.Marshal(events.AgentOrigin{RuntimeName: origin.RuntimeRef.Name, SessionID: origin.SessionID})
		if err != nil {
			return event, err
		}
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		return event, err
	}
	err = json.Unmarshal(encoded, &event)
	return event, err
}
