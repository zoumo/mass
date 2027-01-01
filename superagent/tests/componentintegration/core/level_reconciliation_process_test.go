package core_test

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

type reconciliationGate struct {
	entered chan string
	release chan struct{}
}

func newReconciliationGate(t *testing.T, capacity int) *reconciliationGate {
	t.Helper()
	gate := &reconciliationGate{entered: make(chan string, capacity), release: make(chan struct{})}
	t.Cleanup(gate.open)
	return gate
}

func (gate *reconciliationGate) open() {
	select {
	case <-gate.release:
	default:
		close(gate.release)
	}
}

func (gate *reconciliationGate) enter(id string) {
	select {
	case gate.entered <- id:
	default:
	}
	<-gate.release
}

func (gate *reconciliationGate) next(t *testing.T) string {
	t.Helper()
	select {
	case id := <-gate.entered:
		return id
	case <-time.After(5 * time.Second):
		t.Fatal("Core did not reach the controlled RPC")
		return ""
	}
}

type reconciliationBoundary struct {
	transport.API
	stalled    atomic.Pointer[map[string]bool]
	readGate   atomic.Pointer[reconciliationGate]
	promptGate atomic.Pointer[reconciliationGate]
	target     atomic.Pointer[string]
}

func (api *reconciliationBoundary) GetSession(ref resource.SessionRef) (resource.Session, error) {
	found, err := api.API.GetSession(ref)
	if err != nil {
		return found, err
	}
	nativeID := found.Status.NativeID
	if stalled := api.stalled.Load(); stalled != nil && (*stalled)[nativeID] {
		if gate := api.readGate.Load(); gate != nil {
			gate.enter(nativeID)
		}
		return resource.Session{}, runtime.Unavailable("fixture_session_unavailable")
	}
	if target := api.target.Load(); target != nil && *target == nativeID {
		if gate := api.readGate.Swap(nil); gate != nil {
			gate.enter(nativeID)
		}
	}
	return found, err
}

func (api *reconciliationBoundary) SendPromptV7(ctx context.Context, ref resource.SessionRef, input runtime.Input, expected *resource.SessionPromptPrecondition) (runtime.InputReceipt, error) {
	receipt, err := api.API.SendPromptV7(ctx, ref, input, expected)
	if target := api.target.Load(); target != nil && expected != nil && *target == expected.NativeID {
		if gate := api.promptGate.Swap(nil); gate != nil {
			gate.enter(expected.NativeID)
		}
	}
	return receipt, err
}

func reconciliationFixture(t *testing.T) (*corefixture.Fixture, *corefixture.RouteBoundary, *reconciliationBoundary) {
	t.Helper()
	boundary := corefixture.NewRouteBoundary(t)
	api := &reconciliationBoundary{API: boundary.Svc}
	rpc, err := transport.New(api, transport.Options{FixtureV7Methods: true, WriteTimeout: time.Second, ServerVersion: "controlled-reconciliation"})
	require.NoError(t, err)
	http := httptest.NewServer(rpc)
	t.Cleanup(func() { rpc.Shutdown(); http.Close() })
	fixture := corefixture.New(t)
	fixture.ConfigureExecution("ws" + strings.TrimPrefix(http.URL, "http") + "/jsonrpc")
	return fixture, boundary, api
}

func reconciliationTicket(t *testing.T, fixture *corefixture.Fixture, process *corefixture.Process, token, name string) (ticketpkg.WorkReceipt, sessionpkg.SessionBinding) {
	t.Helper()
	create := corefixture.TicketInput(fixture.Dir, name)
	create.Content = corefixture.WorkContent("Initial work for " + name)
	work := corefixture.RoleWork[ticketpkg.WorkReceipt](t, process, token, "create_ticket", create)
	binding := corefixture.WaitBinding(t, process, "ticket", work.SessionBinding.ID, "ready")
	corefixture.WaitWorkEvent(t, process, work.NotificationEventID, "sent")
	return work, binding
}

func reconciliationDeliveryCount(driver *corefixture.RouteDriver, nativeID, eventID string) int {
	driver.Mu.Lock()
	defer driver.Mu.Unlock()
	count := 0
	for _, input := range driver.Inputs[nativeID] {
		for _, block := range input.Content {
			if block.Text != nil && strings.Contains(block.Text.Text, eventID) {
				count++
			}
		}
	}
	return count
}

func TestReconciliationDiscoversPersistedInputAfterRestart(t *testing.T) {
	t.Parallel()
	fixture, boundary, api := reconciliationFixture(t)
	driver := boundary.Driver
	process := fixture.Start()
	owner, token := workBoundaryIssue(t, fixture, process)
	var bindings []sessionpkg.SessionBinding
	var work []ticketpkg.WorkReceipt
	for index := range 6 {
		receipt, binding := reconciliationTicket(t, fixture, process, token, fmt.Sprintf("rescan-%d", index))
		work, bindings = append(work, receipt), append(bindings, binding)
	}
	process.Stop(t, false)

	db := issueRecoveryDB(t, fixture)
	for index, binding := range bindings {
		for _, suffix := range []string{"z", "a"} {
			eventID := fmt.Sprintf("evt-rescan-%d-%s", index, suffix)
			result, err := db.ExecContext(t.Context(), `INSERT INTO internal_events
 (event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status,content,refs)
 SELECT ?,'ticket_session_update',sender_kind,sender_id,receiver_kind,receiver_id,?,1,'pending',content,refs
 FROM internal_events WHERE event_id=?`, eventID, model.Now(), work[index].NotificationEventID)
			require.NoError(t, err)
			changed, err := result.RowsAffected()
			require.NoError(t, err)
			require.EqualValues(t, 1, changed)
		}
		if index >= 4 {
			state, reason := "dormant", ""
			if index == 5 {
				state, reason = "blocked", "remote_computer_configuration_changed"
			}
			_, err := db.ExecContext(t.Context(), `UPDATE session_bindings SET state=?1,next_attempt_at='',
 body=json_set(body,'$.state',?1,'$.lastError',?2,'$.nextAttemptAt','') WHERE id=?3`, state, reason, binding.ID)
			require.NoError(t, err)
		}
	}
	stalled := make(map[string]bool)
	for _, binding := range bindings[:4] {
		stalled[binding.SessionID] = true
	}
	api.stalled.Store(&stalled)
	gate := newReconciliationGate(t, 4)
	api.readGate.Store(gate)
	process = fixture.Start()
	defer gate.open()
	entered := make(map[string]bool)
	for range 4 {
		entered[gate.next(t)] = true
	}
	require.Equal(t, stalled, entered)
	for index := 4; index < len(bindings); index++ {
		require.Zero(t, reconciliationDeliveryCount(driver, boundary.NativeID(t, bindings[index].SessionID), fmt.Sprintf("evt-rescan-%d-z", index)))
	}
	gate.open()
	for _, binding := range bindings[:4] {
		require.Eventually(t, func() bool {
			var due, reason string
			err := db.QueryRowContext(t.Context(), `SELECT next_attempt_at,coalesce(body->>'$.lastError','') FROM session_bindings WHERE id=?`, binding.ID).Scan(&due, &reason)
			return err == nil && due > model.Now() && strings.Contains(reason, "unavailable")
		}, 5*time.Second, 20*time.Millisecond)
	}
	for index := 4; index < len(bindings); index++ {
		binding := bindings[index]
		nativeID := boundary.NativeID(t, binding.SessionID)
		for _, suffix := range []string{"z", "a"} {
			eventID := fmt.Sprintf("evt-rescan-%d-%s", index, suffix)
			corefixture.WaitWorkEvent(t, process, eventID, "sent")
			require.Equal(t, 1, reconciliationDeliveryCount(driver, nativeID, eventID))
		}
		current := corefixture.WaitBinding(t, process, "ticket", binding.ID, "ready")
		require.Equal(t, binding.Namespace+"/"+binding.Name, current.Namespace+"/"+current.Name)
		require.Equal(t, binding.Generation, current.Generation)
		driver.Mu.Lock()
		var delivered strings.Builder
		for _, input := range driver.Inputs[nativeID] {
			for _, block := range input.Content {
				if block.Text != nil {
					delivered.WriteString(block.Text.Text)
				}
			}
		}
		driver.Mu.Unlock()
		require.Less(t, strings.Index(delivered.String(), fmt.Sprintf("evt-rescan-%d-z", index)), strings.Index(delivered.String(), fmt.Sprintf("evt-rescan-%d-a", index)))
	}

	corefixture.WaitBinding(t, process, "issue", owner.OwnerID, "ready")
	ticket := work[5].Ticket
	first := corefixture.TicketLifecycle("rescan-first", ticket)
	firstResult := corefixture.RoleWork[ticketpkg.WorkReceipt](t, process, token, "send_to_ticket", first)
	second := corefixture.TicketLifecycle("rescan-second", firstResult.Ticket)
	secondResult := corefixture.RoleWork[ticketpkg.WorkReceipt](t, process, token, "send_to_ticket", second)
	require.Equal(t, secondResult, corefixture.RoleWork[ticketpkg.WorkReceipt](t, process, token, "send_to_ticket", second))
	require.Equal(t, firstResult, corefixture.RoleWork[ticketpkg.WorkReceipt](t, process, token, "send_to_ticket", first))
	for _, saved := range []ticketpkg.WorkReceipt{firstResult, secondResult} {
		corefixture.WaitWorkEvent(t, process, saved.NotificationEventID, "sent")
		require.Equal(t, 1, reconciliationDeliveryCount(driver, boundary.NativeID(t, bindings[5].SessionID), saved.NotificationEventID))
	}
	process.Stop(t, false)
}

func TestReconciliationCancellationFencesConcurrentInput(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{"before_claim", "before_receipt"} {
		t.Run(phase, func(t *testing.T) {
			fixture, boundary, api := reconciliationFixture(t)
			process := fixture.Start()
			_, token := workBoundaryIssue(t, fixture, process)
			work, binding := reconciliationTicket(t, fixture, process, token, phase)
			api.target.Store(&binding.SessionID)
			gate := newReconciliationGate(t, 1)
			if phase == "before_claim" {
				api.readGate.Store(gate)
			} else {
				api.promptGate.Store(gate)
			}
			update := corefixture.RoleWork[ticketpkg.WorkReceipt](t, process, token, "send_to_ticket", corefixture.TicketLifecycle("updated", work.Ticket))
			require.Equal(t, binding.SessionID, gate.next(t))
			cancel := corefixture.RoleWork[ticketpkg.WorkReceipt](t, process, token, "cancel_ticket", corefixture.TicketLifecycle("canceled", update.Ticket))
			require.Equal(t, "canceled", cancel.Ticket.Status)
			eventID := update.NotificationEventID
			require.Empty(t, corefixture.WaitWorkEvent(t, process, eventID, "superseded").SentAt)
			gate.open()
			db := issueRecoveryDB(t, fixture)
			if phase == "before_receipt" {
				require.Eventually(t, func() bool {
					var completed bool
					err := db.QueryRowContext(t.Context(), `SELECT delivery_status='superseded'
 AND json_array_length(attempts)=1 AND attempts->>'$[0].outcome'='delivered' AND attempts->>'$[0].sessionUid'=?
 FROM internal_events WHERE event_id=?`, binding.Namespace+"/"+binding.Name, eventID).Scan(&completed)
					return err == nil && completed
				}, 5*time.Second, 20*time.Millisecond)
			}
			process.Stop(t, false)
			process = fixture.Start()
			require.Equal(t, "dormant", corefixture.WaitBinding(t, process, "ticket", binding.ID, "dormant").State)
			require.Empty(t, corefixture.WaitWorkEvent(t, process, eventID, "superseded").SentAt)
			wantCount := 0
			if phase == "before_receipt" {
				wantCount = 1
			}
			var attempts int
			require.NoError(t, db.QueryRowContext(t.Context(), `SELECT json_array_length(attempts) FROM internal_events WHERE event_id=?`, eventID).Scan(&attempts))
			require.Equal(t, wantCount, attempts)
			require.Equal(t, wantCount, reconciliationDeliveryCount(boundary.Driver, boundary.NativeID(t, binding.SessionID), eventID))
			process.Stop(t, false)
		})
	}
}
