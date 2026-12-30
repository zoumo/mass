package core_test

import (
	"context"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

type ticketResumeBoundary struct {
	transport.API
	target        atomic.Pointer[string]
	mode          string
	unarchiveGate *reconciliationGate
	unarchives    atomic.Int32
	unarchiveRead atomic.Bool
	resumes       atomic.Int32
	unsafeResume  atomic.Bool
	restarting    atomic.Bool
	busyProbes    atomic.Int32
	rejectBusy    atomic.Bool
	evidenceReads atomic.Int32
}

func (api *ticketResumeBoundary) targeted(ref resource.SessionRef) bool {
	target := api.target.Load()
	return target != nil && ref.SessionID == *target
}

func (api *ticketResumeBoundary) GetSession(ref resource.SessionRef) (resource.Session, error) {
	if api.targeted(ref) && api.restarting.Load() {
		return resource.Session{}, runtime.Unavailable("fixture_massd_restarting")
	}
	found, err := api.API.GetSession(ref)
	if err == nil && api.targeted(ref) && api.unarchives.Load() > 0 && !found.Spec.Archived {
		api.unarchiveRead.Store(true)
		if api.mode == "mismatched-uid" {
			found.Metadata.UID += "-different"
		}
	}
	return found, err
}

func (api *ticketResumeBoundary) UnarchiveSession(ref resource.SessionRef) (resource.Session, error) {
	if !api.targeted(ref) {
		return api.API.UnarchiveSession(ref)
	}
	if api.unarchives.Add(1) == 1 {
		switch api.mode {
		case "slow-retry":
			time.Sleep(4050 * time.Millisecond)
			fallthrough
		case "retry":
			return resource.Session{}, runtime.Unavailable("fixture_unarchive_unavailable")
		}
	}
	found, err := api.API.UnarchiveSession(ref)
	if api.unarchiveGate != nil {
		api.unarchiveGate.enter(ref.SessionID)
	}
	return found, err
}

func (api *ticketResumeBoundary) ResumeSessionWithOptions(ctx context.Context, ref resource.SessionRef, input resource.SessionResume) (resource.SessionTransition, error) {
	if api.targeted(ref) {
		if input.Prompt != nil || api.unarchives.Load() > 0 && !api.unarchiveRead.Load() {
			api.unsafeResume.Store(true)
		}
		attempt := api.resumes.Add(1)
		if api.mode == "slow-retry" && attempt == 1 {
			timer := time.NewTimer(3100 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return resource.SessionTransition{}, ctx.Err()
			case <-timer.C:
			}
		}
		if api.mode == "retry" && attempt == 1 || api.mode == "slow-retry" && attempt <= 2 {
			return resource.SessionTransition{}, &runtime.OperationError{Code: "conflict", Reason: runtime.ResumeReasonCapacity}
		}
		if api.mode == "missing-material" {
			return resource.SessionTransition{}, &runtime.OperationError{Code: "conflict", Reason: resource.SessionReasonRecoveryMissing}
		}
	}
	return api.API.ResumeSessionWithOptions(ctx, ref, input)
}

func (api *ticketResumeBoundary) SendPrompt(ctx context.Context, ref resource.SessionRef, input runtime.Input) (runtime.InputReceipt, error) {
	if api.targeted(ref) {
		found, err := api.API.GetSession(ref)
		if err == nil && found.Status.State == events.Running {
			api.busyProbes.Add(1)
			if api.rejectBusy.Load() {
				return runtime.InputReceipt{InputID: input.InputID, Result: "not_applied", Acceptance: runtime.Acceptance{Sent: new(true)}}, nil
			}
		}
	}
	return api.API.SendPrompt(ctx, ref, input)
}

func (api *ticketResumeBoundary) InputEvidence(ref resource.SessionRef, id string) (runtime.InputEvidence, error) {
	if api.targeted(ref) {
		api.evidenceReads.Add(1)
	}
	if reader, ok := api.API.(interface {
		InputEvidence(resource.SessionRef, string) (runtime.InputEvidence, error)
	}); ok {
		return reader.InputEvidence(ref, id)
	}
	return runtime.InputEvidence{}, store.ErrNotFound
}

func ticketResumeFixture(t *testing.T, api transport.API) *corefixture.Fixture {
	t.Helper()
	rpc, err := transport.New(api, transport.Options{WriteTimeout: time.Second, ServerVersion: "controlled-ticket-resume"})
	require.NoError(t, err)
	server := httptest.NewServer(rpc)
	t.Cleanup(func() { rpc.Shutdown(); server.Close() })
	fixture := corefixture.New(t)
	fixture.ConfigureExecution("ws" + strings.TrimPrefix(server.URL, "http") + "/jsonrpc")
	config, err := os.ReadFile(fixture.Config)
	require.NoError(t, err)
	corefixture.WriteFile(t, fixture.Config, string(config)+"\nidleReminderDelay: 2s\n")
	return fixture
}

func TestTicketReplacementKeepsSharedRuntimePeer(t *testing.T) {
	t.Parallel()
	boundary := corefixture.NewRouteBoundaryWithRuntime(t, "claude")
	api := &ticketResumeBoundary{API: boundary.Svc, mode: "missing-material"}
	fixture := ticketResumeFixture(t, api)
	process := fixture.Start()
	owner, ownerToken := workBoundaryIssue(t, fixture, process)
	work, original := reconciliationTicket(t, fixture, process, ownerToken, "missing-material")
	peerWork, companion := reconciliationTicket(t, fixture, process, ownerToken, "shared-runtime-peer")
	observeFixtureIdle(t, boundary, original)
	process.Stop(t, false)
	running, err := boundary.Svc.GetRuntime(original.RuntimeRef)
	require.NoError(t, err)
	require.Equal(t, "running", running.Status.State)
	archived, err := boundary.Svc.ArchiveSession(resource.SessionRef{SessionID: original.SessionID})
	require.NoError(t, err)
	require.Equal(t, resource.SessionReasonOwnerReleased, archived.Status.Reason)
	api.target.Store(&original.SessionID)
	process = fixture.Start()
	restoredOwner := corefixture.WaitBinding(t, process, "issue", owner.OwnerID, "ready")
	require.Equal(t, owner.ID, restoredOwner.ID)
	require.Equal(t, owner.SessionUID, restoredOwner.SessionUID)
	corefixture.WaitBinding(t, process, "ticket", companion.ID, "ready")
	queued := corefixture.RoleWork[ticketpkg.WorkReceipt](t, process, ownerToken, "send_to_ticket", corefixture.TicketLifecycle("recover-shared-ticket", work.Ticket))
	waitInternalEvent(t, fixture, queued.NotificationEventID, "sent")
	retired := corefixture.WaitBinding(t, process, "ticket", original.ID, "revoked")
	require.Equal(t, "native_session_isolated", retired.Close.Method)
	ready := corefixture.WaitBinding(t, process, "ticket", retired.Recovery.ReplacementSessionBindingID, "ready")
	require.NotEqual(t, original.SessionUID, ready.SessionUID)
	current, err := boundary.Svc.GetRuntime(original.RuntimeRef)
	require.NoError(t, err)
	require.Equal(t, running.Metadata.ResourceVersion, current.Metadata.ResourceVersion)
	update := corefixture.RoleWork[ticketpkg.WorkReceipt](t, process, ownerToken, "send_to_ticket", corefixture.TicketLifecycle("keep-peer-working", peerWork.Ticket))
	waitInternalEvent(t, fixture, update.NotificationEventID, "sent")
	require.Equal(t, 1, reconciliationDeliveryCount(boundary.Driver, boundary.NativeID(t, companion.SessionID), update.NotificationEventID))
}

func TestTicketReconciliationResumesReleasedArchivedSessionWithoutClose(t *testing.T) {
	for _, scenario := range []string{"retry", "slow-retry", "mismatched-uid", "cancel-after-unarchive"} {
		t.Run(scenario, func(t *testing.T) {
			if scenario != "slow-retry" {
				t.Parallel()
			}
			boundary := corefixture.NewRouteBoundary(t)
			boundary.Driver.AllowResume = true
			api := &ticketResumeBoundary{API: boundary.Svc, mode: scenario}
			if scenario == "cancel-after-unarchive" {
				api.unarchiveGate = newReconciliationGate(t, 1)
				defer api.unarchiveGate.open()
			}
			fixture := ticketResumeFixture(t, api)
			process := fixture.Start()
			_, token := workBoundaryIssue(t, fixture, process)
			work, original := reconciliationTicket(t, fixture, process, token, scenario)
			ref := resource.SessionRef{SessionID: original.SessionID}
			canceled := corefixture.RoleWork[ticketpkg.WorkReceipt](t, process, token, "cancel_ticket", corefixture.TicketLifecycle("cancel", work.Ticket))
			stopped := corefixture.WaitObservedStop(t, process, "session-bindings", original.ID)
			require.Nil(t, corefixture.WaitBinding(t, process, "ticket", original.ID, "dormant").Close)
			require.NotNil(t, stopped.Receipt)
			require.Equal(t, "noActiveWork", stopped.Receipt.Result)
			observeFixtureIdle(t, boundary, original)
			archived, err := boundary.Svc.ArchiveSession(ref)
			require.NoError(t, err)
			require.True(t, archived.Spec.Archived)
			require.Equal(t, events.SessionState("offline"), archived.Status.State)
			require.Equal(t, resource.SessionReasonOwnerReleased, archived.Status.Reason)
			api.target.Store(&original.SessionID)

			reopened := corefixture.RoleWork[ticketpkg.WorkReceipt](t, process, token, "reopen_ticket", corefixture.StartRequest("reopen", canceled.Ticket))
			reopenedAt := time.Now()
			require.True(t, reopened.SessionBinding.HandoffPending)
			switch scenario {
			case "retry", "slow-retry":
				wantResumes := 2
				if scenario == "slow-retry" {
					wantResumes = 3
					var current sessionpkg.SessionBinding
					var delivered corefixture.WorkEventRecord
					require.Eventually(t, func() bool {
						current = corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+original.ID)
						if current.State != "ready" {
							return strings.Contains(current.LastError, "operator_review_required")
						}
						delivered = corefixture.ReadRecord[corefixture.WorkEventRecord](t, process, "internal-events/"+reopened.NotificationEventID)
						return delivered.Status == "sent"
					}, 18*time.Second, 100*time.Millisecond)
					require.NotContains(t, current.LastError, "operator_review_required")
					require.Equal(t, "sent", delivered.Status)
				} else {
					corefixture.WaitWorkEvent(t, process, reopened.NotificationEventID, "sent")
				}
				t.Logf("reopen to sent: %s", time.Since(reopenedAt))
				ready := corefixture.WaitBinding(t, process, "ticket", original.ID, "ready")
				if scenario == "slow-retry" {
					require.NotNil(t, ready.Recovery)
					startedAt, err := time.Parse(time.RFC3339Nano, ready.Recovery.ResumeStartedAt)
					require.NoError(t, err)
					completedAt, err := time.Parse(time.RFC3339Nano, ready.Recovery.CompletedAt)
					require.NoError(t, err)
					require.GreaterOrEqual(t, completedAt.Sub(startedAt), 12*time.Second)
				}
				require.Equal(t, original.SessionUID, ready.SessionUID)
				require.Equal(t, original.SessionID, ready.SessionID)
				require.Equal(t, original.Generation, ready.Generation)
				require.EqualValues(t, 2, api.unarchives.Load())
				require.EqualValues(t, wantResumes, api.resumes.Load())
				require.False(t, api.unsafeResume.Load())
				require.Equal(t, 1, reconciliationDeliveryCount(boundary.Driver, boundary.NativeID(t, original.SessionID), reopened.NotificationEventID))
			case "mismatched-uid":
				blocked := corefixture.WaitBinding(t, process, "ticket", original.ID, "blocked")
				require.Equal(t, "session_configuration_conflict", blocked.LastError)
				corefixture.WaitWorkEvent(t, process, reopened.NotificationEventID, "pending")
				require.Zero(t, api.resumes.Load())
			case "cancel-after-unarchive":
				require.Equal(t, original.SessionID, api.unarchiveGate.next(t))
				corefixture.RoleWork[ticketpkg.WorkReceipt](t, process, token, "cancel_ticket", corefixture.TicketLifecycle("cancel-again", reopened.Ticket))
				api.unarchiveGate.open()
				corefixture.WaitBinding(t, process, "ticket", original.ID, "dormant")
				corefixture.WaitWorkEvent(t, process, reopened.NotificationEventID, "superseded")
			}
			require.Len(t, ticketBindings(t, process), 1)
			process.Stop(t, false)
			if scenario != "retry" && scenario != "slow-retry" {
				require.Zero(t, api.resumes.Load())
				require.Zero(t, reconciliationDeliveryCount(boundary.Driver, boundary.NativeID(t, original.SessionID), reopened.NotificationEventID))
			}
		})
	}
}

func TestTicketPromptRejectionRequiresPreparationDespiteStaleSnapshot(t *testing.T) {
	for _, state := range []events.SessionState{events.Idle, events.Unknown} {
		t.Run(string(state), func(t *testing.T) {
			t.Parallel()
			boundary := corefixture.NewRouteBoundary(t)
			boundary.Driver.AllowResume = true
			api := &coldPromptDelivery{API: boundary.Svc, snapshot: state, reject: "capacity"}
			fixture := ticketResumeFixture(t, api)
			process := fixture.Start()
			_, token := workBoundaryIssue(t, fixture, process)
			work, original := reconciliationTicket(t, fixture, process, token, "stale-ticket-snapshot")
			ref := resource.SessionRef{SessionID: original.SessionID}
			closed, err := boundary.Svc.CloseSession(t.Context(), ref)
			require.NoError(t, err)
			require.Equal(t, events.SessionState("offline"), closed.Status.State)
			api.sessionID.Store(&original.SessionID)

			queued := corefixture.RoleWork[ticketpkg.WorkReceipt](t, process, token, "send_to_ticket",
				corefixture.TicketLifecycle("recover-stale-ticket", work.Ticket))
			read := func() sessionpkg.SessionBinding {
				return corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+original.ID)
			}
			var pending sessionpkg.SessionBinding
			require.Eventually(t, func() bool {
				pending = read()
				return pending.State == "pending" && pending.Recovery != nil && pending.Recovery.Resume != nil &&
					pending.Recovery.Resume.Reason == runtime.ResumeReasonCapacity
			}, 6*time.Second, 25*time.Millisecond)
			require.NotEmpty(t, pending.Recovery.ResumeStartedAt)
			require.NotEmpty(t, pending.NextAttemptAt)
			require.EqualValues(t, 1, api.prompts.Load())
			require.EqualValues(t, 1, api.resumeNeeded.Load())
			waitInternalEvent(t, fixture, queued.NotificationEventID, "pending")

			waitInternalEvent(t, fixture, queued.NotificationEventID, "sent")
			ready := read()
			require.Equal(t, "ready", ready.State)
			require.Equal(t, original.SessionID, ready.SessionID)
			require.Equal(t, original.SessionUID, ready.SessionUID)
			require.Equal(t, pending.Recovery.ResumeStartedAt, ready.Recovery.ResumeStartedAt)
			require.EqualValues(t, 2, api.resumes.Load())
			require.Zero(t, api.withInput.Load())
			require.EqualValues(t, 2, api.prompts.Load())
			require.EqualValues(t, 1, api.resumeNeeded.Load())
			require.Equal(t, 1, reconciliationDeliveryCount(boundary.Driver, boundary.NativeID(t, original.SessionID), queued.NotificationEventID))
		})
	}
}

func TestTicketReconciliationQueuesRejectedBusyInputAcrossRestart(t *testing.T) {
	for _, scenario := range []string{"core-restart", "massd-restart"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			testTicketReconciliationQueuesRejectedBusyInput(t, scenario)
		})
	}
}

func testTicketReconciliationQueuesRejectedBusyInput(t *testing.T, scenario string) {
	t.Helper()
	boundary := corefixture.NewRouteBoundary(t)
	boundary.Driver.AllowResume = true
	api := &ticketResumeBoundary{API: boundary.Svc}
	fixture := ticketResumeFixture(t, api)
	process := fixture.Start()
	owner, token := workBoundaryIssue(t, fixture, process)
	work, binding := reconciliationTicket(t, fixture, process, token, "busy-restart")
	api.target.Store(&binding.SessionID)
	observeFixtureState(t, boundary, binding, events.Running)
	steered := corefixture.RoleWork[ticketpkg.WorkReceipt](t, process, token, "send_to_ticket", corefixture.TicketLifecycle("steer", work.Ticket))
	corefixture.WaitWorkEvent(t, process, steered.NotificationEventID, "sent")
	require.EqualValues(t, 1, api.busyProbes.Load())
	process.Stop(t, false)

	db := issueRecoveryDB(t, fixture)
	const unknown = "evt-unknown-before-independent-input"
	_, err := db.ExecContext(t.Context(), `INSERT INTO internal_events
 (event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status,content,refs,attempts)
 SELECT ?,'ticket_session_update',sender_kind,sender_id,receiver_kind,receiver_id,?,1,'dispatching',content,refs,
 json_array(json_object('id',?,'method','start_or_steer','bindingId',?,'sessionId',?,'sessionUid',?,'inputHash','unconfirmed','outcome','transport_unknown'))
 FROM internal_events WHERE event_id=?`, unknown, model.Now(), uuid.NewString(), binding.ID, binding.SessionID, binding.SessionUID, steered.NotificationEventID)
	require.NoError(t, err)
	api.rejectBusy.Store(true)
	process = fixture.Start()
	corefixture.WaitBinding(t, process, "issue", owner.OwnerID, "ready")
	first := corefixture.RoleWork[ticketpkg.WorkReceipt](t, process, token, "send_to_ticket", corefixture.TicketLifecycle("queued-first", steered.Ticket))
	require.Eventually(t, func() bool {
		var waiting bool
		err := db.QueryRowContext(t.Context(), `SELECT delivery_status='pending' AND attempts->>'$[#-1].errorReason'='session_busy'
 FROM internal_events WHERE event_id=?`, first.NotificationEventID).Scan(&waiting)
		return err == nil && waiting
	}, 6*time.Second, 25*time.Millisecond)
	second := corefixture.RoleWork[ticketpkg.WorkReceipt](t, process, token, "send_to_ticket", corefixture.TicketLifecycle("queued-second", first.Ticket))
	switch scenario {
	case "core-restart":
		process.Stop(t, false)
		process = fixture.Start()
		corefixture.WaitBinding(t, process, "ticket", binding.ID, "ready")
		require.Never(t, func() bool { return api.busyProbes.Load() != 2 }, 1300*time.Millisecond, 25*time.Millisecond)
		observeFixtureIdle(t, boundary, binding)
	case "massd-restart":
		api.restarting.Store(true)
		ref := resource.SessionRef{SessionID: binding.SessionID}
		applied, err := boundary.Svc.GetSession(ref)
		require.NoError(t, err)
		_, err = boundary.Svc.CloseSession(t.Context(), ref)
		require.NoError(t, err)
		// Keep Core alive while replacing the MASS observation with what
		// startup reports after an interruption of an applied Session.
		unconfirmed := boundary.MarkOwnershipUnconfirmed(t, ref, applied.Status.AppliedGeneration)
		require.Equal(t, unconfirmed.Metadata.Generation, unconfirmed.Status.AppliedGeneration)
		require.Positive(t, unconfirmed.Status.AppliedGeneration)
		api.restarting.Store(false)
		require.Eventually(t, func() bool {
			found, err := boundary.Svc.GetSession(ref)
			return api.resumes.Load() == 1 && err == nil && found.Status.Reason == "" &&
				found.Status.AppliedGeneration == unconfirmed.Status.AppliedGeneration
		}, 8*time.Second, 25*time.Millisecond)
		observeFixtureIdle(t, boundary, binding)
		ready := corefixture.WaitBinding(t, process, "ticket", binding.ID, "ready")
		require.Equal(t, binding.SessionUID, ready.SessionUID)
		require.Equal(t, binding.SessionID, ready.SessionID)
		require.Equal(t, binding.Generation, ready.Generation)
		require.False(t, api.unsafeResume.Load())
		require.EqualValues(t, 1, api.resumes.Load())
		require.EqualValues(t, 2, api.busyProbes.Load())
	}
	for _, id := range []string{first.NotificationEventID, second.NotificationEventID} {
		corefixture.WaitWorkEvent(t, process, id, "sent")
		require.Equal(t, 1, reconciliationDeliveryCount(boundary.Driver, boundary.NativeID(t, binding.SessionID), id))
	}
	reminder := waitReminder(t, process, binding)
	corefixture.WaitWorkEvent(t, process, reminder.ReminderEventID, "sent")
	require.Len(t, corefixture.WorkEvents(t, process, replyReminder), 1)
	require.Eventually(t, func() bool { return api.evidenceReads.Load() > 0 }, 5*time.Second, 25*time.Millisecond)
	var unresolved bool
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT delivery_status='dispatching' AND json_array_length(attempts)=1
 AND attempts->>'$[0].outcome'='transport_unknown' FROM internal_events WHERE event_id=?`, unknown).Scan(&unresolved))
	require.True(t, unresolved)
	require.Zero(t, reconciliationDeliveryCount(boundary.Driver, boundary.NativeID(t, binding.SessionID), unknown))
	require.Equal(t, 1, reconciliationDeliveryCount(boundary.Driver, boundary.NativeID(t, binding.SessionID), work.NotificationEventID))
	require.Equal(t, 1, reconciliationDeliveryCount(boundary.Driver, boundary.NativeID(t, binding.SessionID), steered.NotificationEventID))
	boundary.Driver.Mu.Lock()
	var delivered strings.Builder
	for _, input := range boundary.Driver.Inputs[boundary.NativeID(t, binding.SessionID)] {
		for _, block := range input.Content {
			if block.Text != nil {
				delivered.WriteString(block.Text.Text)
			}
		}
	}
	boundary.Driver.Mu.Unlock()
	require.Less(t, strings.Index(delivered.String(), first.NotificationEventID), strings.Index(delivered.String(), second.NotificationEventID))
}

func TestTicketReconciliationContextWaitsForWorkBeforeUnarchiving(t *testing.T) {
	t.Parallel()
	boundary := corefixture.NewRouteBoundary(t)
	boundary.Driver.AllowResume = true
	boundary.Driver.InjectReceipt = runtime.InjectReceipt{Acceptance: runtime.Acceptance{Sent: new(true)}}
	api := &ticketResumeBoundary{API: boundary.Svc}
	fixture := ticketResumeFixture(t, api)
	process := fixture.Start()
	_, token := workBoundaryIssue(t, fixture, process)
	work, binding := reconciliationTicket(t, fixture, process, token, "background-before-work")
	observeFixtureIdle(t, boundary, binding)
	ref := resource.SessionRef{SessionID: binding.SessionID}
	_, err := boundary.Svc.ArchiveSession(ref)
	require.NoError(t, err)
	api.target.Store(&binding.SessionID)

	background := corefixture.RoleWork[ticketpkg.WorkReceipt](t, process, token, "supplement_ticket", corefixture.TicketLifecycle("background", work.Ticket))
	require.Eventually(t, func() bool {
		current := corefixture.ReadRecord[bindingObservation](t, process, "session-bindings/"+binding.ID)
		return current.LastError == "session_not_ready"
	}, 5*time.Second, 25*time.Millisecond)
	corefixture.WaitWorkEvent(t, process, background.NotificationEventID, "pending")
	require.Zero(t, api.unarchives.Load())
	require.Zero(t, api.resumes.Load())

	next := corefixture.RoleWork[ticketpkg.WorkReceipt](t, process, token, "send_to_ticket", corefixture.TicketLifecycle("new-work", background.Ticket))
	corefixture.WaitWorkEvent(t, process, background.NotificationEventID, "sent")
	corefixture.WaitWorkEvent(t, process, next.NotificationEventID, "sent")
	require.EqualValues(t, 1, api.unarchives.Load())
	require.EqualValues(t, 1, api.resumes.Load())
	require.False(t, api.unsafeResume.Load())
	require.Equal(t, 1, reconciliationDeliveryCount(boundary.Driver, boundary.NativeID(t, binding.SessionID), next.NotificationEventID))
}
