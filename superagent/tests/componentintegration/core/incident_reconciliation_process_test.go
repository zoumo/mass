package core_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

type incidentBoundary struct {
	reconciliationBoundary
	missing atomic.Pointer[string]
	mu      sync.Mutex
	prompts map[string][]string
}

func (api *incidentBoundary) SendPromptV7(ctx context.Context, ref resource.SessionRef, input runtime.PromptInput, expected *resource.SessionPromptPrecondition) (runtime.InputReceipt, error) {
	receipt, err := api.API.SendPromptV7(ctx, ref, input, expected)
	if err == nil && expected != nil && len(input.Content) > 0 && input.Content[0].Text != nil {
		api.mu.Lock()
		api.prompts[expected.NativeID] = append(api.prompts[expected.NativeID], input.Content[0].Text.Text)
		api.mu.Unlock()
	}
	return receipt, err
}

func (api *incidentBoundary) GetSession(ref resource.SessionRef) (resource.Session, error) {
	found, err := api.reconciliationBoundary.GetSession(ref)
	if id := api.missing.Load(); err == nil && id != nil && found.Status.NativeID == *id && found.Status.State == "offline" {
		found.Status.Reason = resource.SessionReasonRecoveryMissing
	}
	return found, err
}

func (api *incidentBoundary) ListHistoryEvents(ref resource.SessionRef, query store.HistoryQuery) (store.HistoryPage, error) {
	if id := api.missing.Load(); id != nil {
		if found, err := api.API.GetSession(ref); err == nil && found.Status.NativeID == *id {
			return store.HistoryPage{}, runtime.Unavailable("fixture_native_history_unavailable")
		}
	}
	return api.API.ListHistoryEvents(ref, query)
}

func TestReconciliationIncidentTwoTicketsEightInputs(t *testing.T) {
	t.Parallel()
	boundary := corefixture.NewRouteBoundaryWithRuntime(t, "codex", "agent", "replacement")
	boundary.Driver.AllowResume = true
	api := &incidentBoundary{prompts: make(map[string][]string)}
	api.API = boundary.Svc
	fixture := ticketResumeFixture(t, api)
	config, err := os.ReadFile(fixture.Config)
	require.NoError(t, err)
	corefixture.WriteFile(t, fixture.Config, strings.NewReplacer(
		"name: review\n        runtimeRef: agent", "name: review\n        runtimeRef: replacement",
		"idleReminderDelay: 2s", "idleReminderDelay: 1h",
	).Replace(string(config)))
	baseline := os.Getenv("SUPERAGENT_INCIDENT_BASELINE")
	fixture.Executable = baseline
	process := fixture.Start()
	owner, token := workBoundaryIssue(t, fixture, process)

	var original [2]sessionpkg.SessionBinding
	var canceled [2]ticketpkg.Ticket
	var oldInput [2]string
	var oldReply ticketpkg.ReplyReceipt
	for index, template := range []string{"default", "review"} {
		create := corefixture.TicketInput(fixture.Dir, template)
		create.Template, create.Content = template, corefixture.WorkContent("This original result must not be repeated.")
		work := corefixture.RoleWork[ticketpkg.WorkReceipt](t, process, token, "create_ticket", create)
		oldInput[index] = work.NotificationEventID
		waitInternalEvent(t, fixture, work.NotificationEventID, "sent")
		original[index] = corefixture.WaitBinding(t, process, "ticket", work.SessionBinding.ID, "ready")
		if index == 1 {
			request := ticketpkg.ReplyIssueRequest{OperationID: "old-result", Content: corefixture.MarkdownReply("Original work completed")}
			oldReply = corefixture.RoleWork[ticketpkg.ReplyReceipt](t, process, corefixture.RoleToken(t, fixture, original[index]), "reply_issue", request)
			waitInternalEvent(t, fixture, oldReply.EventID, "sent")
		}
		stop := corefixture.RoleWork[ticketpkg.WorkReceipt](t, process, token, "cancel_ticket", corefixture.TicketLifecycle("cancel-"+template, work.Ticket))
		canceled[index] = stop.Ticket
		observed := corefixture.WaitObservedStop(t, process, "session-bindings", original[index].ID)
		require.NotNil(t, observed.Receipt)
		require.Equal(t, "noActiveWork", observed.Receipt.Result)
		require.Nil(t, corefixture.WaitBinding(t, process, "ticket", original[index].ID, "dormant").Close)
		archived, err := boundary.Svc.ArchiveSession(resource.SessionRef{Namespace: original[index].Namespace, Name: original[index].Name})
		require.NoError(t, err)
		require.True(t, archived.Spec.Archived)
		require.Equal(t, resource.SessionReasonOwnerReleased, archived.Status.Reason)
	}

	api.stalled.Store(&map[string]bool{original[0].SessionID: true, original[1].SessionID: true})
	var ids [2][]string
	var lastRequest ticketpkg.TicketRequest
	var lastReceipt ticketpkg.WorkReceipt
	for index, ticket := range canceled {
		reopened := corefixture.RoleWork[ticketpkg.WorkReceipt](t, process, token, "reopen_ticket", corefixture.StartRequest("reopen-"+ticket.ID, ticket))
		require.True(t, reopened.SessionBinding.HandoffPending)
		ids[index] = append(ids[index], reopened.NotificationEventID)
		lastReceipt = reopened
		for ordinal := 2; ordinal <= 4; ordinal++ {
			lastRequest = corefixture.TicketLifecycle(fmt.Sprintf("work-%s-%d", ticket.ID, ordinal), lastReceipt.Ticket)
			lastReceipt = corefixture.RoleWork[ticketpkg.WorkReceipt](t, process, token, "send_to_ticket", lastRequest)
			ids[index] = append(ids[index], lastReceipt.NotificationEventID)
		}
	}
	db := issueRecoveryDB(t, fixture)
	const unknownID = "evt-incident-unknown"
	_, err = db.ExecContext(t.Context(), `INSERT INTO internal_events
 (event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status,content,refs,attempts)
 SELECT ?1,kind,sender_kind,sender_id,receiver_kind,receiver_id,?2,1,'dispatching',content,refs,
 json_array(json_object('id','lost-response','bindingId',?3,'sessionId',?4,'sessionUid',?5,'outcome','transport_unknown'))
 FROM internal_events WHERE event_id=?6`, unknownID, model.Now(), original[1].ID, original[1].SessionID, original[1].Namespace+"/"+original[1].Name, oldInput[1])
	require.NoError(t, err)
	attempts := func(id string) int {
		var count int
		require.NoError(t, db.QueryRowContext(t.Context(), "SELECT json_array_length(attempts) FROM internal_events WHERE event_id=?", id).Scan(&count))
		return count
	}
	if baseline != "" {
		api.stalled.Store(nil)
		for _, binding := range original {
			require.Eventually(t, func() bool {
				current := corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+binding.ID)
				return strings.Contains(current.LastError, "session_writer_unconfirmed")
			}, 9*time.Second, 25*time.Millisecond)
		}
	}
	process.Stop(t, true)
	for index, items := range ids {
		for _, id := range items {
			require.Zero(t, attempts(id), "old or held input %s", id)
		}
		api.mu.Lock()
		prompts := append([]string(nil), api.prompts[original[index].SessionID]...)
		api.mu.Unlock()
		require.Equal(t, []string{oldInput[index]}, incidentEventIDs(t, prompts))
	}
	t.Logf("baseline process=%t: two Tickets, zero attempts for %v", baseline != "", ids)

	stopped, err := boundary.Svc.StopRuntime(t.Context(), original[1].RuntimeRef)
	require.NoError(t, err)
	require.Equal(t, "stopped", stopped.Status.State)
	api.missing.Store(&original[1].SessionID)
	api.stalled.Store(nil)
	fixture.Executable = ""
	process = fixture.Start()
	for _, items := range ids {
		for _, id := range items {
			waitInternalEvent(t, fixture, id, "sent")
			require.Equal(t, 1, attempts(id), id)
		}
	}
	same := corefixture.WaitBinding(t, process, "ticket", original[0].ID, "ready")
	require.Equal(t, original[0].Namespace+"/"+original[0].Name, same.Namespace+"/"+same.Name)
	require.Equal(t, original[0].Generation, same.Generation)
	retired := corefixture.WaitBinding(t, process, "ticket", original[1].ID, "revoked")
	require.NotNil(t, retired.Close)
	require.Equal(t, "runtime_stopped_uid:"+stopped.Metadata.UID, retired.Close.Method)
	require.NotNil(t, retired.Recovery)
	replacement := corefixture.WaitBinding(t, process, "ticket", retired.Recovery.ReplacementSessionBindingID, "ready")
	require.NotEqual(t, original[1].Namespace+"/"+original[1].Name, replacement.Namespace+"/"+replacement.Name)
	require.Equal(t, original[1].Generation+1, replacement.Generation)

	api.mu.Lock()
	samePrompts := append([]string(nil), api.prompts[same.SessionID]...)
	replacementPrompts := append([]string(nil), api.prompts[replacement.SessionID]...)
	api.mu.Unlock()
	require.Equal(t, append([]string{oldInput[0]}, ids[0]...), incidentEventIDs(t, samePrompts))
	require.Equal(t, ids[1], incidentEventIDs(t, replacementPrompts))
	require.NotContains(t, replacementPrompts[0], "你正在接替前一个 Session")
	require.NotContains(t, replacementPrompts[0], unknownID)
	ref := resource.SessionRef{Namespace: retired.Namespace, Name: retired.Name}
	archived, err := boundary.Svc.GetSession(ref)
	require.NoError(t, err)
	require.True(t, archived.Spec.Archived)
	require.Equal(t, "superseded", waitInternalEvent(t, fixture, unknownID, "superseded").Status)
	require.Equal(t, 1, attempts(unknownID), "uncertain effects remain unknown and are not replayed")

	process.Stop(t, true)
	process = fixture.Start()
	corefixture.WaitBinding(t, process, "ticket", replacement.ID, "ready")
	corefixture.WaitBinding(t, process, "issue", owner.OwnerID, "ready")
	summary := checkReplacementHistoryTools(t, fixture, process, replacement, oldReply.EventID)
	require.Contains(t, summary, "你正在接替前一个 Session")
	require.Contains(t, summary, "list_internal_events({})")
	require.Contains(t, summary, unknownID)
	status, reply := corefixture.RequestMCPTool(t, process.Endpoint, "get_internal_event", corefixture.RoleToken(t, fixture, replacement),
		map[string]any{"event_id": oldInput[0]})
	errorCode(t, status, reply, http.StatusNotFound, "not_found")
	require.Equal(t, lastReceipt, corefixture.RoleWork[ticketpkg.WorkReceipt](t, process, token, "send_to_ticket", lastRequest))
	for index, target := range []sessionpkg.SessionBinding{same, replacement} {
		for _, id := range ids[index] {
			var bindingID, uid, outcome string
			require.NoError(t, db.QueryRowContext(t.Context(), `SELECT attempts->>'$[0].bindingId',attempts->>'$[0].sessionUid',
 attempts->>'$[0].outcome' FROM internal_events WHERE event_id=?`, id).Scan(&bindingID, &uid, &outcome))
			require.Equal(t, target.ID, bindingID, id)
			require.Equal(t, target.Namespace+"/"+target.Name, uid, id)
			require.Equal(t, "delivered", outcome, id)
			require.Equal(t, 1, attempts(id), id)
		}
	}
	require.Len(t, internalRows(t, fixture, "event_id=? AND kind='ticket_reply'", oldReply.EventID), 1)
	require.Equal(t, 1, attempts(oldInput[0]))
	require.Equal(t, 1, attempts(oldInput[1]))
	t.Logf("restored %s generation %d; replaced %s generation %d with %s generation %d; all eight confirmed; %s unknown",
		same.Namespace+"/"+same.Name, same.Generation, retired.Namespace+"/"+retired.Name, retired.Generation, replacement.Namespace+"/"+replacement.Name, replacement.Generation, unknownID)
}

func incidentEventIDs(t *testing.T, prompts []string) []string {
	t.Helper()
	var ids []string
	for _, prompt := range prompts {
		var header struct{ Events []corefixture.InternalEvent }
		require.NoError(t, json.Unmarshal([]byte(internalBatchJSON(t, prompt)), &header))
		for _, event := range header.Events {
			ids = append(ids, event.ID)
		}
	}
	return ids
}
