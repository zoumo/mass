package transport

import (
	"context"
	"encoding/json"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/store"
)

type observeV7Params struct {
	Query json.RawMessage `json:"query"`
	Page  json.RawMessage `json:"page"`
}

func decodeObserveV7(params observeV7Params, query any) (resource.PageRequest, error) {
	var page resource.PageRequest
	if len(params.Query) != 0 && decodeFixedObject(&params.Query, query) != nil {
		return page, errInvalidRPCParams
	}
	if len(params.Page) == 0 {
		return page, nil
	}
	var fields pageRPC
	if decodeFixedObject(&params.Page, &fields) != nil {
		return page, errInvalidRPCParams
	}
	after, afterErr := decodeOptionalString(fields.After, false)
	limit, limitErr := decodeOptionalValue[int](fields.Limit)
	if afterErr != nil || limitErr != nil || limit != nil && *limit < 1 {
		return page, errInvalidRPCParams
	}
	page.After = after
	if limit != nil {
		page.Limit = *limit
	}
	return page, nil
}

func (c *rpcConnection) prepareSessionV7List(raw *json.RawMessage) (rpcCall, bool, error) {
	var params observeV7Params
	if raw != nil && decodeFixedObject(raw, &params) != nil {
		return nil, true, errInvalidRPCParams
	}
	var filter struct {
		Namespace  json.RawMessage `json:"namespace"`
		RuntimeRef json.RawMessage `json:"runtimeRef"`
		State      json.RawMessage `json:"state"`
		Archive    json.RawMessage `json:"archive"`
	}
	page, err := decodeObserveV7(params, &filter)
	namespace, namespaceErr := decodeOptionalString(filter.Namespace, false)
	state, stateErr := decodeOptionalString(filter.State, false)
	archive, archiveErr := decodeOptionalString(filter.Archive, false)
	if err != nil || namespaceErr != nil || stateErr != nil || archiveErr != nil ||
		resource.ValidateSessionState(events.SessionState(state)) != nil ||
		resource.ValidateSessionArchiveFilter(resource.SessionArchiveFilter(archive)) != nil {
		return nil, true, errInvalidRPCParams
	}
	var ref rpcwire.RuntimeRef
	if len(filter.RuntimeRef) != 0 && (decodeFixedObject(&filter.RuntimeRef, &ref) != nil || ref.Name == "") {
		return nil, true, errInvalidRPCParams
	}
	query := resource.SessionQuery{
		Namespace: namespace, RuntimeRef: ref.Name, State: events.SessionState(state),
		Archive: resource.SessionArchiveFilter(archive), After: page.After, Limit: page.Limit,
	}
	return func(context.Context) (any, error) {
		page, err := c.api.ListSessions(query)
		if err != nil {
			return nil, err
		}
		items := make([]rpcwire.SessionV7, len(page.Items))
		for index, item := range page.Items {
			items[index] = rpcwire.NewSessionV7(item)
		}
		return struct {
			Items []rpcwire.SessionV7 `json:"items"`
			Next  string              `json:"next,omitempty"`
		}{items, page.Next}, nil
	}, true, nil
}

func (c *rpcConnection) prepareSessionV7History(raw *json.RawMessage) (rpcCall, bool, error) {
	var params struct {
		sessionRefV7Params
		observeV7Params
	}
	if decodeFixedObject(raw, &params) != nil {
		return nil, true, errInvalidRPCParams
	}
	ref, err := decodeSessionV7Ref(params.SessionRef)
	if err != nil {
		return nil, true, err
	}
	var filter struct {
		Types json.RawMessage `json:"types"`
		Order json.RawMessage `json:"order"`
	}
	page, err := decodeObserveV7(params.observeV7Params, &filter)
	types, typesErr := decodeOptionalValue[[]string](filter.Types)
	order, orderErr := decodeOptionalString(filter.Order, false)
	if err != nil || typesErr != nil || orderErr != nil ||
		order != "" && order != store.HistoryOrderAsc && order != store.HistoryOrderDesc {
		return nil, true, errInvalidRPCParams
	}
	query := store.HistoryQuery{Order: order, After: page.After, Limit: page.Limit, HideSessionID: true}
	if types != nil {
		if len(*types) == 0 {
			return nil, true, errInvalidRPCParams
		}
		for _, kind := range *types {
			if !events.PublicType(kind) {
				return nil, true, errInvalidRPCParams
			}
		}
		query.Types = *types
	}
	return func(context.Context) (any, error) {
		page, err := c.api.ListHistoryEvents(ref, query)
		if err != nil {
			return nil, err
		}
		items := make([]eventV7, len(page.Events))
		for index, event := range page.Events {
			items[index] = eventV7{event}
		}
		return struct {
			Events        []eventV7 `json:"events"`
			Next          string    `json:"next,omitempty"`
			SyncedEventID *string   `json:"syncedEventId"`
			ResumeAfter   string    `json:"resumeAfter,omitempty"`
		}{items, page.Next, page.SyncedEventID, page.ResumeAfter}, nil
	}, true, nil
}

type eventV7 struct{ events.SessionEvent }

func (event eventV7) MarshalJSON() ([]byte, error) {
	if err := rpcwire.ValidateLossless(event.Payload()); err != nil {
		return nil, err
	}
	encoded, err := event.SessionEvent.MarshalJSON()
	if err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		return nil, err
	}
	delete(fields, "sessionId")
	if event.Agent != nil {
		fields["agent"], err = json.Marshal(rpcwire.SessionAgentV7{
			RuntimeRef: rpcwire.RuntimeRef{Name: event.Agent.RuntimeName},
			SessionID:  event.Agent.SessionID,
		})
		if err != nil {
			return nil, err
		}
	}
	return json.Marshal(fields)
}
