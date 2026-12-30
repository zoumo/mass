package service

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

func TestSessionHandoffRejectsQueuedOldCloseAndArchive(t *testing.T) {
	for _, test := range []struct {
		name string
		mode closeMode
	}{
		{name: "close", mode: closeOnly},
		{name: "archiveForce", mode: archiveForce},
	} {
		t.Run(test.name, func(t *testing.T) {
			driver := &exitFixtureDriver{}
			svc, _, old, _ := exitFixture(t, driver)
			ref := resource.SessionRef{SessionID: old.session.Status.SessionID}
			unlock, err := svc.sessionOperation(ref.SessionID)
			require.NoError(t, err)
			unlock = sync.OnceFunc(unlock)
			defer unlock()
			done := make(chan error, 1)
			go func() {
				_, err := svc.closeSession(t.Context(), ref, nil, test.mode)
				done <- err
			}()
			require.Eventually(t, func() bool {
				svc.mu.Lock()
				defer svc.mu.Unlock()
				return svc.sessionOps[ref.SessionID].users == 2
			}, time.Second, time.Millisecond)
			target := switchExitFixture(t, svc, old)
			unlock()
			require.ErrorIs(t, <-done, runtime.ErrFailedPrecondition)
			current, err := svc.meta.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, target, current)
			require.Zero(t, driver.closes.Load())
			retry, err := svc.sessionOperation(ref.SessionID)
			require.NoError(t, err, "rejected operation must release its admission fence")
			retry()
		})
	}
}

func TestSessionHandoffParkedExitRetiresOnlyOriginalLane(t *testing.T) {
	driver := &exitFixtureDriver{}
	svc, run, old, native := exitFixture(t, driver)
	run.runtimeName = old.session.Spec.RuntimeRef
	target := switchExitFixture(t, svc, old)
	svc.releaseExitedSession(t.Context(), run, old, native.SessionID, native.Source)
	svc.mu.Lock()
	remaining := run.lanes[native.SessionID]
	svc.mu.Unlock()
	require.Nil(t, remaining)
	require.EqualValues(t, 1, driver.closes.Load())
	ref := resource.SessionRef{SessionID: native.SessionID}
	current, err := svc.meta.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, target, current)
	require.Equal(t, old.session.Status.NativeID, current.Recovery.Previous[old.session.Spec.RuntimeRef].NativeID)
}

func TestSessionHandoffCleanupCannotActOnLaterRoute(t *testing.T) {
	driver := &exitFixtureDriver{}
	svc, run, old, _ := exitFixture(t, driver)
	run.runtimeName = old.session.Spec.RuntimeRef
	captured := handoffSource{run: run, lane: old, route: old.route}
	require.Equal(t, "notNeeded", svc.releaseHandoffSource(t.Context(), captured))
	svc.mu.Lock()
	old.parked, old.route = true, old.route+2
	svc.mu.Unlock()
	require.Equal(t, "notNeeded", svc.releaseHandoffSource(t.Context(), captured))
	require.Zero(t, driver.closes.Load())
}

type gatedHandoffClose struct {
	started chan struct{}
	unblock chan struct{}
}

func (driver gatedHandoffClose) CloseSession(ctx context.Context, _ string) error {
	close(driver.started)
	select {
	case <-driver.unblock:
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestSessionHandoffSettlesReleaseAfterResponseBudget(t *testing.T) {
	driver := gatedHandoffClose{started: make(chan struct{}), unblock: make(chan struct{})}
	svc, run, old, native := exitFixture(t, driver)
	run.runtimeName = old.session.Spec.RuntimeRef
	target := switchExitFixture(t, svc, old)
	svc.mu.Lock()
	old.processExited = true
	svc.mu.Unlock()

	result := svc.stopHandoffSource(t.Context(), handoffSource{run: run, lane: old, route: old.route})
	close(driver.unblock)
	require.Equal(t, "unconfirmed", result)
	select {
	case <-driver.started:
	default:
		t.Fatal("source close did not start")
	}
	require.Eventually(t, func() bool {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		return run.lanes[native.SessionID] == nil
	}, time.Second, time.Millisecond)
	current, err := svc.meta.GetSession(resource.SessionRef{SessionID: native.SessionID})
	require.NoError(t, err)
	require.Equal(t, target, current)
}

func TestSessionHandoffOmitsSensitiveTextBeforeTruncation(t *testing.T) {
	for _, content := range [][]agent.ContentBlock{
		{events.Text("Authorization:"), events.Text("Bearer synthetic-marker")},
		{events.Text(strings.Repeat("context ", 160) + "API_KEY=synthetic-marker")},
		{events.Text("不得外传：synthetic-marker")},
		{events.Text("Endpoint https://name:synthetic-marker@host.invalid")},
	} {
		require.Empty(t, handoffText(content))
		require.Empty(t, handoffUserText(content))
	}
	require.Equal(t, "Continue the task", handoffText([]agent.ContentBlock{events.Text("Continue the task")}))
}

func TestSessionHandoffFiltersAcceptedPrivateJournalQuote(t *testing.T) {
	svc, _, old, _ := exitFixture(t, &exitFixtureDriver{})
	session := old.session
	id := session.Status.SessionID
	sent := true
	record := func(inputID, value string, acceptance *bool) {
		_, err := svc.writeInputJournal(session, events.InputJournal{
			NativeID: session.Status.NativeID, Generation: session.Metadata.Generation,
			Request: agent.UserSubmitRequest{
				InputID: inputID, AttemptID: uuid.NewString(), Purpose: agent.UserInputPurposeUser, Original: []agent.ContentBlock{events.Text(value)},
			},
			Result: &agent.InputReceipt{Result: agent.InputApplied, Acceptance: agent.Acceptance{Sent: acceptance}},
		})
		require.NoError(t, err)
	}
	record("unsafe", "Authorization: Bearer SYNTHETIC_JOURNAL_CREDENTIAL", &sent)
	record("unconfirmed", "SYNTHETIC_UNAPPROVED_QUOTE", nil)
	record("safe", "Finish the remaining step", &sent)
	_, tail, err := svc.history.CommittedBounds(id, "")
	require.NoError(t, err)
	last, err := svc.history.ReadCommitted(id, tail)
	require.NoError(t, err)
	prefix := svc.handoffPrefixFor(session, "another-native", resource.HandoffHistory{Through: tail, EndEventID: last.EventID})
	require.Contains(t, prefix, "Finish the remaining step")
	require.NotContains(t, prefix, "SYNTHETIC_JOURNAL_CREDENTIAL")
	require.NotContains(t, prefix, "SYNTHETIC_UNAPPROVED_QUOTE")
}

func switchExitFixture(t *testing.T, svc *Service, old *lane) resource.Session {
	t.Helper()
	current := old.session
	current.Spec.RuntimeRef = "target"
	current.Status.NativeID = "target-native"
	current.Recovery.RuntimeUID = "target-runtime"
	current.Recovery.Route++
	current.Recovery.Previous = map[string]resource.SessionTarget{
		old.session.Spec.RuntimeRef: {NativeID: old.session.Status.NativeID, RuntimeUID: "source-runtime", Spec: old.session.Spec.SessionSpec},
	}
	ref := resource.SessionRef{SessionID: current.Status.SessionID}
	source, err := svc.meta.GetSession(ref)
	require.NoError(t, err)
	source.Recovery.RuntimeUID = "source-runtime"
	source, err = svc.meta.UpdateSession(source)
	require.NoError(t, err)
	current.Metadata = source.Metadata
	target, err := svc.meta.UpdateSession(current)
	require.NoError(t, err)
	svc.mu.Lock()
	old.parked = true
	svc.mu.Unlock()
	return target
}
