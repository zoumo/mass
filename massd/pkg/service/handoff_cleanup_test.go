package service

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
)

func TestSessionHandoffRejectsQueuedOldCloseAndArchive(t *testing.T) {
	for _, test := range []struct {
		name      string
		mode      closeMode
		readFault bool
	}{
		{name: "close", mode: closeOnly},
		{name: "archiveForce", mode: archiveForce},
		{name: "closeReadFailure", mode: closeOnly, readFault: true},
		{name: "archiveForceReadFailure", mode: archiveForce, readFault: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			driver := &exitFixtureDriver{}
			svc, _, old, _ := exitFixture(t, driver)
			fault := &handoffCloseReadFault{MetaStore: svc.meta, err: errors.New("injected original-route read failure")}
			svc.meta = fault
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
			fault.next.Store(test.readFault)
			unlock()
			operationErr := <-done
			current, err := svc.meta.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, target, current)
			if test.readFault {
				require.ErrorIs(t, operationErr, fault.err)
			} else {
				require.ErrorIs(t, operationErr, runtime.ErrFailedPrecondition)
			}
			require.Zero(t, driver.closes.Load())
			retry, err := svc.sessionOperation(ref.SessionID)
			require.NoError(t, err, "rejected operation must release its admission fence")
			retry()
		})
	}
}

type handoffCloseReadFault struct {
	metastore.MetaStore
	next atomic.Bool
	err  error
}

func (fault *handoffCloseReadFault) GetSession(ref resource.SessionRef) (resource.Session, error) {
	if fault.next.Swap(false) {
		return resource.Session{}, fault.err
	}
	return fault.MetaStore.GetSession(ref)
}

func TestSessionHandoffRejectsExitBetweenReturnPrecheckAndCommit(t *testing.T) {
	driver := &exitFixtureDriver{}
	svc, run, old, native := exitFixture(t, driver)
	run.runtimeName, run.runtimeUID, run.generation = old.session.Spec.RuntimeRef, "source-runtime", 1
	target := switchExitFixture(t, svc, old)
	ref := resource.SessionRef{SessionID: target.Status.SessionID}
	options := resource.SessionHandoff{Target: resource.SessionHandoffTarget{RuntimeRef: run.runtimeName}}
	native.SessionID = old.session.Status.NativeID
	svc.mu.Lock()
	eligibleBeforeExit := canReactivateHandoffLane(old, native.SessionID)
	old.processExited = true
	_, _, err := svc.commitHandoff(ref, target, options, run, old, nil, native, old.session.Spec.SessionSpec, events.Idle, resource.HandoffHistory{}, 0, false)
	svc.mu.Unlock()
	require.True(t, eligibleBeforeExit)
	require.ErrorContains(t, err, "handoff_target_conflict")
	current, err := svc.meta.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, target, current)
	require.Zero(t, driver.closes.Load())
}

func TestSessionHandoffRejectsGenerationChangeWhileQueued(t *testing.T) {
	driver := &exitFixtureDriver{}
	svc, _, old, _ := exitFixture(t, driver)
	ref := resource.SessionRef{SessionID: old.session.Status.SessionID}
	unlock, err := svc.sessionOperation(ref.SessionID)
	require.NoError(t, err)
	unlock = sync.OnceFunc(unlock)
	defer unlock()

	done := make(chan error, 1)
	go func() {
		_, err := svc.HandoffSession(t.Context(), ref, resource.SessionHandoff{
			Target: resource.SessionHandoffTarget{RuntimeRef: "next"},
			Prompt: &runtime.Input{Content: []events.ContentBlock{events.Text("do not send after route change")}},
		})
		done <- err
	}()
	require.Eventually(t, func() bool {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		return svc.sessionOps[ref.SessionID].users == 2
	}, time.Second, time.Millisecond)
	changed, err := svc.meta.GetSession(ref)
	require.NoError(t, err)
	generation := changed.Metadata.Generation
	changed.Spec.Config = &runtime.InitialSessionConfig{Model: "concurrent-model"}
	changed, err = svc.meta.UpdateSession(changed)
	require.NoError(t, err)
	require.Greater(t, changed.Metadata.Generation, generation)
	unlock()

	require.ErrorContains(t, <-done, "handoff_target_conflict")
	current, err := svc.meta.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, changed, current)
	require.Zero(t, driver.closes.Load())
}

type handoffBlockedSubmission struct {
	runtime.Session
	nativeID string
	started  chan struct{}
	finish   chan bool
}

func (peer handoffBlockedSubmission) SubmitUserInput(ctx context.Context, request agent.UserSubmitRequest) (agent.UserSubmitResult, error) {
	close(peer.started)
	if !<-peer.finish {
		return agent.UserSubmitResult{}, errors.New("test canceled pending submission")
	}
	result, err := (dialogueSubmitter{sent: func(agent.UserSubmitRequest) {}}).SubmitUserInput(ctx, request)
	result.Submitted.Root = peer.nativeID
	return result, err
}

func (handoffBlockedSubmission) Cancel(context.Context) (runtime.CancelReceipt, error) {
	return runtime.CancelReceipt{Result: "controlAcknowledged"}, nil
}

type handoffTargetSubmission struct {
	runtime.Session
	inputs chan runtime.Input
}

type handoffConfigPeer struct {
	runtime.Session
	model    string
	outbound chan string
}

func (peer *handoffConfigPeer) SetConfig(_ context.Context, change runtime.ConfigChange) (runtime.ConfigReceipt, error) {
	peer.model = change.Value
	return runtime.ConfigReceipt{Acceptance: runtime.Acceptance{Sent: new(true), NativeAccepted: new(true)}}, nil
}

func (peer *handoffConfigPeer) SendPrompt(context.Context, runtime.Input) (runtime.InputReceipt, error) {
	peer.outbound <- peer.model
	return runtime.InputReceipt{Submission: "synthetic", Result: agent.InputApplied, Acceptance: runtime.Acceptance{Sent: new(true)}}, nil
}

type handoffConfigWriteFault struct {
	metastore.MetaStore
	entered chan struct{}
	release chan struct{}
}

func (fault handoffConfigWriteFault) UpdateSession(next resource.Session) (resource.Session, error) {
	if next.Spec.Config != nil && next.Spec.Config.Model == "competing-model" {
		close(fault.entered)
		<-fault.release
		return resource.Session{}, errors.New("injected configuration write failure")
	}
	return fault.MetaStore.UpdateSession(next)
}

func TestSessionHandoffInputAfterNativeConfigWriteFailure(t *testing.T) {
	svc, _, old, _ := exitFixture(t, &exitFixtureDriver{})
	target := switchExitFixture(t, svc, old)
	target.Spec.Config = &runtime.InitialSessionConfig{Model: "chosen-model"}
	var err error
	target, err = svc.meta.UpdateSession(target)
	require.NoError(t, err)
	ref := resource.SessionRef{SessionID: target.Status.SessionID}
	peer := &handoffConfigPeer{model: target.Spec.Config.Model, outbound: make(chan string, 4)}
	bound := (&sessionBinding{Session: peer}).openedLane(target, events.NewSource())
	fault := handoffConfigWriteFault{MetaStore: svc.meta, entered: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(fault.release) })
	defer release()
	svc.mu.Lock()
	svc.runs[target.Spec.RuntimeRef] = &runBinding{started: true, runtimeName: target.Spec.RuntimeRef, lanes: map[string]*lane{ref.SessionID: bound}}
	svc.meta = fault
	svc.mu.Unlock()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	type configResult struct {
		out resource.ConfigUpdated
		err error
	}
	configured := make(chan configResult, 1)
	go func() {
		out, err := svc.SetSessionConfig(ctx, ref, runtime.ConfigChange{ID: agent.ConfigModel, Value: "competing-model"})
		configured <- configResult{out, err}
	}()
	select {
	case <-fault.entered:
	case result := <-configured:
		t.Fatalf("config did not reach persistence: %v", result.err)
	case <-ctx.Done():
		t.Fatal("config did not reach persistence")
	}
	require.Equal(t, "competing-model", peer.model)

	input := runtime.Input{InputID: "handoff-config-race", Content: []events.ContentBlock{events.Text("Continue")}}
	type inputResult struct {
		receipt runtime.InputReceipt
		err     error
	}
	sent := make(chan inputResult, 1)
	go func() {
		receipt, err := svc.sendPrompt(ctx, target, input, promptAttachment{lane: bound, requireConfirmedConfig: true})
		sent <- inputResult{receipt, err}
	}()
	require.Eventually(t, func() bool {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		return bound.inputInFlight
	}, time.Second, time.Millisecond)
	release()
	config := <-configured
	require.ErrorContains(t, config.err, "config_persistence_failed")
	require.Equal(t, new(true), config.out.Receipt.Acceptance.NativeAccepted)
	current, err := svc.meta.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, target.Metadata.Generation, current.Metadata.Generation)
	require.Equal(t, "chosen-model", current.Spec.Config.Model)

	result := <-sent
	select {
	case model := <-peer.outbound:
		t.Fatalf("handoff input dispatched with native model %q, chosen model %q (error %v)", model, target.Spec.Config.Model, result.err)
	default:
	}
	receipt, outcome := initialInputOutcome("handoff", result.receipt, result.err)
	require.NotNil(t, outcome)
	require.Equal(t, "handoff_input_config_unconfirmed", outcome.Reason)
	require.Equal(t, new(false), receipt.Acceptance.Sent)
	_, err = svc.InputEvidence(ref, input.InputID)
	require.ErrorIs(t, err, store.ErrNotFound)
	retry, err := svc.HandoffSession(ctx, ref, resource.SessionHandoff{
		Target: resource.SessionHandoffTarget{RuntimeRef: target.Spec.RuntimeRef, Model: "chosen-model"}, Prompt: &input,
	})
	require.ErrorContains(t, err, "handoff_target_is_current")
	require.Nil(t, retry.PromptReceipt)
	require.Empty(t, peer.outbound)
	t.Log("native competing-model accepted; store remains chosen-model at the same generation; no handoff input or retry dispatched")

	restored, err := svc.SetSessionConfig(ctx, ref, runtime.ConfigChange{ID: agent.ConfigModel, Value: "chosen-model"})
	require.NoError(t, err)
	require.Equal(t, runtime.ConfigPersistenceUnchanged, restored.Receipt.Persistence)
	require.Equal(t, target.Metadata.Generation, restored.Session.Metadata.Generation)
	input.InputID = "new-explicit-user-input"
	applied, err := svc.sendPrompt(ctx, target, input, promptAttachment{lane: bound, requireConfirmedConfig: true})
	require.NoError(t, err)
	require.Equal(t, input.InputID, applied.InputID)
	require.Len(t, peer.outbound, 1)
	require.Equal(t, "chosen-model", <-peer.outbound)
	t.Log("explicit correction restored chosen-model; one new explicitly requested input dispatched using chosen-model")
}

func (peer handoffTargetSubmission) SendPrompt(_ context.Context, input runtime.Input) (runtime.InputReceipt, error) {
	peer.inputs <- input
	return runtime.InputReceipt{Result: agent.InputApplied, Acceptance: runtime.Acceptance{Sent: new(true)}}, nil
}

func TestSessionHandoffRetainsQueueWhileOldSubmissionIsAdmitted(t *testing.T) {
	for _, exited := range []bool{false, true} {
		name := "interrupt"
		if exited {
			name = "already-exited"
		}
		t.Run(name, func(t *testing.T) {
			driver := &exitFixtureDriver{}
			svc, run, old, native := exitFixture(t, driver)
			run.runtimeName = old.session.Spec.RuntimeRef
			old.ledger = &dialogueState{}
			peer := handoffBlockedSubmission{Session: old.binding.Session, nativeID: old.session.Status.NativeID, started: make(chan struct{}), finish: make(chan bool, 1)}
			old.binding.Session = peer
			unblock := sync.OnceFunc(func() { peer.finish <- false })
			defer unblock()
			ref := resource.SessionRef{SessionID: native.SessionID}
			work := make(chan error, 1)
			go func() {
				_, err := svc.SendPrompt(t.Context(), ref, runtime.Input{InputID: "old-admitted", Content: []events.ContentBlock{events.Text("Delayed old user message")}})
				work <- err
			}()
			select {
			case <-peer.started:
			case err := <-work:
				t.Fatalf("old submission rejected: %v", err)
			case <-time.After(3 * time.Second):
				t.Fatal("old submission never admitted")
			}
			target := switchExitFixture(t, svc, old)
			targetPeer := handoffTargetSubmission{inputs: make(chan runtime.Input, 1)}
			bound := (&sessionBinding{Session: targetPeer}).openedLane(target, events.NewSource())
			bound.ledger = old.ledger
			svc.mu.Lock()
			old.processExited = exited
			svc.runs[target.Spec.RuntimeRef] = &runBinding{started: true, lanes: map[string]*lane{ref.SessionID: bound}}
			svc.mu.Unlock()
			source := handoffSource{run: run, lane: old, route: old.route}
			cleanup, cancel := context.WithTimeout(t.Context(), time.Second)
			result := svc.releaseHandoffSource(cleanup, source)
			cancel()
			svc.mu.Lock()
			owned := run.lanes[native.SessionID] == old
			svc.mu.Unlock()
			if !owned {
				unblock()
				<-work
				<-old.done
				t.Fatal("source cleanup retired the queue before the admitted user event could be enqueued")
			}
			require.Equal(t, "unconfirmed", result)
			require.EqualValues(t, 1, driver.closes.Load())
			current, err := svc.meta.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, target, current)

			continuation, cancel := context.WithTimeout(t.Context(), time.Second)
			_, err = svc.SendPrompt(continuation, ref, runtime.Input{InputID: "new-target-input", Content: []events.ContentBlock{events.Text("继续")}})
			cancel()
			require.NoError(t, err, "the old submission must not hold up work on the new target")
			require.Equal(t, "继续", (<-targetPeer.inputs).Content[0].Text.Text)
			peer.finish <- true
			require.NoError(t, <-work)
			svc.releaseExitedSession(t.Context(), run, old, native.SessionID, native.Source)
			select {
			case <-old.done:
			case <-time.After(time.Second):
				t.Fatal("process exit did not retire the original lane after its producer settled")
			}
			require.EqualValues(t, 1, driver.closes.Load())
			_, tail, err := svc.history.CommittedBounds(native.SessionID, "")
			require.NoError(t, err)
			last, err := svc.history.ReadCommitted(native.SessionID, tail)
			require.NoError(t, err)
			user, ok := last.Payload().(agent.DialogueUser)
			require.True(t, ok)
			require.Equal(t, "old-admitted", user.InputID)
			require.Equal(t, old.session.Status.NativeID, user.Root)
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
	prefix, err := svc.handoffPrefixFor(session, "another-native", resource.HandoffHistory{Through: tail, EndEventID: last.EventID})
	require.NoError(t, err)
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
