package core_test

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/transport"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

type archiveAfterClose struct {
	*ticketIdentityConflict
	closed   chan resource.Session
	conflict bool
}

func (g *archiveAfterClose) CloseSessionWithPrecondition(ctx context.Context, ref resource.SessionRef, precondition *resource.SessionClosePrecondition) (resource.Session, error) {
	closed, err := g.API.CloseSessionWithPrecondition(ctx, ref, precondition)
	if err == nil {
		// Archive after the conditional close commits, before Core can read back.
		_, err = g.API.ArchiveSessionWithForce(ctx, ref, false)
		if g.conflict {
			g.replacedNativeID.Store(&closed.Status.NativeID)
		}
		select {
		case g.closed <- closed:
		case <-ctx.Done():
		}
	}
	return closed, err
}

func TestTicketArchiveAfterHandoffClose(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"resume", "native-id-conflict", "blocked-after-reopen"} {
		t.Run(scenario, func(t *testing.T) {
			testTicketArchiveAfterRotationClose(t, scenario)
		})
	}
}

func testTicketArchiveAfterRotationClose(t *testing.T, scenario string) {
	conflict := scenario == "native-id-conflict"
	boundary := corefixture.NewRouteBoundaryWithRuntime(t, "claude")
	boundary.Driver.AllowResume = true
	identity := &ticketIdentityConflict{API: boundary.Svc}
	gate := &archiveAfterClose{ticketIdentityConflict: identity, closed: make(chan resource.Session, 1), conflict: conflict}
	rpc, err := transport.New(gate, transport.Options{FixtureV7Methods: true, WriteTimeout: time.Second, ServerVersion: "rotation-archive"})
	require.NoError(t, err)
	server := httptest.NewServer(rpc)
	t.Cleanup(func() { rpc.Shutdown(); server.Close() })
	f := corefixture.New(t)
	f.ConfigureExecution("ws" + strings.TrimPrefix(server.URL, "http") + "/jsonrpc")
	p := f.Start()
	owner, _ := workBoundaryIssue(t, f, p)
	issue := startRoleMCP(t, f, owner)
	create := corefixture.TicketInput(f.Dir, "start")
	create.Content = corefixture.WorkContent("Initial work")
	work := mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", create)
	old := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
	corefixture.WaitWorkEvent(t, p, work.NotificationEventID, "sent")
	done := mcpWork[ticketpkg.WorkReceipt](t, issue, "cancel_ticket", corefixture.TicketLifecycle("cancel", work.Ticket))
	corefixture.WaitObservedStop(t, p, "session-bindings", old.ID)
	ref := resource.SessionRef{Namespace: old.Namespace, Name: old.Name}
	observeFixtureIdle(t, boundary, old)
	var reopened ticketpkg.WorkReceipt
	if scenario == "blocked-after-reopen" {
		request := corefixture.StartRequest("reopen", done.Ticket)
		request.Content = nil
		pending := mcpWork[ticketpkg.WorkReceipt](t, issue, "reopen_ticket", request)
		blocked := mcpWork[ticketpkg.WorkReceipt](t, issue, "block_ticket", corefixture.TicketLifecycle("block", pending.Ticket))
		reopened = mcpWork[ticketpkg.WorkReceipt](t, issue, "send_to_ticket", corefixture.StartRequest("dispatch", blocked.Ticket))
	} else {
		reopened = mcpWork[ticketpkg.WorkReceipt](t, issue, "reopen_ticket", corefixture.StartRequest("resume-with-work", done.Ticket))
	}
	require.NotNil(t, reopened.SessionBinding)
	require.True(t, reopened.SessionBinding.HandoffPending)
	select {
	case closed := <-gate.closed:
		require.Equal(t, old.Namespace+"/"+old.Name, closed.Metadata.Namespace+"/"+closed.Metadata.Name)
		require.EqualValues(t, "offline", closed.Status.State)
	case <-time.After(8 * time.Second):
		t.Fatal("missing conditional close for writer handoff")
	}
	if conflict {
		blocked := corefixture.WaitBinding(t, p, "ticket", reopened.SessionBinding.ID, "blocked")
		require.Equal(t, "session_configuration_conflict", blocked.LastError)
		require.Equal(t, old.Namespace+"/"+old.Name, blocked.Namespace+"/"+blocked.Name)
		corefixture.WaitWorkEvent(t, p, reopened.NotificationEventID, "pending")
		return
	}
	ready := corefixture.WaitBinding(t, p, "ticket", reopened.SessionBinding.ID, "ready")
	current, err := boundary.Svc.GetSession(ref)
	require.NoError(t, err)
	require.False(t, current.Spec.Archived)
	require.Empty(t, corefixture.WorkEvents(t, p, "ticket_execution_unconfirmed"))
	require.Equal(t, old.SessionID, ready.SessionID)
	require.Equal(t, old.Namespace+"/"+old.Name, ready.Namespace+"/"+ready.Name)
	require.Equal(t, reopened.NotificationEventID, ready.StartEventID)
	corefixture.WaitWorkEvent(t, p, reopened.NotificationEventID, "sent")
	require.Len(t, ticketBindings(t, p), 1)
	boundary.Driver.Mu.Lock()
	defer boundary.Driver.Mu.Unlock()
	inputs := boundary.Driver.Inputs[boundary.NativeID(t, old.SessionID)]
	require.Len(t, inputs, 2)
	require.Contains(t, inputs[1].Content[0].Text.Text, reopened.NotificationEventID)
}

func observeFixtureIdle(t *testing.T, boundary *corefixture.RouteBoundary, old sessionpkg.SessionBinding) {
	t.Helper()
	observeFixtureState(t, boundary, old, events.Idle)
}

func observeFixtureState(t *testing.T, boundary *corefixture.RouteBoundary, old sessionpkg.SessionBinding, state events.SessionState) {
	t.Helper()
	ref := resource.SessionRef{Namespace: old.Namespace, Name: old.Name}
	nativeID := boundary.NativeID(t, old.SessionID)
	boundary.Driver.Mu.Lock()
	source := boundary.Driver.Sources[nativeID]
	boundary.Driver.Mu.Unlock()
	event, err := events.NewEvent(events.EventBase{
		EventID: uuid.NewString(), Time: time.Now().UTC(),
		Namespace: old.Namespace, SessionName: old.Name, SessionID: nativeID,
	}, events.StateUpdate{State: state}, source)
	require.NoError(t, err)
	require.NoError(t, boundary.Driver.Pipe.Send(t.Context(), event))
	require.Eventually(t, func() bool {
		original, err := boundary.Svc.GetSession(ref)
		return err == nil && original.Status.State == state
	}, time.Second, 10*time.Millisecond)
}
