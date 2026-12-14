package agentrelay

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/runtime"
)

type loadCleanupSession struct {
	agent.Session
	id                     string
	source                 agent.HistorySource
	eventsErr, closeErr    error
	eventCalls, closeCalls int
}

func (s *loadCleanupSession) ID() string { return s.id }

func (s *loadCleanupSession) ReplaySource() agent.HistorySource { return s.source }

func (*loadCleanupSession) Capabilities() agent.Capabilities { return agent.Capabilities{} }

func (*loadCleanupSession) EffectiveTools() agent.EffectiveTools {
	return agent.EffectiveTools{Elicitation: true}
}

func (s *loadCleanupSession) Events() (agent.EventStream, error) {
	s.eventCalls++
	return nil, s.eventsErr
}

func (s *loadCleanupSession) Close(ctx context.Context) error {
	s.closeCalls++
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.closeErr
}

type loadCleanupProvider struct {
	agent.Core
	native   *loadCleanupSession
	onResume func()
	resumes  int
}

func (*loadCleanupProvider) Start(context.Context) (agent.Capabilities, error) {
	return agent.Capabilities{}, nil
}

func (*loadCleanupProvider) Stop(context.Context) error { return nil }

func (p *loadCleanupProvider) ResumeWithReplay(_ context.Context, options agent.ResumeOptions) (agent.ReplaySession, error) {
	p.resumes++
	if options.SessionID != p.native.id {
		return nil, errors.New("unexpected resume identity")
	}
	if p.onResume != nil {
		p.onResume()
	}
	return p.native, nil
}

func TestClaudeLoadPreRelayFailureCleanup(t *testing.T) {
	for _, phase := range []string{"started-marker", "relay-claim", "relay-claim-close-failure"} {
		t.Run(phase, func(t *testing.T) {
			cwd, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			const id = "11111111-1111-4111-8111-111111111111"
			native := &loadCleanupSession{
				id:        id,
				source:    agent.HistorySource{SessionID: id, Scope: agent.HistoryMainSession},
				eventsErr: errors.New("synthetic Events refusal"),
			}
			closeFailure := errors.New("synthetic native close uncertainty")
			if phase == "relay-claim-close-failure" {
				native.closeErr = &agent.Error{Code: agent.ErrorOutcomeUnknown, Reason: "close_outcome_unknown", Cause: closeFailure}
			}
			provider := &loadCleanupProvider{native: native}
			driver := NewCore(provider, Options{Prepare: func(runtime.SessionSpec, *agent.OpenOptions) error { return nil }})
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			_, err = driver.Start(ctx)
			require.NoError(t, err)
			session := driver.NewSession(runtime.Address{Namespace: "one", SessionName: "loaded"})
			require.NoError(t, err)
			read, cancelRead := context.WithCancel(ctx)
			defer cancelRead()
			if phase == "started-marker" {
				provider.onResume = cancelRead
			}
			_, err = session.Open(read, runtime.OpenRequest{Spec: runtime.SessionSpec{Cwd: cwd}, ResumeID: id, LoadID: "load"})
			require.Error(t, err)
			require.Equal(t, 1, provider.resumes, "failure must occur after native resume succeeds")
			switch phase {
			case "started-marker":
				require.ErrorIs(t, err, context.Canceled)
			default:
				require.Equal(t, 1, native.eventCalls, "failure must reach relay stream acquisition")
			}
			if phase != "started-marker" {
				stream := session.Events()
				_, receiveErr := stream.Next(ctx)
				require.NoError(t, receiveErr)
				ack, cancelAck := context.WithCancel(ctx)
				cancelAck()
				_, receiveErr = stream.Next(ack)
				require.ErrorIs(t, receiveErr, context.Canceled)
			}
			cleanup := session.CancelHistoryLoad(ctx)
			require.Equal(t, 1, native.closeCalls)
			if native.closeErr != nil {
				require.ErrorIs(t, cleanup, closeFailure)
				require.Error(t, driver.Stop(ctx))
				return
			}
			require.NoError(t, cleanup)
			require.NoError(t, driver.Stop(ctx))
		})
	}
}

func TestClaudeCancelLoadRetainsUnsettledReplayHandoff(t *testing.T) {
	load, cancel := context.WithCancel(t.Context())
	defer cancel()
	closed := &closeResultSession{}
	native := &relaySession{Session: closed, events: make(chan agent.Event, 2)}
	native.events <- agent.Event{
		EventID: "01234567-89ab-4cde-8fab-0123456789ab", SessionID: native.ID(), Time: time.Now(),
		Payload: agent.ReplayCompletedPayload{Verification: "test boundary"},
	}
	native.events <- agent.Event{
		EventID: "11234567-89ab-4cde-8fab-0123456789ab", SessionID: native.ID(), Time: time.Now(), ItemID: "live",
		Payload: agent.AgentMessage{MessageID: "live", Content: []agent.ContentBlock{{Text: &agent.ContentBlockText{Text: "accepted output"}}}},
	}
	close(native.events)
	driver := NewCore(&lifecycleProvider{}, Options{})
	target := heldSession(driver, native)
	relay, err := Start(t.Context(), Config{Session: native, Address: target.address, Sink: target.pipe.Send, Replay: &ReplayConfig{
		Context: load, LoadID: "load",
		Complete: func(ctx context.Context) error {
			cancel()
			return ctx.Err()
		},
	}})
	require.NoError(t, err)
	target.relay = relay
	select {
	case <-target.relay.Done():
	case <-time.After(time.Second):
		t.Fatal("replay relay did not settle")
	}
	require.ErrorIs(t, target.relay.WaitReplay(), context.Canceled)

	for range 2 {
		err := target.CancelHistoryLoad(t.Context())
		require.ErrorIs(t, err, context.Canceled)
		require.NotErrorIs(t, err, runtime.ErrResourcesReleased)
		require.Error(t, driver.Stop(t.Context()))
	}
	require.Equal(t, 1, closed.closes)
}

type replayHandoffSession struct {
	*closeResultSession
	markerTaken chan struct{}
	releaseTail chan struct{}
	closed      chan struct{}
	markerRead  bool
}

func (*replayHandoffSession) ID() string                           { return "native" }
func (s *replayHandoffSession) Events() (agent.EventStream, error) { return s, nil }
func (s *replayHandoffSession) Next(ctx context.Context) (agent.Event, error) {
	if !s.markerRead {
		s.markerRead = true
		close(s.markerTaken)
		<-ctx.Done()
		return agent.Event{
			EventID: "01234567-89ab-4cde-8fab-0123456789ab", SessionID: s.ID(), Time: time.Now(),
			Payload: agent.ReplayCompletedPayload{Verification: "test boundary"},
		}, nil
	}
	select {
	case <-s.releaseTail:
		return agent.Event{}, io.EOF
	case <-ctx.Done():
		return agent.Event{}, ctx.Err()
	}
}

func (s *replayHandoffSession) Close(ctx context.Context) error {
	err := s.closeResultSession.Close(ctx)
	close(s.closed)
	return err
}

func TestClaudeCancelLoadRetriesReplayHandoffWithEmptyTail(t *testing.T) {
	ctx, timeout := context.WithTimeout(t.Context(), 3*time.Second)
	defer timeout()
	load, cancel := context.WithCancel(ctx)
	defer cancel()
	native := &replayHandoffSession{
		closeResultSession: &closeResultSession{},
		markerTaken:        make(chan struct{}),
		releaseTail:        make(chan struct{}),
		closed:             make(chan struct{}),
	}
	driver := NewCore(&lifecycleProvider{}, Options{})
	target := heldSession(driver, native)
	relay, err := Start(t.Context(), Config{Session: native, Address: target.address, Sink: target.pipe.Send, Replay: &ReplayConfig{
		Context: load, LoadID: "load",
		Complete: func(context.Context) error {
			t.Error("canceled replay must not enqueue a completion marker")
			return nil
		},
	}})
	require.NoError(t, err)
	target.relay = relay
	go func() {
		if err := target.relay.WaitReplay(); !errors.Is(err, context.Canceled) {
			t.Errorf("load result = %v, want context canceled", err)
		}
	}()
	select {
	case <-native.markerTaken:
	case <-ctx.Done():
		t.Fatal("SDK did not reach the completion marker")
	}
	cancel()
	firstWait, abandon := context.WithCancel(ctx)
	defer abandon()
	first := make(chan error, 1)
	go func() { first <- target.CancelHistoryLoad(firstWait) }()
	select {
	case <-native.closed:
	case <-ctx.Done():
		t.Fatal("the load did not return cancellation before the SDK tail check")
	}
	abandon()
	require.ErrorIs(t, <-first, context.Canceled)
	require.Error(t, driver.Stop(t.Context()))

	close(native.releaseTail)
	for range 2 {
		require.NoError(t, target.CancelHistoryLoad(ctx))
	}
	require.ErrorIs(t, target.relay.WaitReplay(), context.Canceled)
	require.NoError(t, target.relay.DeliveryErr())
	require.Equal(t, 1, native.closes)

	require.NoError(t, driver.Stop(ctx))
}

func (*loadCleanupSession) Status() agent.SessionStatus { return (agent.SessionStatus{}).Clone() }
