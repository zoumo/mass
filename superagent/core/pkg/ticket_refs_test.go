package core

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	coreserver "github.com/zoumo/mass/superagent/core/pkg/server"
)

func TestTicketReferenceSelection(t *testing.T) {
	const legacy = `{"operationId":"op","ticketId":"t","expectedRevision":1,"refs":[{"kind":"trigger_message","id":"m"}]}`
	decode := func(raw string) TicketRequest {
		t.Helper()
		var req TicketRequest
		require.NoError(t, decodeTicketInput([]byte(raw), "send_to_ticket", &req))
		return req
	}
	original := decode(legacy)
	plain := decode(`{"operationId":"op","ticketId":"t","expectedRevision":1,"refs":[{"kind":"trigger_message","id":"m","inline":false}]}`)
	require.Equal(t, model.CreationDigest(json.RawMessage(legacy)), model.CreationDigest(plain))
	require.Equal(t, model.CreationDigest(original), model.CreationDigest(plain))
	selected := decode(`{"operationId":"op","ticketId":"t","expectedRevision":1,"refs":[{"kind":"trigger_message","id":"m","inline":true}]}`)
	require.NotEqual(t, model.CreationDigest(original), model.CreationDigest(selected))
	for _, value := range []string{"true", "false", "null", "42", `"true"`, "{}", "[]"} {
		input := []byte(`{"refs":[{"kind":"trigger_message","id":"m","inline":` + value + `}]}`)
		for _, tool := range []string{"block_ticket", "complete_ticket", "cancel_ticket"} {
			require.Equal(t, "invalid_argument", errorCode(decodeTicketInput(input, tool, &TicketRequest{})), tool, value)
		}
		err := issuepkg.ValidateMutation("complete_issue", input)
		require.Equal(t, "invalid_argument", errorCode(err))
		internal := []byte(`{"refs":[{"kind":"internal_event","id":"e","inline":` + value + `}]}`)
		for _, tool := range []string{"create_ticket", "reopen_ticket", "send_to_ticket", "supplement_ticket", "reply_issue"} {
			require.Equal(t, "invalid_argument", errorCode(decodeTicketInput(internal, tool, &TicketRequest{})), tool, value)
			err := decodeTicketInput(input, tool, &TicketRequest{})
			if value == "true" || value == "false" {
				require.NoError(t, err)
			} else {
				require.Equal(t, "invalid_argument", errorCode(err), tool, value)
			}
		}
	}
}

func TestTicketReferenceProjection(t *testing.T) {
	ctx := t.Context()
	s, err := OpenStore(ctx, testStoreConfig(t), coreserver.TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	const stored = `[{"kind":"trigger_message","id":"m"},{"kind":"trigger_message","id":"m","inline":true}]`
	const want = `[{"kind":"trigger_message","id":"m"},{"kind":"trigger_message","id":"m"}]`
	_, err = s.database().ExecContext(ctx, `INSERT INTO internal_events(event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status,refs)
 VALUES('e','ticket_session_started','issue','i','ticket','t','2026-12-17',1,'pending',?)`, stored)
	require.NoError(t, err)
	var seq int
	var raw []byte
	require.NoError(t, s.database().QueryRowContext(ctx, "SELECT "+agentEventColumns+" FROM internal_events WHERE event_id='e'").Scan(&seq, &raw))
	check := func(raw []byte) {
		t.Helper()
		var event struct {
			Refs json.RawMessage `json:"refs"`
		}
		require.NoError(t, json.Unmarshal(raw, &event))
		require.JSONEq(t, want, string(event.Refs))
	}
	check(raw)
	require.NoError(t, s.database().QueryRowContext(ctx, "SELECT "+internalEventProjection+" FROM internal_events WHERE event_id='e'").Scan(&raw))
	check(raw)
	var event internalEvent
	require.NoError(t, json.Unmarshal([]byte(stored), &event.Refs))
	prompt, err := event.MarshalAgentPromptJSON()
	require.NoError(t, err)
	check(prompt)
	require.True(t, event.Refs[1].Inline)
}

func TestTicketReferenceDeliveryAfterRestart(t *testing.T) {
	ctx := t.Context()
	cfg := testStoreConfig(t)
	store, err := OpenStore(ctx, cfg, coreserver.TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	_, err = store.database().ExecContext(ctx, `INSERT INTO threads(id,source,native_id,created_at,last_message_at) VALUES('thread','source','n','now','now')`)
	require.NoError(t, err)
	for _, text := range []string{"small", strings.Repeat("x", inlineMessageBytes)} {
		_, err = store.database().ExecContext(ctx, `INSERT INTO trigger_messages(source,account_id,native_id,thread_id,accepted_at,canonical,body)
 VALUES('source','a',?,'thread','now','{}',json_object('content',json_array(json_object('type','text','text',?))))`, text, text)
		require.NoError(t, err)
	}
	const plain = `{"kind":"trigger_message","id":"mass-m1"}`
	const selected = `{"kind":"trigger_message","id":"mass-m1","inline":true}`
	const large = `{"kind":"trigger_message","id":"mass-m2","inline":true}`
	for id, refs := range map[string]string{"old": "[" + plain + "]", "new": "[" + plain + "," + selected + "," + selected + "," + large + "]"} {
		_, err = store.database().ExecContext(ctx, `INSERT INTO internal_events(event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status,refs)
 VALUES(?,'ticket_session_update','issue','i','ticket','t','2026-12-17',1,'pending',?)`, id, refs)
		require.NoError(t, err)
	}
	require.NoError(t, store.Close())
	reopened, err := OpenStore(ctx, cfg, coreserver.TelemetryOptions{})
	require.NoError(t, err)
	store = reopened
	tx, err := store.database().BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	batch := newMarkdownInputBatch(SessionBinding{Role: "ticket"})
	for _, id := range []string{"old", "new"} {
		var item internalEvent
		var at string
		require.NoError(t, scanInternalEvent(tx.QueryRowContext(ctx, "SELECT "+internalEventColumns+" FROM internal_events WHERE event_id=?", id), &item, &at))
		view := item
		require.NoError(t, view.loadInlineRefs(ctx, tx, batch))
		added, _, err := batch.appendEvent(view, item)
		require.NoError(t, err)
		require.True(t, added)
	}
	input, err := batch.input()
	require.NoError(t, err)
	require.Len(t, input.Content, 1)
	_, sections, ok := strings.Cut(input.Content[0].Text.Text, markdownHeaderEnd)
	require.True(t, ok)
	require.Equal(t, `
## 消息 2

### 引用 2

> 来源 · source
>
> small
`, sections)
}
