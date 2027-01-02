package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

func TestReplacementPromptBudget(t *testing.T) {
	text := (&replacementPrompt{
		Role: "ticket", ObjectID: "mass-i1-t1", Revision: 7,
		Title: strings.Repeat("长标题\n", 500), Status: "active", Unverified: []string{"evt-check"},
		Pending: []string{"evt-first", "evt-second"},
	}).render(true)
	require.True(t, fitsReplacementPrompt(text))
	require.True(t, utf8.ValidString(text))
	require.Contains(t, text, "你正在接替前一个 Session 继续处理 Ticket mass-i1-t1。")
	require.Contains(t, text, "revision 7")
	require.Less(t, strings.Index(text, "evt-first"), strings.Index(text, "evt-second"))
	require.NotContains(t, text, "长标题\n")
	batch := newMarkdownInputBatch(sessionpkg.SessionBinding{Role: "ticket"})
	accepted := 0
	for index := range batchLimit {
		event := internalEvent{
			ID: fmt.Sprintf("event-%d", index), Kind: ticketSessionUpdateKind,
			Content: &model.StructuredContent{
				Type: "markdown",
				Data: json.RawMessage(`{"text":"` + strings.Repeat("大", 1500) + `"}`),
			},
		}
		added, err := batch.appendEvent(event, event)
		require.NoError(t, err)
		if !added {
			break
		}
		accepted++
	}
	require.Positive(t, accepted)
	require.Less(t, accepted, batchLimit)
	input, err := batch.input()
	require.NoError(t, err)
	require.Len(t, input.Content, 1)
	require.NotNil(t, input.Content[0].Text)
	require.NotContains(t, input.Content[0].Text.Text, text)
	require.Len(t, input.Content[0].Text.Text, batch.size)
	require.LessOrEqual(t, batch.size, batchBytes)
}

func TestReplacementSummaryLegacyUpgrade(t *testing.T) {
	server, peer, legacy := operatorBindingFixture(t, true)
	ctx := t.Context()
	legacy.PreviousSessionBindingID = "older-binding"
	marker := handoffEventID(legacy)
	tx, err := server.store.beginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	require.NoError(t, saveBinding(ctx, tx, legacy))
	require.NoError(t, enqueueReplacementHandoff(ctx, tx, legacy))
	_, err = tx.ExecContext(ctx, `INSERT INTO internal_events
 (event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status)
 VALUES('old-work-result','ticket_session_update','issue',?1,'ticket',?2,?3,1,'sent'),
 ('pending-work','ticket_session_update','issue',?1,'ticket',?2,?3,1,'pending')`, legacy.IssueID, legacy.OwnerID, model.Now())
	require.NoError(t, err)
	require.NoError(t, tx.Commit())

	_, err = server.store.queryEvents(ctx, legacy, marker, eventListArgs{})
	require.Equal(t, "unavailable", errorCode(err))
	server.coordinateInternalEvents(ctx, ctx, legacy, allEventSequences)
	blocked, _, err := server.store.bindingCredentials(ctx, legacy.ID)
	require.NoError(t, err)
	require.Equal(t, "blocked", blocked.State)
	require.Equal(t, replacementGuideMissing, blocked.LastError)
	require.Equal(t, legacy.IdentityDigest, blocked.IdentityDigest)
	require.Zero(t, peer.inputs)

	require.NoError(t, server.store.Close())
	reopened, err := OpenStore(ctx, server.config, TelemetryOptions{})
	require.NoError(t, err)
	server.store = reopened
	blocked, _, err = server.store.bindingCredentials(ctx, legacy.ID)
	require.NoError(t, err)
	require.Equal(t, replacementGuideMissing, blocked.LastError)
	var status, attempts string
	require.NoError(t, server.store.database().QueryRowContext(ctx,
		"SELECT delivery_status, attempts FROM internal_events WHERE event_id='pending-work'").Scan(&status, &attempts))
	require.Equal(t, "pending", status)
	require.JSONEq(t, "[]", attempts)
	_, err = server.store.database().ExecContext(ctx, `UPDATE internal_events
 SET internal_info=json_set(internal_info,'$.replacementSummary','prior-only-summary') WHERE event_id=?`, marker)
	require.NoError(t, err)

	replace := bindingOperatorRequest(t, server.newHTTPAPI().router, http.MethodPost, legacy.ID, "/replacements",
		`{"operationId":"upgrade-replacement","expectedConfigRevision":1}`, bindingOperatorToken, "")
	receipt := checkBindingOperatorResponse[bindingReplacementResult](t, replace, http.StatusOK)
	next, nextToken, err := server.store.bindingCredentials(ctx, receipt.ReplacementBindingID)
	require.NoError(t, err)
	require.Equal(t, legacy.ID, next.PreviousSessionBindingID)
	server.prepare(ctx, ctx, next, nextToken, false)
	next, _, err = server.store.bindingCredentials(ctx, next.ID)
	require.NoError(t, err)
	require.Equal(t, "ready", next.State)
	peer.mu.Lock()
	current := peer.sessions[next.Namespace+"/"+next.Name]
	peer.acceptPrompts = true
	peer.mu.Unlock()
	require.Contains(t, current.Spec.SystemPrompt, replacementReadGuide(next, false))
	require.NotContains(t, current.Spec.SystemPrompt, marker)

	batch, err := server.store.selectInternalBatch(ctx, next, allEventSequences)
	require.NoError(t, err)
	server.config.Features.CodeModeCoreTools = true
	failed, _ := server.dispatchSessionInput(ctx, next, sessionpkg.Attempt{ID: "no-role-tool"}, batch, func(resource.Session) error {
		t.Fatal("work must not be admitted with incompatible Role MCP")
		return nil
	})
	require.Equal(t, codeModeConfigurationChanged, failed.ErrorCode)
	require.Zero(t, peer.inputs)
	server.config.Features.CodeModeCoreTools = false

	chat := chatSession{server: server, binding: next}
	require.NoError(t, chat.admitReplacementSummary(ctx, current))
	require.True(t, server.coordinateInternalEvents(ctx, ctx, next, allEventSequences))
	peer.mu.Lock()
	prompts := append([]runtime.Input(nil), peer.prompts...)
	peer.mu.Unlock()
	require.Len(t, prompts, 1)
	require.Contains(t, prompts[0].Content[0].Text.Text, "pending-work")
	require.NotContains(t, prompts[0].Content[0].Text.Text, "## 接替说明")
	id := handoffEventID(next)
	response, err := server.store.queryEvents(ctx, next, id, eventListArgs{})
	require.NoError(t, err)
	summary, err := json.Marshal(response)
	require.NoError(t, err)
	require.Contains(t, string(summary), "old-work-result")
	require.NotContains(t, string(summary), marker)
	require.NotContains(t, string(summary), "prior-only-summary")
	require.Contains(t, string(summary), `"sent_at":null`)
	_, err = server.store.queryEvents(ctx, legacy, id, eventListArgs{})
	require.Equal(t, "stale_binding", errorCode(err))
	_, err = server.store.queryEvents(ctx, next, id, eventListArgs{TicketID: "other-ticket"})
	require.Equal(t, "not_found", errorCode(err))
	list, err := server.store.queryEvents(ctx, next, "", eventListArgs{Limit: 20})
	require.NoError(t, err)
	serialized, err := json.Marshal(list)
	require.NoError(t, err)
	require.NotContains(t, string(serialized), "## 接替说明")
	var observer string
	require.NoError(t, server.store.database().QueryRowContext(ctx,
		"SELECT "+internalEventProjection+" FROM internal_events WHERE event_id=?", id).Scan(&observer))
	require.NotContains(t, observer, "## 接替说明")
	server.stopTicketWatch(next.ID)
	server.ticketWatchGroup.Wait()
}
