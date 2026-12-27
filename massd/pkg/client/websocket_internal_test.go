package client

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
)

func TestWebSocketEndpoint(t *testing.T) {
	for _, test := range []struct {
		input string
		want  string
		ok    bool
	}{
		{input: "ws://127.0.0.1:24368", want: "ws://127.0.0.1:24368/jsonrpc", ok: true},
		{input: "wss://example.test/", want: "wss://example.test/jsonrpc", ok: true},
		{input: "ws://example.test/jsonrpc", want: "ws://example.test/jsonrpc", ok: true},
		{input: "ws://example.test/jsonrpc/", want: "ws://example.test/jsonrpc", ok: true},
		{input: "wss://example.test/massd", want: "wss://example.test/massd/jsonrpc", ok: true},
		{input: "wss://example.test/apps/massd/", want: "wss://example.test/apps/massd/jsonrpc", ok: true},
		{input: "wss://example.test/apps/massd/jsonrpc", want: "wss://example.test/apps/massd/jsonrpc", ok: true},
		{input: "wss://example.test/apps/massd/jsonrpc/", want: "wss://example.test/apps/massd/jsonrpc", ok: true},
		{input: "ws://[::1]:24368/massd", want: "ws://[::1]:24368/massd/jsonrpc", ok: true},
		{input: "http://127.0.0.1:24368", ok: false},
		{input: "https://example.test/", ok: false},
		{input: "ws:///massd", ok: false},
		{input: "ws://:24368/jsonrpc", ok: false},
		{input: "ws://user:password@example.test/massd", ok: false},
		{input: "ws://example.test/jsonrpc?token=x", ok: false},
		{input: "ws://example.test/jsonrpc?", ok: false},
		{input: "ws://example.test/jsonrpc#fragment", ok: false},
		{input: "ws://example.test/jsonrpc#", ok: false},
		{input: "ws://example.test//massd", ok: false},
		{input: "ws://example.test/massd//", ok: false},
		{input: "ws://example.test/apps/../massd", ok: false},
		{input: "ws://example.test/apps/./massd", ok: false},
		{input: "ws://example.test/apps%2fmassd", ok: false},
		{input: "ws://example.test/apps%5Cmassd", ok: false},
	} {
		t.Run(test.input, func(t *testing.T) {
			endpoint, err := WebSocketEndpoint(test.input)
			if !test.ok {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, test.want, endpoint)
		})
	}
}

func TestDecodeResultReplacesReusedValueAndPreservesOnError(t *testing.T) {
	session := resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "running", Annotations: map[string]string{"old": "1"}},
		Spec:     resource.SessionSpec{RuntimeRef: "agent"},
		Status:   resource.SessionStatus{SessionID: "running", State: events.Unknown, LastWorkState: events.Running, Reason: "stale"},
	}
	require.NoError(t, decodeResult(
		json.RawMessage(`{"metadata":{"namespace":"demo","name":"clean"},"spec":{"runtimeRef":"agent","cwd":"/work"},"status":{"sessionId":"clean","state":"offline"}}`),
		&session,
	))
	require.Equal(t, "clean", session.Metadata.Name)
	require.Nil(t, session.Metadata.Annotations)
	require.Equal(t, "clean", session.Status.SessionID)
	require.Empty(t, session.Status.LastWorkState)
	require.Empty(t, session.Status.Reason)

	page := resource.SessionPage{
		Items: []resource.Session{{Status: resource.SessionStatus{SessionID: "first", LastWorkState: events.Running, Reason: "stale"}}},
		Next:  "cursor-1",
	}
	require.NoError(t, decodeResult(
		json.RawMessage(`{"items":[{"status":{"sessionId":"second","state":"offline"}}]}`),
		&page,
	))
	require.Len(t, page.Items, 1)
	require.Equal(t, "second", page.Items[0].Status.SessionID)
	require.Empty(t, page.Items[0].Status.LastWorkState)
	require.Empty(t, page.Items[0].Status.Reason)
	require.Empty(t, page.Next)

	dynamic := map[string]any{"old": "value"}
	require.NoError(t, decodeResult(json.RawMessage(`{"large":9007199254740993}`), &dynamic))
	require.Equal(t, map[string]any{"large": json.Number("9007199254740993")}, dynamic)

	raw := json.RawMessage(`{"stale":true}`)
	require.NoError(t, decodeResult(json.RawMessage(`{"status":"available"}`), &raw))
	require.JSONEq(t, `{"status":"available"}`, string(raw))

	original := resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "keep"},
		Status:   resource.SessionStatus{SessionID: "keep", State: events.Unknown, LastWorkState: events.Running},
	}
	target := original
	require.Error(t, decodeResult(json.RawMessage(`{invalid`), &target))
	require.Equal(t, original, target)

	var typeErr *json.UnmarshalTypeError
	err := decodeResult(json.RawMessage(`{"metadata":{"name":"partial"},"status":{"state":123}}`), &target)
	require.ErrorAs(t, err, &typeErr)
	require.Equal(t, original, target)

	var invalidErr *json.InvalidUnmarshalError
	require.ErrorAs(t, decodeResult(json.RawMessage(`{}`), resource.Session{}), &invalidErr)
	var typedNil *resource.Session
	require.ErrorAs(t, decodeResult(json.RawMessage(`{}`), typedNil), &invalidErr)
}
